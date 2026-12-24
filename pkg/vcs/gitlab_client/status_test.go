package gitlab_client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitlab "gitlab.com/gitlab-org/api/client-go"

	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/vcs"
)

func newTestStatusClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	gl, err := gitlab.NewClient("token", gitlab.WithBaseURL(srv.URL+"/api/v4"), gitlab.WithCustomRetryMax(0))
	require.NoError(t, err)
	return &Client{c: &GLClient{
		Client:    gl,
		Commits:   &CommitsService{gl.Commits},
		Pipelines: &PipelinesService{gl.Pipelines},
	}}
}

// commitStatusWithin runs CommitStatus with a short deadline and fails the
// test if it outlives that deadline by much.
func commitStatusWithin(t *testing.T, c *Client) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- c.CommitStatus(ctx, vcs.PullRequest{FullName: "org/repo", SHA: "abc"}, pkg.StateSuccess)
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("CommitStatus ignored its context deadline")
		return nil
	}
}

// A GitLab that never answers setting the status must not hold the check past
// its context.
func TestCommitStatusHonoursContextWhenGitLabHangs(t *testing.T) {
	hang := make(chan struct{})
	c := newTestStatusClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pipelines") {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		<-hang
	})
	t.Cleanup(func() { close(hang) }) // runs before the server closes

	err := commitStatusWithin(t, c)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

// Waiting for a matching pipeline to appear stops when the context ends,
// instead of retrying for the full 30s.
func TestCommitStatusPipelineRetryHonoursContext(t *testing.T) {
	c := newTestStatusClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pipelines") {
			_, _ = w.Write([]byte(`[{"id":1,"source":"push"}]`))
			return
		}
		_, _ = w.Write([]byte(`{"id":1}`))
	})

	start := time.Now()
	_ = commitStatusWithin(t, c)
	assert.Less(t, time.Since(start), 3*time.Second)
}

// Comment calls give up with their context too.
func TestNoteCallsHonourContextWhenGitLabHangs(t *testing.T) {
	hang := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-hang }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(hang) })
	gl, err := gitlab.NewClient("token", gitlab.WithBaseURL(srv.URL+"/api/v4"), gitlab.WithCustomRetryMax(0))
	require.NoError(t, err)
	c := &Client{c: &GLClient{Client: gl, Notes: &NotesService{gl.Notes}}}
	pr := vcs.PullRequest{FullName: "org/repo", CheckID: 1}

	calls := map[string]func(ctx context.Context) error{
		"post": func(ctx context.Context) error { _, err := c.PostMessage(ctx, pr, "hi"); return err },
		"tidy": func(ctx context.Context) error { return c.TidyOutdatedComments(ctx, pr) },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- call(ctx) }()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.DeadlineExceeded)
			case <-time.After(5 * time.Second):
				t.Fatal("call ignored its context deadline")
			}
		})
	}
}

// Waiting for a pipeline that never matches must still leave time to set the
// status before the deadline.
func TestCommitStatusIsSetAfterPipelineWaitRunsOut(t *testing.T) {
	var set atomic.Bool
	c := newTestStatusClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pipelines") {
			_, _ = w.Write([]byte(`[{"id":1,"source":"push"}]`))
			return
		}
		set.Store(true)
		_, _ = w.Write([]byte(`{"id":1}`))
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := c.CommitStatus(ctx, vcs.PullRequest{FullName: "org/repo", SHA: "abc"}, pkg.StateSuccess)

	require.NoError(t, err)
	assert.True(t, set.Load())
}

// The status is named after the instance and links to its report.
func TestCommitStatusNameAndLink(t *testing.T) {
	tests := []struct {
		name, identifier, reportURL, wantName string
	}{
		{name: "no identifier", wantName: "kubechecks"},
		{name: "identifier", identifier: "prod", wantName: "kubechecks (prod)"},
		{name: "report link", identifier: "prod", reportURL: "https://gitlab.com/org/repo/-/merge_requests/1#note_9", wantName: "kubechecks (prod)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sent gitlab.SetCommitStatusOptions
			c := newTestStatusClient(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/statuses/") {
					if err := json.NewDecoder(r.Body).Decode(&sent); !assert.NoError(t, err) {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					_, _ = w.Write([]byte(`{}`))
					return
				}
				_, _ = w.Write([]byte(`[]`))
			})
			pr := vcs.PullRequest{FullName: "org/repo", SHA: "abc", ReportURL: tt.reportURL, Config: config.ServerConfig{Identifier: tt.identifier}}
			require.NoError(t, c.CommitStatus(context.Background(), pr, pkg.StateSuccess))

			assert.Equal(t, tt.wantName, deref(sent.Name))
			assert.Equal(t, tt.wantName, deref(sent.Context))
			assert.Equal(t, tt.reportURL, deref(sent.TargetURL))
		})
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func TestConvertStateQueuedIsPending(t *testing.T) {
	assert.Equal(t, gitlab.Pending, convertState(pkg.StateQueued))
	assert.Equal(t, gitlab.Running, convertState(pkg.StateRunning))
}
