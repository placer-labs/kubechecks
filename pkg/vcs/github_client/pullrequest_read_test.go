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
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/vcs"
)

func ghResponse(code int) *github.Response {
	return &github.Response{Response: &http.Response{StatusCode: code}}
}

func headPR(sha string) *github.PullRequest {
	return &github.PullRequest{Head: &github.PullRequestBranch{SHA: github.Ptr(sha)}}
}

var readPR = vcs.PullRequest{Owner: "owner", Name: "repo", CheckID: 7}

// A GitHub hiccup while reading the PR is retried instead of failing the check.
func TestGetPullRequestRetriesTransientErrors(t *testing.T) {
	for name, fail := range map[string]struct {
		resp *github.Response
		err  error
	}{
		"server error":  {ghResponse(http.StatusBadGateway), errors.New("bad gateway")},
		"network error": {nil, errors.New("connection reset by peer")},
	} {
		t.Run(name, func(t *testing.T) {
			mockPR := githubMocks.NewMockPullRequestsServices(t)
			mockPR.On("Get", mock.Anything, "owner", "repo", 7).Return(nil, fail.resp, fail.err).Twice()
			mockPR.On("Get", mock.Anything, "owner", "repo", 7).Return(headPR("abc"), ghResponse(http.StatusOK), nil).Once()
			c := &Client{googleClient: &GClient{PullRequests: mockPR}, readRetry: fastRetry}

			sha, err := c.GetPullRequestHeadSHA(context.Background(), readPR)
			require.NoError(t, err)
			assert.Equal(t, "abc", sha)
			mockPR.AssertNumberOfCalls(t, "Get", 3)
		})
	}
}

// A request GitHub rejects fails the same way every time, so it isn't repeated.
func TestGetPullRequestDoesNotRetryClientErrors(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusUnprocessableEntity, http.StatusUnauthorized} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			mockPR := githubMocks.NewMockPullRequestsServices(t)
			mockPR.On("Get", mock.Anything, "owner", "repo", 7).Return(nil, ghResponse(code), errors.New("rejected")).Once()
			c := &Client{googleClient: &GClient{PullRequests: mockPR}, readRetry: fastRetry}

			_, err := c.GetPullRequestHeadSHA(context.Background(), readPR)
			require.Error(t, err)
			mockPR.AssertNumberOfCalls(t, "Get", 1)
		})
	}
}

func rateLimited(retryAfter time.Duration) (*github.Response, *github.AbuseRateLimitError) {
	resp := &http.Response{StatusCode: http.StatusForbidden, Request: &http.Request{Method: http.MethodGet, URL: &url.URL{Path: "/pulls/7"}}}
	return &github.Response{Response: resp}, &github.AbuseRateLimitError{Response: resp, RetryAfter: github.Ptr(retryAfter)}
}

// A rate limit too long to wait out fails at once.
func TestGetPullRequestGivesUpOnLongRateLimits(t *testing.T) {
	resp, limited := rateLimited(time.Hour)
	mockPR := githubMocks.NewMockPullRequestsServices(t)
	mockPR.On("Get", mock.Anything, "owner", "repo", 7).Return(nil, resp, limited).Once()
	c := &Client{googleClient: &GClient{PullRequests: mockPR}, readRetry: fastRetry}

	start := time.Now()
	_, err := c.GetPullRequestHeadSHA(context.Background(), readPR)
	require.ErrorAs(t, err, &limited)
	assert.Less(t, time.Since(start), time.Second)
	mockPR.AssertNumberOfCalls(t, "Get", 1)
}

// A check waits out a short rate limit.
func TestGetPullRequestWaitsOutShortRateLimits(t *testing.T) {
	resp, limited := rateLimited(20 * time.Millisecond)
	mockPR := githubMocks.NewMockPullRequestsServices(t)
	mockPR.On("Get", mock.Anything, "owner", "repo", 7).Return(nil, resp, limited).Once()
	mockPR.On("Get", mock.Anything, "owner", "repo", 7).Return(headPR("abc"), ghResponse(http.StatusOK), nil).Once()
	c := &Client{googleClient: &GClient{PullRequests: mockPR}, readRetry: fastRetry}

	sha, err := c.GetPullRequestHeadSHA(context.Background(), readPR)
	require.NoError(t, err)
	assert.Equal(t, "abc", sha)
}

// A replan comment reads the PR while GitHub waits on the webhook, so a rate
// limit past that budget fails at once instead of sleeping to the deadline.
func TestReplanGivesUpOnRateLimitPastWebhookBudget(t *testing.T) {
	resp, limited := rateLimited(30 * time.Second)
	mockPR := githubMocks.NewMockPullRequestsServices(t)
	mockPR.On("Get", mock.Anything, "owner", "repo", 9).Return(nil, resp, limited).Once()
	c := &Client{
		cfg:          config.ServerConfig{ReplanCommentMessage: "kubechecks again"},
		googleClient: &GClient{PullRequests: mockPR},
		readRetry:    fastRetry,
	}

	start := time.Now()
	body := `{"action":"created","issue":{"number":9,"pull_request":{"url":"x"}},"comment":{"body":"kubechecks again"},"repository":{"name":"repo","owner":{"login":"owner"}}}`
	_, err := parseHook(t, c, "issue_comment", body)
	require.ErrorAs(t, err, &limited)
	assert.Less(t, time.Since(start), time.Second)
	mockPR.AssertNumberOfCalls(t, "Get", 1)
}

// A cancelled check stops retrying.
func TestGetPullRequestStopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mockPR := githubMocks.NewMockPullRequestsServices(t)
	mockPR.On("Get", mock.Anything, "owner", "repo", 7).
		Run(func(mock.Arguments) { cancel() }).
		Return(nil, ghResponse(http.StatusBadGateway), errors.New("bad gateway")).Once()
	c := &Client{googleClient: &GClient{PullRequests: mockPR}, readRetry: retryConfig{maxRetries: 3, initialBackoff: time.Hour, maxBackoff: time.Hour}}

	_, err := c.GetPullRequestHeadSHA(ctx, readPR)
	require.ErrorIs(t, err, context.Canceled)
	mockPR.AssertNumberOfCalls(t, "Get", 1)
}

// The replan comment and the archive download read the PR through the retry
// too.
func TestPullRequestReadersRetry(t *testing.T) {
	flaky := func(t *testing.T, number int, pr *github.PullRequest) *githubMocks.MockPullRequestsServices {
		mockPR := githubMocks.NewMockPullRequestsServices(t)
		mockPR.On("Get", mock.Anything, "owner", "repo", number).Return(nil, ghResponse(http.StatusServiceUnavailable), errors.New("unavailable")).Once()
		mockPR.On("Get", mock.Anything, "owner", "repo", number).Return(pr, ghResponse(http.StatusOK), nil).Once()
		return mockPR
	}

	t.Run("replan comment", func(t *testing.T) {
		mockPR := flaky(t, 9, &github.PullRequest{Number: github.Ptr(9), Head: &github.PullRequestBranch{SHA: github.Ptr("abc")}})
		c := &Client{
			cfg:          config.ServerConfig{ReplanCommentMessage: "kubechecks again"},
			googleClient: &GClient{PullRequests: mockPR},
			readRetry:    fastRetry,
		}
		body := `{"action":"created","issue":{"number":9,"pull_request":{"url":"x"}},"comment":{"body":"kubechecks again"},"repository":{"name":"repo","owner":{"login":"owner"}}}`
		pr, err := parseHook(t, c, "issue_comment", body)
		require.NoError(t, err)
		assert.Equal(t, 9, pr.CheckID)
	})

	t.Run("archive download", func(t *testing.T) {
		mockPR := flaky(t, 7, &github.PullRequest{
			Head:           &github.PullRequestBranch{SHA: github.Ptr("abc")},
			MergeCommitSHA: github.Ptr("merge"),
			Mergeable:      github.Ptr(true),
		})
		c := &Client{googleClient: &GClient{PullRequests: mockPR}, readRetry: fastRetry, archiveRetry: fastRetry}
		pr := readPR
		pr.SHA = "abc"
		url, err := c.DownloadArchive(context.Background(), pr)
		require.NoError(t, err)
		assert.Equal(t, "https://api.github.com/repos/owner/repo/zipball/merge", url)
	})
}
