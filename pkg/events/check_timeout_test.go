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
