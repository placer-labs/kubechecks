package git

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zapier/kubechecks/pkg/config"
)

// A tree handed out by Clone does not change until it is released, when
// another caller clones a different branch of the same repository.
func TestPersistentCloneIsolatedAcrossBranches(t *testing.T) {
	ctx := context.Background()
	remote := newLocalRemote(t, "feature")
	rm := newTestPersistentManager(t, time.Hour)

	mainRepo, err := rm.Clone(ctx, remote, "main")
	require.NoError(t, err)
	featureRepo, err := rm.Clone(ctx, remote, "feature")
	require.NoError(t, err)

	assert.NoFileExists(t, filepath.Join(mainRepo.Directory, "feature.txt"), "main's tree changed when feature was cloned")
	assert.FileExists(t, filepath.Join(featureRepo.Directory, "feature.txt"))
	assert.NotEqual(t, mainRepo.Directory, featureRepo.Directory)

	rm.Release(ctx, featureRepo)
	assert.NoFileExists(t, filepath.Join(mainRepo.Directory, "feature.txt"))
	assert.FileExists(t, filepath.Join(mainRepo.Directory, "main.txt"), "releasing feature touched main's tree")
	rm.Release(ctx, mainRepo)
}

// ...and when the same branch is cloned again after it moved.
func TestPersistentCloneIsolatedAcrossUpdates(t *testing.T) {
	ctx := context.Background()
	remote := newLocalRemote(t)
	rm := newTestPersistentManager(t, time.Hour)

	before, err := rm.Clone(ctx, remote, "main")
	require.NoError(t, err)
	sha := pushCommit(t, remote, "main", "second.txt")

	after, err := rm.Clone(ctx, remote, "main")
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(after.Directory, "second.txt"))
	got, err := after.GetCurrentCommitSHA()
	require.NoError(t, err)
	assert.Equal(t, sha, got)

	assert.NoFileExists(t, filepath.Join(before.Directory, "second.txt"), "an earlier clone moved to the new commit")
	rm.Release(ctx, before)
	rm.Release(ctx, after)
}

// Tags and commit hashes resolve on every Clone, not only the first.
func TestPersistentCloneTagsAndHashes(t *testing.T) {
	ctx := context.Background()
	remote := newLocalRemote(t, "feature")
	tagRemote(t, remote, "v1", "feature", false)
	tagRemote(t, remote, "v2", "feature", true)
	featureSHA := refHash(t, remote, "refs/heads/feature")
	rm := newTestPersistentManager(t, time.Hour)

	for range 2 {
		for _, rev := range []string{"main", "v1", "v2", featureSHA, featureSHA[:12]} {
			repo, err := rm.Clone(ctx, remote, rev)
			require.NoError(t, err, "clone %s", rev)
			if rev == "main" {
				assert.NoFileExists(t, filepath.Join(repo.Directory, "feature.txt"))
			} else {
				assert.FileExists(t, filepath.Join(repo.Directory, "feature.txt"), "clone %s", rev)
			}
			require.NoError(t, rm.Update(ctx, repo), "update %s", rev)
			rm.Release(ctx, repo)
		}
	}
}

// A cache directory left on disk by an earlier process does not break Clone.
func TestPersistentCloneAfterRestart(t *testing.T) {
	ctx := context.Background()
	remote := newLocalRemote(t)
	dir := t.TempDir()

	first, err := NewPersistentRepoManager(config.ServerConfig{RepoCacheTTL: time.Hour}, dir)
	require.NoError(t, err)
	repo, err := first.Clone(ctx, remote, "main")
	require.NoError(t, err)
	first.Shutdown() // the process dies without releasing

	second, err := NewPersistentRepoManager(config.ServerConfig{RepoCacheTTL: time.Hour}, dir)
	require.NoError(t, err)
	defer second.Shutdown()
	repo2, err := second.Clone(ctx, remote, "main")
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(repo2.Directory, "main.txt"))
	assert.NoDirExists(t, repo.Directory, "checkout from the earlier process left behind")
}

// One caller giving up does not fail the others waiting on the same clone,
// and it stops waiting as soon as its own context ends.
func TestPersistentCloneSharedAcrossContexts(t *testing.T) {
	remote := newLocalRemote(t)
	rm := newTestPersistentManager(t, time.Hour)
	started := make(chan struct{})
	proceed := make(chan struct{})
	rm.beforeCacheClone = func(context.Context) {
		close(started)
		<-proceed
	}

	firstCtx, cancelFirst := context.WithCancel(context.Background())
	firstErr := make(chan error, 1)
	go func() {
		_, err := rm.Clone(firstCtx, remote, "main")
		firstErr <- err
	}()
	<-started

	secondDone := make(chan error, 1)
	go func() {
		repo, err := rm.Clone(context.Background(), remote, "main")
		if err == nil {
			rm.Release(context.Background(), repo)
		}
		secondDone <- err
	}()

	cancelFirst()
	select {
	case err := <-firstErr:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("a cancelled caller kept waiting for the shared clone")
	}

	close(proceed)
	require.NoError(t, <-secondDone, "another caller's cancellation failed the shared clone")
}

// A directory in the way of the cached repo, which this process does not
// track (say a cleanup could not remove it), is replaced.
func TestPersistentCloneReplacesUntrackedRepoDir(t *testing.T) {
	ctx := context.Background()
	remote := newLocalRemote(t)
	rm := newTestPersistentManager(t, time.Hour)
	stale := filepath.Join(rm.persistentDir, sanitizeRepoName(remote))
	require.NoError(t, os.MkdirAll(filepath.Join(stale, "old"), 0o700))

	repo, err := rm.Clone(ctx, remote, "main")
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(repo.Directory, "main.txt"))
	assert.NoDirExists(t, filepath.Join(stale, "old"))
	rm.Release(ctx, repo)
}

// A working copy holds the objects it needs, so it stays usable on its own:
// without the cache, and when shipped elsewhere with its .git directory.
func TestPersistentCheckoutIsSelfContained(t *testing.T) {
	ctx := context.Background()
	rm := newTestPersistentManager(t, time.Hour)
	repo, err := rm.Clone(ctx, newLocalRemote(t, "feature"), "feature")
	require.NoError(t, err)
	defer rm.Release(ctx, repo)

	copied := filepath.Join(t.TempDir(), "copy")
	require.NoError(t, os.CopyFS(copied, os.DirFS(repo.Directory)))
	require.NoError(t, os.RemoveAll(rm.lookup(repo).Directory))

	for _, dir := range []string{repo.Directory, copied} {
		opened, err := gogit.PlainOpen(dir)
		require.NoError(t, err)
		head, err := opened.Head()
		require.NoError(t, err)
		commit, err := opened.CommitObject(head.Hash())
		require.NoError(t, err, dir)
		_, err = commit.Tree()
		require.NoError(t, err)
	}
}

// A relative cache directory works.
func TestPersistentRelativeCacheDir(t *testing.T) {
	ctx := context.Background()
	remote := newLocalRemote(t)
	t.Chdir(t.TempDir())
	rm, err := NewPersistentRepoManager(config.ServerConfig{RepoCacheTTL: time.Hour}, "repos")
	require.NoError(t, err)
	defer rm.Shutdown()

	repo, err := rm.Clone(ctx, remote, "main")
	require.NoError(t, err)
	assert.True(t, filepath.IsAbs(repo.Directory))
	assert.FileExists(t, filepath.Join(repo.Directory, "main.txt"))
	rm.Release(ctx, repo)
}
