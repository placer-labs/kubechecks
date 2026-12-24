package gitlab_client

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go"

	"github.com/zapier/kubechecks/pkg/vcs"
)

// ListOpenPullRequests returns the project's open merge requests, built as a
// webhook for each would be. Merge requests from forks are left out unless
// they are allowed.
func (c *Client) ListOpenPullRequests(ctx context.Context, repo string) ([]vcs.PullRequest, error) {
	pid, err := parseRepoName(repo)
	if err != nil {
		return nil, fmt.Errorf("failed to parse repo name %q: %w", repo, err)
	}
	project, _, err := c.c.Projects.GetProject(pid, nil, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("failed to get project %q: %w", pid, err)
	}
	opts := &gitlab.ListProjectMergeRequestsOptions{PerPage: 100, State: new("opened")}
	var prs []vcs.PullRequest
	for mr, err := range gitlab.Scan2(func(page gitlab.PaginationOptionFunc) ([]*gitlab.BasicMergeRequest, *gitlab.Response, error) {
		return c.c.MergeRequests.ListProjectMergeRequests(pid, opts, page, gitlab.WithContext(ctx))
	}) {
		if err != nil {
			return nil, fmt.Errorf("failed to list merge requests of %q: %w", pid, err)
		}
		if c.rejectFork(mr.IID, mr.SourceProjectID, mr.TargetProjectID) {
			continue
		}
		prs = append(prs, c.buildRepoFromMergeRequest(project, mr))
	}
	return prs, nil
}

// HasCommitStatus reports whether this instance set a status on the merge
// request's head commit.
func (c *Client) HasCommitStatus(ctx context.Context, pr vcs.PullRequest) (bool, error) {
	statuses, _, err := c.c.Commits.GetCommitStatuses(pr.FullName, pr.SHA, &gitlab.GetCommitStatusesOptions{
		Name: new(vcs.StatusContext(pr.Config.Identifier)),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return false, fmt.Errorf("failed to get statuses of %s: %w", pr.SHA, err)
	}
	return len(statuses) > 0, nil
}
