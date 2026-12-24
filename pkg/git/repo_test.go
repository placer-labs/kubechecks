package git

import (
	"context"
	"errors"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zapier/kubechecks/pkg/config"
)

func TestRepoGetAuth(t *testing.T) {
	ctx := context.Background()

	t.Run("credential provider success", func(t *testing.T) {
		cfg := config.ServerConfig{
			GitCreds: func(context.Context) (string, string, error) {
				return "x-access-token", "ghs_installation_token", nil
			},
		}
		repo := New(cfg, "https://github.com/zapier/kubechecks.git", "")

		auth, err := repo.getAuth(ctx)
		require.NoError(t, err)
		require.NotNil(t, auth)
		assert.Equal(t, "x-access-token", auth.Username)
		assert.Equal(t, "ghs_installation_token", auth.Password)
	})

	t.Run("credential provider empty password means anonymous", func(t *testing.T) {
		cfg := config.ServerConfig{
			GitCreds: func(context.Context) (string, string, error) {
				return "x-access-token", "", nil
			},
		}
		repo := New(cfg, "https://github.com/zapier/kubechecks.git", "")

		auth, err := repo.getAuth(ctx)
		require.NoError(t, err)
		assert.Nil(t, auth)
	})

	t.Run("credential provider error propagates without duplicate wrapping", func(t *testing.T) {
		cfg := config.ServerConfig{
			GitCreds: func(context.Context) (string, string, error) {
				return "", "", errors.New("token fetch failed")
			},
		}
		repo := New(cfg, "https://github.com/zapier/kubechecks.git", "")

		auth, err := repo.getAuth(ctx)
		require.Error(t, err)
		assert.Nil(t, auth)
		assert.Equal(t, "token fetch failed", err.Error())
	})

	t.Run("falls back to VcsToken when no provider configured", func(t *testing.T) {
		cfg := config.ServerConfig{VcsToken: "ghp_static_pat"}
		repo := New(cfg, "https://github.com/zapier/kubechecks.git", "")

		auth, err := repo.getAuth(ctx)
		require.NoError(t, err)
		require.NotNil(t, auth)
		assert.Equal(t, "git", auth.Username)
		assert.Equal(t, "ghp_static_pat", auth.Password)
	})

	t.Run("anonymous when neither provider nor VcsToken configured", func(t *testing.T) {
		repo := New(config.ServerConfig{}, "https://github.com/zapier/kubechecks.git", "")

		auth, err := repo.getAuth(ctx)
		require.NoError(t, err)
		assert.Nil(t, auth)
	})
}

func TestRepoGetRemoteHead(t *testing.T) {
	cfg := config.ServerConfig{}
	ctx := context.TODO()

	repo := New(cfg, newLocalRemote(t, "gh-pages"), "")
	repo.BranchName = "gh-pages"
	err := repo.Clone(ctx)
	require.NoError(t, err)

	t.Cleanup(repo.Wipe)

	branch, err := repo.GetRemoteHead(ctx)
	require.NoError(t, err)
	assert.Equal(t, "main", branch)
	currentBranch, err := repo.GetCurrentBranch()
	require.NoError(t, err)
	assert.Equal(t, "gh-pages", currentBranch)
}

func TestIsHexString(t *testing.T) {
	testcases := map[string]struct {
		input    string
		expected bool
	}{
		"full-sha":       {"a3f1c2d4e5b6a7f8c9d0e1f2a3b4c5d6e7f8a9b0", true},
		"short-sha":      {"a3f1c2d", true},
		"too-short":      {"a3f1c", false},
		"branch-name":    {"main", false},
		"tag-name":       {"v1.2.3", false},
		"mixed-case-hex": {"A3F1C2D4E5B6A7F8", true},
		"non-hex-chars":  {"a3f1g2d4", false},
		"empty":          {"", false},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			actual := isHexString(tc.input)
			assert.Equal(t, tc.expected, actual)
		})
	}
}

func TestIsRefNotFound(t *testing.T) {
	testcases := map[string]struct {
		err      error
		expected bool
	}{
		"nil":                              {nil, false},
		"plumbing-err-ref-not-found":       {plumbing.ErrReferenceNotFound, true},
		"generic-error":                    {errors.New("some other error"), false},
		"string-match-reference-not-found": {errors.New("reference not found"), true},
		"string-match-remote-ref":          {errors.New("couldn't find remote ref refs/heads/nonexistent"), true},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			actual := isRefNotFound(tc.err)
			assert.Equal(t, tc.expected, actual)
		})
	}
}

// VCS credentials go only to the configured VCS host, and over plain http
// only when the VCS itself is configured with http.
func TestRepoGetAuthOnlyForVcsHost(t *testing.T) {
	ctx := context.Background()
	testcases := []struct {
		name, vcsType, baseURL, cloneURL string
		want                             bool
	}{
		{"github default", "github", "", "https://github.com/org/repo.git", true},
		{"github default with user", "github", "", "https://kubechecks@github.com/org/repo", true},
		{"github www and case", "github", "", "https://WWW.GitHub.com/org/repo", true},
		{"github api base", "github", "https://api.github.com/", "https://github.com/org/repo", true},
		{"github default port", "github", "", "https://github.com:443/org/repo", true},
		{"github other host", "github", "", "https://example.com/org/repo", false},
		{"github lookalike host", "github", "", "https://github.com.example.com/org/repo", false},
		{"github subdomain", "github", "", "https://gist.github.com/org/repo", false},
		{"github over http", "github", "", "http://github.com/org/repo", false},
		{"github ssh", "github", "", "git@github.com:org/repo.git", false},
		{"local path", "github", "", "/srv/git/repo", false},
		{"data residency", "github", "https://api.acme.ghe.com/", "https://acme.ghe.com/org/repo", true},
		{"data residency other tenant", "github", "https://api.acme.ghe.com/", "https://other.ghe.com/org/repo", false},
		{"api host serving git", "github", "https://api.example.com/api/v3/", "https://api.example.com/org/repo", true},
		{"api prefix on gitlab", "gitlab", "https://api.example.com", "https://example.com/group/repo", false},
		{"enterprise", "github", "https://ghe.example.com/api/v3/", "https://ghe.example.com/org/repo", true},
		{"enterprise to github.com", "github", "https://ghe.example.com/api/v3/", "https://github.com/org/repo", false},
		{"enterprise other port", "github", "https://ghe.example.com/api/v3/", "https://ghe.example.com:8443/org/repo", false},
		{"enterprise custom port", "github", "https://ghe.example.com:8443/api/v3/", "https://ghe.example.com:8443/org/repo", true},
		{"http enterprise", "github", "http://ghe.example.com/api/v3/", "http://ghe.example.com/org/repo", true},
		{"http enterprise over https", "github", "http://ghe.example.com/api/v3/", "https://ghe.example.com/org/repo", true},
		{"gitlab default", "gitlab", "", "https://gitlab.com/group/sub/repo.git", true},
		{"gitlab to github", "gitlab", "", "https://github.com/org/repo", false},
		{"gitlab self-hosted", "gitlab", "https://gitlab.example.com", "https://gitlab.example.com/group/repo", true},
		{"gitlab self-hosted to gitlab.com", "gitlab", "https://gitlab.example.com", "https://gitlab.com/group/repo", false},
	}
	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			for _, provider := range []bool{false, true} {
				cfg := config.ServerConfig{VcsType: tc.vcsType, VcsBaseUrl: tc.baseURL, VcsToken: "token"}
				minted := false
				if provider {
					cfg.GitCreds = func(context.Context) (string, string, error) {
						minted = true
						return "x-access-token", "token", nil
					}
				}
				auth, err := New(cfg, tc.cloneURL, "").getAuth(ctx)
				require.NoError(t, err)
				if tc.want {
					require.NotNil(t, auth, "provider=%v", provider)
					assert.Equal(t, "token", auth.Password)
				} else {
					assert.Nil(t, auth, "provider=%v", provider)
					assert.False(t, minted, "credentials were fetched for another host")
				}
			}
		})
	}
}
