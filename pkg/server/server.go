package server

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/heptiolabs/healthcheck"
	"github.com/labstack/echo-contrib/echoprometheus"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/pkg/errors"
	"github.com/rs/zerolog/log"
	"github.com/ziflex/lecho/v3"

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
	echo            *echo.Echo
	readinessChecks []ReadinessCheck
	shuttingDown    atomic.Bool
}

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
	s.BeginShutdown()

	log.Info().Msg("shutting down queue workers")
	queueErr := s.queueManager.Shutdown(ctx)
	if queueErr != nil {
		log.Error().Err(queueErr).Msg("queue manager shutdown failed")
	}

	var httpErr error
	if s.echo != nil {
		log.Info().Msg("shutting down HTTP server")
		httpCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), HTTPShutdownTimeout)
		defer cancel()
		if httpErr = s.echo.Shutdown(httpCtx); httpErr != nil {
			log.Error().Err(httpErr).Msg("HTTP server shutdown failed")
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

// Start initializes and starts the HTTP server (blocking)
func (s *Server) Start(ctx context.Context) error {
	if err := s.ensureWebhooks(ctx); err != nil {
		log.Warn().Err(err).Msg("failed to create webhooks")
	}

	s.echo = echo.New()
	s.echo.HideBanner = true
	s.echo.Logger = lecho.New(log.Logger)

	s.echo.Use(middleware.Recover())
	s.echo.Use(echoprometheus.NewMiddleware("kubechecks_echo"))

	// add routes
	health := s.healthHandler()
	s.echo.GET("/ready", echo.WrapHandler(health))
	s.echo.GET("/live", echo.WrapHandler(health))
	s.echo.GET("/metrics", echoprometheus.NewHandler())

	hooksGroup := s.echo.Group(s.hooksPrefix())

	ghHooks := NewVCSHookHandler(s.ctr, s.processors, s.aiReviewChecker, s.queueManager)
	ghHooks.AttachHandlers(hooksGroup)

	fmt.Println("Method\tPath")
	for _, r := range s.echo.Routes() {
		fmt.Printf("%s\t%s\n", r.Method, r.Path)
	}

	log.Info().Msg("starting HTTP server on :8080")
	if err := s.echo.Start(":8080"); err != nil && !errors.Is(err, http.ErrServerClosed) {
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
		return errors.Wrap(err, "failed to create a webhook url")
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
