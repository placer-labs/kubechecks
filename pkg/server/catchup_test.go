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
	"github.com/zapier/kubechecks/pkg/checks"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/container"
	"github.com/zapier/kubechecks/pkg/queue"
	"github.com/zapier/kubechecks/pkg/vcs"
)

func testCatchUp(client vcs.Client, repos ...string) (*catchUp, *[]int) {
	var queued []int
	return &catchUp{
		client:     client,
		repos:      repos,
		ready:      func() error { return nil },
		accept:     func(vcs.PullRequest) bool { return true },
		enqueue:    func(_ context.Context, pr vcs.PullRequest) error { queued = append(queued, pr.CheckID); return nil },
		maxPerRepo: 100,
	}, &queued
}

// Only open pull requests whose head has no status are checked; one whose
// status can't be read is skipped.
func TestCatchUpQueuesPullRequestsWithoutStatus(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	client.On("ListOpenPullRequests", mock.Anything, "owner/repo").Return([]vcs.PullRequest{{CheckID: 1}, {CheckID: 2}, {CheckID: 3}}, nil).Once()
	client.On("HasCommitStatus", mock.Anything, mock.Anything).Return(func(_ context.Context, pr vcs.PullRequest) (bool, error) {
		switch pr.CheckID {
		case 2:
			return true, nil
		case 3:
			return false, errors.New("boom")
		}
		return false, nil
	})
	c, queued := testCatchUp(client, "owner/repo")
	c.run(context.Background())
	assert.Equal(t, []int{1}, *queued)
}

// Pull requests that fail the label filter are skipped without reading
// their status, and nothing runs until the app caches are loaded.
func TestCatchUpWaitsForAppsAndFiltersLabels(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	client.On("ListOpenPullRequests", mock.Anything, "owner/repo").Return([]vcs.PullRequest{{CheckID: 1}, {CheckID: 2}}, nil).Once()
	client.On("HasCommitStatus", mock.Anything, mock.MatchedBy(func(pr vcs.PullRequest) bool { return pr.CheckID == 2 })).Return(false, nil).Once()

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
	client.On("HasCommitStatus", mock.Anything, mock.Anything).Return(false, nil)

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
	client.On("HasCommitStatus", mock.Anything, mock.Anything).Return(false, nil)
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
	c := srv.newCatchUp()
	assert.Equal(t, 50, c.maxPerRepo)
	c.ready = func() error { t.Fatal("waited for apps with no repos configured"); return nil }
	c.run(context.Background())
	require.Empty(t, c.repos)
}

// The server's catch-up marks its requests, so the queue can drop one for a
// commit a webhook already queued.
func TestCatchUpMarksRequests(t *testing.T) {
	var got vcs.Trigger
	release := make(chan struct{})
	srv := NewServer(container.Container{Config: config.ServerConfig{MaxRepoWorkerQueueSize: 10}}, nil, nil)
	srv.queueManager = queue.NewQueueManager(queue.Config{QueueSize: 10}, func(_ context.Context, pr vcs.PullRequest, _ container.Container, _ []checks.ProcessorEntry, _ queue.AIReviewChecker) error {
		got = pr.Trigger
		close(release)
		return nil
	})
	t.Cleanup(func() { _ = srv.queueManager.Shutdown(context.Background()) })
	require.NoError(t, srv.newCatchUp().enqueue(context.Background(), vcs.PullRequest{CloneURL: "https://github.com/owner/repo.git", CheckID: 1, SHA: "abc"}))
	<-release
	assert.Equal(t, vcs.TriggerCatchUp, got)
}
