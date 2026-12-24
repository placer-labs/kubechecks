package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	vcsmocks "github.com/zapier/kubechecks/mocks/vcs/mocks"
	"github.com/zapier/kubechecks/pkg/checks"
	"github.com/zapier/kubechecks/pkg/container"
	"github.com/zapier/kubechecks/pkg/msg"
	"github.com/zapier/kubechecks/pkg/queue"
	"github.com/zapier/kubechecks/pkg/vcs"
)

type ctxKey struct{}

func hookContext(ctx context.Context) (echo.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/hooks/github/project", strings.NewReader("{}"))
	return echo.New().NewContext(req, rec), rec
}

// A wrapped "not a supported event" error is still skipped, not rejected,
// and the hook is parsed with the request's context.
func TestHookSkipsWrappedInvalidType(t *testing.T) {
	reqCtx := context.WithValue(context.Background(), ctxKey{}, "request")
	client := vcsmocks.NewMockClient(t)
	client.On("VerifyHook", mock.Anything, mock.Anything).Return([]byte("{}"), nil)
	client.On("ParseHook", mock.MatchedBy(func(ctx context.Context) bool {
		return ctx.Value(ctxKey{}) == "request"
	}), mock.Anything, mock.Anything).Return(vcs.PullRequest{}, fmt.Errorf("pull request closed: %w", vcs.ErrInvalidType))

	h := NewVCSHookHandler(container.Container{VcsClient: client}, nil, nil, queue.NewQueueManager(queue.Config{}, nil))
	c, rec := hookContext(reqCtx)
	require.NoError(t, h.groupHandler(c))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "Skipped", rec.Body.String())
}

// The queue-full notice is posted even after the webhook request has ended,
// within its own deadline.
func TestHookQueueFullPostOutlivesRequest(t *testing.T) {
	pr := vcs.PullRequest{CloneURL: "https://github.com/example/repo.git", CheckID: 7, SHA: "abc"}
	block := make(chan struct{})
	qm := queue.NewQueueManager(queue.Config{QueueSize: 1}, func(context.Context, vcs.PullRequest, container.Container, []checks.ProcessorEntry, queue.AIReviewChecker) error {
		<-block
		return nil
	})
	// cleanups run last-in first-out: unblock the check before shutting down
	t.Cleanup(func() { _ = qm.Shutdown(context.Background()) })
	t.Cleanup(func() { close(block) })

	var (
		postErr      error
		postDeadline time.Time
		hasDeadline  bool
	)
	client := vcsmocks.NewMockClient(t)
	client.On("VerifyHook", mock.Anything, mock.Anything).Return([]byte("{}"), nil)
	client.On("ParseHook", mock.Anything, mock.Anything, mock.Anything).Return(pr, nil)
	client.On("CommitStatus", mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	client.On("PostMessage", mock.Anything, pr, mock.Anything).
		Run(func(args mock.Arguments) {
			ctx := args.Get(0).(context.Context)
			postErr = ctx.Err()
			postDeadline, hasDeadline = ctx.Deadline()
		}).
		Return(&msg.Message{}, nil).Maybe()

	h := NewVCSHookHandler(container.Container{VcsClient: client}, nil, nil, qm)
	var full bool
	for range 10 {
		reqCtx, cancel := context.WithCancel(context.Background())
		cancel() // the caller already gave up
		c, rec := hookContext(reqCtx)
		require.NoError(t, h.groupHandler(c))
		if rec.Body.String() == "Queue full - user notified" {
			full = true
			break
		}
	}
	require.True(t, full, "queue never filled")

	require.NoError(t, postErr)
	require.True(t, hasDeadline)
	assert.WithinDuration(t, time.Now().Add(queueFullPostTimeout), postDeadline, 5*time.Second)
}
