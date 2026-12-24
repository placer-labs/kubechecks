package events

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	vcsmocks "github.com/zapier/kubechecks/mocks/vcs/mocks"
	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/container"
	"github.com/zapier/kubechecks/pkg/msg"
	"github.com/zapier/kubechecks/pkg/vcs"
)

func timedOutCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	t.Cleanup(cancel)
	<-ctx.Done()
	return ctx
}

// After a check timeout, the results that came in are still posted, with a
// note, on a live context, and the status is an error: otherwise the comments
// stay at "running" and the results are lost.
func TestPublishAfterTimeout(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	client.EXPECT().MaxCommentLength().Return(65000)
	hasNote := func(s string) bool {
		return strings.Contains(s, "timed out") && strings.Contains(s, "kubechecks again")
	}
	client.On("UpdateMessage", liveCtx(), mock.Anything, 42, mock.MatchedBy(func(chunks []string) bool {
		return len(chunks) == 1 && hasNote(chunks[0]) && strings.Contains(chunks[0], "finished-app")
	})).Return(nil).Once()
	client.On("UpdateMessage", liveCtx(), mock.Anything, 43, mock.MatchedBy(func(chunks []string) bool {
		return len(chunks) == 1 && hasNote(chunks[0])
	})).Return(nil).Once()
	client.On("CommitStatus", liveCtx(), mock.Anything, pkg.StateError).Return(nil).Once()
	client.EXPECT().ToEmoji(mock.Anything).Return("").Maybe()

	note := msg.NewMessage("repo", 1, 42, client)
	note.AddNewApp(context.Background(), "finished-app")
	note.AddToAppMessage(context.Background(), "finished-app", msg.Result{State: pkg.StateSuccess, Summary: "diff", Details: "ok"})

	ce := &CheckEvent{
		logger:      zerolog.Nop(),
		pullRequest: vcs.PullRequest{SHA: "abc"},
		ctr:         container.Container{VcsClient: client, Config: config.ServerConfig{ReplanCommentMessage: "kubechecks again"}},
		vcsNote:     note,
		aiNote:      &msg.Message{NoteID: 43},
	}
	err := ce.publish(timedOutCtx(t), time.Now())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.True(t, ce.finalStatusSet)
}

// On shutdown the AI review placeholder is settled too, not left at
// "AI review running...".
func TestShutdownSettlesAIPlaceholder(t *testing.T) {
	isRestartNote := func(chunks []string) bool { return len(chunks) == 1 && strings.Contains(chunks[0], "restarted") }
	client := vcsmocks.NewMockClient(t)
	client.On("CommitStatus", liveCtx(), mock.Anything, pkg.StateError).Return(nil).Once()
	client.On("UpdateMessage", liveCtx(), mock.Anything, 42, mock.MatchedBy(isRestartNote)).Return(nil).Once()
	client.On("UpdateMessage", liveCtx(), mock.Anything, 43, mock.MatchedBy(isRestartNote)).Return(nil).Once()

	ce := &CheckEvent{
		logger:      zerolog.Nop(),
		pullRequest: vcs.PullRequest{SHA: "abc"},
		ctr:         container.Container{VcsClient: client, Config: config.ServerConfig{ReplanCommentMessage: "kubechecks again"}},
		vcsNote:     &msg.Message{NoteID: 42},
		aiNote:      &msg.Message{NoteID: 43},
	}
	assert.ErrorIs(t, ce.settle(cancelledBy(pkg.ErrShuttingDown), context.Canceled), context.Canceled)
}

// With announce-no-changes off, a check that timed out keeps its comment:
// the timeout note is news even when nothing else is.
func TestPostReportKeepsTimedOutComment(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	client.EXPECT().MaxCommentLength().Return(65000)
	client.EXPECT().ToEmoji(mock.Anything).Return("").Maybe()
	client.On("UpdateMessage", mock.Anything, mock.Anything, 42, mock.MatchedBy(func(chunks []string) bool {
		return len(chunks) == 1 && strings.Contains(chunks[0], "timed out")
	})).Return(nil).Once()

	note := msg.NewMessage("repo", 1, 42, client)
	note.AddNewApp(context.Background(), "app")
	note.AddToAppMessage(context.Background(), "app", msg.Result{NoChangesDetected: true})
	ce := &CheckEvent{
		logger:  zerolog.Nop(),
		vcsNote: note,
		ctr:     container.Container{VcsClient: client, Config: config.ServerConfig{AnnounceNoChanges: false}},
	}
	require.NoError(t, ce.postReport(context.Background(), context.Background(), time.Now(), fmt.Sprintf(timedOutNote, "kubechecks again")))
}

// slowAggregator aggregates until ctx is done, like an LLM call that outlasts
// the check's deadline.
type slowAggregator struct{ AIReviewChecker }

func (slowAggregator) AggregateReviews(ctx context.Context, _ map[string]string) (string, error) {
	<-ctx.Done()
	return "", ctx.Err()
}

// The deadline can pass while the AI reviews aggregate, after every app has
// finished. The check didn't time out then: its results are complete, so
// they are posted without the note and with their own status, on a context
// that outlives the deadline.
func TestPublishWhenDeadlinePassesDuringAggregation(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	client.EXPECT().MaxCommentLength().Return(65000)
	client.EXPECT().ToEmoji(mock.Anything).Return("").Maybe()
	noNote := func(chunks []string) bool { return len(chunks) == 1 && !strings.Contains(chunks[0], "timed out") }
	client.On("UpdateMessage", liveCtx(), mock.Anything, 42, mock.MatchedBy(noNote)).Return(nil).Once()
	client.On("UpdateMessage", liveCtx(), mock.Anything, 43, mock.MatchedBy(noNote)).Return(nil).Once()
	client.On("CommitStatus", liveCtx(), mock.Anything, pkg.StateSuccess).Return(nil).Once()
	client.On("GetPullRequestHeadSHA", mock.Anything, mock.Anything).Return("abc", nil).Once() // not timed out yet

	note := msg.NewMessage("repo", 1, 42, client)
	note.AddNewApp(context.Background(), "app")
	note.AddToAppMessage(context.Background(), "app", msg.Result{State: pkg.StateSuccess, Summary: "diff"})
	ce := &CheckEvent{
		logger:          zerolog.Nop(),
		pullRequest:     vcs.PullRequest{SHA: "abc"},
		ctr:             container.Container{VcsClient: client, Config: config.ServerConfig{EnableAIReview: true, WorstAIReviewState: pkg.StateSuccess}},
		vcsNote:         note,
		aiNote:          &msg.Message{NoteID: 43},
		aiReviewChecker: slowAggregator{},
		aiReviewResults: []aiReviewAppResult{{AppName: "a", Result: msg.Result{State: pkg.StateSuccess}}, {AppName: "b", Result: msg.Result{State: pkg.StateSuccess}}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	require.NoError(t, ce.publish(ctx, time.Now()))
}

// After a timeout the status goes first: a shutdown can't stop this report,
// and the pod may exit before the comments are done.
func TestTimedOutStatusIsSetFirst(t *testing.T) {
	var calls []string
	client := vcsmocks.NewMockClient(t)
	client.EXPECT().MaxCommentLength().Return(65000)
	client.EXPECT().ToEmoji(mock.Anything).Return("").Maybe()
	client.On("UpdateMessage", liveCtx(), mock.Anything, 42, mock.Anything).
		Run(func(mock.Arguments) { calls = append(calls, "comment") }).Return(nil).Once()
	client.On("CommitStatus", liveCtx(), mock.Anything, pkg.StateError).
		Run(func(mock.Arguments) { calls = append(calls, "status") }).Return(nil).Once()

	ce := &CheckEvent{
		logger:      zerolog.Nop(),
		pullRequest: vcs.PullRequest{SHA: "abc"},
		ctr:         container.Container{VcsClient: client},
		vcsNote:     msg.NewMessage("repo", 1, 42, client),
	}
	require.ErrorIs(t, ce.publish(timedOutCtx(t), time.Now()), context.DeadlineExceeded)
	assert.Equal(t, []string{"status", "comment"}, calls)
}

// A queue cancel (a newer commit, or shutdown) still stops publishing.
func TestReportContextStopsOnQueueCancel(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	reportCtx, stop := reportContext(ctx, false)
	defer stop()
	require.NoError(t, reportCtx.Err())
	cancel(pkg.ErrCheckSuperseded)
	assert.Eventually(t, func() bool { return reportCtx.Err() != nil }, time.Second, time.Millisecond)

	deadlineCtx, cancelDeadline := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancelDeadline()
	<-deadlineCtx.Done()
	reportCtx, stop = reportContext(deadlineCtx, true)
	defer stop()
	time.Sleep(10 * time.Millisecond)
	assert.NoError(t, reportCtx.Err(), "a timed-out check still gets to report")
}

// A check the queue has already cancelled posts nothing: settle reports it.
func TestPublishAfterQueueCancelPostsNothing(t *testing.T) {
	for _, cause := range []error{pkg.ErrCheckSuperseded, pkg.ErrShuttingDown} {
		client := vcsmocks.NewMockClient(t) // strict: any call fails the test
		ce := &CheckEvent{
			logger:  zerolog.Nop(),
			ctr:     container.Container{VcsClient: client},
			vcsNote: msg.NewMessage("repo", 1, 42, client),
			aiNote:  &msg.Message{NoteID: 43},
		}
		require.ErrorIs(t, ce.publish(cancelledBy(cause), time.Now()), cause)

		reportCtx, stop := reportContext(cancelledBy(cause), false)
		require.Error(t, reportCtx.Err(), "the report context is done at once")
		stop()
	}
}

// With announce-no-changes off, an empty AI review's placeholder is deleted;
// when the delete fails it is updated instead, so it doesn't keep saying the
// review is running.
func TestPublishUpdatesAIPlaceholderWhenDeleteFails(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	client.EXPECT().MaxCommentLength().Return(65000)
	client.EXPECT().ToEmoji(mock.Anything).Return("").Maybe()
	client.On("UpdateMessage", mock.Anything, mock.Anything, 42, mock.Anything).Return(nil).Once()
	client.On("DeleteMessage", mock.Anything, mock.Anything, 43).Return(fmt.Errorf("bad gateway")).Once()
	client.On("UpdateMessage", mock.Anything, mock.Anything, 43, mock.Anything).Return(nil).Once()
	client.On("CommitStatus", mock.Anything, mock.Anything, pkg.StateSuccess).Return(nil).Once()
	client.On("GetPullRequestHeadSHA", mock.Anything, mock.Anything).Return("abc", nil).Once()

	note := msg.NewMessage("repo", 1, 42, client)
	note.AddNewApp(context.Background(), "app")
	note.AddToAppMessage(context.Background(), "app", msg.Result{State: pkg.StateSuccess, Summary: "diff"})
	ce := &CheckEvent{
		logger:      zerolog.Nop(),
		pullRequest: vcs.PullRequest{SHA: "abc"},
		ctr:         container.Container{VcsClient: client, Config: config.ServerConfig{AnnounceNoChanges: false}},
		vcsNote:     note,
		aiNote:      &msg.Message{NoteID: 43},
	}
	require.NoError(t, ce.publish(context.Background(), time.Now()))
}
