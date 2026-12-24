package gitlab_client

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	giturls "github.com/chainguard-dev/git-urls"
	"github.com/rs/zerolog/log"
	gitlab "gitlab.com/gitlab-org/api/client-go"

	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/vcs"
)

const GitlabTokenHeader = "X-Gitlab-Token"

type Client struct {
	c   *GLClient
	cfg config.ServerConfig

	username, email string
}

type GLClient struct {
	Client        *gitlab.Client // Underlying GitLab client for direct API access
	MergeRequests MergeRequestsServices
	Notes         NotesServices
	Discussions   DiscussionsServices
	Pipelines     PipelinesServices
	Projects      ProjectsServices
	Commits       CommitsServices
}

var ErrNoToken = errors.New("gitlab token needs to be set")

func CreateGitlabClient(ctx context.Context, cfg config.ServerConfig) (*Client, error) {
	_, span := tracer.Start(ctx, "CreateGitlabClient")
	defer span.End()

	// Initialize the GitLab client with access token
	gitlabToken := cfg.VcsToken
	if gitlabToken == "" {
		return nil, ErrNoToken
	}
	log.Debug().Caller().Msgf("Token Length - %d", len(gitlabToken))

	var gitlabOptions []gitlab.ClientOptionFunc

	gitlabUrl := cfg.VcsBaseUrl
	if gitlabUrl != "" {
		gitlabOptions = append(gitlabOptions, gitlab.WithBaseURL(gitlabUrl))
	}

	c, err := gitlab.NewClient(gitlabToken, gitlabOptions...)
	if err != nil {
		return nil, fmt.Errorf("could not create Gitlab client: %w", err)
	}

	user, _, err := c.Users.CurrentUser(gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("failed to get current user: %w", err)
	}

	client := &Client{
		c: &GLClient{
			Client:        c,
			MergeRequests: &MergeRequestsService{c.MergeRequests},
			Notes:         &NotesService{c.Notes},
			Discussions:   &DiscussionsService{c.Discussions},
			Projects:      &ProjectsService{c.Projects},
			Commits:       &CommitsService{c.Commits},
			Pipelines:     &PipelinesService{c.Pipelines},
		},
		cfg:      cfg,
		username: user.Username,
		email:    user.Email,
	}
	if client.username == "" {
		client.username = vcs.DefaultVcsUsername
	}
	if client.email == "" {
		client.email = vcs.DefaultVcsEmail
	}

	return client, nil
}

func (c *Client) Email() string         { return c.email }
func (c *Client) Username() string      { return c.username }
func (c *Client) CloneUsername() string { return c.username }
func (c *Client) GetName() string       { return "gitlab" }

// GitCredentials returns HTTP basic-auth credentials for git-over-HTTPS operations.
func (c *Client) GitCredentials(_ context.Context) (string, string, error) {
	return c.username, c.cfg.VcsToken, nil
}

// VerifyHook returns an err if the webhook isn't valid
func (c *Client) VerifyHook(r *http.Request, secret string) ([]byte, error) {
	// If we have a secret, and the secret doesn't match, return an error
	if secret != "" && subtle.ConstantTimeCompare([]byte(secret), []byte(r.Header.Get(GitlabTokenHeader))) != 1 {
		return nil, fmt.Errorf("invalid secret")
	}

	// Else, download the request body for processing and return it
	return io.ReadAll(http.MaxBytesReader(nil, r.Body, vcs.MaxWebhookPayloadBytes))
}

var nilPr vcs.PullRequest

// ParseHook parses and validates a webhook event; return an err if this isn't valid
func (c *Client) ParseHook(_ context.Context, r *http.Request, request []byte) (vcs.PullRequest, error) {
	eventRequest, err := gitlab.ParseHook(gitlab.HookEventType(r), request)
	if err != nil {
		return nilPr, err
	}

	switch event := eventRequest.(type) {
	case *gitlab.MergeEvent:
		attrs := event.ObjectAttributes
		if c.rejectFork(attrs.IID, attrs.SourceProjectID, attrs.TargetProjectID) {
			return nilPr, vcs.ErrInvalidType
		}
		switch event.ObjectAttributes.Action {
		case "update":
			if event.ObjectAttributes.OldRev != "" && event.ObjectAttributes.OldRev != event.ObjectAttributes.LastCommit.ID {
				return c.buildRepoFromEvent(event), nil
			}
			// Adding the filter label opts the MR in, so check it now rather
			// than at the next push. A label update carries no oldrev.
			if event.ObjectAttributes.State == "opened" && c.filterLabelAdded(event.Changes.Labels) {
				log.Info().Msg("handling Gitlab label filter added to MR")
				pr := c.buildRepoFromEvent(event)
				pr.Trigger = vcs.TriggerLabel
				return pr, nil
			}
			log.Trace().Msgf("Skipping update event sha didn't change")
		case "open", "reopen":
			pr := c.buildRepoFromEvent(event)
			pr.Trigger = vcs.TriggerOpened
			return pr, nil
		default:
			log.Trace().Msgf("Unhandled Action %s", event.ObjectAttributes.Action)
			return nilPr, vcs.ErrInvalidType
		}
	case *gitlab.MergeCommentEvent:
		mr := event.MergeRequest
		if c.rejectFork(mr.IID, mr.SourceProjectID, mr.TargetProjectID) {
			return nilPr, vcs.ErrInvalidType
		}
		switch event.ObjectAttributes.Action {
		case gitlab.CommentEventActionCreate:
			if strings.EqualFold(strings.TrimSpace(event.ObjectAttributes.Note), strings.TrimSpace(c.cfg.ReplanCommentMessage)) {
				if state := mr.State; state == "closed" || state == "merged" {
					log.Info().Str("state", state).Msg("ignoring Gitlab replan comment on a merge request that is not open")
					return nilPr, vcs.ErrInvalidType
				}
				log.Info().Msgf("Got %s comment, Running again", c.cfg.ReplanCommentMessage)
				return c.buildRepoFromComment(event), nil
			} else {
				log.Info().Msg("ignoring Gitlab merge comment event due to non matching string")
				return nilPr, vcs.ErrInvalidType
			}
		default:
			log.Info().Msg("ignoring Gitlab issue comment event due to non matching string")
			return nilPr, vcs.ErrInvalidType
		}
	default:
		log.Trace().Msgf("Unhandled Event: %T", event)
		return nilPr, vcs.ErrInvalidType
	}
	return nilPr, vcs.ErrInvalidType
}

func parseRepoName(url string) (string, error) {
	parsed, err := giturls.Parse(url)
	if err != nil {
		return "", err
	}

	path := parsed.Path
	path = strings.TrimSuffix(path, ".git")
	path = strings.TrimPrefix(path, "/")
	return path, nil
}

func (c *Client) GetHookByUrl(ctx context.Context, repoName, webhookUrl string) (*vcs.WebHookConfig, error) {
	pid, err := parseRepoName(repoName)
	if err != nil {
		return nil, fmt.Errorf("failed to parse repo url: %w", err)
	}
	opts := &gitlab.ListProjectHooksOptions{PerPage: 100}
	for hook, err := range gitlab.Scan2(func(page gitlab.PaginationOptionFunc) ([]*gitlab.ProjectHook, *gitlab.Response, error) {
		return c.c.Projects.ListProjectHooks(pid, opts, page, gitlab.WithContext(ctx))
	}) {
		if err != nil {
			return nil, fmt.Errorf("failed to list project webhooks: %w", err)
		}
		if hook.URL == webhookUrl {
			var events []string
			// TODO: translate GL specific event names to VCS agnostic
			if hook.MergeRequestsEvents {
				events = append(events, string(gitlab.MergeRequestEventTargetType))
			}
			if hook.NoteEvents {
				events = append(events, string(gitlab.NoteEventTargetType))
			}

			return &vcs.WebHookConfig{
				Url:    hook.URL,
				Events: events,
			}, nil
		}
	}

	return nil, vcs.ErrHookNotFound
}

func (c *Client) CreateHook(ctx context.Context, repoName, webhookUrl, webhookSecret string) error {
	pid, err := parseRepoName(repoName)
	if err != nil {
		return fmt.Errorf("failed to parse repo name: %w", err)
	}

	_, _, err = c.c.Projects.AddProjectHook(pid, &gitlab.AddProjectHookOptions{
		URL:                 new(webhookUrl),
		MergeRequestsEvents: new(true),
		NoteEvents:          new(true),
		Token:               new(webhookSecret),
	}, gitlab.WithContext(ctx))

	// The client returns an error for any non-2xx status.
	if err != nil {
		return fmt.Errorf("failed to create project webhook: %w", err)
	}

	return nil
}

var reMergeRequest = regexp.MustCompile(`(.*)!(\d+)`)

func (c *Client) LoadHook(ctx context.Context, id string) (vcs.PullRequest, error) {
	m := reMergeRequest.FindStringSubmatch(id)
	if len(m) != 3 {
		return nilPr, errors.New("must be in format REPOPATH!MR")
	}

	repoPath := m[1]
	mrNumber, err := strconv.ParseInt(m[2], 10, 32)
	if err != nil {
		return nilPr, fmt.Errorf("failed to parse merge request number: %w", err)
	}

	project, _, err := c.c.Projects.GetProject(repoPath, nil, gitlab.WithContext(ctx))
	if err != nil {
		return nilPr, fmt.Errorf("failed to get project '%s': %w", repoPath, err)
	}

	mergeRequest, _, err := c.c.MergeRequests.GetMergeRequest(repoPath, int64(mrNumber), nil, gitlab.WithContext(ctx))
	if err != nil {
		return nilPr, fmt.Errorf("failed to get merge request '%d' in project '%s': %w", mrNumber, repoPath, err)
	}

	return c.buildRepoFromMergeRequest(project, &mergeRequest.BasicMergeRequest), nil
}

// buildRepoFromMergeRequest builds a vcs.PullRequest from a merge request
// read from the API and its target project.
func (c *Client) buildRepoFromMergeRequest(project *gitlab.Project, mergeRequest *gitlab.BasicMergeRequest) vcs.PullRequest {
	return vcs.PullRequest{
		BaseRef:       mergeRequest.TargetBranch,
		HeadRef:       headRevision(mergeRequest.SourceProjectID, mergeRequest.TargetProjectID, mergeRequest.SourceBranch, mergeRequest.SHA),
		DefaultBranch: project.DefaultBranch,
		Remote:        "",
		CloneURL:      project.HTTPURLToRepo,
		Name:          project.Name,
		Owner:         "",
		CheckID:       int(mergeRequest.IID),
		SHA:           mergeRequest.SHA,
		FullName:      project.PathWithNamespace,
		Username:      c.username,
		Email:         c.email,
		Labels:        mergeRequest.Labels,
		Title:         mergeRequest.Title,
		Description:   mergeRequest.Description,
		URL:           mergeRequest.WebURL,

		Config: c.cfg,
	}
}

// headRevision names the MR head in the target project. A fork's branch name
// means nothing there, so fork MRs are identified by their head SHA instead.
func headRevision(sourceProjectID, targetProjectID int64, sourceBranch, sha string) string {
	if isFork(sourceProjectID, targetProjectID) {
		return sha
	}
	return sourceBranch
}

func isFork(sourceProjectID, targetProjectID int64) bool {
	return sourceProjectID != targetProjectID
}

func (c *Client) rejectFork(iid, sourceProjectID, targetProjectID int64) bool {
	if c.cfg.AllowForkPullRequests || !isFork(sourceProjectID, targetProjectID) {
		return false
	}
	log.Info().Int64("mr", iid).Msg("ignoring merge request from a fork; set allow-fork-pull-requests to check it")
	return true
}

// filterLabelAdded reports whether a merge request update added the label
// filter's label.
func (c *Client) filterLabelAdded(changes gitlab.EventChangesLabels) bool {
	hasFilterLabel := func(labels []*gitlab.EventLabel) bool {
		return slices.ContainsFunc(labels, func(l *gitlab.EventLabel) bool {
			return l != nil && vcs.IsFilterLabel(l.Title, c.cfg.LabelFilter)
		})
	}
	return hasFilterLabel(changes.Current) && !hasFilterLabel(changes.Previous)
}

func (c *Client) buildRepoFromEvent(event *gitlab.MergeEvent) vcs.PullRequest {
	// Convert all labels from this MR to a string array of label names
	var labels []string
	for _, label := range event.Labels {
		labels = append(labels, label.Title)
	}

	return vcs.PullRequest{
		BaseRef:       event.ObjectAttributes.TargetBranch,
		HeadRef:       headRevision(event.ObjectAttributes.SourceProjectID, event.ObjectAttributes.TargetProjectID, event.ObjectAttributes.SourceBranch, event.ObjectAttributes.LastCommit.ID),
		DefaultBranch: event.Project.DefaultBranch,
		FullName:      event.Project.PathWithNamespace,
		CloneURL:      event.Project.GitHTTPURL,
		Name:          event.Project.Name,
		CheckID:       int(event.ObjectAttributes.IID),
		SHA:           event.ObjectAttributes.LastCommit.ID,
		Username:      c.username,
		Email:         c.email,
		Labels:        labels,
		Title:         event.ObjectAttributes.Title,
		Description:   event.ObjectAttributes.Description,
		URL:           event.ObjectAttributes.URL,

		Config: c.cfg,
	}
}

func (c *Client) buildRepoFromComment(event *gitlab.MergeCommentEvent) vcs.PullRequest {
	// Convert all labels from this MR to a string array of label names
	var labels []string
	for _, label := range event.MergeRequest.Labels {
		labels = append(labels, label.Title)
	}
	return vcs.PullRequest{
		BaseRef:       event.MergeRequest.TargetBranch,
		HeadRef:       headRevision(event.MergeRequest.SourceProjectID, event.MergeRequest.TargetProjectID, event.MergeRequest.SourceBranch, event.MergeRequest.LastCommit.ID),
		DefaultBranch: event.Project.DefaultBranch,
		FullName:      event.Project.PathWithNamespace,
		CloneURL:      event.Project.GitHTTPURL,
		Name:          event.Project.Name,
		CheckID:       int(event.MergeRequest.IID),
		SHA:           event.MergeRequest.LastCommit.ID,
		Username:      c.username,
		Email:         c.email,
		Labels:        labels,
		Title:         event.MergeRequest.Title,
		Description:   event.MergeRequest.Description,
		URL:           event.MergeRequest.URL,

		Config: c.cfg,
	}
}

// GetPullRequestFiles returns the list of files changed in a merge request
func (c *Client) GetPullRequestFiles(ctx context.Context, pr vcs.PullRequest) ([]string, error) {
	log.Debug().
		Caller().
		Str("repo", pr.FullName).
		Int("mr_number", pr.CheckID).
		Msg("fetching MR files from GitLab API")

	// List all diffs for the merge request, handling pagination
	var allFiles []string
	filesSeen := make(map[string]bool) // Deduplicate files

	opts := &gitlab.ListMergeRequestDiffsOptions{
		PerPage: 100,
		Page:    1,
	}

	for {
		diffs, resp, err := c.c.MergeRequests.ListMergeRequestDiffs(pr.FullName, int64(pr.CheckID), opts, gitlab.WithContext(ctx))
		if err != nil {
			return nil, fmt.Errorf("failed to list MR diffs from GitLab: %w", err)
		}

		add := func(filePath string) {
			if filePath != "" && filePath != "/dev/null" && !filesSeen[filePath] {
				allFiles = append(allFiles, filePath)
				filesSeen[filePath] = true
			}
		}
		for _, diff := range diffs {
			// Use NewPath for added/modified files, OldPath for deleted files
			filePath := diff.NewPath
			if filePath == "" || filePath == "/dev/null" {
				filePath = diff.OldPath
			}
			add(filePath)
			// a renamed file also affects the app that held it
			if diff.RenamedFile {
				add(diff.OldPath)
			}
		}

		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}

	log.Debug().
		Caller().
		Str("repo", pr.FullName).
		Int("mr_number", pr.CheckID).
		Int("file_count", len(allFiles)).
		Msg("fetched MR files from GitLab API")

	return allFiles, nil
}

// GetArchive waits for GitLab to compute the MR's merge result and returns the
// archive of it, downloaded with the token in a PRIVATE-TOKEN header.
func (c *Client) GetArchive(ctx context.Context, pr vcs.PullRequest) (vcs.Archive, error) {
	// Retry configuration for waiting on GitLab to check merge status
	const (
		maxRetries     = 5
		initialBackoff = 5 * time.Second
		maxBackoff     = 60 * time.Second
	)

	backoff := initialBackoff

	// Retry loop: GitLab needs time to check merge status after MR creation/update
retryLoop:
	for attempt := 0; attempt <= maxRetries; attempt++ {
		urlencoded := strings.ReplaceAll(pr.FullName, "/", "%2F")
		// Check MR readiness using merge_ref endpoint
		readiness := c.checkMRReadiness(ctx, urlencoded, pr.CheckID)

		switch readiness.Status {
		case mrReady:
			// MR is ready - proceed with download
			log.Debug().
				Caller().
				Str("repo", pr.FullName).
				Int("mr_number", pr.CheckID).
				Str("detailed_status", readiness.DetailedStatus).
				Str("reason", readiness.Reason).
				Msg("MR is ready")
			break retryLoop

		case mrTransient:
			// MR is still being processed - retry if attempts remain
			if attempt == maxRetries {
				log.Warn().
					Caller().
					Str("repo", pr.FullName).
					Int("mr_number", pr.CheckID).
					Int("attempts", attempt+1).
					Str("detailed_status", readiness.DetailedStatus).
					Str("reason", readiness.Reason).
					Msg("MR status still transient after retries")
				return vcs.Archive{}, fmt.Errorf("MR merge status not ready after retries (status: %s, waited ~%v)", readiness.DetailedStatus, time.Duration(attempt+1)*initialBackoff)
			}

			// Wait before retrying (exponential backoff)
			log.Debug().
				Caller().
				Str("repo", pr.FullName).
				Int("mr_number", pr.CheckID).
				Int("attempt", attempt+1).
				Dur("backoff", backoff).
				Str("detailed_status", readiness.DetailedStatus).
				Msg("MR status transient, retrying...")

			select {
			case <-ctx.Done():
				return vcs.Archive{}, ctx.Err()
			case <-time.After(backoff):
				backoff *= 2
				if backoff > maxBackoff {
					backoff = maxBackoff
				}
			}
			continue

		case mrFailed:
			// MR cannot be merged - permanent failure
			return vcs.Archive{}, fmt.Errorf("MR cannot be merged: %s (detailed_status: %s)", readiness.Reason, readiness.DetailedStatus)
		}
	}

	// Use GitLab's special ref for preview merges: refs/merge-requests/<iid>/merge
	// This gives us the merged state without actually merging the MR
	// Note: merge_commit_sha is null until MR is actually merged, so we can't use it
	mergeRef := fmt.Sprintf("refs/merge-requests/%d/merge", pr.CheckID)

	// CRITICAL: Resolve the merge ref to its actual commit SHA for proper cache invalidation
	// The ref path stays the same but points to different commits as the MR is updated
	// We must resolve it to the SHA to detect when new commits are pushed
	mergeRefSHA, err := c.resolveMergeRefToSHA(ctx, pr.FullName, mergeRef)
	if err != nil {
		return vcs.Archive{}, fmt.Errorf("failed to resolve merge ref to SHA: %w", err)
	}

	// URL-encode the project path (replace / with %2F)
	projectPathEncoded := strings.ReplaceAll(pr.FullName, "/", "%2F")

	// Construct archive URL using GitLab API
	// Use the resolved SHA, not the ref path, so the archive is of this exact commit.
	// Format: https://gitlab.com/api/v4/projects/{project_path_encoded}/repository/archive.zip?sha={sha}
	var archiveURL string
	if c.cfg.VcsBaseUrl != "" {
		// Self-hosted GitLab
		baseURL := strings.TrimSuffix(c.cfg.VcsBaseUrl, "/")
		archiveURL = fmt.Sprintf("%s/api/v4/projects/%s/repository/archive.zip?sha=%s",
			baseURL, projectPathEncoded, mergeRefSHA)
	} else {
		// GitLab.com
		archiveURL = fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/repository/archive.zip?sha=%s",
			projectPathEncoded, mergeRefSHA)
	}

	log.Debug().
		Caller().
		Str("repo", pr.FullName).
		Int("mr_number", pr.CheckID).
		Str("merge_ref", mergeRef).
		Str("merge_ref_sha", mergeRefSHA).
		Str("head_sha", pr.SHA).
		Str("archive_url", archiveURL).
		Msg("generated archive URL using resolved merge ref SHA")

	return vcs.Archive{
		SHA: mergeRefSHA,
		Link: func(context.Context) (vcs.ArchiveLink, error) {
			return vcs.ArchiveLink{URL: archiveURL, Headers: map[string]string{"PRIVATE-TOKEN": c.cfg.VcsToken}}, nil
		},
	}, nil
}

// MRReadinessStatus represents the readiness state of a merge request
type MRReadinessStatus int

const (
	mrReady     MRReadinessStatus = iota // MR is ready to proceed
	mrTransient                          // MR is being processed, retry needed
	mrFailed                             // MR cannot be merged, permanent failure
)

// MRReadiness contains the readiness status and details
type MRReadiness struct {
	Status         MRReadinessStatus
	DetailedStatus string
	Reason         string
}

// checkMRReadiness determines if an MR is ready for archive download by querying the merge_ref endpoint
// This is simpler and more reliable than checking various status fields
// Returns the readiness status based on HTTP response codes:
// - 200: merge_ref exists, MR is ready
// - 400: conflicts or invalid state (permanent failure)
// - 404: merge_ref not ready yet, GitLab still processing (retry)
// - 429: rate limited (retry)
func (c *Client) checkMRReadiness(ctx context.Context, projectID any, mrIID int) MRReadiness {
	// Query the merge_ref endpoint to check if merge is possible
	// GET /projects/:id/merge_requests/:merge_request_iid/merge_ref
	// See: https://docs.gitlab.com/api/merge_requests.html#merge-to-default-merge-ref-path

	// URL-encode the project path (replace / with %2F for GitLab API)
	projectIDStr := fmt.Sprintf("%v", projectID)
	projectPathEncoded := strings.ReplaceAll(projectIDStr, "/", "%2F")

	log.Debug().
		Caller().
		Str("project_path", projectIDStr).
		Str("project_path_encoded", projectPathEncoded).
		Int("mr_iid", mrIID).
		Msg("checking MR readiness using merge_ref endpoint")

	req, err := c.c.Client.NewRequest("GET", fmt.Sprintf("projects/%s/merge_requests/%d/merge_ref", projectPathEncoded, mrIID), nil, []gitlab.RequestOptionFunc{gitlab.WithContext(ctx)})
	if err != nil {
		log.Error().
			Caller().
			Err(err).
			Interface("project_id", projectID).
			Int("mr_iid", mrIID).
			Msg("failed to create merge_ref API request")
		return MRReadiness{
			Status:         mrFailed,
			DetailedStatus: "api_error",
			Reason:         fmt.Sprintf("Failed to create merge_ref request: %v", err),
		}
	}

	resp, err := c.c.Client.Do(req, nil)
	if err != nil {
		// Check if it's an HTTP error
		if resp != nil {
			switch resp.StatusCode {
			case http.StatusBadRequest:
				// Bad request - MR has conflicts or is not mergeable
				return MRReadiness{
					Status:         mrFailed,
					DetailedStatus: "not_mergeable",
					Reason:         "MR has conflicts or cannot be merged (HTTP 400)",
				}
			case http.StatusNotFound:
				// Not found - merge_ref not ready yet, GitLab still processing
				return MRReadiness{
					Status:         mrTransient,
					DetailedStatus: "merge_ref_not_ready",
					Reason:         "merge_ref not available yet, GitLab still processing (HTTP 404)",
				}
			case http.StatusTooManyRequests:
				// Rate limited - should retry
				return MRReadiness{
					Status:         mrTransient,
					DetailedStatus: "rate_limited",
					Reason:         "GitLab API rate limit reached (HTTP 429)",
				}
			default:
				// Other HTTP error
				return MRReadiness{
					Status:         mrFailed,
					DetailedStatus: fmt.Sprintf("http_%d", resp.StatusCode),
					Reason:         fmt.Sprintf("merge_ref endpoint returned HTTP %d: %v", resp.StatusCode, err),
				}
			}
		}
		// Non-HTTP error
		return MRReadiness{
			Status:         mrFailed,
			DetailedStatus: "api_error",
			Reason:         fmt.Sprintf("Failed to query merge_ref endpoint: %v", err),
		}
	}

	// HTTP 200 - merge_ref exists, MR is ready
	if resp.StatusCode == http.StatusOK {
		return MRReadiness{
			Status:         mrReady,
			DetailedStatus: "mergeable",
			Reason:         "merge_ref endpoint returned success (HTTP 200)",
		}
	}

	// Unexpected status code
	return MRReadiness{
		Status:         mrFailed,
		DetailedStatus: fmt.Sprintf("http_%d", resp.StatusCode),
		Reason:         fmt.Sprintf("Unexpected HTTP status %d from merge_ref endpoint", resp.StatusCode),
	}
}

// resolveMergeRefToSHA resolves a GitLab merge ref to its current commit SHA
// This is critical for cache invalidation - the ref path stays the same but points to different commits
// Example: refs/merge-requests/123/merge -> abc123def456...
func (c *Client) resolveMergeRefToSHA(ctx context.Context, projectPath, mergeRef string) (string, error) {
	const (
		maxRetries     = 3
		initialBackoff = 2 * time.Second
	)

	log.Debug().
		Caller().
		Str("project_path", projectPath).
		Str("merge_ref", mergeRef).
		Msg("resolving merge ref to commit SHA")

	var commit *gitlab.Commit
	var err error
	backoff := initialBackoff

	// Retry with backoff in case GitLab hasn't fully processed the merge ref yet
	for attempt := 0; attempt <= maxRetries; attempt++ {
		// Use GitLab Commits API to get the commit that the ref points to
		// GET /projects/:id/repository/commits/:sha
		// The :sha parameter accepts commit SHAs, branch names, or tag names (including refs)
		commit, _, err = c.c.Client.Commits.GetCommit(projectPath, mergeRef, nil, gitlab.WithContext(ctx))
		if err == nil && commit != nil && commit.ID != "" {
			// Success
			log.Debug().
				Caller().
				Str("project_path", projectPath).
				Str("merge_ref", mergeRef).
				Str("resolved_sha", commit.ID).
				Int("attempts", attempt+1).
				Msg("successfully resolved merge ref to commit SHA")
			return commit.ID, nil
		}

		// If this is the last attempt, give up
		if attempt == maxRetries {
			break
		}

		// Wait before retrying
		log.Debug().
			Caller().
			Str("project_path", projectPath).
			Str("merge_ref", mergeRef).
			Int("attempt", attempt+1).
			Dur("backoff", backoff).
			Err(err).
			Msg("failed to resolve merge ref, retrying...")

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(backoff):
			backoff *= 2
		}
	}

	// All retries exhausted
	if err != nil {
		return "", fmt.Errorf("failed to resolve merge ref %s to commit SHA after %d attempts: %w", mergeRef, maxRetries+1, err)
	}
	if commit == nil || commit.ID == "" {
		return "", fmt.Errorf("resolved commit has empty ID for merge ref %s after %d attempts", mergeRef, maxRetries+1)
	}

	return commit.ID, nil
}
