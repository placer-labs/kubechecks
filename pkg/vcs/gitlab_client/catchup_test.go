package gitlab_client

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitlab "gitlab.com/gitlab-org/api/client-go"

	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/vcs"
)

func newCatchupClient(t *testing.T, cfg config.ServerConfig, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	gl, err := gitlab.NewClient("token", gitlab.WithBaseURL(srv.URL+"/api/v4"), gitlab.WithCustomRetryMax(0))
	require.NoError(t, err)
	return &Client{cfg: cfg, c: &GLClient{
		Client:        gl,
		Commits:       &CommitsService{gl.Commits},
		MergeRequests: &MergeRequestsService{gl.MergeRequests},
		Projects:      &ProjectsService{gl.Projects},
	}}
}

// Open merge requests are read from every page and built like a webhook's,
// leaving out forks.
func TestListOpenPullRequests(t *testing.T) {
	var states []string
	c := newCatchupClient(t, config.ServerConfig{}, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/api/v4/projects/group%2Frepo":
			_, _ = fmt.Fprint(w, `{"id":1,"name":"repo","path_with_namespace":"group/repo","http_url_to_repo":"https://gitlab.example.com/group/repo.git","default_branch":"main"}`)
		case "/api/v4/projects/group%2Frepo/merge_requests":
			states = append(states, r.URL.Query().Get("state"))
			if r.URL.Query().Get("page") != "2" {
				w.Header().Set("X-Next-Page", "2")
				_, _ = fmt.Fprint(w, `[{"iid":1,"sha":"aaa","source_branch":"one","target_branch":"main","source_project_id":1,"target_project_id":1,"labels":["x"]}]`)
				return
			}
			_, _ = fmt.Fprint(w, `[{"iid":2,"sha":"bbb","source_branch":"two","target_branch":"main","source_project_id":9,"target_project_id":1}]`)
		default:
			http.NotFound(w, r)
		}
	})

	prs, err := c.ListOpenPullRequests(context.Background(), "https://gitlab.example.com/group/repo.git")
	require.NoError(t, err)
	assert.Equal(t, []string{"opened", "opened"}, states)
	require.Len(t, prs, 1, "the fork's merge request is left out")
	assert.Equal(t, 1, prs[0].CheckID)
	assert.Equal(t, "aaa", prs[0].SHA)
	assert.Equal(t, "one", prs[0].HeadRef)
	assert.Equal(t, "main", prs[0].DefaultBranch)
	assert.Equal(t, "group/repo", prs[0].FullName)
	assert.Equal(t, []string{"x"}, prs[0].Labels)
}

func TestGetCommitStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want vcs.CheckStatus
	}{
		"none":    {`[]`, vcs.CheckStatus{}},
		"running": {`[{"status":"running","name":"kubechecks (e2e)","created_at":"2026-12-24T10:00:00Z","started_at":"2026-12-24T10:01:00Z"}]`, vcs.CheckStatus{Found: true, Pending: true, UpdatedAt: time.Date(2026, 12, 24, 10, 1, 0, 0, time.UTC)}},
		"success": {`[{"status":"success","name":"kubechecks (e2e)","created_at":"2026-12-24T10:00:00Z","finished_at":"2026-12-24T10:05:00Z"}]`, vcs.CheckStatus{Found: true, UpdatedAt: time.Date(2026, 12, 24, 10, 5, 0, 0, time.UTC)}},
	} {
		t.Run(name, func(t *testing.T) {
			var gotName string
			c := newCatchupClient(t, config.ServerConfig{}, func(w http.ResponseWriter, r *http.Request) {
				gotName = r.URL.Query().Get("name")
				_, _ = fmt.Fprint(w, tc.body)
			})
			got, err := c.GetCommitStatus(context.Background(), vcs.PullRequest{FullName: "group/repo", SHA: "aaa", Config: config.ServerConfig{Identifier: "e2e"}})
			require.NoError(t, err)
			assert.Equal(t, "kubechecks (e2e)", gotName)
			assert.True(t, tc.want.UpdatedAt.Equal(got.UpdatedAt), "updated at %s", got.UpdatedAt)
			got.UpdatedAt = tc.want.UpdatedAt
			assert.Equal(t, tc.want, got)
		})
	}
}
