package events

import (
	"context"
	"errors"
	"strings"
	"testing"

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

func TestSettle(t *testing.T) {
	boom := errors.New("boom")
	cancelledBySupersede := func() context.Context {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(pkg.ErrCheckSuperseded)
		return ctx
	}
	tests := map[string]struct {
		ctx            context.Context
		err            error
		superseded     bool
		finalStatusSet bool
		wantStatus     *pkg.CommitState
		wantErr        error
	}{
		"early exit without error sets a terminal status": {err: nil, wantStatus: new(pkg.StateSkip)},
		"error sets an error status":                      {err: boom, wantStatus: new(pkg.StateError), wantErr: boom},
		"error status is set even after cancellation": {
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			}(),
			err: context.Canceled, wantStatus: new(pkg.StateError), wantErr: context.Canceled,
		},
		"status already set is left alone": {err: nil, finalStatusSet: true},
		"superseded before posting":        {err: nil, superseded: true},
		"cancelled by a newer commit":      {ctx: cancelledBySupersede(), err: context.Canceled},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			client := vcsmocks.NewMockClient(t)
			if tt.wantStatus != nil {
				client.On("CommitStatus", mock.MatchedBy(func(ctx context.Context) bool { return ctx.Err() == nil }), mock.Anything, *tt.wantStatus).Return(nil).Once()
			}
			ce := &CheckEvent{
				logger:         zerolog.Nop(),
				pullRequest:    vcs.PullRequest{SHA: "abc"},
				ctr:            container.Container{VcsClient: client},
				superseded:     tt.superseded,
				finalStatusSet: tt.finalStatusSet,
			}
			ctx := tt.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			err := ce.settle(ctx, tt.err)
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func liveCtx() any {
	return mock.MatchedBy(func(ctx context.Context) bool { return ctx.Err() == nil })
}

func cancelledBy(cause error) context.Context {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(cause)
	return ctx
}

// A final status whose API call failed must not count as set, or settle skips
// its retry and the PR stays pending.
func TestCommitStatusFailureIsRetriedBySettle(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	ctx := cancelledBy(context.DeadlineExceeded)
	client.On("CommitStatus", ctx, mock.Anything, pkg.StateSuccess).Return(context.Canceled).Once()
	client.On("CommitStatus", liveCtx(), mock.Anything, pkg.StateError).Return(nil).Once()

	ce := &CheckEvent{
		logger:      zerolog.Nop(),
		pullRequest: vcs.PullRequest{SHA: "abc"},
		ctr:         container.Container{VcsClient: client},
	}
	ce.CommitStatus(ctx, pkg.StateSuccess)
	assert.False(t, ce.finalStatusSet)

	err := ce.settle(ctx, context.Canceled)
	require.ErrorIs(t, err, context.Canceled)
	assert.True(t, ce.finalStatusSet)
}

func TestSettleOnShutdown(t *testing.T) {
	const replan = "kubechecks again"
	isRestartNote := func(s string) bool { return strings.Contains(s, "restarted") && strings.Contains(s, replan) }

	t.Run("replaces the running comment and sets an error status", func(t *testing.T) {
		client := vcsmocks.NewMockClient(t)
		client.On("UpdateMessage", liveCtx(), mock.Anything, 42, mock.MatchedBy(func(chunks []string) bool {
			return len(chunks) == 1 && isRestartNote(chunks[0])
		})).Return(nil).Once()
		client.On("CommitStatus", liveCtx(), mock.Anything, pkg.StateError).Return(nil).Once()

		ce := &CheckEvent{
			logger:      zerolog.Nop(),
			pullRequest: vcs.PullRequest{SHA: "abc"},
			ctr:         container.Container{VcsClient: client, Config: config.ServerConfig{ReplanCommentMessage: replan}},
			vcsNote:     &msg.Message{NoteID: 42},
		}
		assert.ErrorIs(t, ce.settle(cancelledBy(pkg.ErrShuttingDown), context.Canceled), context.Canceled)
	})

	t.Run("posts a comment when the check had none yet", func(t *testing.T) {
		client := vcsmocks.NewMockClient(t)
		client.On("PostMessage", liveCtx(), mock.Anything, mock.MatchedBy(isRestartNote)).Return(&msg.Message{}, nil).Once()
		client.On("CommitStatus", liveCtx(), mock.Anything, pkg.StateError).Return(nil).Once()

		ce := &CheckEvent{
			logger:      zerolog.Nop(),
			pullRequest: vcs.PullRequest{SHA: "abc"},
			ctr:         container.Container{VcsClient: client, Config: config.ServerConfig{ReplanCommentMessage: replan}},
		}
		assert.ErrorIs(t, ce.settle(cancelledBy(pkg.ErrShuttingDown), context.Canceled), context.Canceled)
	})

	t.Run("a status call that runs out of time leaves time for the comment", func(t *testing.T) {
		client := vcsmocks.NewMockClient(t)
		client.On("CommitStatus", mock.Anything, mock.Anything, pkg.StateError).
			Run(func(args mock.Arguments) { <-args.Get(0).(context.Context).Done() }).
			Return(context.DeadlineExceeded).Once()
		client.On("UpdateMessage", liveCtx(), mock.Anything, 42, mock.MatchedBy(func(chunks []string) bool {
			return len(chunks) == 1 && isRestartNote(chunks[0])
		})).Return(nil).Once()

		ce := &CheckEvent{
			logger:      zerolog.Nop(),
			pullRequest: vcs.PullRequest{SHA: "abc"},
			ctr:         container.Container{VcsClient: client, Config: config.ServerConfig{ReplanCommentMessage: replan}},
			vcsNote:     &msg.Message{NoteID: 42},
		}
		assert.ErrorIs(t, ce.settle(cancelledBy(pkg.ErrShuttingDown), context.Canceled), context.Canceled)
	})

	t.Run("a check that finished before the cancel is left alone", func(t *testing.T) {
		client := vcsmocks.NewMockClient(t)
		ce := &CheckEvent{
			logger:         zerolog.Nop(),
			pullRequest:    vcs.PullRequest{SHA: "abc"},
			ctr:            container.Container{VcsClient: client},
			finalStatusSet: true,
		}
		assert.NoError(t, ce.settle(cancelledBy(pkg.ErrShuttingDown), nil))
	})
}

// A computed result whose status call failed is retried as that result, not
// as Skip, which GitHub and GitLab show as success.
func TestSettleRetriesTheUnsentStatus(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	client.On("CommitStatus", mock.Anything, mock.Anything, pkg.StateFailure).Return(errors.New("502 Bad Gateway")).Once()
	client.On("CommitStatus", liveCtx(), mock.Anything, pkg.StateFailure).Return(nil).Once()

	ce := &CheckEvent{
		logger:      zerolog.Nop(),
		pullRequest: vcs.PullRequest{SHA: "abc"},
		ctr:         container.Container{VcsClient: client},
	}
	ce.CommitStatus(context.Background(), pkg.StateFailure)
	require.NoError(t, ce.settle(context.Background(), nil))
	assert.True(t, ce.finalStatusSet)
	assert.Equal(t, pkg.StateNone, ce.unsentStatus)
}
