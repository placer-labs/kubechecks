package github_client

import (
	"cmp"
	"context"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/rs/zerolog/log"

	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/vcs"
)

func toGithubCommitStatus(state pkg.CommitState) *string {
	switch state {
	case pkg.StateError, pkg.StatePanic:
		return pkg.Pointer("error")
	case pkg.StateFailure:
		return pkg.Pointer("failure")
	case pkg.StateRunning:
		return pkg.Pointer("pending")
	case pkg.StateSuccess, pkg.StateWarning, pkg.StateNone, pkg.StateSkip:
		return pkg.Pointer("success")
	}

	log.Warn().Str("state", state.BareString()).Msg("failed to convert to a github commit status")
	return pkg.Pointer("failure")
}

// defaultStatusTimeout bounds setting one commit status, retries included.
const defaultStatusTimeout = 10 * time.Second

func (c *Client) CommitStatus(ctx context.Context, pr vcs.PullRequest, status pkg.CommitState) error {
	log.Info().Str("repo", pr.Name).Str("sha", pr.SHA).Str("status", status.BareString()).Msg("setting Github commit status")
	repoStatus := github.RepoStatus{
		State:       toGithubCommitStatus(status),
		Description: pkg.Pointer(status.BareString()),
		Context:     pkg.Pointer(vcs.StatusContext(pr.Config.Identifier)),
	}
	if pr.ReportURL != "" {
		repoStatus.TargetURL = pkg.Pointer(pr.ReportURL)
	}
	// Setting the same status twice is harmless, so any failure worth
	// retrying is retried, but only for so long: a check waits on its status,
	// and a long rate limit is better reported than waited out.
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(c.statusTimeout, defaultStatusTimeout))
	defer cancel()
	rc := c.statusRetry.withDefaults(3, time.Second, 8*time.Second)
	var created *github.RepoStatus
	err := rc.do(ctx, "setting the commit status", true, func() (*github.Response, error) {
		var resp *github.Response
		var err error
		created, resp, err = c.googleClient.Repositories.CreateStatus(ctx, pr.Owner, pr.Name, pr.SHA, repoStatus)
		return resp, err
	})
	if err != nil {
		log.Err(err).Msg("could not set Github commit status")
		return err
	}
	log.Debug().Caller().Interface("status", created).Msg("Github commit status set")
	return nil
}
