package github_client

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	githubMocks "github.com/zapier/kubechecks/mocks/github_client/mocks"
	"github.com/zapier/kubechecks/pkg/archive"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/vcs"
)

// The archive link comes from the API with the client's credentials, and the
// signed link it points to, on another host, is downloaded without them. This
// holds for a PAT and a GitHub App, against GitHub Enterprise at either base URL.
func TestArchiveLinkAndDownload(t *testing.T) {
	appKey := testAppKey(t)
	for _, auth := range []struct {
		name  string
		cfg   config.ServerConfig
		token string
	}{
		{name: "PAT", cfg: config.ServerConfig{VcsToken: "ghp_pat"}, token: "ghp_pat"},
		{name: "App", cfg: config.ServerConfig{GithubAppID: 123, GithubInstallationID: 456, GithubPrivateKey: appKey}, token: "ghs_installation"},
	} {
		for _, base := range []string{"", "/api/v3"} {
			t.Run(auth.name+" base "+base, func(t *testing.T) {
				var downloadAuth []string
				download := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					downloadAuth = append(downloadAuth, r.Header.Get("Authorization"))
					if r.URL.Path != "/org/repo/zip/merge-sha" || r.URL.Query().Get("token") != "sig" {
						http.Error(w, "bad link", http.StatusForbidden)
						return
					}
					_, _ = w.Write(testZip(t))
				}))
				t.Cleanup(download.Close)

				var apiAuth []string
				api := http.NewServeMux()
				api.HandleFunc("POST /api/v3/app/installations/456/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"token":"ghs_installation","expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`))
				})
				api.HandleFunc("GET /api/v3/repos/org/repo/zipball/merge-sha", func(w http.ResponseWriter, r *http.Request) {
					apiAuth = append(apiAuth, r.Header.Get("Authorization"))
					http.Redirect(w, r, download.URL+"/org/repo/zip/merge-sha?token=sig", http.StatusFound)
				})
				srv := httptest.NewServer(api)
				t.Cleanup(srv.Close)

				cfg := auth.cfg
				cfg.VcsUsername, cfg.VcsEmail = "bot", "bot@example.com"
				cfg.VcsBaseUrl, cfg.VcsUploadUrl = srv.URL+base, srv.URL+base
				c, err := CreateGithubClient(t.Context(), cfg)
				require.NoError(t, err)
				c.googleClient.PullRequests = NewMockPullRequestsServicesWithGet(t, prResponse{
					headSHA: "sha1", mergeCommitSHA: "merge-sha", mergeable: new(true),
				})
				c.archiveRetry = fastRetry

				a, err := c.GetArchive(t.Context(), vcs.PullRequest{Owner: "org", Name: "repo", SHA: "sha1"})
				require.NoError(t, err)
				assert.Equal(t, "merge-sha", a.SHA)

				link, err := a.Link(t.Context())
				require.NoError(t, err)
				u, err := url.Parse(link.URL)
				require.NoError(t, err)
				assert.Equal(t, mustHost(t, download.URL), u.Host, "the link points at the download host")
				assert.Empty(t, link.Headers)
				assert.True(t, link.Signed)

				cache, err := archive.NewCache(archive.Config{BaseDir: t.TempDir()})
				require.NoError(t, err)
				t.Cleanup(cache.Shutdown)
				dir, err := cache.GetOrDownload(t.Context(), a)
				require.NoError(t, err)
				_, err = os.Stat(filepath.Join(dir, "README.md"))
				require.NoError(t, err)

				require.Len(t, apiAuth, 2, "one link per call to Link")
				for _, h := range apiAuth {
					assert.Contains(t, h, auth.token, "the API gets the client's token")
				}
				assert.Equal(t, []string{""}, downloadAuth, "the download host gets no token")
			})
		}
	}
}

// A failed link request carries the API's status, so the caller can tell
// a missing archive from an outage.
func TestArchiveLinkStatusError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"message":"unavailable"}`, http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	c, err := CreateGithubClient(t.Context(), config.ServerConfig{
		VcsToken: "t", VcsUsername: "bot", VcsEmail: "bot@example.com", VcsBaseUrl: srv.URL, VcsUploadUrl: srv.URL,
	})
	require.NoError(t, err)

	_, err = c.archiveLink(context.Background(), "org", "repo", "merge-sha")
	statusErr, ok := errors.AsType[*vcs.StatusError](err)
	require.True(t, ok, "got %v", err)
	assert.Equal(t, http.StatusServiceUnavailable, statusErr.StatusCode)
}

func mustHost(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u.Host
}

// testZip is a GitHub-style archive: one top-level directory holding README.md.
func testZip(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	dir := &zip.FileHeader{Name: "org-repo-merge-sha/"}
	dir.SetMode(0o755 | os.ModeDir)
	_, err := zw.CreateHeader(dir)
	require.NoError(t, err)
	file := &zip.FileHeader{Name: "org-repo-merge-sha/README.md"}
	file.SetMode(0o644)
	w, err := zw.CreateHeader(file)
	require.NoError(t, err)
	_, err = w.Write([]byte("hello"))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// Each call to Link asks GitHub again, for the merge commit, following
// only a 301 for a moved repo, so an expired link is replaced by a fresh one.
func TestArchiveLinkIsFreshPerCall(t *testing.T) {
	repos := githubMocks.NewMockRepositoriesServices(t)
	opts := &github.RepositoryContentGetOptions{Ref: "merge-sha"}
	first, _ := url.Parse("https://codeload.github.com/org/repo/zip/merge-sha?token=one")
	second, _ := url.Parse("https://codeload.github.com/org/repo/zip/merge-sha?token=two")
	repos.EXPECT().GetArchiveLink(mock.Anything, "org", "repo", github.Zipball, opts, 1).Return(first, nil, nil).Once()
	repos.EXPECT().GetArchiveLink(mock.Anything, "org", "repo", github.Zipball, opts, 1).Return(second, nil, nil).Once()

	c := &Client{
		googleClient: &GClient{
			PullRequests: NewMockPullRequestsServicesWithGet(t, prResponse{headSHA: "sha1", mergeCommitSHA: "merge-sha", mergeable: new(true)}),
			Repositories: repos,
		},
		archiveRetry: fastRetry,
	}
	a, err := c.GetArchive(t.Context(), vcs.PullRequest{Owner: "org", Name: "repo", SHA: "sha1"})
	require.NoError(t, err)

	l1, err := a.Link(t.Context())
	require.NoError(t, err)
	l2, err := a.Link(t.Context())
	require.NoError(t, err)
	assert.Equal(t, first.String(), l1.URL)
	assert.Equal(t, second.String(), l2.URL)
}

// A renamed or transferred repo answers with a 301 to its new API path. The
// client follows it and returns the signed link from there.
func TestArchiveLinkFollowsMovedRepo(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v3/repos/old/name/zipball/merge-sha", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/api/v3/repositories/42/zipball/merge-sha", http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /api/v3/repositories/42/zipball/merge-sha", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://codeload.example.com/zip/merge-sha?token=sig", http.StatusFound)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := CreateGithubClient(t.Context(), config.ServerConfig{
		VcsToken: "t", VcsUsername: "bot", VcsEmail: "bot@example.com", VcsBaseUrl: srv.URL, VcsUploadUrl: srv.URL,
	})
	require.NoError(t, err)

	link, err := c.archiveLink(t.Context(), "old", "name", "merge-sha")
	require.NoError(t, err)
	assert.Equal(t, "https://codeload.example.com/zip/merge-sha?token=sig", link.URL)
}

// When GitHub refuses the App's installation token, the link request fails
// as a 401, so the PR is told to fix the credentials rather than to retry.
func TestArchiveLinkRefusedAppToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/app/installations/456/access_tokens" {
			http.Error(w, `{"message":"A JSON web token could not be decoded"}`, http.StatusUnauthorized)
			return
		}
		t.Errorf("unexpected request %s", r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	c, err := CreateGithubClient(t.Context(), config.ServerConfig{
		GithubAppID: 123, GithubInstallationID: 456, GithubPrivateKey: testAppKey(t),
		VcsUsername: "bot", VcsEmail: "bot@example.com", VcsBaseUrl: srv.URL, VcsUploadUrl: srv.URL,
	})
	require.NoError(t, err)

	_, err = c.archiveLink(t.Context(), "org", "repo", "merge-sha")
	statusErr, ok := errors.AsType[*vcs.StatusError](err)
	require.True(t, ok, "got %v", err)
	assert.Equal(t, http.StatusUnauthorized, statusErr.StatusCode)
}

// A relative Location is resolved against the API host and gets the token;
// no link at all is a permanent error, not an empty URL.
func TestArchiveLinkRelativeOrMissingLocation(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v3/repos/org/repo/zipball/relative", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/_codeload/org/repo/zip/relative?token=sig")
		w.WriteHeader(http.StatusFound)
	})
	mux.HandleFunc("GET /api/v3/repos/org/repo/zipball/none", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := CreateGithubClient(t.Context(), config.ServerConfig{
		VcsToken: "t", VcsUsername: "bot", VcsEmail: "bot@example.com", VcsBaseUrl: srv.URL, VcsUploadUrl: srv.URL,
	})
	require.NoError(t, err)

	link, err := c.archiveLink(t.Context(), "org", "repo", "relative")
	require.NoError(t, err)
	assert.Equal(t, srv.URL+"/_codeload/org/repo/zip/relative?token=sig", link.URL)
	// Same host as the API (GHE without subdomain isolation): the token goes
	// along, as it would on a followed redirect.
	assert.Equal(t, map[string]string{"Authorization": "Bearer t"}, link.Headers)

	_, err = c.archiveLink(t.Context(), "org", "repo", "none")
	require.ErrorIs(t, err, vcs.ErrNoArchiveLink)
}
