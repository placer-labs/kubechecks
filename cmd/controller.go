package cmd

import (
	"context"
	"fmt"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/zapier/kubechecks/pkg/app_watcher"

	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/container"
	"github.com/zapier/kubechecks/pkg/queue"
	"github.com/zapier/kubechecks/pkg/server"
	"github.com/zapier/kubechecks/telemetry"
)

// ControllerCmd represents the run command
var ControllerCmd = &cobra.Command{
	Use:   "controller",
	Short: "Start the VCS Webhook handler.",
	Long:  ``,
	Run: func(cmd *cobra.Command, args []string) {
		ctx := context.Background()

		log.Info().
			Str("git-tag", pkg.GitTag).
			Str("git-commit", pkg.GitCommit).
			Msg("Starting KubeChecks")

		log.Info().Msg("parsing configuration")
		cfg, err := config.New()
		if err != nil {
			log.Fatal().Err(err).Msg("failed to parse configuration")
		}

		ctr, err := container.New(ctx, cfg)
		if err != nil {
			log.Fatal().Err(err).Msg("failed to create container")
		}

		// watch app modifications, if necessary
		var appWatcher *app_watcher.ApplicationWatcher
		var appSetWatcher *app_watcher.ApplicationSetWatcher
		if cfg.MonitorAllApplications {
			appWatcher, err = app_watcher.NewApplicationWatcher(ctr, ctx)
			if err != nil {
				log.Fatal().Err(err).Msg("failed to create watch applications")
			}
			go appWatcher.Run(ctx, 1)

			appSetWatcher, err = app_watcher.NewApplicationSetWatcher(ctr, ctx)
			if err != nil {
				log.Fatal().Err(err).Msg("failed to create watch application sets")
			}
			go appSetWatcher.Run(ctx)
		} else {
			log.Info().Msgf("not monitoring applications, MonitorAllApplications: %+v", cfg.MonitorAllApplications)
		}

		log.Info().Strs("locations", cfg.PoliciesLocation).Msg("processing policies locations")
		if err = processLocations(ctx, ctr, cfg.PoliciesLocation); err != nil {
			log.Fatal().Err(err).Msg("failed to process policy locations")
		}

		log.Info().Strs("locations", cfg.SchemasLocations).Msg("processing schemas locations")
		if err = processLocations(ctx, ctr, cfg.SchemasLocations); err != nil {
			log.Fatal().Err(err).Msg("failed to process schema locations")
		}

		processors, err := getProcessors(ctr)
		if err != nil {
			log.Fatal().Err(err).Msg("failed to create processors")
		}

		t, err := initTelemetry(ctx, cfg)
		if err != nil {
			log.Panic().Err(err).Msg("Failed to initialize telemetry")
		}
		defer t.Shutdown()

		// Create AI review checker (nil if disabled)
		aiReviewChecker := getAIReviewChecker(ctr)

		// Create server
		srv := server.NewServer(ctr, processors, aiReviewChecker)
		if cfg.LeaderElection {
			lock, err := newLeaseLock(cfg)
			if err != nil {
				// Checks don't need the lease: keep serving, and leave the
				// leader-only work to a replica that can take it.
				log.Error().Err(err).Msg("leader election is unavailable: this replica serves webhooks and runs checks, but skips webhook registration and the startup catch-up")
				srv.SkipStartupTasks()
			} else {
				srv.UseLeaderElection(lock)
			}
		}

		// Gate /ready on the informer caches being synced. Until the
		// app/appset watchers have completed their initial list, a webhook
		// hitting this pod would see an empty VcsToArgoMap and silently
		// match no apps. With this check, kubelet keeps the pod out of
		// the Service endpoint set until it can actually do useful work.
		if appWatcher != nil {
			srv.AddReadinessCheck("application-informer-synced", func() error {
				if !appWatcher.HasSynced() {
					return fmt.Errorf("application informer not yet synced")
				}
				return nil
			})
		}
		if appSetWatcher != nil {
			srv.AddReadinessCheck("applicationset-informer-synced", func() error {
				if !appSetWatcher.HasSynced() {
					return fmt.Errorf("applicationset informer not yet synced")
				}
				return nil
			})
		}

		// Start HTTP server in background
		log.Info().Msg("starting web server")
		go func() {
			if err := srv.Start(ctx); err != nil {
				log.Fatal().Err(err).Msg("failed to start web server")
			}
		}()

		// Wait for shutdown signal
		log.Info().Msg("listening for requests")
		waitForShutdown()

		// Begin graceful shutdown, bounded so it finishes inside the pod's grace period
		log.Info().
			Dur("timeout", cfg.ShutdownTimeout).
			Dur("delay", cfg.ShutdownDelay).
			Msg("shutting down gracefully")
		shutdownServer(srv, cfg.ShutdownTimeout, cfg.ShutdownDelay)

		// Shutdown kubechecks controller resources such as repo worker
		ctr.Shutdown()

		log.Info().Msg("shutdown complete")
	},
}

func initTelemetry(ctx context.Context, cfg config.ServerConfig) (*telemetry.OperatorTelemetry, error) {
	return telemetry.Init(
		ctx, "kubechecks", pkg.GitTag, pkg.GitCommit,
		cfg.EnableOtel, cfg.OtelCollectorHost, cfg.OtelCollectorPort,
	)
}

// shutdownServer spends the timeout in three steps:
//  1. delay: /ready fails while webhooks are still accepted, so the endpoint
//     removal reaches the Service and ingress before anything is refused;
//  2. drain: new webhooks get 503 and queued requests are dropped with a PR
//     comment, while running checks get the rest of the time to finish;
//  3. grace: checks still running are cancelled and report their status,
//     then the HTTP listener closes.
func shutdownServer(srv *server.Server, timeout, delay time.Duration) {
	reserved := queue.DefaultCancelGrace + server.HTTPShutdownTimeout
	if timeout <= reserved {
		log.Warn().
			Dur("timeout", timeout).
			Dur("needed", reserved).
			Msg("shutdown timeout is too short: running checks are cancelled at once, and exit may take longer than the timeout")
	}
	deadline := time.Now().Add(timeout)
	drainDeadline := deadline.Add(-reserved)

	if maxDelay := time.Until(drainDeadline) / 2; delay > maxDelay {
		log.Warn().
			Dur("delay", delay).
			Dur("timeout", timeout).
			Msg("shutdown delay leaves no time to drain, shortening it")
		delay = max(maxDelay, 0)
	}

	srv.BeginShutdown()
	if delay > 0 {
		log.Info().Dur("delay", delay).Msg("not ready, waiting for endpoints to update")
		time.Sleep(delay)
	}

	ctx, cancel := context.WithDeadline(context.Background(), drainDeadline)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Error().Err(err).Msg("server shutdown failed")
	}
}

// waitForShutdown blocks until a termination signal is received. After it
// returns, a second SIGTERM or SIGINT stops the process immediately.
func waitForShutdown() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	<-ctx.Done()
	stop()
	log.Info().Msg("received shutdown signal, a second one exits immediately")
}

func panicIfError(err error) {
	if err != nil {
		panic(err)
	}
}

func init() {
	RootCmd.AddCommand(ControllerCmd)

	flags := ControllerCmd.Flags()
	stringFlag(flags, "fallback-k8s-version", "Fallback target Kubernetes version for schema / upgrade checks (KUBECHECKS_FALLBACK_K8S_VERSION).",
		newStringOpts().withDefault("1.23.0"))
	boolFlag(flags, "show-debug-info", "Set to true to print debug info to the footer of MR comments (KUBECHECKS_SHOW_DEBUG_INFO).")

	stringFlag(flags, "argocd-repository-endpoint", `Location of the argocd repository service endpoint.`,
		newStringOpts().withDefault("argocd-repo-server.argocd:8081"))
	boolFlag(flags, "argocd-repository-insecure", `True if you need to skip validating the grpc tls certificate.`,
		newBoolOpts().withDefault(true))
	boolFlag(flags, "argocd-send-full-repository", `Set to true if you want to try to send the full repository to ArgoCD when generating manifests.`)
	boolFlag(flags, "argocd-server-side-diff", `Ask the ArgoCD API to compute diffs with a server-side apply dry run, so fields set by defaulting or mutating webhooks stop showing as changes.`)
	int64Flag(flags, "argocd-server-side-diff-concurrency", "Maximum concurrent server-side diff batches per application.",
		newInt64Opts().withDefault(4))
	int64Flag(flags, "argocd-server-side-diff-max-batch-kb", "Maximum server-side diff request batch size in KB.",
		newInt64Opts().withDefault(250))
	stringFlag(flags, "label-filter", `(Optional) If set, The label that must be set on an MR (as "kubechecks:<value>") for kubechecks to process the merge request webhook. Adding that label to an open MR checks it right away (KUBECHECKS_LABEL_FILTER).`)
	stringFlag(flags, "openai-api-token", "OpenAI API Token.")
	stringFlag(flags, "webhook-url-base", "The endpoint to listen on for incoming PR/MR event webhooks. For example, 'https://checker.mycompany.com'.")
	stringFlag(flags, "webhook-url-prefix", "If your application is running behind a proxy that uses path based routing, set this value to match the path prefix. For example, '/hello/world'.")
	stringFlag(flags, "webhook-secret", "Optional secret key for validating the source of incoming webhooks.")
	boolFlag(flags, "monitor-all-applications", "Monitor all applications in argocd automatically.",
		newBoolOpts().withDefault(true))
	boolFlag(flags, "ensure-webhooks", "Ensure that webhooks are created in repositories referenced by argo.")
	boolFlag(flags, "leader-election", "Run webhook registration and the startup catch-up on one replica only, the holder of a Lease. Turn it on when running more than one replica. Needs a Role that allows managing Leases in the pod's namespace.")
	stringFlag(flags, "leader-election-lease-name", "Name of the Lease used for leader election. Defaults to 'kubechecks', or 'kubechecks-<identifier>' with an identifier, so instances in one namespace don't share it.")
	stringFlag(flags, "leader-election-namespace", "Namespace of the Lease used for leader election. Defaults to the pod's namespace.")
	stringSliceFlag(flags, "catchup-repos", "Repositories whose open pull requests are checked at startup when their head commit has no status from this instance, such as those whose webhooks arrived while kubechecks was down. A commit with any status, pending included, is left alone. At most half the repo queue per repository. A comma-separated list of clone urls (https or ssh) or 'owner/repo' paths. Empty turns it off. Every replica runs it, or with leader election only the leader. It reads the status of this instance's identifier, so give each instance on the same repositories its own identifier.")
	stringFlag(flags, "repo-refresh-interval", "Interval between static repo refreshes (for schemas and policies).",
		newStringOpts().withDefault("5m"))

	panicIfError(viper.BindPFlags(flags))
}
