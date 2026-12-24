package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	vcsmocks "github.com/zapier/kubechecks/mocks/vcs/mocks"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/container"
	"github.com/zapier/kubechecks/pkg/msg"
	"github.com/zapier/kubechecks/pkg/queue"
	"github.com/zapier/kubechecks/pkg/vcs"
)

func TestReadyFailsOnceShutdownBegins(t *testing.T) {
	s := &Server{}
	health := s.healthHandler()
	probe := func(path string) int {
		rec := httptest.NewRecorder()
		health.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		return rec.Code
	}

	assert.Equal(t, http.StatusOK, probe("/ready"))
	s.BeginShutdown()
	assert.Equal(t, http.StatusServiceUnavailable, probe("/ready"))
	assert.Equal(t, http.StatusOK, probe("/live"), "liveness must not fail during shutdown, or the kubelet restarts the pod")
}

// A webhook that reaches a pod after its queue stopped gets a PR comment and
// a 202. It gets a 503 only if the comment failed: GitLab disables a hook
// after a few failed deliveries in a row.
func TestHookAfterShutdown(t *testing.T) {
	tests := map[string]struct {
		postErr  error
		wantCode int
	}{
		"user notified":       {wantCode: http.StatusAccepted},
		"notification failed": {postErr: errors.New("502"), wantCode: http.StatusServiceUnavailable},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			pr := vcs.PullRequest{CloneURL: "https://github.com/example/repo.git", CheckID: 7, SHA: "abc"}
			client := vcsmocks.NewMockClient(t)
			client.On("VerifyHook", mock.Anything, mock.Anything).Return([]byte("{}"), nil)
			client.On("ParseHook", mock.Anything, mock.Anything, mock.Anything).Return(pr, nil)
			client.On("PostMessage", mock.Anything, pr, mock.MatchedBy(func(m string) bool {
				return strings.Contains(m, "shutting down") && strings.Contains(m, "kubechecks again")
			})).Return(&msg.Message{}, tt.postErr).Once()

			qm := queue.NewQueueManager(queue.Config{}, nil)
			require.NoError(t, qm.Shutdown(context.Background()))
			h := NewVCSHookHandler(container.Container{
				VcsClient: client,
				Config:    config.ServerConfig{ReplanCommentMessage: "kubechecks again"},
			}, nil, nil, qm)

			rec := httptest.NewRecorder()
			c := echo.New().NewContext(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/hooks/github/project", strings.NewReader("{}")), rec)
			require.NoError(t, h.groupHandler(c))
			assert.Equal(t, tt.wantCode, rec.Code)
		})
	}
}
