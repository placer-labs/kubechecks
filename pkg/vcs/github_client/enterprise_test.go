package github_client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zapier/kubechecks/pkg/config"
)

// GitHub Enterprise may be configured with the bare host or with /api/v3.
// Either way REST goes to /api/v3/ and GraphQL to /api/graphql.
func TestEnterpriseURLs(t *testing.T) {
	for name, base := range map[string]string{
		"bare host":        "",
		"bare host, slash": "/",
		"api/v3":           "/api/v3",
		"api/v3, slash":    "/api/v3/",
	} {
		t.Run(name, func(t *testing.T) {
			var (
				mu    sync.Mutex
				paths []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				paths = append(paths, r.URL.Path)
				mu.Unlock()
				_, _ = w.Write([]byte(`{"data":{"viewer":{"login":"bot"}}}`))
			}))
			t.Cleanup(srv.Close)

			c, err := CreateGithubClient(context.Background(), config.ServerConfig{
				VcsToken:     "token",
				VcsUsername:  "bot",
				VcsEmail:     "bot@example.com",
				VcsBaseUrl:   srv.URL + base,
				VcsUploadUrl: srv.URL + base,
			})
			require.NoError(t, err)

			var q struct{ Viewer struct{ Login string } }
			require.NoError(t, c.shurcoolClient.Query(context.Background(), &q, nil))
			assert.Equal(t, []string{"/api/graphql"}, paths)
		})
	}
}

func TestGraphqlURL(t *testing.T) {
	assert.Equal(t, "https://ghe.example.com/api/graphql", graphqlURL("https://ghe.example.com/api/v3/"))
	assert.Equal(t, "https://api.acme.ghe.com/graphql", graphqlURL("https://api.acme.ghe.com/"))
	assert.Equal(t, "https://api.github.com/graphql", graphqlURL("https://api.github.com/"))
}

// Without enterprise URLs the clients talk to github.com.
func TestCloudURLs(t *testing.T) {
	rest, _, err := newAPIClients(config.ServerConfig{VcsBaseUrl: "https://github.com"}, http.DefaultClient)
	require.NoError(t, err)
	assert.Equal(t, "https://api.github.com/", rest.BaseURL())
}
