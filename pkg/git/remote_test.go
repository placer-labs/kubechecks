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
		DefaultBranch: plumbing.Main,
		Bare:          true,
	})
	require.NoError(t, err)

	work := filepath.Join(dir, "work")
	repo, err := gogit.PlainInitWithOptions(work, &gogit.PlainInitOptions{
		DefaultBranch: plumbing.Main,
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

// pushCommit adds a commit with one new file to branch on remote and returns
// the commit's hash.
func pushCommit(t *testing.T, remote, branch, file string) string {
	t.Helper()
	work := t.TempDir()
	repo, err := gogit.PlainClone(work, false, &gogit.CloneOptions{
		URL:           remote,
		ReferenceName: plumbing.NewBranchReferenceName(branch),
	})
	require.NoError(t, err)
	wt, err := repo.Worktree()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(work, file), []byte(file), 0o600))
	_, err = wt.Add(file)
	require.NoError(t, err)
	hash, err := wt.Commit(file, &gogit.CommitOptions{
		Author: &object.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
	})
	require.NoError(t, err)
	require.NoError(t, repo.Push(&gogit.PushOptions{
		RefSpecs: []gogitconfig.RefSpec{gogitconfig.RefSpec("refs/heads/" + branch + ":refs/heads/" + branch)},
	}))
	return hash.String()
}

// tagRemote creates a lightweight or annotated tag on remote at branch's tip.
func tagRemote(t *testing.T, remote, tag, branch string, annotated bool) {
	t.Helper()
	repo, err := gogit.PlainOpen(remote)
	require.NoError(t, err)
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branch), true)
	require.NoError(t, err)
	var opts *gogit.CreateTagOptions
	if annotated {
		opts = &gogit.CreateTagOptions{
			Message: tag,
			Tagger:  &object.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
		}
	}
	_, err = repo.CreateTag(tag, ref.Hash(), opts)
	require.NoError(t, err)
}

// refHash returns the hash ref points to on remote.
func refHash(t *testing.T, remote, ref string) string {
	t.Helper()
	repo, err := gogit.PlainOpen(remote)
	require.NoError(t, err)
	r, err := repo.Reference(plumbing.ReferenceName(ref), true)
	require.NoError(t, err)
	return r.Hash().String()
}
