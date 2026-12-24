package git

import (
	"context"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-git/go-billy/v5/osfs"
	gogit "github.com/go-git/go-git/v5"
	gogitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	gogithttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/filesystem"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"
	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/config"
)

// HTTPClient interface for HTTP operations to enable testing
type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

type Repo struct {
	// informational
	BranchName string
	Config     config.ServerConfig
	CloneURL   string

	// exposed state
	Directory string

	BaseBranchName string // Original base branch (e.g., main/master)
	MergeCommitSHA string // Archive cache key; set only for archive-mode repos
}

// openRepo opens the repository in dir, like gogit.PlainOpen, but lets it
// read objects through absolute alternates paths: a Clone result from the
// persistent cache borrows its objects from the cache's object store.
func openRepo(dir string) (*gogit.Repository, error) {
	worktree := osfs.New(dir)
	dot, err := worktree.Chroot(gogit.GitDirName)
	if err != nil {
		return nil, err
	}
	if _, err := dot.Stat(""); err != nil {
		return nil, gogit.ErrRepositoryNotExists
	}
	storage := filesystem.NewStorageWithOptions(dot, cache.NewObjectLRUDefault(), filesystem.Options{
		AlternatesFS: osfs.New(string(filepath.Separator)),
	})
	return gogit.Open(storage, worktree)
}

func New(cfg config.ServerConfig, cloneUrl, branchName string) *Repo {
	if branchName == "" {
		branchName = "HEAD"
	}

	return &Repo{
		CloneURL:   cloneUrl,
		BranchName: branchName,
		Config:     cfg,
	}
}

// getAuth returns authentication options for go-git operations.
// Returns nil for anonymous/public access when no credentials are configured.
//
// When a credential provider is configured (config.GitCreds) it is used, which allows
// GitHub App installation tokens to authenticate clones — the App transport only backs
// the REST API client, so git-over-HTTPS needs credentials resolved here. It falls back
// to the static VcsToken when no provider is set.
func (r *Repo) getAuth(ctx context.Context) (*gogithttp.BasicAuth, error) {
	if !isVcsURL(r.Config, r.CloneURL) {
		// Repositories can come from Application manifests; the VCS
		// credentials are only for the VCS itself.
		return nil, nil
	}

	if r.Config.GitCreds != nil {
		username, password, err := r.Config.GitCreds(ctx)
		if err != nil {
			// Return the provider error unwrapped; every caller wraps it with
			// "failed to get git credentials", so wrapping here too would duplicate that context.
			return nil, err
		}
		if password == "" {
			return nil, nil
		}
		return &gogithttp.BasicAuth{Username: username, Password: password}, nil
	}

	// If no token configured, use anonymous access (for public repos)
	if r.Config.VcsToken == "" {
		return nil, nil
	}

	// Extract username from clone URL if present, otherwise use default
	username := "git"
	if parsed, err := url.Parse(r.CloneURL); err == nil && parsed.User != nil {
		username = parsed.User.Username()
	}

	return &gogithttp.BasicAuth{
		Username: username,
		Password: r.Config.VcsToken,
	}, nil
}

// isVcsURL reports whether cloneURL is served by the configured VCS: same
// host and port as its base URL, over https, or over http when the base URL
// is http. Host names are compared case-insensitively and without a "www."
// prefix, and GitHub's API host stands for github.com. Other URLs, including
// ssh-style ones, which these credentials do not apply to, are not.
func isVcsURL(cfg config.ServerConfig, cloneURL string) bool {
	base := cfg.VcsBaseUrl
	if base == "" {
		vcsType := cfg.VcsType
		if vcsType == "" {
			vcsType = "github"
		}
		base = "https://" + vcsType + ".com"
	}
	want, err := url.Parse(base)
	if err != nil || want.Host == "" {
		return false
	}
	got, err := url.Parse(cloneURL)
	if err != nil || got.Host == "" {
		return false
	}
	switch got.Scheme {
	case "https":
	case "http":
		if want.Scheme != "http" {
			return false
		}
	default:
		return false
	}
	return hostKey(want) == hostKey(got)
}

// hostKey is u's host name, lowercased and without "www.", with its port when
// that is not the scheme's default.
func hostKey(u *url.URL) string {
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	if host == "api.github.com" {
		host = "github.com"
	}
	port := u.Port()
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	if port == "" {
		return host
	}
	return net.JoinHostPort(host, port)
}

func (r *Repo) Clone(ctx context.Context) error {
	var err error

	if r.Directory == "" {
		r.Directory, err = os.MkdirTemp("/tmp", "kubechecks-repo-")
		if err != nil {
			return errors.Wrap(err, "failed to make temp dir")
		}
	}

	log.Info().
		Str("temp-dir", r.Directory).
		Str("clone-url", r.CloneURL).
		Str("branch", r.BranchName).
		Msg("cloning git repo with go-git")

	_, span := tracer.Start(ctx, "CloneRepo")
	defer span.End()

	auth, err := r.getAuth(ctx)
	if err != nil {
		return errors.Wrap(err, "failed to get git credentials")
	}

	// Prepare clone options
	cloneOpts := &gogit.CloneOptions{
		URL:  r.CloneURL,
		Auth: auth,
	}

	// If branch is specified and not HEAD, checkout that branch after clone
	// Note: We don't use SingleBranch=true because it doesn't set up refs/remotes/origin/HEAD
	// which is needed by GetRemoteHead(). For policy repos, having all branches is acceptable.
	if r.BranchName != "HEAD" && r.BranchName != "" {
		cloneOpts.ReferenceName = plumbing.NewBranchReferenceName(r.BranchName)
	}

	// Clone the repository, falling back to tag or commit-SHA references when
	// the initial branch-based clone fails with "reference not found".
	repo, err := gogit.PlainCloneContext(ctx, r.Directory, false, cloneOpts)
	if err != nil {
		if r.BranchName != "HEAD" && r.BranchName != "" && isRefNotFound(err) {
			log.Info().Str("branch", r.BranchName).Msg("branch reference not found, retrying as tag")

			// Retry as a tag reference
			cloneOpts.ReferenceName = plumbing.NewTagReferenceName(r.BranchName)
			repo, err = gogit.PlainCloneContext(ctx, r.Directory, false, cloneOpts)

			if err != nil && isRefNotFound(err) && isHexString(r.BranchName) {
				// Looks like a commit SHA — clone the default branch then checkout the SHA
				log.Info().Str("sha", r.BranchName).Msg("tag reference not found, retrying as commit SHA")
				cloneOpts.ReferenceName = ""
				repo, err = gogit.PlainCloneContext(ctx, r.Directory, false, cloneOpts)
				if err == nil {
					worktree, wtErr := repo.Worktree()
					if wtErr != nil {
						err = errors.Wrap(wtErr, "failed to get worktree for SHA checkout")
					} else {
						checkoutErr := worktree.Checkout(&gogit.CheckoutOptions{
							Hash:  plumbing.NewHash(r.BranchName),
							Force: true,
						})
						if checkoutErr != nil {
							err = errors.Wrapf(checkoutErr, "failed to checkout commit SHA %s", r.BranchName)
						}
					}
				}
			}
		}

		if err != nil {
			log.Error().Err(err).Msg("unable to clone repository with go-git")
			return errors.Wrap(err, "failed to clone repository")
		}
	}

	// Set up refs/remotes/origin/HEAD symbolic reference
	// This is needed by GetRemoteHead() and mirrors what git binary does automatically
	if err := r.setupRemoteHead(ctx, repo); err != nil {
		log.Warn().Err(err).Msg("failed to set up refs/remotes/origin/HEAD, continuing anyway")
		// Don't fail the clone operation, GetRemoteHead() has fallback logic
	}

	if log.Trace().Enabled() {
		if err = filepath.WalkDir(r.Directory, printFile); err != nil {
			log.Warn().Err(err).Msg("failed to walk directory")
		}
	}

	log.Info().Msg("repo has been cloned with go-git")
	return nil
}

// initCache clones the repository's branches into r.Directory without
// checking out a working copy, for PersistentRepoManager's object cache.
func (r *Repo) initCache(ctx context.Context) error {
	auth, err := r.getAuth(ctx)
	if err != nil {
		return fmt.Errorf("failed to get git credentials: %w", err)
	}
	repo, err := gogit.PlainCloneContext(ctx, r.Directory, false, &gogit.CloneOptions{
		URL:        r.CloneURL,
		Auth:       auth,
		NoCheckout: true,
		Tags:       gogit.NoTags,
	})
	if err != nil {
		return err
	}
	return r.setupRemoteHead(ctx, repo)
}

// setupRemoteHead creates the refs/remotes/origin/HEAD symbolic reference
// that points to the default branch. This mirrors what git binary does automatically.
func (r *Repo) setupRemoteHead(ctx context.Context, repo *gogit.Repository) error {
	// Query the remote to find the default branch
	remote, err := repo.Remote("origin")
	if err != nil {
		return errors.Wrap(err, "failed to get origin remote")
	}

	auth, err := r.getAuth(ctx)
	if err != nil {
		return errors.Wrap(err, "failed to get git credentials")
	}

	refs, err := remote.List(&gogit.ListOptions{
		Auth: auth,
	})
	if err != nil {
		return errors.Wrap(err, "failed to list remote refs")
	}

	// Find the HEAD reference
	var defaultBranch string
	for _, ref := range refs {
		if ref.Name() == plumbing.HEAD {
			defaultBranch = ref.Target().Short()
			break
		}
	}

	if defaultBranch == "" {
		return errors.New("remote HEAD not found")
	}

	// Create the symbolic reference refs/remotes/origin/HEAD -> refs/remotes/origin/{defaultBranch}
	originHeadRef := plumbing.NewSymbolicReference(
		plumbing.NewRemoteReferenceName("origin", "HEAD"),
		plumbing.NewRemoteReferenceName("origin", defaultBranch),
	)

	if err := repo.Storer.SetReference(originHeadRef); err != nil {
		return errors.Wrap(err, "failed to set refs/remotes/origin/HEAD")
	}

	log.Debug().
		Caller().
		Str("default-branch", defaultBranch).
		Msg("set up refs/remotes/origin/HEAD")

	return nil
}

func printFile(s string, d fs.DirEntry, err error) error {
	if err != nil {
		return err
	}
	if !d.IsDir() {
		println(s)
	}
	return nil
}

func (r *Repo) GetRemoteHead(ctx context.Context) (string, error) {
	repo, err := openRepo(r.Directory)
	if err != nil {
		return "", errors.Wrap(err, "failed to open repository")
	}

	// Try to get the symbolic reference for origin/HEAD first
	ref, err := repo.Reference("refs/remotes/origin/HEAD", true)
	if err == nil {
		// Extract branch name from reference (e.g., refs/remotes/origin/main -> main)
		branchName := ref.Name().String()
		branchName = strings.TrimPrefix(branchName, "refs/remotes/origin/")
		return branchName, nil
	}

	// If refs/remotes/origin/HEAD doesn't exist (go-git doesn't create it),
	// query the remote to find the default branch
	remote, err := repo.Remote("origin")
	if err != nil {
		return "", errors.Wrap(err, "failed to get remote 'origin'")
	}

	auth, err := r.getAuth(ctx)
	if err != nil {
		return "", errors.Wrap(err, "failed to get git credentials")
	}

	// List remote refs to find HEAD
	refs, err := remote.List(&gogit.ListOptions{
		Auth: auth,
	})
	if err != nil {
		return "", errors.Wrap(err, "failed to list remote refs")
	}

	// Find the HEAD ref
	for _, ref := range refs {
		if ref.Name() == plumbing.HEAD {
			// HEAD points to the default branch
			targetBranch := ref.Target().Short()
			return targetBranch, nil
		}
	}

	return "", errors.New("failed to determine remote HEAD")
}

func (r *Repo) GetCurrentBranch() (string, error) {
	repo, err := openRepo(r.Directory)
	if err != nil {
		return "", errors.Wrap(err, "failed to open repository")
	}

	// Get the HEAD reference
	head, err := repo.Head()
	if err != nil {
		return "", errors.Wrap(err, "failed to determine which branch HEAD points to")
	}

	// Extract branch name from reference (e.g., refs/heads/main -> main)
	branchName := head.Name().Short()

	return branchName, nil
}

// Checkout checks out a branch using go-git
func (r *Repo) Checkout(branchName string) error {
	log.Debug().
		Caller().
		Str("branch", branchName).
		Str("path", r.Directory).
		Msg("checking out branch with go-git")

	// Open the repository
	repo, err := openRepo(r.Directory)
	if err != nil {
		return errors.Wrap(err, "failed to open repository")
	}

	// Get the worktree
	worktree, err := repo.Worktree()
	if err != nil {
		return errors.Wrap(err, "failed to get worktree")
	}

	// Checkout the branch
	checkoutOpts := &gogit.CheckoutOptions{
		Branch: plumbing.NewBranchReferenceName(branchName),
		Force:  false, // Don't force, preserve local changes if any
	}

	if err := worktree.Checkout(checkoutOpts); err != nil {
		return errors.Wrapf(err, "failed to checkout branch %s", branchName)
	}

	log.Debug().
		Caller().
		Str("branch", branchName).
		Msg("successfully checked out branch")

	return nil
}

func (r *Repo) Update(ctx context.Context) error {
	// Record fetch metrics
	repoFetchTotal.Inc()
	timer := prometheus.NewTimer(repoFetchDuration)
	defer timer.ObserveDuration()

	if err := r.update(ctx); err != nil {
		repoFetchFailed.Inc()
		log.Error().Err(err).Str("revision", r.BranchName).Msg("failed to update repository")
		return err
	}

	repoFetchSuccess.Inc()
	log.Debug().
		Caller().
		Str("url", r.CloneURL).
		Str("branch", r.BranchName).
		Msg("updated branch to latest")
	return nil
}

// update fetches the repo's revision (a branch, tag or commit hash) and
// hard-resets the working copy to it.
func (r *Repo) update(ctx context.Context) error {
	repo, err := openRepo(r.Directory)
	if err != nil {
		return fmt.Errorf("failed to open repository: %w", err)
	}

	auth, err := r.getAuth(ctx)
	if err != nil {
		return fmt.Errorf("failed to get git credentials: %w", err)
	}

	var commit plumbing.Hash
	if r.BranchName == "HEAD" || r.BranchName == "" {
		err := repo.FetchContext(ctx, &gogit.FetchOptions{RemoteName: "origin", Auth: auth})
		if err != nil && !errors.Is(err, gogit.NoErrAlreadyUpToDate) {
			return fmt.Errorf("failed to fetch: %w", err)
		}
		ref, err := repo.Reference(plumbing.NewRemoteHEADReferenceName("origin"), true)
		if err != nil {
			return fmt.Errorf("failed to resolve origin/HEAD: %w", err)
		}
		commit = ref.Hash()
	} else {
		rev, err := fetchRevision(ctx, repo, auth, r.BranchName)
		if err != nil {
			return err
		}
		commit = rev.hash
	}

	worktree, err := repo.Worktree()
	if err != nil {
		return fmt.Errorf("failed to get worktree: %w", err)
	}
	if err := worktree.Reset(&gogit.ResetOptions{Commit: commit, Mode: gogit.HardReset}); err != nil {
		return fmt.Errorf("failed to reset to %s: %w", r.BranchName, err)
	}
	return nil
}

// resolvedRevision is a revision fetched from origin and resolved to a commit.
type resolvedRevision struct {
	hash plumbing.Hash
	// branch is set when the revision is a branch: refs/remotes/origin/<branch>
	// points at hash.
	branch string
}

// fetchRevision fetches rev from origin and resolves it to a commit, trying
// it as a branch, then as a tag, then as a commit hash (full or abbreviated),
// the order Repo.Clone tries them in.
func fetchRevision(ctx context.Context, repo *gogit.Repository, auth *gogithttp.BasicAuth, rev string) (resolvedRevision, error) {
	fetch := func(specs ...gogitconfig.RefSpec) error {
		opts := &gogit.FetchOptions{RemoteName: "origin", RefSpecs: specs}
		if auth != nil {
			opts.Auth = auth
		}
		err := repo.FetchContext(ctx, opts)
		if errors.Is(err, gogit.NoErrAlreadyUpToDate) {
			return nil
		}
		return err
	}
	notFound := func(err error) bool {
		return errors.Is(err, gogit.NoMatchingRefSpecError{}) || isRefNotFound(err)
	}

	err := fetch(gogitconfig.RefSpec(fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", rev, rev)))
	if err == nil {
		ref, err := repo.Reference(plumbing.NewRemoteReferenceName("origin", rev), true)
		if err != nil {
			return resolvedRevision{}, fmt.Errorf("failed to resolve branch %s: %w", rev, err)
		}
		return resolvedRevision{hash: ref.Hash(), branch: rev}, nil
	}
	if !notFound(err) {
		return resolvedRevision{}, fmt.Errorf("failed to fetch branch %s: %w", rev, err)
	}

	tagRef := plumbing.NewTagReferenceName(rev)
	err = fetch(gogitconfig.RefSpec(fmt.Sprintf("+%s:%s", tagRef, tagRef)))
	if err == nil {
		hash, err := repo.ResolveRevision(plumbing.Revision(tagRef))
		if err != nil {
			return resolvedRevision{}, fmt.Errorf("failed to resolve tag %s: %w", rev, err)
		}
		return resolvedRevision{hash: *hash}, nil
	}
	if !notFound(err) {
		return resolvedRevision{}, fmt.Errorf("failed to fetch tag %s: %w", rev, err)
	}

	if isHexString(rev) {
		if hash, err := repo.ResolveRevision(plumbing.Revision(rev)); err == nil {
			return resolvedRevision{hash: *hash}, nil
		}
		// ResolveRevision looks up abbreviated hashes among the repository's
		// own objects only, not those it reads through alternates, so check
		// the commit already checked out.
		if head, err := repo.Head(); err == nil && strings.HasPrefix(head.Hash().String(), strings.ToLower(rev)) {
			return resolvedRevision{hash: head.Hash()}, nil
		}
		// The commit may be on a branch not fetched yet.
		if err := fetch("+refs/heads/*:refs/remotes/origin/*"); err != nil {
			return resolvedRevision{}, fmt.Errorf("failed to fetch branches: %w", err)
		}
		if hash, err := repo.ResolveRevision(plumbing.Revision(rev)); err == nil {
			return resolvedRevision{hash: *hash}, nil
		}
	}
	return resolvedRevision{}, fmt.Errorf("revision %q is not a branch, tag or commit of the repository: %w", rev, plumbing.ErrReferenceNotFound)
}

func (r *Repo) Wipe() {
	pkg.WipeDir(r.Directory)
}

// GetListOfChangedFiles returns a list of files that have changed between the current branch and the target branch
func (r *Repo) GetListOfChangedFiles(ctx context.Context) ([]string, error) {
	_, span := tracer.Start(ctx, "RepoGetListOfChangedFiles")
	defer span.End()

	// Open the repository
	repo, err := openRepo(r.Directory)
	if err != nil {
		log.Error().Err(err).Msg("failed to open repository")
		return nil, errors.Wrap(err, "failed to open repository")
	}

	// Get HEAD commit
	headRef, err := repo.Head()
	if err != nil {
		log.Error().Err(err).Msg("failed to get HEAD")
		return nil, errors.Wrap(err, "failed to get HEAD")
	}

	// Get origin/<branch> commit
	remoteBranchRef := fmt.Sprintf("refs/remotes/origin/%s", r.BranchName)
	baseRef, err := repo.Reference(plumbing.ReferenceName(remoteBranchRef), true)
	if err != nil {
		log.Error().Err(err).Str("ref", remoteBranchRef).Msg("failed to get base branch reference")
		return nil, errors.Wrapf(err, "failed to get reference %s", remoteBranchRef)
	}

	// Get commit objects
	headCommit, err := repo.CommitObject(headRef.Hash())
	if err != nil {
		return nil, errors.Wrap(err, "failed to get HEAD commit")
	}

	baseCommit, err := repo.CommitObject(baseRef.Hash())
	if err != nil {
		return nil, errors.Wrap(err, "failed to get base commit")
	}

	// Get trees
	headTree, err := headCommit.Tree()
	if err != nil {
		return nil, errors.Wrap(err, "failed to get HEAD tree")
	}

	baseTree, err := baseCommit.Tree()
	if err != nil {
		return nil, errors.Wrap(err, "failed to get base tree")
	}

	// Calculate diff
	changes, err := baseTree.Diff(headTree)
	if err != nil {
		log.Error().Err(err).Msg("unable to diff branches")
		return nil, errors.Wrap(err, "failed to diff trees")
	}

	// Extract file paths
	var fileList []string
	for _, change := range changes {
		// Include both From and To names to handle renames
		if change.From.Name != "" {
			fileList = append(fileList, change.From.Name)
		}
		if change.To.Name != "" && change.To.Name != change.From.Name {
			fileList = append(fileList, change.To.Name)
		}
	}

	return fileList, nil
}

// GetCurrentCommitSHA returns the current commit SHA
func (r *Repo) GetCurrentCommitSHA() (string, error) {
	repo, err := openRepo(r.Directory)
	if err != nil {
		return "", errors.Wrap(err, "failed to open repository")
	}

	// Get the HEAD reference
	head, err := repo.Head()
	if err != nil {
		return "", errors.Wrap(err, "failed to get current commit SHA")
	}

	// Return full SHA for better traceability and zero collision risk
	// Branch names have no practical length limit, and the SHA is used for debugging
	sha := head.Hash().String()
	return sha, nil
}

// isRefNotFound returns true when the error indicates a git reference was not
// found on the remote (either NoMatchingRefSpecError or plumbing.ErrReferenceNotFound).
func isRefNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return true
	}
	// go-git wraps the error in places; also check string match as last resort
	return strings.Contains(err.Error(), "reference not found") ||
		strings.Contains(err.Error(), "couldn't find remote ref")
}

// isHexString returns true when s looks like a git commit SHA (hex characters,
// typically 40 chars for full SHA or at least 7 for abbreviated SHA).
func isHexString(s string) bool {
	if len(s) < 7 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}
