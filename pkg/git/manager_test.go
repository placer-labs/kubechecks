package git

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zapier/kubechecks/pkg/config"
)

// newTestPersistentManager builds a manager without its background routines,
// so tests drive cleanup themselves.
func newTestPersistentManager(t *testing.T, ttl time.Duration) *PersistentRepoManager {
	t.Helper()
	return &PersistentRepoManager{
		repos:         make(map[string]*PersistentRepo),
		persistentDir: t.TempDir(),
		cfg:           config.ServerConfig{RepoCacheTTL: ttl},
		done:          make(chan struct{}),
	}
}

// Each Clone gets a working copy of its own; releasing it removes the copy,
// and the repo can be checked out again afterwards.
func TestPersistentReleaseRemovesCheckout(t *testing.T) {
	ctx := context.Background()
	remote := newLocalRemote(t, "feature")
	rm := newTestPersistentManager(t, time.Hour)

	for _, branch := range []string{"HEAD", "main", "feature", "main", "HEAD"} {
		repo, err := rm.Clone(ctx, remote, branch)
		require.NoError(t, err, "clone %s", branch)
		assert.FileExists(t, repo.Directory+"/main.txt")
		if branch == "feature" {
			assert.FileExists(t, repo.Directory+"/feature.txt")
		} else {
			assert.NoFileExists(t, repo.Directory+"/feature.txt", "switching to %s kept the other branch's files", branch)
		}
		current, err := repo.GetCurrentBranch()
		require.NoError(t, err)
		if branch != "HEAD" {
			assert.Equal(t, branch, current)
		}
		head, err := repo.GetRemoteHead(ctx)
		require.NoError(t, err)
		assert.Equal(t, "main", head)

		rm.Release(ctx, repo)
		assert.NoDirExists(t, repo.Directory, "working copy of %s left behind", branch)
		assert.Equal(t, int32(0), rm.lookup(repo).refCount.Load())
	}
}

// Cleanup leaves a repo alone while a check holds it, and removes it once
// released and idle past the TTL.
func TestPersistentCleanupSkipsReposInUse(t *testing.T) {
	ctx := context.Background()
	rm := newTestPersistentManager(t, 0)

	repo, err := rm.Clone(ctx, newLocalRemote(t), "main")
	require.NoError(t, err)
	cacheDir := rm.lookup(repo).Directory

	rm.cleanupStaleRepos()
	assert.DirExists(t, cacheDir)
	assert.FileExists(t, repo.Directory+"/main.txt")
	assert.NotNil(t, rm.lookup(repo))

	rm.Release(ctx, repo)
	rm.cleanupStaleRepos()
	assert.NoDirExists(t, cacheDir)
	assert.Nil(t, rm.lookup(repo))
}

// Refreshing a repo counts as using it.
func TestPersistentUpdateCountsAsUse(t *testing.T) {
	ctx := context.Background()
	rm := newTestPersistentManager(t, time.Minute)

	remote := newLocalRemote(t)
	repo, err := rm.Clone(ctx, remote, "main")
	require.NoError(t, err)
	pr := rm.lookup(repo)
	pr.lastUsed.Store(time.Now().Add(-time.Hour).UnixNano())
	pushCommit(t, remote, "main", "second.txt")

	require.NoError(t, rm.Update(ctx, repo))

	assert.Less(t, pr.idleFor(time.Now()), time.Minute)
	assert.FileExists(t, repo.Directory+"/second.txt", "Update did not refresh the working copy in place")
	rm.Release(ctx, repo)
}

// Checks cloning and releasing the same repo while cleanup runs: every repo
// handed out stays on disk until it is released. Run with -race.
func TestPersistentConcurrentCloneAndCleanup(t *testing.T) {
	ctx := context.Background()
	remote := newLocalRemote(t, "feature")
	rm := newTestPersistentManager(t, 0)

	stop := make(chan struct{})
	cleanerDone := make(chan struct{})
	go func() {
		defer close(cleanerDone)
		for {
			select {
			case <-stop:
				return
			default:
				rm.cleanupStaleRepos()
				time.Sleep(time.Millisecond)
			}
		}
	}()

	var wg sync.WaitGroup
	for i := range 6 {
		branch := []string{"main", "feature", "HEAD"}[i%3]
		wg.Go(func() {
			for range 5 {
				repo, err := rm.Clone(ctx, remote, branch)
				if err != nil {
					t.Errorf("clone %s: %v", branch, err)
					return
				}
				assert.DirExists(t, repo.Directory)
				assert.Equal(t, branch, repo.BranchName)
				rm.Release(ctx, repo)
			}
		})
	}
	wg.Wait()
	close(stop)
	<-cleanerDone
}

func TestPersistentShutdownTwice(t *testing.T) {
	rm, err := NewPersistentRepoManager(config.ServerConfig{RepoCacheTTL: time.Hour}, t.TempDir())
	require.NoError(t, err)
	assert.NotPanics(t, func() {
		rm.Shutdown()
		rm.Shutdown()
	})
}

// Releasing one check's clone leaves other clones, another check's or the
// policy repos kept for the process, in place.
func TestEphemeralReleaseRemovesOnlyThatClone(t *testing.T) {
	ctx := context.Background()
	remote := newLocalRemote(t)
	rm := NewEphemeralRepoManager(config.ServerConfig{})

	kept, err := rm.Clone(ctx, remote, "main")
	require.NoError(t, err)
	t.Cleanup(kept.Wipe)
	released, err := rm.Clone(ctx, remote, "main")
	require.NoError(t, err)

	rm.Release(ctx, released)

	assert.NoDirExists(t, released.Directory)
	assert.DirExists(t, kept.Directory)

	rm.Shutdown()
	assert.NoDirExists(t, kept.Directory)
}

// A cache directory that cannot be created is an error for the caller, not
// an exit from inside the library.
func TestNewPersistentRepoManagerReturnsDirError(t *testing.T) {
	file := t.TempDir() + "/file"
	require.NoError(t, os.WriteFile(file, nil, 0o600))

	_, err := NewPersistentRepoManager(config.ServerConfig{}, file+"/repos")
	assert.Error(t, err)
}
