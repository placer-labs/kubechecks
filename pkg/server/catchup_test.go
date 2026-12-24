package server

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	vcsmocks "github.com/zapier/kubechecks/mocks/vcs/mocks"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/container"
	"github.com/zapier/kubechecks/pkg/queue"
	"github.com/zapier/kubechecks/pkg/vcs"
)

func testCatchUp(client vcs.Client, repos ...string) (*catchUp, *[]int) {
	var queued []int
	return &catchUp{
		client:  client,
		repos:   repos,
		ready:   func() error { return nil },
		accept:  func(vcs.PullRequest) bool { return true },
		enqueue: func(_ context.Context, pr vcs.PullRequest) error { queued = append(queued, pr.CheckID); return nil },
		now:     time.Now,

		pendingWait: time.Millisecond,
		maxPerRepo:  100,
	}, &queued
}

// Only open pull requests whose head has no result are checked: no status,
// or a pending one that stays unchanged, so no check is behind it.
func TestCatchUpQueuesPullRequestsWithoutResult(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	prs := []vcs.PullRequest{{CheckID: 1}, {CheckID: 2}, {CheckID: 3}, {CheckID: 4}, {CheckID: 5}}
	statuses := map[int]vcs.CheckStatus{
		1: {},            // never checked
		2: {Found: true}, // has a result
		3: {Found: true, Pending: true, UpdatedAt: now.Add(-time.Hour)},
		4: {Found: true, Pending: true, UpdatedAt: now.Add(-time.Minute)},
	}
	for name, tc := range map[string]struct {
		staleAfter time.Duration
		want       []int
	}{
		"any pending is lost":       {0, []int{1, 3, 4}},
		"pending lost after 30 min": {30 * time.Minute, []int{1, 3}},
		"pending never lost":        {-1, []int{1}},
	} {
		t.Run(name, func(t *testing.T) {
			client := vcsmocks.NewMockClient(t)
			client.On("ListOpenPullRequests", mock.Anything, "owner/repo").Return(prs, nil).Once()
			client.On("GetCommitStatus", mock.Anything, mock.Anything).Return(func(_ context.Context, pr vcs.PullRequest) (vcs.CheckStatus, error) {
				if pr.CheckID == 5 {
					return vcs.CheckStatus{}, errors.New("boom")
				}
				return statuses[pr.CheckID], nil
			})
			c, queued := testCatchUp(client, "owner/repo")
			c.pendingStaleAfter = tc.staleAfter
			c.now = func() time.Time { return now }

			c.run(context.Background())
			assert.Equal(t, tc.want, *queued)
		})
	}
}

// Pull requests that fail the label filter are skipped without reading
// their status, and nothing runs until the app caches are loaded.
func TestCatchUpWaitsForAppsAndFiltersLabels(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	client.On("ListOpenPullRequests", mock.Anything, "owner/repo").Return([]vcs.PullRequest{{CheckID: 1}, {CheckID: 2}}, nil).Once()
	client.On("GetCommitStatus", mock.Anything, mock.MatchedBy(func(pr vcs.PullRequest) bool { return pr.CheckID == 2 })).Return(vcs.CheckStatus{}, nil).Once()

	c, queued := testCatchUp(client, "owner/repo")
	var polls atomic.Int32
	c.ready = func() error {
		if polls.Add(1) < 3 {
			return errors.New("informer not synced")
		}
		return nil
	}
	c.pollInterval = time.Millisecond
	c.accept = func(pr vcs.PullRequest) bool { return pr.CheckID == 2 }

	c.run(context.Background())
	assert.Equal(t, int32(3), polls.Load())
	assert.Equal(t, []int{2}, *queued)
}

// A full queue skips the rest of that repository, a failing repository
// doesn't stop the next one, and a queue that shuts down stops the catch-up.
func TestCatchUpEnqueueErrors(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	client.On("ListOpenPullRequests", mock.Anything, "broken/repo").Return(nil, errors.New("not found")).Once()
	client.On("ListOpenPullRequests", mock.Anything, "full/repo").Return([]vcs.PullRequest{{CheckID: 1}, {CheckID: 2}}, nil).Once()
	client.On("ListOpenPullRequests", mock.Anything, "owner/repo").Return([]vcs.PullRequest{{CheckID: 3}, {CheckID: 4}}, nil).Once()
	client.On("GetCommitStatus", mock.Anything, mock.Anything).Return(vcs.CheckStatus{}, nil)

	c, _ := testCatchUp(client, "broken/repo", "full/repo", "owner/repo", "never/reached")
	var attempts []int
	c.enqueue = func(_ context.Context, pr vcs.PullRequest) error {
		attempts = append(attempts, pr.CheckID)
		switch pr.CheckID {
		case 1:
			return errors.New("queue full")
		case 4:
			return queue.ErrShuttingDown
		}
		return nil
	}

	c.run(context.Background())
	assert.Equal(t, []int{1, 3, 4}, attempts, "PR 2 skipped after the full queue; shutdown stops before never/reached")
}

// The catch-up queues at most maxPerRepo checks per repository, leaving room
// for webhooks.
func TestCatchUpLeavesRoomInQueue(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	client.On("ListOpenPullRequests", mock.Anything, "owner/repo").Return([]vcs.PullRequest{{CheckID: 1}, {CheckID: 2}, {CheckID: 3}}, nil).Once()
	client.On("GetCommitStatus", mock.Anything, mock.Anything).Return(vcs.CheckStatus{}, nil)
	c, queued := testCatchUp(client, "owner/repo")
	c.maxPerRepo = 2
	c.run(context.Background())
	assert.Equal(t, []int{1, 2}, *queued)
}

func TestCatchUpOffWithoutRepos(t *testing.T) {
	assert.Empty(t, catchUpRepos([]string{"", " "}))
	assert.Equal(t, []string{"a/b", "c/d"}, catchUpRepos([]string{" a/b", "", "c/d"}))

	client := vcsmocks.NewMockClient(t) // no calls expected
	srv := NewServer(container.Container{VcsClient: client, Config: config.ServerConfig{CatchupRepos: []string{""}, MaxRepoWorkerQueueSize: 100}}, nil, nil)
	c := srv.newCatchUp(0)
	assert.Equal(t, 50, c.maxPerRepo)
	c.ready = func() error { t.Fatal("waited for apps with no repos configured"); return nil }
	c.run(context.Background())
	require.Empty(t, c.repos)
}

// A pending status that turns final while the catch-up waits belongs to a
// check on a pod that was shutting down: it is not checked again.
func TestCatchUpSkipsPendingThatSettles(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	client.On("ListOpenPullRequests", mock.Anything, "owner/repo").Return([]vcs.PullRequest{{CheckID: 1}, {CheckID: 2}}, nil).Once()
	pending := vcs.CheckStatus{Found: true, Pending: true}
	client.On("GetCommitStatus", mock.Anything, mock.Anything).Return(pending, nil).Twice()
	client.On("GetCommitStatus", mock.Anything, mock.MatchedBy(func(pr vcs.PullRequest) bool { return pr.CheckID == 1 })).
		Return(vcs.CheckStatus{Found: true}, nil).Once()
	client.On("GetCommitStatus", mock.Anything, mock.MatchedBy(func(pr vcs.PullRequest) bool { return pr.CheckID == 2 })).
		Return(pending, nil).Once()

	c, queued := testCatchUp(client, "owner/repo")
	c.run(context.Background())
	assert.Equal(t, []int{2}, *queued)
}
