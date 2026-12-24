package github_client

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/bradleyfalzon/ghinstallation/v2"
	"github.com/google/go-github/v93/github"
	"github.com/pkg/errors"
	"github.com/rs/zerolog/log"

	"github.com/zapier/kubechecks/pkg/vcs"
)

// GetArchive waits for GitHub to compute the PR's merge commit and returns
// the archive of it.
func (c *Client) GetArchive(ctx context.Context, pr vcs.PullRequest) (vcs.Archive, error) {
	ctx, span := tracer.Start(ctx, "GetArchive")
	defer span.End()

	// Retry configuration for waiting on GitHub to compute merge commit SHA.
	// This waits for a condition; getPullRequest retries a read that fails.
	rc := c.archiveRetry.withDefaults(10, 1*time.Second, 16*time.Second)

	var ghPR *github.PullRequest
	var err error
	backoff := rc.initialBackoff

	// Retry loop: GitHub needs time to compute merge_commit_sha after PR creation/update
	for attempt := 0; attempt <= rc.maxRetries; attempt++ {
		// Get PR details to find merge_commit_sha
		ghPR, err = c.getPullRequest(ctx, pr.Owner, pr.Name, pr.CheckID)
		if err != nil {
			return vcs.Archive{}, errors.Wrap(err, "failed to get PR details")
		}

		// CRITICAL: Validate that GitHub has processed the latest commit
		// When a new commit is pushed, GitHub may return outdated merge_commit_sha from the previous commit.
		// We must verify:
		// 1. HEAD SHA matches the expected SHA from the webhook
		// 2. Merge commit SHA is available (non-empty)
		// 3. Mergeable is non-nil (GitHub has finished recomputing the merge)
		//    When Mergeable is nil, GitHub is still processing - merge_commit_sha may be STALE
		//    from the previous HEAD, even though head.sha already reflects the new commit.
		headSHAMatches := ghPR.Head != nil && ghPR.Head.SHA != nil && *ghPR.Head.SHA == pr.SHA
		mergeCommitAvailable := ghPR.MergeCommitSHA != nil && *ghPR.MergeCommitSHA != ""
		mergeComputed := ghPR.Mergeable != nil // nil means GitHub is still computing

		// If GitHub has finished computing and determined the PR is not mergeable
		// for the current HEAD, short-circuit instead of waiting through all backoff intervals.
		// This comes first: GitHub may still return the merge commit of an earlier head.
		// We require headSHAMatches because if the API is still serving stale PR data,
		// Mergeable reflects the previous commit and may flip once the API catches up.
		if headSHAMatches && mergeComputed && !*ghPR.Mergeable {
			log.Warn().
				Caller().
				Str("repo", pr.FullName).
				Int("pr_number", pr.CheckID).
				Str("head_sha", pr.SHA).
				Msg("PR is not mergeable (has conflicts); stopping retries")
			return vcs.Archive{}, errors.New("PR is not mergeable (has conflicts)")
		}

		if headSHAMatches && mergeCommitAvailable && mergeComputed {
			// Success - merge commit SHA is ready AND corresponds to the current HEAD
			log.Debug().
				Caller().
				Str("repo", pr.FullName).
				Int("pr_number", pr.CheckID).
				Str("head_sha", pr.SHA).
				Str("merge_commit_sha", *ghPR.MergeCommitSHA).
				Bool("mergeable", *ghPR.Mergeable).
				Msg("merge commit SHA is current and ready")
			break
		}

		// If this is the last attempt, fail with detailed info
		if attempt == rc.maxRetries {
			var reason string
			if !headSHAMatches {
				apiHeadSHA := "nil"
				if ghPR.Head != nil && ghPR.Head.SHA != nil {
					apiHeadSHA = *ghPR.Head.SHA
				}
				reason = fmt.Sprintf("HEAD SHA mismatch (expected: %s, got: %s)", pr.SHA, apiHeadSHA)
			} else if !mergeComputed {
				reason = "GitHub still computing merge status (mergeable is nil)"
			} else if !mergeCommitAvailable {
				reason = "merge commit SHA not available"
			}

			log.Warn().
				Caller().
				Str("repo", pr.FullName).
				Int("pr_number", pr.CheckID).
				Int("attempts", attempt+1).
				Str("reason", reason).
				Msg("failed to get current merge commit SHA after retries")
			return vcs.Archive{}, fmt.Errorf("PR merge commit SHA not ready (may have conflicts or GitHub still processing): %s", reason)
		}

		// Wait before retrying (exponential backoff)
		log.Debug().
			Caller().
			Str("repo", pr.FullName).
			Int("pr_number", pr.CheckID).
			Int("attempt", attempt+1).
			Dur("backoff", backoff).
			Bool("head_sha_matches", headSHAMatches).
			Bool("merge_commit_available", mergeCommitAvailable).
			Bool("merge_computed", mergeComputed).
			Msg("merge commit SHA not yet current, retrying...")

		select {
		case <-ctx.Done():
			return vcs.Archive{}, ctx.Err()
		case <-time.After(backoff):
			// Exponential backoff with cap
			backoff *= 2
			if backoff > rc.maxBackoff {
				backoff = rc.maxBackoff
			}
		}
	}

	mergeCommitSHA := *ghPR.MergeCommitSHA

	log.Debug().
		Caller().
		Str("repo", pr.FullName).
		Int("pr_number", pr.CheckID).
		Str("merge_commit_sha", mergeCommitSHA).
		Msg("merge commit ready for archive download")

	return vcs.Archive{
		SHA: mergeCommitSHA,
		Link: func(ctx context.Context) (vcs.ArchiveLink, error) {
			return c.archiveLink(ctx, pr.Owner, pr.Name, mergeCommitSHA)
		},
	}, nil
}

// archiveLink asks GitHub where to download the zipball of sha. The API
// answers with a redirect to a pre-signed codeload URL that carries its own
// credentials and expires within minutes, so the download sends no token and
// each attempt asks again. One 301 is followed, since GitHub answers a renamed
// or transferred repo with one (go-github follows it only on the same host). Going through the SDK covers PAT, App and GitHub
// Enterprise auth alike.
func (c *Client) archiveLink(ctx context.Context, owner, repo, sha string) (vcs.ArchiveLink, error) {
	u, resp, err := c.googleClient.Repositories.GetArchiveLink(ctx, owner, repo, github.Zipball, &github.RepositoryContentGetOptions{Ref: sha}, 1)
	if err != nil {
		err = fmt.Errorf("failed to get archive link: %w", err)
		if resp != nil && resp.Response != nil {
			return vcs.ArchiveLink{}, &vcs.StatusError{StatusCode: resp.StatusCode, Err: err}
		}
		// A GitHub App whose installation token GitHub refuses (bad key, app
		// or installation ID) fails inside the transport, with no response.
		// That's a configuration problem, so report it as the 401 it is
		// rather than as a transient error worth retrying.
		var tokenErr *ghinstallation.HTTPError
		if errors.As(err, &tokenErr) && tokenErr.Response != nil && tokenErr.Response.StatusCode/100 == 4 {
			return vcs.ArchiveLink{}, &vcs.StatusError{StatusCode: http.StatusUnauthorized, Err: err}
		}
		return vcs.ArchiveLink{}, err
	}
	if u == nil || u.String() == "" {
		return vcs.ArchiveLink{}, fmt.Errorf("GitHub answered the archive request without a redirect: %w", vcs.ErrNoArchiveLink)
	}
	// The Location may be relative (some proxies, GitHub Enterprise setups);
	// resolve it against the request that got it.
	var apiHost string
	if resp != nil && resp.Response != nil && resp.Request != nil && resp.Request.URL != nil {
		u = resp.Request.URL.ResolveReference(u)
		apiHost = resp.Request.URL.Host
	}
	if u.Scheme == "" || u.Host == "" {
		return vcs.ArchiveLink{}, fmt.Errorf("GitHub answered the archive request with a link that has no host: %w", vcs.ErrNoArchiveLink)
	}
	link := vcs.ArchiveLink{URL: u.String(), Signed: true}
	// GitHub Enterprise without subdomain isolation serves the link from its
	// own host (/_codeload/...). Send the token there, as an HTTP client
	// following the redirect would; never to another host.
	if u.Host == apiHost {
		token, err := c.gitToken(ctx)
		if err != nil {
			return vcs.ArchiveLink{}, err
		}
		link.Headers = map[string]string{"Authorization": "Bearer " + token}
	}
	return link, nil
}

func (c *Client) GetPullRequestHeadSHA(ctx context.Context, pr vcs.PullRequest) (string, error) {
	ghPR, err := c.getPullRequest(ctx, pr.Owner, pr.Name, pr.CheckID)
	if err != nil {
		return "", errors.Wrap(err, "failed to get PR details")
	}
	return ghPR.GetHead().GetSHA(), nil
}
