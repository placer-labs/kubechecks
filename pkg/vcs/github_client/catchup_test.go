package github_client

import (
	"context"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	githubMocks "github.com/zapier/kubechecks/mocks/github_client/mocks"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/vcs"
)

func catchupPR(number int, sha, headRepo string) *github.PullRequest {
	base := &github.Repository{FullName: new("owner/repo"), Name: new("repo"), Owner: &github.User{Login: new("owner")},
		CloneURL: new("https://github.com/owner/repo.git"), DefaultBranch: new("main")}
	return &github.PullRequest{
		Number: new(number),
		Head:   &github.PullRequestBranch{Ref: new("feature"), SHA: new(sha), Repo: &github.Repository{FullName: new(headRepo)}},
		Base:   &github.PullRequestBranch{Ref: new("main"), Repo: base},
		Labels: []*github.Label{{Name: "x"}},
	}
}

// Open pull requests are listed and built like a webhook's, leaving out forks.
func TestListOpenPullRequests(t *testing.T) {
	for _, repo := range []string{"owner/repo", "https://github.com/owner/repo.git", "git@github.com:owner/repo.git"} {
		t.Run(repo, func(t *testing.T) {
			mockPR := githubMocks.NewMockPullRequestsServices(t)
			mockPR.On("ListIter", mock.Anything, "owner", "repo",
				mock.MatchedBy(func(o *github.PullRequestListOptions) bool { return o.State == "open" }),
			).Return(seqOf([]*github.PullRequest{catchupPR(1, "aaa", "owner/repo"), catchupPR(2, "bbb", "fork/repo")}, nil)).Once()
			c := &Client{googleClient: &GClient{PullRequests: mockPR}}

			prs, err := c.ListOpenPullRequests(context.Background(), repo)
			require.NoError(t, err)
			require.Len(t, prs, 1, "the fork's pull request is left out")
			assert.Equal(t, 1, prs[0].CheckID)
			assert.Equal(t, "aaa", prs[0].SHA)
			assert.Equal(t, "main", prs[0].DefaultBranch)
			assert.Equal(t, "owner/repo", prs[0].FullName)
			assert.Equal(t, []string{"x"}, prs[0].Labels)
		})
	}
}

func TestGetCommitStatus(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	status := func(context, state string) *github.RepoStatus {
		return &github.RepoStatus{Context: new(context), State: new(state), UpdatedAt: &github.Timestamp{Time: at}}
	}
	for name, tc := range map[string]struct {
		statuses []*github.RepoStatus
		want     vcs.CheckStatus
	}{
		"none":           {[]*github.RepoStatus{status("ci", "success")}, vcs.CheckStatus{}},
		"pending":        {[]*github.RepoStatus{status("ci", "success"), status("kubechecks (e2e)", "pending")}, vcs.CheckStatus{Found: true, Pending: true, UpdatedAt: at}},
		"newest wins":    {[]*github.RepoStatus{status("kubechecks (e2e)", "success"), status("kubechecks (e2e)", "pending")}, vcs.CheckStatus{Found: true, UpdatedAt: at}},
		"other instance": {[]*github.RepoStatus{status("kubechecks", "pending")}, vcs.CheckStatus{}},
	} {
		t.Run(name, func(t *testing.T) {
			repos := githubMocks.NewMockRepositoriesServices(t)
			repos.On("ListStatusesIter", mock.Anything, "owner", "repo", "aaa", mock.Anything).Return(seqOf(tc.statuses, nil)).Once()
			c := &Client{googleClient: &GClient{Repositories: repos}}

			got, err := c.GetCommitStatus(context.Background(), vcs.PullRequest{Owner: "owner", Name: "repo", SHA: "aaa", Config: config.ServerConfig{Identifier: "e2e"}})
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
