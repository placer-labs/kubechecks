package main

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// gitRepo is a bare repository built with plumbing commands only, so pull
// requests can be committed without a worktree. Argo CD fetches it over
// smart HTTP, and the fake GitHub API serves its zipballs and changed files,
// so what kubechecks downloads and what Argo CD syncs come from the same
// commits.
type gitRepo struct {
	dir string // the bare repository

	mu sync.Mutex // serialises use of the shared index file and the maps

	// Every branch and commit the fake created. Requests name refs and
	// commits; they are looked up here and only the stored values are passed
	// to git, so nothing a request sends ever becomes a git argument.
	branches map[string]string // name -> commit
	commits  map[string]string // commit -> commit

	pulls int // names pull request refs; see nextPull
}

// nextPull returns a fresh number for a pull request's git refs. It is the
// fake's own counter, not the PR number a test sends, so no request value
// ends up in a ref name.
func (g *gitRepo) nextPull() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pulls++
	return g.pulls
}

// lookup returns the commit for a branch or commit the fake created.
func (g *gitRepo) lookup(rev string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if sha, ok := g.branches[rev]; ok {
		return sha, nil
	}
	if sha, ok := g.commits[rev]; ok {
		return sha, nil
	}
	return "", fmt.Errorf("unknown branch or commit %q", rev)
}

// setRef points ref at sha and records the commit. The caller holds mu.
func (g *gitRepo) setRef(ctx context.Context, ref, sha string) error {
	if _, err := g.git(ctx, nil, "update-ref", ref, sha); err != nil {
		return err
	}
	g.commits[sha] = sha
	if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		g.branches[branch] = sha
	}
	return nil
}

var gitEnv = []string{
	"GIT_AUTHOR_NAME=e2e", "GIT_AUTHOR_EMAIL=e2e@example.com",
	"GIT_COMMITTER_NAME=e2e", "GIT_COMMITTER_EMAIL=e2e@example.com",
	"GIT_CONFIG_NOSYSTEM=1", "HOME=/nonexistent",
}

var (
	refPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
	shaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// validRef rejects anything but a plain branch name or commit SHA. The values
// come from HTTP requests and end up as git arguments, where a leading "-"
// would be read as an option.
func validRef(ref string) error {
	if !refPattern.MatchString(ref) || strings.Contains(ref, "..") {
		return fmt.Errorf("invalid ref %q", ref)
	}
	return nil
}

func validSHA(sha string) error {
	if !shaPattern.MatchString(sha) {
		return fmt.Errorf("invalid commit SHA %q", sha)
	}
	return nil
}

// validPath rejects paths that leave the repository, could be read as an
// option, or would break update-index's comma-separated --cacheinfo.
func validPath(p string) error {
	if !filepath.IsLocal(p) || strings.HasPrefix(p, "-") || strings.ContainsAny(p, ",\n") {
		return fmt.Errorf("invalid path %q", p)
	}
	return nil
}

func (g *gitRepo) git(ctx context.Context, stdin []byte, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir", g.dir}, args...)...)
	cmd.Env = append(os.Environ(), gitEnv...)
	cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+filepath.Join(g.dir, "e2e-index"))
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, stderr.String())
	}
	return strings.TrimSpace(stdout.String()), nil
}

// initRepo creates a bare repository whose main branch holds the files under
// src, and points the other branches at the same commit.
func initRepo(ctx context.Context, dir, src string, branches ...string) (*gitRepo, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	g := &gitRepo{dir: dir, branches: map[string]string{}, commits: map[string]string{}}
	if _, err := g.git(ctx, nil, "init", "--bare", "--quiet", "--initial-branch=main"); err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = b
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read fixtures: %w", err)
	}
	sha, err := g.commit(ctx, "", "main", "fixtures", files, nil)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, b := range branches {
		if err := validRef(b); err != nil {
			return nil, err
		}
		if err := g.setRef(ctx, "refs/heads/"+b, sha); err != nil {
			return nil, err
		}
	}
	return g, nil
}

// commit writes files (and removes deletes) on top of parent, a commit from
// lookup, and points branch at the result. An empty parent starts from an
// empty tree. Paths and the message go to git on stdin, not as arguments.
func (g *gitRepo) commit(ctx context.Context, parent, branch, message string, files map[string][]byte, deletes []string) (string, error) {
	if err := validRef(branch); err != nil {
		return "", err
	}
	for p := range files {
		if err := validPath(p); err != nil {
			return "", err
		}
	}
	for _, p := range deletes {
		if err := validPath(p); err != nil {
			return "", err
		}
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	readTree := []string{"read-tree", "--empty"}
	if parent != "" {
		readTree = []string{"read-tree", parent}
	}
	if _, err := g.git(ctx, nil, readTree...); err != nil {
		return "", err
	}

	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	var index bytes.Buffer
	for _, p := range paths {
		blob, err := g.git(ctx, files[p], "hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&index, "100644 blob %s\t%s\n", blob, p)
	}
	for _, p := range deletes {
		// Mode 0 removes the path from the index.
		fmt.Fprintf(&index, "0 %s\t%s\n", strings.Repeat("0", 40), p)
	}
	if index.Len() > 0 {
		if _, err := g.git(ctx, index.Bytes(), "update-index", "--index-info"); err != nil {
			return "", err
		}
	}

	tree, err := g.git(ctx, nil, "write-tree")
	if err != nil {
		return "", err
	}
	args := []string{"commit-tree", tree}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	sha, err := g.git(ctx, []byte(message), args...)
	if err != nil {
		return "", err
	}
	if err := g.setRef(ctx, "refs/heads/"+branch, sha); err != nil {
		return "", err
	}
	return sha, nil
}

// merge creates the commit GitHub would report as the pull request's
// merge_commit_sha: head's tree with base and head as parents, kept alive by
// refs/pull/<ref>/merge, where ref comes from nextPull. Tests branch from the
// tip of base, so head's tree is the merged result.
func (g *gitRepo) merge(ctx context.Context, ref, number int, base, head string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	sha, err := g.git(ctx, fmt.Appendf(nil, "Merge pull request #%d", number), "commit-tree", head+"^{tree}", "-p", base, "-p", head)
	if err != nil {
		return "", err
	}
	if err := g.setRef(ctx, fmt.Sprintf("refs/pull/%d/merge", ref), sha); err != nil {
		return "", err
	}
	return sha, nil
}

func (g *gitRepo) changedFiles(ctx context.Context, base, head string) ([]string, error) {
	out, err := g.git(ctx, nil, "diff", "--name-only", base, head)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

// zipball returns what GitHub's zipball endpoint returns: the tree at rev, a
// commit from lookup, inside a single "<name>-<short sha>/" directory.
func (g *gitRepo) zipball(ctx context.Context, name, rev string) ([]byte, error) {
	sha, err := g.lookup(rev)
	if err != nil {
		return nil, err
	}
	return g.archive(ctx, fmt.Sprintf("--prefix=%s-%s/", name, sha[:7]), sha)
}

func (g *gitRepo) archive(ctx context.Context, prefix, sha string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", "--git-dir", g.dir, "archive", "--format=zip", prefix, sha)
	cmd.Env = append(os.Environ(), gitEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git archive %s: %w: %s", sha, err, stderr.String())
	}
	return stdout.Bytes(), nil
}
