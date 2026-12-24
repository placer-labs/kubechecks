package github_client

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	githubMocks "github.com/zapier/kubechecks/mocks/github_client/mocks"
	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/vcs"
)

func TestCommitStatusContextAndLink(t *testing.T) {
	tests := []struct {
		name        string
		identifier  string
		reportURL   string
		wantContext string
	}{
		{name: "no identifier", wantContext: "kubechecks"},
		{name: "identifier", identifier: "prod", wantContext: "kubechecks (prod)"},
		{name: "report link", identifier: "prod", reportURL: "https://github.com/owner/repo/pull/1#issuecomment-9", wantContext: "kubechecks (prod)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sent github.RepoStatus
			repos := new(githubMocks.MockRepositoriesServices)
			repos.On("CreateStatus", mock.Anything, "owner", "repo", "abc123", mock.Anything).
				Run(func(args mock.Arguments) { sent = args.Get(4).(github.RepoStatus) }).
				Return(&github.RepoStatus{}, &github.Response{Response: &http.Response{StatusCode: http.StatusCreated}}, nil)
			c := &Client{googleClient: &GClient{Repositories: repos}}

			pr := vcs.PullRequest{
				Owner: "owner", Name: "repo", SHA: "abc123", CheckID: 1,
				ReportURL: tt.reportURL,
				Config:    config.ServerConfig{Identifier: tt.identifier},
			}
			require.NoError(t, c.CommitStatus(context.Background(), pr, pkg.StateSuccess))

			assert.Equal(t, tt.wantContext, sent.GetContext())
			assert.Equal(t, tt.reportURL, sent.GetTargetURL())
			assert.Nil(t, sent.ID, "GitHub ignores the id of a status it creates")
		})
	}
}

// A GitHub hiccup while setting the status is retried, so the PR isn't left
// pending.
func TestCommitStatusRetriesServerErrors(t *testing.T) {
	repos := new(githubMocks.MockRepositoriesServices)
	repos.On("CreateStatus", mock.Anything, "owner", "repo", "abc123", mock.Anything).
		Return(nil, &github.Response{Response: &http.Response{StatusCode: http.StatusBadGateway}}, errors.New("bad gateway")).Twice()
	repos.On("CreateStatus", mock.Anything, "owner", "repo", "abc123", mock.Anything).
		Return(&github.RepoStatus{}, &github.Response{Response: &http.Response{StatusCode: http.StatusCreated}}, nil).Once()
	c := &Client{googleClient: &GClient{Repositories: repos}, statusRetry: fastRetry}

	pr := vcs.PullRequest{Owner: "owner", Name: "repo", SHA: "abc123"}
	require.NoError(t, c.CommitStatus(context.Background(), pr, pkg.StateSuccess))
	repos.AssertNumberOfCalls(t, "CreateStatus", 3)
}

// A request GitHub rejects fails the same way every time, so it isn't repeated.
func TestCommitStatusDoesNotRetryRejections(t *testing.T) {
	repos := new(githubMocks.MockRepositoriesServices)
	repos.On("CreateStatus", mock.Anything, "owner", "repo", "abc123", mock.Anything).
		Return(nil, &github.Response{Response: &http.Response{StatusCode: http.StatusUnprocessableEntity}}, errors.New("unprocessable"))
	c := &Client{googleClient: &GClient{Repositories: repos}, statusRetry: fastRetry}

	pr := vcs.PullRequest{Owner: "owner", Name: "repo", SHA: "abc123"}
	require.Error(t, c.CommitStatus(context.Background(), pr, pkg.StateSuccess))
	repos.AssertNumberOfCalls(t, "CreateStatus", 1)
}

// A long rate limit fails the status call instead of holding the check until
// it lifts.
func TestCommitStatusGivesUpOnLongRateLimits(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusForbidden, Request: &http.Request{Method: http.MethodPost, URL: &url.URL{Path: "/statuses"}}}
	limited := &github.AbuseRateLimitError{Response: resp, RetryAfter: github.Ptr(90 * time.Second)}
	repos := new(githubMocks.MockRepositoriesServices)
	repos.On("CreateStatus", mock.Anything, "owner", "repo", "abc123", mock.Anything).
		Return(nil, &github.Response{Response: resp}, limited)
	c := &Client{googleClient: &GClient{Repositories: repos}, statusRetry: fastRetry, statusTimeout: 50 * time.Millisecond}

	start := time.Now()
	pr := vcs.PullRequest{Owner: "owner", Name: "repo", SHA: "abc123"}
	require.Error(t, c.CommitStatus(context.Background(), pr, pkg.StateRunning))
	assert.Less(t, time.Since(start), 5*time.Second)
}
