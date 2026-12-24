package server

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/zapier/kubechecks/pkg/queue"
	"github.com/zapier/kubechecks/pkg/vcs"
)

// catchUp checks the open pull requests of a fixed list of repositories whose
// head commit has no result from this instance, such as those whose webhooks
// arrived while kubechecks was down. It never looks for repositories or
// webhooks itself.
type catchUp struct {
	client vcs.Client
	repos  []string
	// pendingStaleAfter is how old a pending status must be before its check
	// can count as lost; 0 means any age, and a negative value never.
	pendingStaleAfter time.Duration
	// pendingWait is how long a pending status must stay unchanged before
	// its check counts as lost.
	pendingWait time.Duration
	// ready reports whether the app caches are loaded; until then a check
	// would match no apps.
	ready   func() error
	accept  func(vcs.PullRequest) bool
	enqueue func(context.Context, vcs.PullRequest) error

	// identifier is the instance's; without one, the status read is the one
	// every instance without an identifier sets.
	identifier string
	// maxPerRepo bounds the checks queued per repository, leaving room in
	// its queue for webhooks.
	maxPerRepo int

	pollInterval time.Duration
	now          func() time.Time
}

// pendingWaitMargin is added to the shutdown timeout before a pending status
// counts as lost.
const pendingWaitMargin = time.Minute

// catchUpRepos are the configured repositories, with blanks dropped.
func catchUpRepos(repos []string) []string {
	var out []string
	for _, repo := range repos {
		if repo = strings.TrimSpace(repo); repo != "" {
			out = append(out, repo)
		}
	}
	return out
}

// newCatchUp wires the catch-up to the server's queue and gates.
func (s *Server) newCatchUp(pendingStaleAfter time.Duration) *catchUp {
	// A pod shutting down sets its checks' final status within its shutdown
	// timeout. In a rolling update it gets SIGTERM only once this pod is
	// ready and the old one is scaled down, hence the margin.
	wait := max(s.ctr.Config.ShutdownTimeout, 0) + pendingWaitMargin
	hooks := NewVCSHookHandler(s.ctr, s.processors, s.aiReviewChecker, s.queueManager)
	return &catchUp{
		client:            s.ctr.VcsClient,
		repos:             catchUpRepos(s.ctr.Config.CatchupRepos),
		pendingStaleAfter: pendingStaleAfter,
		pendingWait:       wait,
		ready:             s.appsLoaded,
		accept:            hooks.passesLabelFilter,
		identifier:        s.ctr.Config.Identifier,
		maxPerRepo:        max(s.ctr.Config.MaxRepoWorkerQueueSize, 2) / 2,
		enqueue: func(ctx context.Context, pr vcs.PullRequest) error {
			pr.Trigger = vcs.TriggerCatchUp
			return s.queueManager.Enqueue(ctx, queue.EnqueueParams{
				PullRequest:     pr,
				Container:       s.ctr,
				Processors:      s.processors,
				AIReviewChecker: s.aiReviewChecker,
			})
		},
		pollInterval: time.Second,
		now:          time.Now,
	}
}

// appsLoaded runs the registered readiness checks, which wait for the app
// caches.
func (s *Server) appsLoaded() error {
	for _, rc := range s.readinessChecks {
		if err := rc.Check(); err != nil {
			return err
		}
	}
	return nil
}

// run waits for the app caches, then queues a check for each open pull
// request that needs one. It returns early when ctx ends or the queue shuts
// down.
func (c *catchUp) run(ctx context.Context) {
	if len(c.repos) == 0 {
		return
	}
	for c.ready() != nil {
		select {
		case <-ctx.Done():
			return
		case <-time.After(c.pollInterval):
		}
	}
	log.Info().Strs("repos", c.repos).Msg("checking open pull requests missed while kubechecks was down")
	if c.identifier == "" {
		log.Warn().Msg("catch-up without an identifier reads the plain \"kubechecks\" status, which any other instance without an identifier on these repositories sets too")
	}
	var pending []pendingCheck
	for _, repo := range c.repos {
		p, err := c.repo(ctx, repo)
		if err != nil {
			if errors.Is(err, queue.ErrShuttingDown) || ctx.Err() != nil {
				return
			}
			log.Error().Err(err).Str("repo", repo).Msg("failed to catch up on open pull requests")
		}
		pending = append(pending, p...)
	}
	if err := c.recheckPending(ctx, pending); err != nil && !errors.Is(err, queue.ErrShuttingDown) && ctx.Err() == nil {
		log.Error().Err(err).Msg("failed to catch up on pending checks")
	}
}

// pendingCheck is a pull request whose head has a pending status.
type pendingCheck struct {
	pr     vcs.PullRequest
	status vcs.CheckStatus
}

// repo queues the open pull requests of repo whose head has no status, and
// returns those whose pending status may be left by a lost check.
func (c *catchUp) repo(ctx context.Context, repo string) ([]pendingCheck, error) {
	prs, err := c.client.ListOpenPullRequests(ctx, repo)
	if err != nil {
		return nil, err
	}
	queued := 0
	var pending []pendingCheck
	for _, pr := range prs {
		if !c.accept(pr) {
			continue
		}
		status, err := c.client.GetCommitStatus(ctx, pr)
		if err != nil {
			log.Warn().Err(err).Str("repo", repo).Int("check_id", pr.CheckID).Msg("failed to read the commit status, skipping")
			continue
		}
		switch {
		case !status.Found:
			if queued >= c.maxPerRepo {
				log.Warn().Str("repo", repo).Int("max", c.maxPerRepo).Msg("queued as many missed checks as leaves room for webhooks, skipping the rest")
				return pending, nil
			}
			full, err := c.enqueue1(ctx, pr)
			if err != nil {
				return pending, err
			}
			if full {
				return pending, nil
			}
			queued++
		case c.mayBeLost(status):
			pending = append(pending, pendingCheck{pr, status})
		}
	}
	log.Info().Str("repo", repo).Int("open", len(prs)).Int("queued", queued).Int("pending", len(pending)).Msg("caught up on open pull requests")
	return pending, nil
}

// mayBeLost reports whether a status is pending and old enough to be left by
// a check that is no longer running.
func (c *catchUp) mayBeLost(status vcs.CheckStatus) bool {
	switch {
	case !status.Pending, c.pendingStaleAfter < 0:
		return false
	case c.pendingStaleAfter == 0:
		return true
	default:
		return c.now().Sub(status.UpdatedAt) >= c.pendingStaleAfter
	}
}

// recheckPending queues the checks whose status is still pending, unchanged,
// after pendingWait. A pending status may belong to a check on a pod that is
// shutting down, as in a rolling update, where the new pod starts first; that
// pod sets a final status within its shutdown timeout.
func (c *catchUp) recheckPending(ctx context.Context, pending []pendingCheck) error {
	if len(pending) == 0 {
		return nil
	}
	log.Info().Int("pending", len(pending)).Dur("wait", c.pendingWait).Msg("waiting before checking pull requests left pending")
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(c.pendingWait):
	}
	for _, p := range pending {
		status, err := c.client.GetCommitStatus(ctx, p.pr)
		if err != nil {
			log.Warn().Err(err).Int("check_id", p.pr.CheckID).Msg("failed to read the commit status, skipping")
			continue
		}
		if status != p.status {
			continue // a final status, or a new check, arrived meanwhile
		}
		if _, err := c.enqueue1(ctx, p.pr); err != nil {
			return err
		}
	}
	return nil
}

// enqueue1 queues one check. A full queue is reported, not retried, and
// nothing is posted on the PR: unlike a webhook, nobody is waiting for it.
func (c *catchUp) enqueue1(ctx context.Context, pr vcs.PullRequest) (full bool, err error) {
	err = c.enqueue(ctx, pr)
	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, queue.ErrShuttingDown):
		return false, err
	default:
		log.Warn().Err(err).Str("repo", pr.FullName).Int("check_id", pr.CheckID).Msg("could not queue a missed check, skipping the repository's rest")
		return true, nil
	}
}
