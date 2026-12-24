package server

import (
	"cmp"
	"context"
	"time"

	"github.com/rs/zerolog/log"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

// Lease timings, client-go's usual values: a dead leader is replaced within
// about 15s, and the lease is renewed every 2s.
const (
	leaseDuration = 15 * time.Second
	renewDeadline = 10 * time.Second
	retryPeriod   = 2 * time.Second
)

// UseLeaderElection makes the startup tasks (webhook registration and the
// catch-up) run on one replica only: whichever holds lock. Without it every
// replica runs them, which is right for a single replica.
func (s *Server) UseLeaderElection(lock resourcelock.Interface) {
	s.leaderLock = lock
}

// runStartupTasks registers webhooks and catches up on missed pull requests,
// on this replica or, with leader election, on the leader.
func (s *Server) runStartupTasks(ctx context.Context) {
	if s.leaderLock == nil {
		go func() {
			if err := s.ensureWebhooks(ctx); err != nil {
				log.Warn().Err(err).Msg("failed to create webhooks")
			}
		}()
		go s.newCatchUp().run(ctx)
		return
	}

	ctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	// Shutdown may have run already, before Start got here: don't take the
	// lease on the way out.
	if s.shuttingDown.Load() {
		cancel()
		return
	}
	s.stopElection = cancel
	go s.lead(ctx)
}

// lead takes part in the election until ctx ends. The leader runs the startup
// tasks once per term. Losing the lease stops only those: checks run under
// the queue's own context, so the ones in flight carry on.
//
// A replica that restarts while another holds the lease runs no catch-up:
// the webhooks it would have missed went to the replicas still up.
func (s *Server) lead(ctx context.Context) {
	for ctx.Err() == nil {
		elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
			Lock:            s.leaderLock,
			LeaseDuration:   s.leaseDuration(),
			RenewDeadline:   s.renewDeadline(),
			RetryPeriod:     s.retryPeriod(),
			ReleaseOnCancel: true,
			Name:            "kubechecks",
			Callbacks: leaderelection.LeaderCallbacks{
				OnStartedLeading: func(leaderCtx context.Context) {
					log.Info().Str("identity", s.leaderLock.Identity()).Msg("became leader, running startup tasks")
					if err := s.ensureWebhooks(leaderCtx); err != nil {
						log.Warn().Err(err).Msg("failed to create webhooks")
					}
					s.newCatchUp().run(leaderCtx)
				},
				OnStoppedLeading: func() {
					log.Info().Str("identity", s.leaderLock.Identity()).Msg("no longer the leader")
				},
				OnNewLeader: func(identity string) {
					log.Info().Str("leader", identity).Msg("leader elected")
				},
			},
		})
		if err != nil {
			log.Error().Err(err).Msg("invalid leader election config, startup tasks will not run")
			return
		}
		elector.Run(ctx)
	}
}

func (s *Server) leaseDuration() time.Duration { return cmp.Or(s.leaseTimings.lease, leaseDuration) }
func (s *Server) renewDeadline() time.Duration { return cmp.Or(s.leaseTimings.renew, renewDeadline) }
func (s *Server) retryPeriod() time.Duration   { return cmp.Or(s.leaseTimings.retry, retryPeriod) }
