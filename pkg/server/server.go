package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/pprof"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/heptiolabs/healthcheck"
	"github.com/labstack/echo-contrib/echoprometheus"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog/log"
	"github.com/ziflex/lecho/v3"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/zapier/kubechecks/pkg/checks"
	"github.com/zapier/kubechecks/pkg/container"
	"github.com/zapier/kubechecks/pkg/queue"
	"github.com/zapier/kubechecks/pkg/vcs"
)

const KubeChecksHooksPathPrefix = "/hooks"

// ReadinessCheck returns nil when the component it guards is ready to
// serve traffic. Used to gate the HTTP /ready probe so a freshly-started
// pod is not added to the Service before its informer caches have synced —
// otherwise webhook traffic would hit a pod that sees an empty
// VcsToArgoMap and silently match no apps.
type ReadinessCheck struct {
	Name  string
	Check func() error
}

type Server struct {
	ctr             container.Container
	processors      []checks.ProcessorEntry
	aiReviewChecker queue.AIReviewChecker
	queueManager    *queue.QueueManager
	readinessChecks []ReadinessCheck
	shuttingDown    atomic.Bool

	// leaderLock, when set, limits the startup tasks to the leader.
	leaderLock resourcelock.Interface
	// leaseTimings override the lease timings in tests.
	leaseTimings struct{ lease, renew, retry time.Duration }

	// mu guards the listeners, which Start creates in its own goroutine
	// while Shutdown may run at any time.
	mu    sync.Mutex
	echo  *echo.Echo
	admin *http.Server
	// skipStartupTasks is set when leader election is on but unavailable.
	skipStartupTasks bool
	// stopElection leaves the leader election, releasing the lease.
	stopElection context.CancelFunc
}

// AdminAddrOff as --admin-addr disables the admin listener. An empty value
// does too, but an empty environment variable counts as unset.
const AdminAddrOff = "off"

// Limits on webhook connections: headers must arrive within 10s and the whole
// request within 30s, and idle keep-alive connections close after 2m. Bodies
// are also capped by size in VerifyHook.
const (
	webhookReadHeaderTimeout = 10 * time.Second
	webhookReadTimeout       = 30 * time.Second
	webhookIdleTimeout       = 2 * time.Minute
)

// HTTPShutdownTimeout bounds closing the listener once the queue has drained.
const HTTPShutdownTimeout = 3 * time.Second

func NewServer(ctr container.Container, processors []checks.ProcessorEntry, aiReviewChecker queue.AIReviewChecker) *Server {
	// Create queue manager with configurable queue size
	queueSize := ctr.Config.MaxRepoWorkerQueueSize
	if queueSize <= 0 {
		queueSize = 100 // Fallback to default if not configured
	}

	queueManager := queue.NewQueueManager(
		queue.Config{QueueSize: queueSize, CheckTimeout: ctr.Config.CheckTimeout},
		ProcessCheckEvent,
	)

	log.Info().
		Int("repo_worker_queue_size", queueSize).
		Msg("initialized repo worker queue manager")

	return &Server{
		ctr:             ctr,
		processors:      processors,
		aiReviewChecker: aiReviewChecker,
		queueManager:    queueManager,
	}
}

// AddReadinessCheck registers a readiness check. Probes registered here
// gate /ready: kubelet keeps the pod out of the Service until every check
// returns nil.
func (s *Server) AddReadinessCheck(name string, check func() error) {
	s.readinessChecks = append(s.readinessChecks, ReadinessCheck{Name: name, Check: check})
}

// BeginShutdown makes /ready fail, so the pod leaves the Service endpoints
// while it keeps accepting webhooks that were already routed to it.
func (s *Server) BeginShutdown() {
	s.shuttingDown.Store(true)
}

// Shutdown stops the queue (new webhooks get 503), waits for running checks
// until ctx ends, then closes the HTTP listener. The listener stays open while
// the queue drains so late webhooks get an answer instead of a refused
// connection.
func (s *Server) Shutdown(ctx context.Context) error {
	log.Info().Msg("shutting down server")
	// Hand the lease over now, so another replica takes on the startup
	// tasks while this one drains. Setting shuttingDown under the lock keeps
	// an election from starting after this.
	s.mu.Lock()
	s.BeginShutdown()
	stopElection := s.stopElection
	s.mu.Unlock()
	if stopElection != nil {
		stopElection()
	}

	log.Info().Msg("shutting down queue workers")
	queueErr := s.queueManager.Shutdown(ctx)
	if queueErr != nil {
		log.Error().Err(queueErr).Msg("queue manager shutdown failed")
	}

	s.mu.Lock()
	webhooks, admin := s.echo, s.admin
	s.mu.Unlock()

	httpCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), HTTPShutdownTimeout)
	defer cancel()
	var httpErr error
	if webhooks != nil {
		log.Info().Msg("shutting down HTTP server")
		if httpErr = webhooks.Shutdown(httpCtx); httpErr != nil {
			log.Error().Err(httpErr).Msg("HTTP server shutdown failed")
		}
	}
	// The admin listener closes last, so /ready keeps answering (with a
	// failure) for the whole drain.
	if admin != nil {
		if err := admin.Shutdown(httpCtx); err != nil {
			log.Error().Err(err).Msg("admin server shutdown failed")
			httpErr = cmp.Or(httpErr, err)
		}
	}

	if queueErr != nil {
		return queueErr
	}
	return httpErr
}

// healthHandler serves /live and /ready. /ready fails until every readiness
// check passes, and from the moment shutdown begins.
func (s *Server) healthHandler() healthcheck.Handler {
	health := healthcheck.NewHandler()
	health.AddReadinessCheck("not-shutting-down", func() error {
		if s.shuttingDown.Load() {
			return errors.New("shutting down")
		}
		return nil
	})
	for _, rc := range s.readinessChecks {
		health.AddReadinessCheck(rc.Name, rc.Check)
	}
	return health
}

// adminHandler serves the endpoints meant for the kubelet, Prometheus and
// operators, never for the internet: /live, /ready, /metrics and, if enabled,
// /debug/pprof/. /debug/pprof/cmdline is left out: it serves the process
// arguments.
func (s *Server) adminHandler() http.Handler {
	mux := http.NewServeMux()
	health := s.healthHandler()
	mux.Handle("GET /live", health)
	mux.Handle("GET /ready", health)
	mux.Handle("GET /metrics", promhttp.Handler())
	if s.ctr.Config.EnablePprof {
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	}
	return mux
}

// listenAdmin binds the admin port, unless it is disabled. It binds here
// rather than in the serving goroutine, so a port that's taken fails startup
// like the webhook port does, instead of leaving a running process whose
// probes always fail.
func (s *Server) listenAdmin(ctx context.Context) (*http.Server, net.Listener, error) {
	addr := s.ctr.Config.AdminAddr
	if addr == "" || addr == AdminAddrOff {
		return nil, nil, nil
	}
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to start admin server: %w", err)
	}
	return &http.Server{
		Addr:              addr,
		Handler:           s.adminHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}, l, nil
}

// Start serves the admin endpoints on --admin-addr and webhooks on :8080, and
// blocks until the webhook listener stops. The listeners come up before
// webhook registration, which makes one VCS API call per repo and can be
// slow, so the probes answer during it.
func (s *Server) Start(ctx context.Context) error {
	webhooks := echo.New()
	webhooks.HideBanner = true
	webhooks.Server.ReadHeaderTimeout = webhookReadHeaderTimeout
	webhooks.Server.ReadTimeout = webhookReadTimeout
	webhooks.Server.IdleTimeout = webhookIdleTimeout
	webhooks.Logger = lecho.New(log.Logger)

	webhooks.Use(middleware.Recover())
	webhooks.Use(echoprometheus.NewMiddleware("kubechecks_echo"))

	// Also served on the admin listener. Kept here for deployments whose
	// probes and scrapers still point at this port.
	health := s.healthHandler()
	webhooks.GET("/ready", echo.WrapHandler(health))
	webhooks.GET("/live", echo.WrapHandler(health))
	webhooks.GET("/metrics", echoprometheus.NewHandler())

	hooksGroup := webhooks.Group(s.hooksPrefix())

	ghHooks := NewVCSHookHandler(s.ctr, s.processors, s.aiReviewChecker, s.queueManager)
	ghHooks.AttachHandlers(hooksGroup)

	for _, r := range webhooks.Routes() {
		log.Debug().Str("method", r.Method).Str("path", r.Path).Msg("route")
	}

	admin, adminListener, err := s.listenAdmin(ctx)
	if err != nil {
		return err
	}

	s.mu.Lock()
	s.echo, s.admin = webhooks, admin
	s.mu.Unlock()

	if admin != nil {
		log.Info().Str("addr", admin.Addr).Bool("pprof", s.ctr.Config.EnablePprof).Msg("starting admin server")
		go func() {
			if err := admin.Serve(adminListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error().Err(err).Msg("admin server failed")
			}
		}()
	}

	s.runStartupTasks(ctx)

	log.Info().Msg("starting HTTP server on :8080")
	if err := webhooks.Start(":8080"); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("failed to start HTTP server: %w", err)
	}

	return nil
}

func (s *Server) hooksPrefix() string {
	prefix := s.ctr.Config.UrlPrefix
	serverUrl, err := url.JoinPath("/", prefix, KubeChecksHooksPathPrefix)
	if err != nil {
		log.Warn().Err(err).Msg(":whatintarnation:")
	}

	return strings.TrimSuffix(serverUrl, "/")
}

func (s *Server) ensureWebhooks(ctx context.Context) error {
	if !s.ctr.Config.EnsureWebhooks {
		return nil
	}

	if !s.ctr.Config.MonitorAllApplications {
		return errors.New("must enable 'monitor-all-applications' to create webhooks")
	}

	urlBase := s.ctr.Config.WebhookUrlBase
	if urlBase == "" {
		return errors.New("must define 'webhook-url-base' to create webhooks")
	}

	log.Info().Msg("ensuring all webhooks are created correctly")

	vcsClient := s.ctr.VcsClient

	fullUrl, err := url.JoinPath(urlBase, s.hooksPrefix(), vcsClient.GetName(), "project")
	if err != nil {
		log.Warn().Str("urlBase", urlBase).Msg("failed to create a webhook url")
		return fmt.Errorf("failed to create a webhook url: %w", err)
	}
	log.Info().Str("webhookUrl", fullUrl).Msg("webhook URL for this kubechecks instance")

	for _, repo := range s.ctr.VcsToArgoMap.GetVcsRepos() {
		wh, err := vcsClient.GetHookByUrl(ctx, repo, fullUrl)
		if err != nil && !errors.Is(err, vcs.ErrHookNotFound) {
			log.Error().Err(err).Msgf("failed to get hook for %s:", repo)
			continue
		}

		if wh == nil {
			if err = vcsClient.CreateHook(ctx, repo, fullUrl, s.ctr.Config.WebhookSecret); err != nil {
				log.Info().Err(err).Msgf("failed to create hook for %s:", repo)
			}
		}
	}

	return nil
}
