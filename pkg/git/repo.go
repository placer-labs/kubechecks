package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	gogit "github.com/go-git/go-git/v5"
	gogitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	gogithttp "github.com/go-git/go-git/v5/plumbing/transport/http"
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

	TempBranch     string // Temporary branch name for isolated PR checks
	BaseBranchName string // Original base branch (e.g., main/master)
	MergeCommitSHA string // Archive cache key; set only for archive-mode repos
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

func (r *Repo) Clone(ctx context.Context) error {
	var err error

	if r.Directory == "" {
		r.Directory, err = os.MkdirTemp("/tmp", "kubechecks-repo-")
		if err != nil {
			return fmt.Errorf("failed to make temp dir: %w", err)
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
		return fmt.Errorf("failed to get git credentials: %w", err)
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
						err = fmt.Errorf("failed to get worktree for SHA checkout: %w", wtErr)
					} else {
						checkoutErr := worktree.Checkout(&gogit.CheckoutOptions{
							Hash:  plumbing.NewHash(r.BranchName),
							Force: true,
						})
						if checkoutErr != nil {
							err = fmt.Errorf("failed to checkout commit SHA %s: %w", r.BranchName, checkoutErr)
						}
					}
				}
			}
		}

		if err != nil {
			log.Error().Err(err).Msg("unable to clone repository with go-git")
			return fmt.Errorf("failed to clone repository: %w", err)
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

// setupRemoteHead creates the refs/remotes/origin/HEAD symbolic reference
// that points to the default branch. This mirrors what git binary does automatically.
func (r *Repo) setupRemoteHead(ctx context.Context, repo *gogit.Repository) error {
	// Query the remote to find the default branch
	remote, err := repo.Remote("origin")
	if err != nil {
		return fmt.Errorf("failed to get origin remote: %w", err)
	}

	auth, err := r.getAuth(ctx)
	if err != nil {
		return fmt.Errorf("failed to get git credentials: %w", err)
	}

	refs, err := remote.List(&gogit.ListOptions{
		Auth: auth,
	})
	if err != nil {
		return fmt.Errorf("failed to list remote refs: %w", err)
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
		return fmt.Errorf("failed to set refs/remotes/origin/HEAD: %w", err)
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
	repo, err := gogit.PlainOpen(r.Directory)
	if err != nil {
		return "", fmt.Errorf("failed to open repository: %w", err)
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
		return "", fmt.Errorf("failed to get remote 'origin': %w", err)
	}

	auth, err := r.getAuth(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get git credentials: %w", err)
	}

	// List remote refs to find HEAD
	refs, err := remote.List(&gogit.ListOptions{
		Auth: auth,
	})
	if err != nil {
		return "", fmt.Errorf("failed to list remote refs: %w", err)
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
	repo, err := gogit.PlainOpen(r.Directory)
	if err != nil {
		return "", fmt.Errorf("failed to open repository: %w", err)
	}

	// Get the HEAD reference
	head, err := repo.Head()
	if err != nil {
		return "", fmt.Errorf("failed to determine which branch HEAD points to: %w", err)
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
	repo, err := gogit.PlainOpen(r.Directory)
	if err != nil {
		return fmt.Errorf("failed to open repository: %w", err)
	}

	// Get the worktree
	worktree, err := repo.Worktree()
	if err != nil {
		return fmt.Errorf("failed to get worktree: %w", err)
	}

	// Checkout the branch
	checkoutOpts := &gogit.CheckoutOptions{
		Branch: plumbing.NewBranchReferenceName(branchName),
		Force:  false, // Don't force, preserve local changes if any
	}

	if err := worktree.Checkout(checkoutOpts); err != nil {
		return fmt.Errorf("failed to checkout branch %s: %w", branchName, err)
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

	// Open the repository
	repo, err := gogit.PlainOpen(r.Directory)
	if err != nil {
		repoFetchFailed.Inc()
		return fmt.Errorf("failed to open repository: %w", err)
	}

	auth, err := r.getAuth(ctx)
	if err != nil {
		repoFetchFailed.Inc()
		return fmt.Errorf("failed to get git credentials: %w", err)
	}

	// Fetch latest changes from remote
	fetchOpts := &gogit.FetchOptions{
		RemoteName: "origin",
		Auth:       auth,
	}

	// If branch is specified, fetch only that branch
	if r.BranchName != "HEAD" && r.BranchName != "" {
		fetchOpts.RefSpecs = []gogitconfig.RefSpec{
			gogitconfig.RefSpec(fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", r.BranchName, r.BranchName)),
		}
	}

	if err := repo.FetchContext(ctx, fetchOpts); err != nil && !errors.Is(err, gogit.NoErrAlreadyUpToDate) {
		repoFetchFailed.Inc()
		log.Error().Err(err).Msgf("failed to fetch branch %s", r.BranchName)
		return fmt.Errorf("failed to fetch branch %s: %w", r.BranchName, err)
	}

	// Get the worktree
	worktree, err := repo.Worktree()
	if err != nil {
		repoFetchFailed.Inc()
		return fmt.Errorf("failed to get worktree: %w", err)
	}

	// Get the reference to origin/branch
	remoteBranch := fmt.Sprintf("refs/remotes/origin/%s", r.BranchName)
	ref, err := repo.Reference(plumbing.ReferenceName(remoteBranch), true)
	if err != nil {
		repoFetchFailed.Inc()
		log.Error().Err(err).Msgf("failed to get reference to %s", remoteBranch)
		return fmt.Errorf("failed to get reference to %s: %w", remoteBranch, err)
	}

	// Reset to match remote branch (hard reset)
	resetOpts := &gogit.ResetOptions{
		Commit: ref.Hash(),
		Mode:   gogit.HardReset,
	}

	if err := worktree.Reset(resetOpts); err != nil {
		repoFetchFailed.Inc()
		log.Error().Err(err).Msgf("failed to reset to origin/%s", r.BranchName)
		return fmt.Errorf("failed to reset to origin/%s: %w", r.BranchName, err)
	}

	repoFetchSuccess.Inc()
	log.Debug().
		Caller().
		Str("url", r.CloneURL).
		Str("branch", r.BranchName).
		Msg("updated branch to latest")

	return nil
}

func (r *Repo) Wipe() {
	pkg.WipeDir(r.Directory)
}

// GetListOfChangedFiles returns a list of files that have changed between the current branch and the target branch
func (r *Repo) GetListOfChangedFiles(ctx context.Context) ([]string, error) {
	_, span := tracer.Start(ctx, "RepoGetListOfChangedFiles")
	defer span.End()

	// Open the repository
	repo, err := gogit.PlainOpen(r.Directory)
	if err != nil {
		log.Error().Err(err).Msg("failed to open repository")
		return nil, fmt.Errorf("failed to open repository: %w", err)
	}

	// Get HEAD commit
	headRef, err := repo.Head()
	if err != nil {
		log.Error().Err(err).Msg("failed to get HEAD")
		return nil, fmt.Errorf("failed to get HEAD: %w", err)
	}

	// Get origin/<branch> commit
	remoteBranchRef := fmt.Sprintf("refs/remotes/origin/%s", r.BranchName)
	baseRef, err := repo.Reference(plumbing.ReferenceName(remoteBranchRef), true)
	if err != nil {
		log.Error().Err(err).Str("ref", remoteBranchRef).Msg("failed to get base branch reference")
		return nil, fmt.Errorf("failed to get reference %s: %w", remoteBranchRef, err)
	}

	// Get commit objects
	headCommit, err := repo.CommitObject(headRef.Hash())
	if err != nil {
		return nil, fmt.Errorf("failed to get HEAD commit: %w", err)
	}

	baseCommit, err := repo.CommitObject(baseRef.Hash())
	if err != nil {
		return nil, fmt.Errorf("failed to get base commit: %w", err)
	}

	// Get trees
	headTree, err := headCommit.Tree()
	if err != nil {
		return nil, fmt.Errorf("failed to get HEAD tree: %w", err)
	}

	baseTree, err := baseCommit.Tree()
	if err != nil {
		return nil, fmt.Errorf("failed to get base tree: %w", err)
	}

	// Calculate diff
	changes, err := baseTree.Diff(headTree)
	if err != nil {
		log.Error().Err(err).Msg("unable to diff branches")
		return nil, fmt.Errorf("failed to diff trees: %w", err)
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
	repo, err := gogit.PlainOpen(r.Directory)
	if err != nil {
		return "", fmt.Errorf("failed to open repository: %w", err)
	}

	// Get the HEAD reference
	head, err := repo.Head()
	if err != nil {
		return "", fmt.Errorf("failed to get current commit SHA: %w", err)
	}

	// Return full SHA for better traceability and zero collision risk
	// Branch names have no practical length limit, and the SHA is used for debugging
	sha := head.Hash().String()
	return sha, nil
}

// CreateTempBranch creates a temporary branch for isolated PR checks
// prIdentifier should be unique (e.g., timestamp)
// commitSHA is used in the branch name for traceability
func (r *Repo) CreateTempBranch(ctx context.Context, prIdentifier, commitSHA string) (string, error) {
	_, span := tracer.Start(ctx, "CreateTempBranch")
	defer span.End()

	// Sanitize inputs
	safePRID := sanitizeBranchName(prIdentifier)
	safeSHA := sanitizeBranchName(commitSHA)

	// Create unique temp branch name
	tempBranch := fmt.Sprintf("temp-pr-%s-%s", safePRID, safeSHA)

	log.Debug().
		Caller().
		Str("temp_branch", tempBranch).
		Str("from_branch", r.BranchName).
		Msg("creating temporary branch")

	// Open the repository
	repo, err := gogit.PlainOpen(r.Directory)
	if err != nil {
		return "", fmt.Errorf("failed to open repository: %w", err)
	}

	// Get current HEAD
	headRef, err := repo.Head()
	if err != nil {
		return "", fmt.Errorf("failed to get HEAD: %w", err)
	}

	// Create new branch reference
	branchRef := plumbing.NewBranchReferenceName(tempBranch)
	ref := plumbing.NewHashReference(branchRef, headRef.Hash())
	if err := repo.Storer.SetReference(ref); err != nil {
		log.Error().Err(err).Msgf("failed to create temp branch reference")
		return "", fmt.Errorf("failed to create branch %s: %w", tempBranch, err)
	}

	// Checkout the new branch
	worktree, err := repo.Worktree()
	if err != nil {
		return "", fmt.Errorf("failed to get worktree: %w", err)
	}

	checkoutOpts := &gogit.CheckoutOptions{
		Branch: branchRef,
	}
	if err := worktree.Checkout(checkoutOpts); err != nil {
		log.Error().Err(err).Msg("failed to checkout temp branch")
		return "", fmt.Errorf("failed to checkout branch %s: %w", tempBranch, err)
	}

	log.Debug().
		Caller().
		Str("temp_branch", tempBranch).
		Msg("temporary branch created successfully")

	return tempBranch, nil
}

// RemoveTempBranch deletes a check's temp branch. If it is still checked out,
// HEAD is first detached at the same commit, so the working copy, which other
// checks may be reading, does not change.
func (r *Repo) RemoveTempBranch(ctx context.Context, tempBranch string) error {
	_, span := tracer.Start(ctx, "RemoveTempBranch")
	defer span.End()

	if tempBranch == "" {
		return nil
	}

	repo, err := gogit.PlainOpen(r.Directory)
	if err != nil {
		return fmt.Errorf("failed to open repository: %w", err)
	}

	branchRef := plumbing.NewBranchReferenceName(tempBranch)
	head, err := repo.Storer.Reference(plumbing.HEAD)
	if err != nil {
		return fmt.Errorf("failed to read HEAD: %w", err)
	}
	if head.Type() == plumbing.SymbolicReference && head.Target() == branchRef {
		if err := r.detachHead(); err != nil {
			return fmt.Errorf("failed to detach HEAD: %w", err)
		}
	}

	if err := repo.Storer.RemoveReference(branchRef); err != nil {
		return fmt.Errorf("failed to delete temp branch %s: %w", tempBranch, err)
	}

	log.Debug().
		Caller().
		Str("temp_branch", tempBranch).
		Msg("temporary branch removed")

	return nil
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

// sanitizeBranchName removes characters that are invalid in git branch names
func sanitizeBranchName(name string) string {
	// Replace invalid characters with hyphens
	replacer := strings.NewReplacer(
		" ", "-",
		"/", "-",
		"\\", "-",
		":", "-",
		"~", "-",
		"^", "-",
		"?", "-",
		"*", "-",
		"[", "-",
		"]", "-",
	)
	sanitized := replacer.Replace(name)

	// Remove any consecutive hyphens
	for strings.Contains(sanitized, "--") {
		sanitized = strings.ReplaceAll(sanitized, "--", "-")
	}

	// Trim hyphens from start and end
	sanitized = strings.Trim(sanitized, "-")

	return sanitized
}

// detachHead points HEAD straight at its current commit, leaving the working
// copy as it is.
func (r *Repo) detachHead() error {
	repo, err := gogit.PlainOpen(r.Directory)
	if err != nil {
		return fmt.Errorf("failed to open repository: %w", err)
	}
	head, err := repo.Head()
	if err != nil {
		return fmt.Errorf("failed to resolve HEAD: %w", err)
	}
	return repo.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, head.Hash()))
}
