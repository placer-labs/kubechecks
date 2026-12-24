package queue

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	vcsmocks "github.com/zapier/kubechecks/mocks/vcs/mocks"
	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/checks"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/container"
	"github.com/zapier/kubechecks/pkg/msg"
	"github.com/zapier/kubechecks/pkg/vcs"
)

func TestCheckTimeoutCancelsHungCheck(t *testing.T) {
	done := make(chan error, 1)
	qm := NewQueueManager(Config{CheckTimeout: 50 * time.Millisecond},
		func(ctx context.Context, _ vcs.PullRequest, _ container.Container, _ []checks.ProcessorEntry, _ AIReviewChecker) error {
			<-ctx.Done()
			done <- ctx.Err()
			return ctx.Err()
		})
	t.Cleanup(func() { _ = qm.Shutdown(context.Background()) })

	require.NoError(t, qm.Enqueue(context.Background(), EnqueueParams{
		PullRequest: vcs.PullRequest{CloneURL: "https://github.com/example/repo.git", CheckID: 1},
	}))

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("check was not cancelled by the timeout")
	}
}

func blockingCheck(started chan<- vcs.PullRequest, causes chan<- error) ProcessFunc {
	return func(ctx context.Context, pr vcs.PullRequest, _ container.Container, _ []checks.ProcessorEntry, _ AIReviewChecker) error {
		started <- pr
		<-ctx.Done()
		causes <- context.Cause(ctx)
		return ctx.Err()
	}
}

func prAt(sha string) EnqueueParams {
	return EnqueueParams{PullRequest: vcs.PullRequest{CloneURL: "https://github.com/example/repo.git", CheckID: 7, SHA: sha}}
}

func TestNewCommitCancelsRunningCheck(t *testing.T) {
	started := make(chan vcs.PullRequest, 3)
	causes := make(chan error, 3)
	// The cancelled check returns only once "three" is queued, so the worker
	// can't pick up "two" while it is still the latest commit.
	finish := make(chan struct{})
	check := blockingCheck(started, causes)
	qm := NewQueueManager(Config{}, func(ctx context.Context, pr vcs.PullRequest, ctr container.Container, p []checks.ProcessorEntry, ai AIReviewChecker) error {
		err := check(ctx, pr, ctr, p, ai)
		<-finish
		return err
	})
	t.Cleanup(func() { qm.cancelAll(nil) })

	client := vcsmocks.NewMockClient(t)
	client.EXPECT().CommitStatus(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	client.EXPECT().GetPullRequestHeadSHA(mock.Anything, mock.Anything).Return("three", nil)

	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "one")))
	assert.Equal(t, "one", (<-started).SHA)

	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "two")))
	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "three")))
	require.ErrorIs(t, <-causes, pkg.ErrCheckSuperseded)
	close(finish)

	select {
	case pr := <-started:
		assert.Equal(t, "three", pr.SHA, "the queued check for the intermediate commit must be dropped")
	case <-time.After(5 * time.Second):
		t.Fatal("latest commit was never checked")
	}
}

func TestSameCommitDoesNotCancelRunningCheck(t *testing.T) {
	started := make(chan vcs.PullRequest, 2)
	causes := make(chan error, 2)
	qm := NewQueueManager(Config{}, blockingCheck(started, causes))
	t.Cleanup(func() { qm.cancelAll(nil) })

	require.NoError(t, qm.Enqueue(context.Background(), prAt("one")))
	<-started
	require.NoError(t, qm.Enqueue(context.Background(), prAt("one")))

	select {
	case err := <-causes:
		t.Fatalf("running check was cancelled: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestShutdownCancelsInFlightChecks(t *testing.T) {
	started := make(chan vcs.PullRequest, 1)
	causes := make(chan error, 1)
	qm := NewQueueManager(Config{CancelGrace: time.Second}, blockingCheck(started, causes))

	require.NoError(t, qm.Enqueue(context.Background(), prAt("one")))
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, qm.Shutdown(ctx), context.DeadlineExceeded)
	assert.ErrorIs(t, <-causes, pkg.ErrShuttingDown)
}

func TestEnqueueAfterShutdownIsRejected(t *testing.T) {
	qm := NewQueueManager(Config{}, blockingCheck(make(chan vcs.PullRequest, 1), make(chan error, 1)))
	require.NoError(t, qm.Shutdown(context.Background()))

	require.ErrorIs(t, qm.Enqueue(context.Background(), prAt("one")), ErrShuttingDown)
	qm.mu.RLock()
	defer qm.mu.RUnlock()
	assert.Empty(t, qm.queues, "no queue or worker may be created after shutdown")
}

func TestEnqueueToExistingQueueAfterShutdownIsRejected(t *testing.T) {
	started := make(chan vcs.PullRequest, 1)
	qm := NewQueueManager(Config{CancelGrace: time.Second}, func(ctx context.Context, pr vcs.PullRequest, _ container.Container, _ []checks.ProcessorEntry, _ AIReviewChecker) error {
		started <- pr
		return nil
	})
	require.NoError(t, qm.Enqueue(context.Background(), prAt("one")))
	<-started
	require.NoError(t, qm.Shutdown(context.Background()))

	assert.ErrorIs(t, qm.Enqueue(context.Background(), prAt("two")), ErrShuttingDown)
}

// Requests still queued behind a running check are dropped, and their PRs told
// so, as soon as shutdown starts rather than after the running check ends.
// The worker must not start them.
func TestShutdownNotifiesQueuedRequestsRightAway(t *testing.T) {
	started := make(chan vcs.PullRequest, 2)
	causes := make(chan error, 2)
	qm := NewQueueManager(Config{CancelGrace: time.Second}, blockingCheck(started, causes))

	client := vcsmocks.NewMockClient(t)
	client.EXPECT().CommitStatus(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	notified := make(chan int, 2)
	client.On("PostMessage", mock.Anything, mock.Anything, mock.MatchedBy(func(m string) bool {
		return strings.Contains(m, "shutting down") && strings.Contains(m, "kubechecks again")
	})).Run(func(args mock.Arguments) {
		notified <- args.Get(1).(vcs.PullRequest).CheckID
	}).Return(&msg.Message{}, nil).Once()

	withClient := func(p EnqueueParams) EnqueueParams {
		p.Container = container.Container{VcsClient: client, Config: config.ServerConfig{ReplanCommentMessage: "kubechecks again"}}
		return p
	}
	running := withClient(prAt("one"))
	queued := withClient(prAt("two"))
	queued.PullRequest.CheckID = 8

	require.NoError(t, qm.Enqueue(context.Background(), running))
	<-started
	require.NoError(t, qm.Enqueue(context.Background(), queued))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- qm.Shutdown(ctx) }()

	select {
	case id := <-notified:
		assert.Equal(t, 8, id)
	case <-time.After(2 * time.Second):
		t.Fatal("queued request was not notified while the running check was still going")
	}

	cancel()
	require.ErrorIs(t, <-shutdownDone, context.Canceled)
	require.ErrorIs(t, <-causes, pkg.ErrShuttingDown)
	select {
	case pr := <-started:
		t.Fatalf("worker started check %d after shutdown", pr.CheckID)
	default:
	}
}

// A push during shutdown is turned away, so it must not cancel the running
// check for the previous commit either, or neither commit gets checked.
func TestEnqueueDuringShutdownKeepsRunningCheck(t *testing.T) {
	started := make(chan vcs.PullRequest, 1)
	causes := make(chan error, 1)
	qm := NewQueueManager(Config{CancelGrace: time.Second}, blockingCheck(started, causes))

	require.NoError(t, qm.Enqueue(context.Background(), prAt("one")))
	<-started

	ctx, cancel := context.WithCancel(context.Background())
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- qm.Shutdown(ctx) }()
	require.Eventually(t, func() bool {
		qm.mu.RLock()
		defer qm.mu.RUnlock()
		return qm.closing
	}, time.Second, 5*time.Millisecond)

	require.ErrorIs(t, qm.Enqueue(context.Background(), prAt("two")), ErrShuttingDown)
	select {
	case cause := <-causes:
		t.Fatalf("running check was cancelled: %v", cause)
	case <-time.After(100 * time.Millisecond):
	}

	cancel()
	require.ErrorIs(t, <-shutdownDone, context.Canceled)
	assert.ErrorIs(t, <-causes, pkg.ErrShuttingDown)
}

// A PR opened with the filter label on gets an opened and a labeled event
// for the same commit, in either order; the commit is checked once. A replan
// comment still checks it again.
func TestOpenedWithFilterLabelIsCheckedOnce(t *testing.T) {
	at := func(sha string, trigger vcs.Trigger) EnqueueParams {
		p := prAt(sha)
		p.PullRequest.Trigger = trigger
		return p
	}

	for name, first := range map[string]vcs.Trigger{"opened first": vcs.TriggerOpened, "labeled first": vcs.TriggerLabel} {
		t.Run(name, func(t *testing.T) {
			second := vcs.TriggerLabel
			if first == vcs.TriggerLabel {
				second = vcs.TriggerOpened
			}
			started := make(chan vcs.PullRequest, 4)
			release := make(chan struct{})
			qm := NewQueueManager(Config{}, func(ctx context.Context, pr vcs.PullRequest, _ container.Container, _ []checks.ProcessorEntry, _ AIReviewChecker) error {
				started <- pr
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil
			})
			t.Cleanup(func() { qm.cancelAll(nil) })

			require.NoError(t, qm.Enqueue(context.Background(), at("one", first)))
			assert.Equal(t, first, (<-started).Trigger)

			require.NoError(t, qm.Enqueue(context.Background(), at("one", second)), "running commit")
			require.NoError(t, qm.Enqueue(context.Background(), at("one", vcs.TriggerOther)), "replan")
			close(release)

			assert.Equal(t, vcs.TriggerOther, (<-started).Trigger, "the replan runs")
			select {
			case pr := <-started:
				t.Fatalf("commit %s checked again (trigger %d)", pr.SHA, pr.Trigger)
			case <-time.After(200 * time.Millisecond):
			}
		})
	}
}

// A labeled request is a duplicate only of one that is actually queued or
// running: a request the full queue turned away doesn't count.
func TestRejectedRequestDoesNotSwallowLabel(t *testing.T) {
	started := make(chan vcs.PullRequest, 4)
	release := make(chan struct{})
	qm := NewQueueManager(Config{QueueSize: 1}, func(ctx context.Context, pr vcs.PullRequest, _ container.Container, _ []checks.ProcessorEntry, _ AIReviewChecker) error {
		started <- pr
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	})
	t.Cleanup(func() { qm.cancelAll(nil) })

	other := func(id int, sha string, trigger vcs.Trigger) EnqueueParams {
		p := prAt(sha)
		p.PullRequest.CheckID = id
		p.PullRequest.Trigger = trigger
		return p
	}
	require.NoError(t, qm.Enqueue(context.Background(), other(1, "a", vcs.TriggerOther)))
	<-started
	require.NoError(t, qm.Enqueue(context.Background(), other(2, "b", vcs.TriggerOther)), "fills the queue")
	require.Error(t, qm.Enqueue(context.Background(), other(7, "one", vcs.TriggerOpened)), "queue full")

	close(release)
	<-started // PR 2
	require.NoError(t, qm.Enqueue(context.Background(), other(7, "one", vcs.TriggerLabel)))
	select {
	case pr := <-started:
		assert.Equal(t, vcs.TriggerLabel, pr.Trigger)
	case <-time.After(5 * time.Second):
		t.Fatal("adding the label after the queue was full never checked the commit")
	}
}

// A newer commit the full queue turned away doesn't cancel the running check:
// nothing would check either commit then.
func TestRejectedCommitDoesNotCancelRunningCheck(t *testing.T) {
	started := make(chan vcs.PullRequest, 2)
	causes := make(chan error, 2)
	qm := NewQueueManager(Config{QueueSize: 1}, blockingCheck(started, causes))
	t.Cleanup(func() { qm.cancelAll(nil) })

	require.NoError(t, qm.Enqueue(context.Background(), prAt("one")))
	<-started
	fill := prAt("x")
	fill.PullRequest.CheckID = 2
	require.NoError(t, qm.Enqueue(context.Background(), fill))
	require.Error(t, qm.Enqueue(context.Background(), prAt("two")), "queue full")

	select {
	case err := <-causes:
		t.Fatalf("running check was cancelled: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
}

func prWithClient(client vcs.Client, sha string) EnqueueParams {
	p := prAt(sha)
	p.Container = container.Container{VcsClient: client}
	return p
}

// A late or redelivered event for an older commit must not cancel the check
// of the PR's real head, which would then never set a status.
func TestLateOlderCommitDoesNotCancelHeadCheck(t *testing.T) {
	started := make(chan vcs.PullRequest, 2)
	causes := make(chan error, 2)
	qm := NewQueueManager(Config{}, blockingCheck(started, causes))
	t.Cleanup(func() { qm.cancelAll(nil) })

	client := vcsmocks.NewMockClient(t)
	client.EXPECT().CommitStatus(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	client.EXPECT().GetPullRequestHeadSHA(mock.Anything, mock.Anything).Return("two", nil)

	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "two")))
	assert.Equal(t, "two", (<-started).SHA)
	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "one")))

	select {
	case err := <-causes:
		t.Fatalf("head check was cancelled: %v", err)
	case pr := <-started:
		t.Fatalf("older commit %s was checked", pr.SHA)
	case <-time.After(100 * time.Millisecond):
	}
}

// A force-push back to an earlier commit (one, two, back to one) makes that
// commit the head again, so it supersedes the running check.
func TestForcePushBackSupersedes(t *testing.T) {
	started := make(chan vcs.PullRequest, 3)
	causes := make(chan error, 3)
	qm := NewQueueManager(Config{}, blockingCheck(started, causes))
	t.Cleanup(func() { qm.cancelAll(nil) })

	client := vcsmocks.NewMockClient(t)
	client.EXPECT().CommitStatus(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	client.EXPECT().GetPullRequestHeadSHA(mock.Anything, mock.Anything).Return("one", nil)

	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "two")))
	assert.Equal(t, "two", (<-started).SHA)
	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "one")))
	require.ErrorIs(t, <-causes, pkg.ErrCheckSuperseded)

	select {
	case pr := <-started:
		assert.Equal(t, "one", pr.SHA)
	case <-time.After(5 * time.Second):
		t.Fatal("the head commit was never checked")
	}
}

// When the head can't be read, nothing is cancelled or skipped: the new
// commit waits for the running check, and is then checked.
func TestHeadLookupFailureStopsNothing(t *testing.T) {
	started := make(chan vcs.PullRequest, 2)
	release := make(chan struct{})
	qm := NewQueueManager(Config{}, func(ctx context.Context, pr vcs.PullRequest, _ container.Container, _ []checks.ProcessorEntry, _ AIReviewChecker) error {
		started <- pr
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			t.Errorf("check for %s was cancelled: %v", pr.SHA, context.Cause(ctx))
			return ctx.Err()
		}
	})
	t.Cleanup(func() { qm.cancelAll(nil) })

	client := vcsmocks.NewMockClient(t)
	client.EXPECT().CommitStatus(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	client.EXPECT().GetPullRequestHeadSHA(mock.Anything, mock.Anything).Return("", errors.New("api down"))

	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "one")))
	assert.Equal(t, "one", (<-started).SHA)
	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "two")))
	// let supersedeIfHead give up
	time.Sleep(supersedeReads*supersedeReadInterval + 500*time.Millisecond)
	close(release)

	select {
	case pr := <-started:
		assert.Equal(t, "two", pr.SHA)
	case <-time.After(5 * time.Second):
		t.Fatal("the new commit was never checked")
	}
}

// One out-of-date head read must not leave a real push unchecked: the head
// is read again, and the push supersedes the running check once it shows.
func TestLaggingHeadReadDoesNotDropNewPush(t *testing.T) {
	started := make(chan vcs.PullRequest, 2)
	causes := make(chan error, 2)
	qm := NewQueueManager(Config{}, blockingCheck(started, causes))
	t.Cleanup(func() { qm.cancelAll(nil) })

	client := vcsmocks.NewMockClient(t)
	client.EXPECT().CommitStatus(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	client.EXPECT().GetPullRequestHeadSHA(mock.Anything, mock.Anything).Return("two", nil).Once()
	client.EXPECT().GetPullRequestHeadSHA(mock.Anything, mock.Anything).Return("three", nil)

	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "two")))
	assert.Equal(t, "two", (<-started).SHA)
	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "three")))
	select {
	case err := <-causes:
		require.ErrorIs(t, err, pkg.ErrCheckSuperseded)
	case <-time.After(5 * time.Second):
		t.Fatal("the running check was never superseded")
	}

	select {
	case pr := <-started:
		assert.Equal(t, "three", pr.SHA)
	case <-time.After(5 * time.Second):
		t.Fatal("the new push was never checked")
	}
}

// A late event for an older commit, queued after the head's, must not make
// the worker skip the head: it is the head the read names, not the commit
// queued last.
func TestLateEventQueuedAfterTheHeadDoesNotSkipIt(t *testing.T) {
	started := make(chan vcs.PullRequest, 3)
	causes := make(chan error, 3)
	qm := NewQueueManager(Config{}, blockingCheck(started, causes))
	t.Cleanup(func() { qm.cancelAll(nil) })

	client := vcsmocks.NewMockClient(t)
	client.EXPECT().CommitStatus(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	client.EXPECT().GetPullRequestHeadSHA(mock.Anything, mock.Anything).Return("three", nil)

	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "one")))
	assert.Equal(t, "one", (<-started).SHA)
	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "three")))
	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "two")))
	require.ErrorIs(t, <-causes, pkg.ErrCheckSuperseded)

	select {
	case pr := <-started:
		assert.Equal(t, "three", pr.SHA)
	case <-time.After(5 * time.Second):
		t.Fatal("the head commit was skipped")
	}
}

// statusRecorder records the commit statuses set through a mock client.
type statusRecorder struct {
	mu       sync.Mutex
	statuses map[string][]pkg.CommitState
}

func recordStatuses(t *testing.T, client *vcsmocks.MockClient) *statusRecorder {
	t.Helper()
	r := &statusRecorder{statuses: map[string][]pkg.CommitState{}}
	client.EXPECT().CommitStatus(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, pr vcs.PullRequest, s pkg.CommitState) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.statuses[pr.SHA] = append(r.statuses[pr.SHA], s)
			return nil
		}).Maybe()
	return r
}

func (r *statusRecorder) of(sha string) []pkg.CommitState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.statuses[sha])
}

// A queued request is reported as queued, and the check starts only after
// that status call returned, so the queued status can't land after the
// check's own.
func TestQueuedStatusIsSetBeforeTheCheckStarts(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	rec := recordStatuses(t, client)
	ran := make(chan []pkg.CommitState, 1)
	qm := NewQueueManager(Config{}, func(_ context.Context, pr vcs.PullRequest, _ container.Container, _ []checks.ProcessorEntry, _ AIReviewChecker) error {
		ran <- rec.of(pr.SHA)
		return nil
	})
	t.Cleanup(func() { _ = qm.Shutdown(context.Background()) })

	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "one")))
	select {
	case seen := <-ran:
		assert.Equal(t, []pkg.CommitState{pkg.StateQueued}, seen)
	case <-time.After(5 * time.Second):
		t.Fatal("check never ran")
	}
}

// A queued request skipped because the PR moved on gets a final status, so
// its commit doesn't stay queued.
func TestSupersededQueuedRequestIsSkipped(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	// two is the head when it arrives, then three is pushed.
	client.EXPECT().GetPullRequestHeadSHA(mock.Anything, mock.Anything).Return("two", nil).Once()
	client.EXPECT().GetPullRequestHeadSHA(mock.Anything, mock.Anything).Return("three", nil)
	rec := recordStatuses(t, client)
	started := make(chan vcs.PullRequest, 3)
	causes := make(chan error, 3)
	finish := make(chan struct{})
	check := blockingCheck(started, causes)
	qm := NewQueueManager(Config{}, func(ctx context.Context, pr vcs.PullRequest, ctr container.Container, p []checks.ProcessorEntry, ai AIReviewChecker) error {
		err := check(ctx, pr, ctr, p, ai)
		<-finish
		return err
	})
	t.Cleanup(func() { qm.cancelAll(nil) })

	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "one")))
	<-started
	two := prWithClient(client, "two")
	require.NoError(t, qm.Enqueue(context.Background(), two))
	require.NoError(t, qm.Enqueue(context.Background(), prWithClient(client, "three")))
	close(finish)
	assert.Equal(t, "three", (<-started).SHA)
	assert.Eventually(t, func() bool {
		s := rec.of("two")
		return len(s) == 2 && s[0] == pkg.StateQueued && s[1] == pkg.StateSkip
	}, 5*time.Second, 10*time.Millisecond, "statuses for two: %v", rec.of("two"))
}

// Requests dropped by shutdown get an error status before the comment.
func TestDroppedRequestGetsErrorStatus(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	rec := recordStatuses(t, client)
	client.EXPECT().PostMessage(mock.Anything, mock.Anything, mock.Anything).Return(&msg.Message{}, nil).Maybe()

	rq := &RepoQueue{repoURL: "r"}
	request := newCheckRequest(prWithClient(client, "one"))
	go postQueuedStatus(request)
	rq.notifyDropped(context.Background(), []*CheckRequest{request})
	assert.Equal(t, []pkg.CommitState{pkg.StateQueued, pkg.StateError}, rec.of("one"))
}

// A dropped request's error status waits for its queued status call without
// cancelling it, since a cancelled write the VCS already received could still
// land after the error. A slow status call doesn't hold up the comment.
func TestDroppedRequestWaitsForTheQueuedStatusCall(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	release := make(chan struct{})
	var mu sync.Mutex
	var got []pkg.CommitState
	var queuedCtxErr error
	client.EXPECT().CommitStatus(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, _ vcs.PullRequest, s pkg.CommitState) error {
			if s == pkg.StateQueued {
				<-release
				mu.Lock()
				queuedCtxErr = ctx.Err()
				mu.Unlock()
			}
			mu.Lock()
			defer mu.Unlock()
			got = append(got, s)
			return nil
		})
	commented := make(chan struct{})
	client.EXPECT().PostMessage(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(context.Context, vcs.PullRequest, string) (*msg.Message, error) {
			close(commented)
			return &msg.Message{}, nil
		})

	rq := &RepoQueue{repoURL: "r"}
	request := newCheckRequest(prWithClient(client, "one"))
	go postQueuedStatus(request)
	dropped := make(chan struct{})
	go func() {
		rq.notifyDropped(context.Background(), []*CheckRequest{request})
		close(dropped)
	}()

	select {
	case <-commented:
	case <-time.After(5 * time.Second):
		t.Fatal("the comment waited for the status call")
	}
	close(release)
	<-dropped
	mu.Lock()
	defer mu.Unlock()
	require.NoError(t, queuedCtxErr)
	assert.Equal(t, []pkg.CommitState{pkg.StateQueued, pkg.StateError}, got)
}

// A request the worker picked up just before Shutdown, while its queued
// status call was still running, is dropped rather than started.
func TestShutdownDuringTheQueuedWaitDropsTheRequest(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	rec := recordStatuses(t, client)
	client.EXPECT().PostMessage(mock.Anything, mock.Anything, mock.Anything).Return(&msg.Message{}, nil).Once()
	rq := &RepoQueue{
		repoURL: "r",
		rootCtx: context.Background(),
		done:    make(chan struct{}),
		running: map[int]runningCheck{},
		latest:  map[int]latestCommit{},
		processFunc: func(context.Context, vcs.PullRequest, container.Container, []checks.ProcessorEntry, AIReviewChecker) error {
			t.Error("a check started after shutdown")
			return nil
		},
	}
	request := newCheckRequest(prWithClient(client, "one"))
	close(rq.done)
	go postQueuedStatus(request)
	rq.processRequest(request)
	assert.Equal(t, []pkg.CommitState{pkg.StateQueued, pkg.StateError}, rec.of("one"))
}

// supersedeIfHead cancels only the run it was started for, only while its
// request still waits, and not once the queue is shutting down.
func TestSupersedeIfHeadCancelsOnlyItsRun(t *testing.T) {
	for name, tc := range map[string]struct {
		run      uint64 // the run now in rq.running, the goroutine was started for run 1
		pickedUp bool
		shutdown bool
		want     bool
	}{
		"its run, request waiting":             {run: 1, want: true},
		"a later run of the same commit":       {run: 2},
		"request already begun or skipped":     {run: 1, pickedUp: true},
		"queue shutting down, request dropped": {run: 1, shutdown: true},
	} {
		t.Run(name, func(t *testing.T) {
			client := vcsmocks.NewMockClient(t)
			client.EXPECT().GetPullRequestHeadSHA(mock.Anything, mock.Anything).Return("B", nil).Maybe()
			cancelled := false
			rq := &RepoQueue{
				rootCtx: context.Background(),
				done:    make(chan struct{}),
				running: map[int]runningCheck{7: {sha: "A", run: tc.run, cancel: func(error) { cancelled = true }}},
			}
			if tc.shutdown {
				close(rq.done)
			}
			request := &CheckRequest{PullRequest: prAt("B").PullRequest, Container: container.Container{VcsClient: client}, pickedUp: tc.pickedUp}

			rq.supersedeIfHead(request, 1)
			assert.Equal(t, tc.want, cancelled)
		})
	}
}

// The catch-up doesn't queue a commit a webhook already queued.
func TestCatchUpSkipsQueuedCommit(t *testing.T) {
	started := make(chan vcs.PullRequest, 4)
	release := make(chan struct{})
	qm := NewQueueManager(Config{}, func(ctx context.Context, pr vcs.PullRequest, _ container.Container, _ []checks.ProcessorEntry, _ AIReviewChecker) error {
		started <- pr
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	})
	t.Cleanup(func() { qm.cancelAll(nil) })

	webhook := prAt("one")
	webhook.PullRequest.Trigger = vcs.TriggerOpened
	require.NoError(t, qm.Enqueue(context.Background(), webhook))
	<-started
	catchUp := prAt("one")
	catchUp.PullRequest.Trigger = vcs.TriggerCatchUp
	require.NoError(t, qm.Enqueue(context.Background(), catchUp))
	close(release)
	select {
	case pr := <-started:
		t.Fatalf("commit %s checked again (trigger %d)", pr.SHA, pr.Trigger)
	case <-time.After(200 * time.Millisecond):
	}
}
