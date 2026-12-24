package archive

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	vcsmocks "github.com/zapier/kubechecks/mocks/vcs/mocks"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/vcs"
)

func newTestManager(mockClient *vcsmocks.MockClient) *Manager {
	return &Manager{
		vcsClient: mockClient,
		cfg:       config.ServerConfig{ReplanCommentMessage: "kubechecks replan"},
	}
}

func TestPostArchiveErrorMessage(t *testing.T) {
	pr := vcs.PullRequest{FullName: "org/repo", CheckID: 42, BaseRef: "main"}

	tests := []struct {
		name                    string
		ctx                     func() context.Context
		cloneErr                error
		wantMsgContains         []string
		wantMsgExcludes         []string
		wantNonCancelledPostCtx bool // assert PostMessage receives a non-cancelled context
	}{
		{
			name:            "context.DeadlineExceeded in clone error",
			ctx:             func() context.Context { return context.Background() },
			cloneErr:        context.DeadlineExceeded,
			wantMsgContains: []string{"timed out", "kubechecks replan"},
		},
		{
			// Canceled ≠ timeout — should say "interrupted", not "timed out"
			name:            "context.Canceled in clone error",
			ctx:             func() context.Context { return context.Background() },
			cloneErr:        context.Canceled,
			wantMsgContains: []string{"interrupted", "kubechecks replan"},
			wantMsgExcludes: []string{"timed out"},
		},
		{
			// HTTP error in cloneErr takes priority even when ctx is also cancelled;
			// PostMessage must receive a fresh (non-cancelled) context.
			name: "HTTP 503 with cancelled ctx — HTTP wins, fresh postCtx",
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			cloneErr:                &HTTPError{StatusCode: http.StatusServiceUnavailable},
			wantMsgContains:         []string{"503", "kubechecks replan"},
			wantMsgExcludes:         []string{"timed out", "interrupted"},
			wantNonCancelledPostCtx: true,
		},
		{
			// ctx cancelled with DeadlineExceeded, no typed error — ctx.Err() fallback (timeout)
			name: "cancelled ctx (deadline) with generic error — timeout fallback",
			ctx: func() context.Context {
				ctx, cancel := context.WithTimeout(context.Background(), 0)
				cancel()
				return ctx
			},
			cloneErr:                fmt.Errorf("some generic failure"),
			wantMsgContains:         []string{"timed out", "kubechecks replan"},
			wantNonCancelledPostCtx: true,
		},
		{
			// ctx cancelled (not deadline), no typed error — ctx.Err() fallback (interrupted)
			name: "cancelled ctx (cancel) with generic error — interrupted fallback",
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			cloneErr:                fmt.Errorf("some generic failure"),
			wantMsgContains:         []string{"interrupted", "kubechecks replan"},
			wantMsgExcludes:         []string{"timed out"},
			wantNonCancelledPostCtx: true,
		},
		{
			name:            "HTTP 404 not found",
			ctx:             func() context.Context { return context.Background() },
			cloneErr:        &HTTPError{StatusCode: http.StatusNotFound},
			wantMsgContains: []string{"404", "kubechecks replan"},
		},
		{
			name:            "HTTP 429 rate limited",
			ctx:             func() context.Context { return context.Background() },
			cloneErr:        &HTTPError{StatusCode: http.StatusTooManyRequests},
			wantMsgContains: []string{"429", "kubechecks replan"},
		},
		{
			name:            "HTTP 503 server error",
			ctx:             func() context.Context { return context.Background() },
			cloneErr:        &HTTPError{StatusCode: http.StatusServiceUnavailable},
			wantMsgContains: []string{"503", "Service Unavailable", "kubechecks replan"},
		},
		{
			// 401 = bad/missing token — say "authentication", not "authorization"
			name:            "HTTP 401 unauthorized — authentication message, no retry",
			ctx:             func() context.Context { return context.Background() },
			cloneErr:        &HTTPError{StatusCode: http.StatusUnauthorized},
			wantMsgContains: []string{"401", "Authentication", "token"},
			wantMsgExcludes: []string{"kubechecks replan", "Authorization", "permissions"},
		},
		{
			// 403 = insufficient scope — say "authorization"/"permissions", not "authentication"
			name:            "HTTP 403 forbidden — authorization message, no retry",
			ctx:             func() context.Context { return context.Background() },
			cloneErr:        &HTTPError{StatusCode: http.StatusForbidden},
			wantMsgContains: []string{"403", "permissions"},
			wantMsgExcludes: []string{"kubechecks replan", "Authentication"},
		},
		{
			// The VCS API answered the request for a download link with a 503.
			name:            "link request 503",
			ctx:             func() context.Context { return context.Background() },
			cloneErr:        fmt.Errorf("failed to get archive download link: %w", &vcs.StatusError{StatusCode: http.StatusServiceUnavailable, Err: errors.New("unavailable")}),
			wantMsgContains: []string{"503", "kubechecks replan"},
		},
		{
			name:            "no usable link",
			ctx:             func() context.Context { return context.Background() },
			cloneErr:        fmt.Errorf("failed to get archive download link: %w", vcs.ErrNoArchiveLink),
			wantMsgContains: []string{"without a usable download link", "kubechecks logs"},
			wantMsgExcludes: []string{"kubechecks replan"},
		},
		{
			name:            "link request 401",
			ctx:             func() context.Context { return context.Background() },
			cloneErr:        &vcs.StatusError{StatusCode: http.StatusUnauthorized, Err: errors.New("bad credentials")},
			wantMsgContains: []string{"401", "valid VCS token"},
			wantMsgExcludes: []string{"kubechecks replan"},
		},
		{
			// 400/422/405/410 are permanent — no replan suggestion
			name:            "HTTP 422 unprocessable — permanent 4xx, no retry",
			ctx:             func() context.Context { return context.Background() },
			cloneErr:        &HTTPError{StatusCode: http.StatusUnprocessableEntity},
			wantMsgContains: []string{"422", "permanent error", "kubechecks logs"},
			wantMsgExcludes: []string{"kubechecks replan"},
		},
		{
			name:            "wrapped HTTP 502",
			ctx:             func() context.Context { return context.Background() },
			cloneErr:        errors.Wrap(&HTTPError{StatusCode: http.StatusBadGateway}, "failed to download"),
			wantMsgContains: []string{"502", "kubechecks replan"},
		},
		{
			name:            "generic network error",
			ctx:             func() context.Context { return context.Background() },
			cloneErr:        fmt.Errorf("connection refused"),
			wantMsgContains: []string{"transient error", "kubechecks replan"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := vcsmocks.NewMockClient(t)

			// postCtxErr is captured inside Run so we observe Err() before
			// the deferred cancel() in PostArchiveErrorMessage fires on return.
			var postCtxErr error
			mockClient.On("PostMessage", mock.Anything, pr, mock.AnythingOfType("string")).
				Run(func(args mock.Arguments) {
					postCtxErr = args.Get(0).(context.Context).Err()
				}).
				Return(nil, nil)

			m := newTestManager(mockClient)
			ctx := tt.ctx()

			err := m.PostArchiveErrorMessage(ctx, pr, tt.cloneErr)
			require.NoError(t, err)

			calls := mockClient.Calls
			assert.Len(t, calls, 1, "expected exactly one PostMessage call")
			postedMsg := calls[0].Arguments.String(2)
			for _, want := range tt.wantMsgContains {
				assert.Contains(t, postedMsg, want)
			}
			for _, excluded := range tt.wantMsgExcludes {
				assert.NotContains(t, postedMsg, excluded)
			}
			if tt.wantNonCancelledPostCtx {
				assert.NoError(t, postCtxErr, "PostMessage should receive a non-cancelled context when original ctx is done")
			}
		})
	}

	t.Run("PostMessage failure propagates error", func(t *testing.T) {
		mockClient := vcsmocks.NewMockClient(t)
		mockClient.On("PostMessage", mock.Anything, pr, mock.AnythingOfType("string")).
			Return(nil, fmt.Errorf("vcs unavailable"))

		m := newTestManager(mockClient)
		err := m.PostArchiveErrorMessage(context.Background(), pr, fmt.Errorf("network error"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "vcs unavailable")
	})
}

// Clone uses the archive ValidatePullRequest found, without asking the VCS
// again, and asks for its download link only then.
func TestCloneReusesValidatedArchive(t *testing.T) {
	pr := vcs.PullRequest{FullName: "org/repo", CheckID: 42, SHA: "abc"}
	var links int
	archive := vcs.Archive{SHA: "merge-sha", Link: func(context.Context) (vcs.ArchiveLink, error) {
		links++
		return vcs.ArchiveLink{}, errors.New("no link")
	}}
	mockClient := vcsmocks.NewMockClient(t)
	mockClient.EXPECT().GetArchive(mock.Anything, pr).Return(archive, nil).Once()
	cache, err := NewCache(Config{BaseDir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(cache.Shutdown)
	cache.retryDelay = time.Millisecond
	m := newTestManager(mockClient)
	m.cache = cache

	require.NoError(t, m.ValidatePullRequest(context.Background(), pr))
	assert.Zero(t, links, "validation doesn't fetch a link, which could expire before the clone")
	_, err = m.Clone(context.Background(), "https://github.com/org/repo.git", "main", pr)
	require.ErrorContains(t, err, "no link")
	assert.Equal(t, 3, links, "one fresh link per download attempt")

	_, stillCached := m.validated.Load(validatedKey(pr))
	assert.False(t, stillCached)
}

// Notices carry this instance's report marker so the next run tidies them away.
func TestNoticesCarryTheReportMarker(t *testing.T) {
	pr := vcs.PullRequest{FullName: "org/repo", CheckID: 42, BaseRef: "main"}
	mockClient := vcsmocks.NewMockClient(t)
	var posted []string
	mockClient.On("PostMessage", mock.Anything, pr, mock.AnythingOfType("string")).
		Run(func(args mock.Arguments) { posted = append(posted, args.String(2)) }).
		Return(nil, nil)

	m := &Manager{vcsClient: mockClient, cfg: config.ServerConfig{Identifier: "prod"}}
	require.NoError(t, m.PostConflictMessage(context.Background(), pr))
	require.NoError(t, m.PostArchiveErrorMessage(context.Background(), pr, errors.New("boom")))

	require.Len(t, posted, 2)
	for _, body := range posted {
		assert.True(t, vcs.IsOwnReport("bot", body, "bot", "prod"), body)
	}
}
