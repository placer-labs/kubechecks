package git

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	gogitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/require"
)

// newLocalRemote creates a bare repository on disk with a commit on main, its
// default branch, and one more commit on each extra branch. It returns the path
// to clone from.
func newLocalRemote(t *testing.T, branches ...string) string {
	t.Helper()
	dir := t.TempDir()
	remote := filepath.Join(dir, "remote.git")
	_, err := gogit.PlainInitWithOptions(remote, &gogit.PlainInitOptions{
		InitOptions: gogit.InitOptions{DefaultBranch: plumbing.Main},
		Bare:        true,
	})
	require.NoError(t, err)

	work := filepath.Join(dir, "work")
	repo, err := gogit.PlainInitWithOptions(work, &gogit.PlainInitOptions{
		InitOptions: gogit.InitOptions{DefaultBranch: plumbing.Main},
	})
	require.NoError(t, err)
	wt, err := repo.Worktree()
	require.NoError(t, err)

	commit := func(name string) {
		require.NoError(t, os.WriteFile(filepath.Join(work, name), []byte(name), 0o600))
		_, err := wt.Add(name)
		require.NoError(t, err)
		_, err = wt.Commit(name, &gogit.CommitOptions{
			Author: &object.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
		})
		require.NoError(t, err)
	}

	commit("main.txt")
	for _, branch := range branches {
		require.NoError(t, wt.Checkout(&gogit.CheckoutOptions{Branch: plumbing.NewBranchReferenceName(branch), Create: true}))
		commit(branch + ".txt")
		require.NoError(t, wt.Checkout(&gogit.CheckoutOptions{Branch: plumbing.Main}))
	}

	_, err = repo.CreateRemote(&gogitconfig.RemoteConfig{Name: "origin", URLs: []string{remote}})
	require.NoError(t, err)
	require.NoError(t, repo.Push(&gogit.PushOptions{
		RemoteName: "origin",
		RefSpecs:   []gogitconfig.RefSpec{"refs/heads/*:refs/heads/*"},
	}))
	return remote
}
