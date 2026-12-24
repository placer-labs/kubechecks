package github_client

import (
	"context"
	"fmt"

	"github.com/google/go-github/v93/github"

	"github.com/zapier/kubechecks/pkg/vcs"
)

// ListOpenPullRequests returns the repository's open pull requests, built as
// a webhook for each would be. Pull requests from forks are left out unless
// they are allowed.
func (c *Client) ListOpenPullRequests(ctx context.Context, repo string) ([]vcs.PullRequest, error) {
	owner, name, err := parseRepo(repo)
	if err != nil {
		return nil, err
	}
	var prs []vcs.PullRequest
	opts := &github.PullRequestListOptions{State: "open", PerPage: 100}
	for pr, err := range c.googleClient.PullRequests.ListIter(ctx, owner, name, opts) {
		if err != nil {
			return nil, fmt.Errorf("failed to list pull requests of %s/%s: %w", owner, name, err)
		}
		if c.rejectFork(pr) {
			continue
		}
		prs = append(prs, c.buildRepo(pr))
	}
	return prs, nil
}

// HasCommitStatus reports whether this instance set a status on the pull
// request's head commit.
func (c *Client) HasCommitStatus(ctx context.Context, pr vcs.PullRequest) (bool, error) {
	statusContext := vcs.StatusContext(pr.Config.Identifier)
	for status, err := range c.googleClient.Repositories.ListStatusesIter(ctx, pr.Owner, pr.Name, pr.SHA, &github.ListOptions{PerPage: 100}) {
		if err != nil {
			return false, fmt.Errorf("failed to list statuses of %s: %w", pr.SHA, err)
		}
		if status.GetContext() == statusContext {
			return true, nil
		}
	}
	return false, nil
}
