package gitlab_client

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/vcs"
)

// GitLab archives are of the resolved merge ref, downloaded from the API with
// the token in a PRIVATE-TOKEN header, from a link that doesn't expire.
func TestGetArchive(t *testing.T) {
	c := newTestStatusClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/api/v4/projects/group%2Fproject/merge_requests/7/merge_ref":
			_, _ = w.Write([]byte(`{"commit_id":"merge-sha"}`))
		case "/api/v4/projects/group%2Fproject/repository/commits/refs%2Fmerge-requests%2F7%2Fmerge":
			_, _ = w.Write([]byte(`{"id":"merge-sha"}`))
		default:
			http.NotFound(w, r)
		}
	})
	c.cfg = config.ServerConfig{VcsToken: "glpat", VcsBaseUrl: "https://gitlab.example.com/"}

	a, err := c.GetArchive(t.Context(), vcs.PullRequest{FullName: "group/project", CheckID: 7})
	require.NoError(t, err)
	assert.Equal(t, "merge-sha", a.SHA)

	link, err := a.Link(t.Context())
	require.NoError(t, err)
	assert.Equal(t, vcs.ArchiveLink{
		URL:     "https://gitlab.example.com/api/v4/projects/group%2Fproject/repository/archive.zip?sha=merge-sha",
		Headers: map[string]string{"PRIVATE-TOKEN": "glpat"},
	}, link)
}
