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
// head commit has no status from this instance, such as those whose webhooks
// arrived while kubechecks was down. It never looks for repositories or
// webhooks itself.
//
// A commit with a pending status is left alone: its check may still be
// running, on this instance's old pod or another replica. One whose pod was
// killed without shutting down stays pending until someone asks for a replan.
type catchUp struct {
	client vcs.Client
	repos  []string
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
}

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
func (s *Server) newCatchUp() *catchUp {
	hooks := NewVCSHookHandler(s.ctr, s.processors, s.aiReviewChecker, s.queueManager)
	return &catchUp{
		client:     s.ctr.VcsClient,
		repos:      catchUpRepos(s.ctr.Config.CatchupRepos),
		ready:      s.appsLoaded,
		accept:     hooks.passesLabelFilter,
		identifier: s.ctr.Config.Identifier,
		maxPerRepo: max(s.ctr.Config.MaxRepoWorkerQueueSize, 2) / 2,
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
// request whose head has no status. It returns early when ctx ends or the
// queue shuts down.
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
	for _, repo := range c.repos {
		if err := c.repo(ctx, repo); err != nil {
			if errors.Is(err, queue.ErrShuttingDown) || ctx.Err() != nil {
				return
			}
			log.Error().Err(err).Str("repo", repo).Msg("failed to catch up on open pull requests")
		}
	}
}

func (c *catchUp) repo(ctx context.Context, repo string) error {
	prs, err := c.client.ListOpenPullRequests(ctx, repo)
	if err != nil {
		return err
	}
	queued := 0
	for _, pr := range prs {
		if !c.accept(pr) {
			continue
		}
		hasStatus, err := c.client.HasCommitStatus(ctx, pr)
		if err != nil {
			log.Warn().Err(err).Str("repo", repo).Int("check_id", pr.CheckID).Msg("failed to read the commit status, skipping")
			continue
		}
		if hasStatus {
			continue
		}
		if queued >= c.maxPerRepo {
			log.Warn().Str("repo", repo).Int("max", c.maxPerRepo).Msg("queued as many missed checks as leaves room for webhooks, skipping the rest")
			break
		}
		// A full queue is not retried, and nothing is posted on the PR:
		// unlike a webhook, nobody is waiting for it.
		if err := c.enqueue(ctx, pr); err != nil {
			if errors.Is(err, queue.ErrShuttingDown) {
				return err
			}
			log.Warn().Err(err).Str("repo", repo).Int("check_id", pr.CheckID).Msg("could not queue a missed check, skipping the repository's rest")
			break
		}
		queued++
	}
	log.Info().Str("repo", repo).Int("open", len(prs)).Int("queued", queued).Msg("caught up on open pull requests")
	return nil
}
