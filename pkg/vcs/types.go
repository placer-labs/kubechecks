package vcs

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/msg"
)

type WebHookConfig struct {
	Url       string
	SecretKey string
	Events    []string
}

// Client represents a VCS client
type Client interface {
	// PostMessage takes in project name in form "owner/repo" (ie zapier/kubechecks), the PR/MR id, and the actual message
	PostMessage(context.Context, PullRequest, string) (*msg.Message, error)
	// UpdateMessage update a message with new content. Content that does not fit in one comment
	// arrives as several chunks: the first replaces the message, the rest are posted after it.
	UpdateMessage(ctx context.Context, pr PullRequest, noteID int, chunks []string) error
	// VerifyHook validates a webhook secret and return the body; must be called even if no secret
	VerifyHook(*http.Request, string) ([]byte, error)
	// ParseHook parses webook payload for valid events, with context for request-scoped values
	ParseHook(context.Context, *http.Request, []byte) (PullRequest, error)
	// GetPullRequestHeadSHA returns the PR/MR's current head commit, which moves on every push
	GetPullRequestHeadSHA(ctx context.Context, pr PullRequest) (string, error)
	// CommitStatus sets a status for a specific commit on the remote VCS
	CommitStatus(context.Context, PullRequest, pkg.CommitState) error
	// GetCommitStatus returns the status this instance set on the PR/MR's head
	// commit, if it set one
	GetCommitStatus(ctx context.Context, pr PullRequest) (CheckStatus, error)
	// ListOpenPullRequests returns the open PRs/MRs of a repository, given as
	// a clone URL or its path ("owner/repo"), as webhooks would describe them.
	// PRs/MRs from forks are left out unless they are allowed.
	ListOpenPullRequests(ctx context.Context, repo string) ([]PullRequest, error)
	// GetHookByUrl gets a webhook by url
	GetHookByUrl(ctx context.Context, repoName, webhookUrl string) (*WebHookConfig, error)
	// CreateHook creates a webhook that points at kubechecks
	CreateHook(ctx context.Context, repoName, webhookUrl, webhookSecret string) error
	// GetName returns the VCS client name (e.g. "github" or "gitlab")
	GetName() string
	// TidyOutdatedComments either by hiding or deleting them
	TidyOutdatedComments(context.Context, PullRequest) error
	// LoadHook creates an EventRequest from the ID of an actual request
	LoadHook(ctx context.Context, repoAndId string) (PullRequest, error)

	// GetPullRequestFiles returns the list of files changed in a pull request
	// Returns slice of file paths relative to repository root
	GetPullRequestFiles(ctx context.Context, pr PullRequest) ([]string, error)
	// GetArchive waits until the PR/MR's merge result is ready and returns the
	// archive of it. It fails if the PR/MR can't be merged.
	GetArchive(ctx context.Context, pr PullRequest) (Archive, error)
	// GitCredentials returns HTTP basic-auth credentials (username, password) for
	// git-over-HTTPS operations such as cloning policy and schema repositories. The
	// password may be a short-lived token resolved per call, so this may perform a
	// network request and must be passed a context.
	GitCredentials(ctx context.Context) (username, password string, err error)

	// PostReviewSuggestions posts a PR review with inline code suggestions.
	// Each suggestion targets a specific file+line in the PR diff.
	PostReviewSuggestions(ctx context.Context, pr PullRequest, summary string, suggestions []ReviewSuggestion) error

	// MaxCommentLength returns the maximum allowed comment length for this VCS provider
	MaxCommentLength() int

	Username() string
	CloneUsername() string
	Email() string
	ToEmoji(pkg.CommitState) string
}

// CheckStatus is the commit status an instance set on a commit.
type CheckStatus struct {
	// Found is false when the instance set no status on the commit.
	Found bool
	// Pending is true while the status says the check is running.
	Pending bool
	// UpdatedAt is when the status was last set.
	UpdatedAt time.Time
}

// ReviewSuggestion represents a code suggestion to post on a specific file+line in a PR.
type ReviewSuggestion struct {
	Path       string // file path in the PR
	StartLine  int    // first line for multi-line suggestion (0 = single line)
	EndLine    int    // line number in the PR diff (RIGHT side)
	Body       string // explanation text
	Suggestion string // corrected code
}

// AIReviewResult holds the result of an AI review including any code suggestions.
type AIReviewResult struct {
	Result      msg.Result
	Suggestions []ReviewSuggestion
}

// Archive is the zip of a PR/MR's merge result.
type Archive struct {
	// SHA is the commit the archive holds. It keys the archive cache.
	SHA string
	// Link returns where to download the archive from, for one download
	// attempt. Call it again for each attempt: a pre-signed link expires
	// within minutes.
	Link func(ctx context.Context) (ArchiveLink, error)
}

// ArchiveLink is one download location of an Archive.
type ArchiveLink struct {
	URL string
	// Headers are sent with the download, e.g. a token.
	Headers map[string]string
	// Signed is set for a pre-signed URL that carries its own credentials and
	// expires; a 403 or 404 from it may only mean it went stale.
	Signed bool
}

// StatusError is an API error with the HTTP status the VCS answered.
type StatusError struct {
	StatusCode int
	Err        error
}

func (e *StatusError) Error() string { return e.Err.Error() }
func (e *StatusError) Unwrap() error { return e.Err }

// ErrNoArchiveLink marks a VCS answer that holds no usable download link.
// Retrying gets the same answer, so it isn't retried.
var ErrNoArchiveLink = errors.New("no usable archive download link")
