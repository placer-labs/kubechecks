package archive

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zapier/kubechecks/pkg/vcs"
)

func TestCacheRefCountWithConcurrentCallers(t *testing.T) {
	zipBytes := buildTestZip(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(50 * time.Millisecond)
		_, _ = w.Write(zipBytes)
	}))
	defer srv.Close()

	c, err := NewCache(Config{BaseDir: t.TempDir(), TTL: time.Nanosecond})
	require.NoError(t, err)
	defer c.Shutdown()

	const sha = "deadbeef"
	const callers = 5
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			_, err := c.GetOrDownload(context.Background(), staticArchive(sha, srv.URL+"/archive.zip", nil))
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	require.Equal(t, int32(callers), c.entries[sha].refCount)

	for range callers - 1 {
		c.Release(srv.URL, sha)
	}
	c.cleanupStaleArchives()
	require.Contains(t, c.entries, sha, "archive with a live reference must survive cleanup")

	c.Release(srv.URL, sha)
	c.Release(srv.URL, sha)
	assert.Equal(t, int32(0), c.entries[sha].refCount)

	c.cleanupStaleArchives()
	assert.NotContains(t, c.entries, sha)
}

// A cache directory that cannot be created is an error for the caller, not
// an exit from inside the library.
func TestNewCacheReturnsDirError(t *testing.T) {
	file := t.TempDir() + "/file"
	require.NoError(t, os.WriteFile(file, nil, 0o600))

	_, err := NewCache(Config{BaseDir: file + "/archives"})
	require.Error(t, err)
}

// staticArchive is an archive whose link never changes, like GitLab's.
func staticArchive(sha, link string, headers map[string]string) vcs.Archive {
	return vcs.Archive{SHA: sha, Link: func(context.Context) (vcs.ArchiveLink, error) {
		return vcs.ArchiveLink{URL: link, Headers: headers}, nil
	}}
}

// A signed link that has expired by the time it is used answers 403 or 404.
// The download is retried with a fresh link, which works.
func TestCacheRefreshesExpiredSignedLink(t *testing.T) {
	for _, expired := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(http.StatusText(expired), func(t *testing.T) {
			zipBytes := buildTestZip(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("token") != "fresh" {
					w.WriteHeader(expired)
					return
				}
				_, _ = w.Write(zipBytes)
			}))
			defer srv.Close()

			c, err := NewCache(Config{BaseDir: t.TempDir()})
			require.NoError(t, err)
			defer c.Shutdown()
			c.retryDelay = time.Millisecond

			var links []string
			archive := vcs.Archive{SHA: "deadbeef", Link: func(context.Context) (vcs.ArchiveLink, error) {
				token := "stale"
				if len(links) > 0 {
					token = "fresh"
				}
				links = append(links, token)
				return vcs.ArchiveLink{URL: srv.URL + "/zip?token=" + token, Signed: true}, nil
			}}
			dir, err := c.GetOrDownload(context.Background(), archive)
			require.NoError(t, err)
			assert.FileExists(t, filepath.Join(dir, "README.md"))
			assert.Equal(t, []string{"stale", "fresh"}, links)
		})
	}
}

// A 403 from a link that isn't signed (GitLab's) means no access, and is not
// retried.
func TestCacheDoesNotRetryForbiddenUnsignedLink(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		assert.Equal(t, "glpat", r.Header.Get("PRIVATE-TOKEN"))
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	c, err := NewCache(Config{BaseDir: t.TempDir()})
	require.NoError(t, err)
	defer c.Shutdown()
	c.retryDelay = time.Millisecond

	_, err = c.GetOrDownload(context.Background(), staticArchive("deadbeef", srv.URL+"/archive.zip", map[string]string{"PRIVATE-TOKEN": "glpat"}))
	require.Error(t, err)
	assert.Equal(t, 1, hits)
}

// An answer without a usable link is tried once.
func TestCacheDoesNotRetryMissingLink(t *testing.T) {
	c, err := NewCache(Config{BaseDir: t.TempDir()})
	require.NoError(t, err)
	defer c.Shutdown()
	c.retryDelay = time.Millisecond

	var calls int
	_, err = c.GetOrDownload(context.Background(), vcs.Archive{SHA: "deadbeef", Link: func(context.Context) (vcs.ArchiveLink, error) {
		calls++
		return vcs.ArchiveLink{}, vcs.ErrNoArchiveLink
	}})
	require.ErrorIs(t, err, vcs.ErrNoArchiveLink)
	assert.Equal(t, 1, calls)
}

// Archives extracted by an earlier process are not tracked by this one, so
// nothing would expire them: a new cache removes them, and leaves anything
// else in the directory alone, including a running cache's archives.
func TestNewCacheRemovesLeftoverArchives(t *testing.T) {
	dir := t.TempDir()
	sha1 := strings.Repeat("a", 40)
	sha256 := strings.Repeat("b", 64)
	for _, name := range []string{sha1, sha256, "keep", strings.Repeat("z", 40)} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, name, "x"), 0o700))
	}

	c, err := NewCache(Config{BaseDir: dir})
	require.NoError(t, err)
	live := filepath.Join(c.baseDir, sha1)
	require.NoError(t, os.MkdirAll(live, 0o700))

	other, err := NewCache(Config{BaseDir: dir})
	require.NoError(t, err)
	defer other.Shutdown()
	assert.DirExists(t, live, "a running cache's archive was removed")

	c.Shutdown()
	again, err := NewCache(Config{BaseDir: dir})
	require.NoError(t, err)
	defer again.Shutdown()
	assert.NoDirExists(t, live, "an archive of a cache that is gone was left")

	assert.NoDirExists(t, filepath.Join(dir, sha1))
	assert.NoDirExists(t, filepath.Join(dir, sha256))
	assert.DirExists(t, filepath.Join(dir, "keep"))
	assert.DirExists(t, filepath.Join(dir, strings.Repeat("z", 40)))
}
