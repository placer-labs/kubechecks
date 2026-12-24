package archive

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/git"
	"github.com/zapier/kubechecks/pkg/vcs"
)

// Manager manages archive-based repository access
// It provides a similar interface to git.RepoManager but uses VCS archives instead
type Manager struct {
	cache     *Cache
	vcsClient vcs.Client
	cfg       config.ServerConfig

	// validated holds the archive ValidatePullRequest found, for Clone to
	// use. It keeps the SHA and a way to get a link, not a link, which could
	// expire in between.
	validated sync.Map
}

func validatedKey(pr vcs.PullRequest) string {
	return fmt.Sprintf("%s#%d@%s", pr.FullName, pr.CheckID, pr.SHA)
}

// NewManager creates a new archive manager
func NewManager(cfg config.ServerConfig, vcsClient vcs.Client) (*Manager, error) {
	cache, err := NewCache(Config{
		BaseDir: cfg.ArchiveCacheDir,
		TTL:     cfg.ArchiveCacheTTL,
	})
	if err != nil {
		return nil, err
	}

	return &Manager{
		cache:     cache,
		vcsClient: vcsClient,
		cfg:       cfg,
	}, nil
}

// Clone retrieves a repository using VCS archive downloads
// Returns a git.Repo-like structure pointing to the extracted archive
// Note: This satisfies a similar interface to git.RepoManager.Clone
func (m *Manager) Clone(ctx context.Context, cloneURL, branchName string, pr vcs.PullRequest) (*git.Repo, error) {
	log.Info().
		Str("clone_url", cloneURL).
		Str("branch", branchName).
		Int("pr_number", pr.CheckID).
		Msg("using archive mode instead of git clone")

	var archive vcs.Archive
	if v, ok := m.validated.LoadAndDelete(validatedKey(pr)); ok {
		archive = v.(vcs.Archive)
	} else {
		var err error
		archive, err = m.vcsClient.GetArchive(ctx, pr)
		if err != nil {
			return nil, fmt.Errorf("failed to get archive from VCS: %w", err)
		}
	}
	// The merge commit, not the PR head, keys the cache: the head stays
	// put when the base branch moves, and the merge result changes.
	mergeCommitSHA := archive.SHA

	// Download and extract archive (or get from cache)
	extractedPath, err := m.cache.GetOrDownload(ctx, archive)
	if err != nil {
		return nil, fmt.Errorf("failed to download and extract archive: %w", err)
	}

	// Create a git.Repo structure pointing to the extracted archive
	// This allows existing code to work with the archive as if it were a git repo
	repo := &git.Repo{
		BranchName:     branchName,
		Config:         m.cfg,
		CloneURL:       cloneURL,
		Directory:      extractedPath,
		BaseBranchName: branchName,
		MergeCommitSHA: mergeCommitSHA,
		// Note: No TempBranch needed - archives are immutable snapshots
	}

	log.Info().
		Str("clone_url", cloneURL).
		Str("extracted_path", extractedPath).
		Msg("archive downloaded and ready")

	return repo, nil
}

// GetChangedFiles retrieves the list of changed files from VCS API
// This replaces the git diff operation
func (m *Manager) GetChangedFiles(ctx context.Context, pr vcs.PullRequest) ([]string, error) {
	log.Debug().
		Caller().
		Str("repo", pr.FullName).
		Int("pr_number", pr.CheckID).
		Msg("fetching changed files from VCS API")

	files, err := m.vcsClient.GetPullRequestFiles(ctx, pr)
	if err != nil {
		return nil, fmt.Errorf("failed to get PR files from VCS: %w", err)
	}

	log.Info().
		Str("repo", pr.FullName).
		Int("pr_number", pr.CheckID).
		Int("file_count", len(files)).
		Msg("fetched changed files from VCS API")

	return files, nil
}

// Cleanup is a no-op for archive manager (cache has its own TTL-based cleanup)
func (m *Manager) Cleanup() {
	log.Debug().Caller().Msg("archive manager: cleanup is managed by background TTL routine")
}

// Shutdown stops the archive cache
func (m *Manager) Shutdown() {
	log.Info().Msg("shutting down archive manager")
	m.cache.Shutdown()
}

// Release releases a reference to an archive
func (m *Manager) Release(cloneURL, mergeCommitSHA string) {
	m.cache.Release(cloneURL, mergeCommitSHA)
}

// ValidatePullRequest checks if a PR is suitable for archive mode
// Returns error if PR has conflicts or is not mergeable
func (m *Manager) ValidatePullRequest(ctx context.Context, pr vcs.PullRequest) error {
	// Getting the archive fails if the PR has conflicts
	archive, err := m.vcsClient.GetArchive(ctx, pr)
	if err != nil {
		return fmt.Errorf("PR cannot use archive mode (may have conflicts): %w", err)
	}
	m.validated.Store(validatedKey(pr), archive)
	return nil
}

// PostConflictMessage posts a message to the PR when it has conflicts
func (m *Manager) PostConflictMessage(ctx context.Context, pr vcs.PullRequest) error {
	message := fmt.Sprintf("⚠️ This request cannot be checked.\n\n"+
		"PR/MR may be in draft, or resolve conflicts with the base branch (%s) before running checks.\n\n"+
		"To re-trigger checks after resolving conflicts, comment `%s`.",
		pr.BaseRef,
		m.cfg.ReplanCommentMessage,
	)

	_, err := m.vcsClient.PostMessage(ctx, pr, vcs.WithReportMarker(m.cfg.Identifier, message))
	if err != nil {
		return fmt.Errorf("failed to post conflict message: %w", err)
	}

	log.Info().
		Str("repo", pr.FullName).
		Int("pr_number", pr.CheckID).
		Msg("posted conflict resolution message")

	return nil
}

// PostArchiveErrorMessage posts a specific error message to the PR based on the type of download failure.
// If the original context is already cancelled (e.g. timeout), a background context is used so the
// message can still be delivered.
func (m *Manager) PostArchiveErrorMessage(ctx context.Context, pr vcs.PullRequest, cloneErr error) error {
	replan := m.cfg.ReplanCommentMessage

	// Classify by the error itself first; ctx.Err() is a fallback for cases where the
	// context was cancelled for an unrelated reason after Clone returned.
	status, hasHTTP := httpStatus(cloneErr)

	// Shared message strings — used in both the cloneErr branch and the ctx.Err() fallback
	// so that wording stays consistent if either is ever updated.
	timedOutMsg := fmt.Sprintf(
		"⚠️ Kubechecks timed out waiting for the repository archive to be ready.\n\n"+
			"The VCS may still be computing the merge result. Comment `%s` to retry.",
		replan,
	)
	interruptedMsg := fmt.Sprintf(
		"⚠️ The archive download was interrupted before completing.\n\n"+
			"This is usually caused by a shutdown or restart. Comment `%s` to retry.",
		replan,
	)

	var message string
	switch {
	case errors.Is(cloneErr, context.DeadlineExceeded):
		message = timedOutMsg

	case errors.Is(cloneErr, context.Canceled):
		message = interruptedMsg

	case errors.Is(cloneErr, vcs.ErrNoArchiveLink):
		message = "⚠️ The VCS answered the archive request without a usable download link.\n\n" +
			"Retrying won't help. Check the kubechecks logs for details."

	case hasHTTP && status == http.StatusNotFound:
		message = fmt.Sprintf(
			"⚠️ Repository archive not found (HTTP 404).\n\n"+
				"The VCS may still be preparing the merged archive. Comment `%s` to retry.",
			replan,
		)

	case hasHTTP && status == http.StatusTooManyRequests:
		message = fmt.Sprintf(
			"⚠️ Rate limited while downloading the repository archive (HTTP 429).\n\n"+
				"Comment `%s` to retry.",
			replan,
		)

	case hasHTTP && status >= http.StatusInternalServerError:
		message = fmt.Sprintf(
			"⚠️ VCS server error while downloading the repository archive (HTTP %d %s).\n\n"+
				"The VCS may be experiencing issues. Comment `%s` to retry.",
			status, http.StatusText(status), replan,
		)

	case hasHTTP && status == http.StatusUnauthorized:
		// 401 = authentication failure (missing or invalid token)
		message = "⚠️ Authentication failed downloading the repository archive (HTTP 401 Unauthorized).\n\n" +
			"Check that kubechecks has a valid VCS token configured."

	case hasHTTP && status == http.StatusForbidden:
		// 403 = authorization failure (token valid but lacks required scope/permissions)
		message = "⚠️ Access denied downloading the repository archive (HTTP 403 Forbidden).\n\n" +
			"Check that the kubechecks VCS token has sufficient repository permissions."

	case hasHTTP && status >= 400 && status < 500:
		// Any remaining 4xx not handled above (400, 405, 410, 422, etc.) is a permanent
		// client error — retrying via replan won't change the outcome.
		message = fmt.Sprintf(
			"⚠️ Failed to download the repository archive (HTTP %d %s).\n\n"+
				"This is a permanent error. Check the kubechecks logs for details.",
			status, http.StatusText(status),
		)

	case hasHTTP:
		// Unexpected non-4xx, non-5xx response (e.g. 3xx not followed as redirect).
		message = fmt.Sprintf(
			"⚠️ Failed to download the repository archive (HTTP %d %s).\n\n"+
				"Comment `%s` to retry.",
			status, http.StatusText(status), replan,
		)

	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		message = timedOutMsg

	case ctx.Err() != nil:
		message = interruptedMsg

	default:
		message = fmt.Sprintf(
			"⚠️ Failed to download the repository archive due to a transient error.\n\n"+
				"Comment `%s` to retry.",
			replan,
		)
	}

	// Use a fresh context if the original was cancelled so the message is still delivered.
	// A 30s timeout bounds the fallback — a hung VCS should not leak this goroutine indefinitely.
	postCtx := ctx
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		postCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
	}

	_, err := m.vcsClient.PostMessage(postCtx, pr, vcs.WithReportMarker(m.cfg.Identifier, message))
	if err != nil {
		return fmt.Errorf("failed to post archive error message: %w", err)
	}

	log.Info().
		Str("repo", pr.FullName).
		Int("pr_number", pr.CheckID).
		Msg("posted archive download error message")

	return nil
}
