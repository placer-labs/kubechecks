package github_client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	githubMocks "github.com/zapier/kubechecks/mocks/github_client/mocks"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/vcs"
)

const hookPullRequest = `{"number":9,"head":{"ref":"feature","sha":"abc","repo":{"name":"repo","full_name":"owner/repo","owner":{"login":"owner"}}},"base":{"ref":"main","repo":{"name":"repo","full_name":"owner/repo","owner":{"login":"owner"}}}}`

func parseHook(t *testing.T, c *Client, event, body string) (vcs.PullRequest, error) {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/hooks", strings.NewReader(body))
	r.Header.Set("X-GitHub-Event", event)
	return c.ParseHook(context.Background(), r, []byte(body))
}

func TestParseHook_PullRequestActions(t *testing.T) {
	for name, tc := range map[string]struct {
		body    string
		handled bool
	}{
		"opened":            {`{"action":"opened","pull_request":` + hookPullRequest + `}`, true},
		"synchronize":       {`{"action":"synchronize","pull_request":` + hookPullRequest + `}`, true},
		"reopened":          {`{"action":"reopened","pull_request":` + hookPullRequest + `}`, true},
		"base changed":      {`{"action":"edited","changes":{"base":{"ref":{"from":"develop"}}},"pull_request":` + hookPullRequest + `}`, true},
		"title edited":      {`{"action":"edited","changes":{"title":{"from":"old"}},"pull_request":` + hookPullRequest + `}`, false},
		"body edited":       {`{"action":"edited","changes":{"body":{"from":"old"}},"pull_request":` + hookPullRequest + `}`, false},
		"edited no changes": {`{"action":"edited","pull_request":` + hookPullRequest + `}`, false},
		"closed":            {`{"action":"closed","pull_request":` + hookPullRequest + `}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			pr, err := parseHook(t, &Client{}, "pull_request", tc.body)
			if !tc.handled {
				assert.ErrorIs(t, err, vcs.ErrInvalidType)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 9, pr.CheckID)
			assert.Equal(t, "abc", pr.SHA)
		})
	}
}

func TestParseHook_IssueComment(t *testing.T) {
	const pullRequestIssue = `{"number":9,"pull_request":{"url":"https://api.github.com/repos/owner/repo/pulls/9"}}`
	const plainIssue = `{"number":9}`
	repo := `"repository":{"name":"repo","owner":{"login":"owner"}}`

	for name, tc := range map[string]struct {
		body    string
		handled bool
	}{
		"replan on a PR":         {`{"action":"created","issue":` + pullRequestIssue + `,"comment":{"body":"kubechecks again"},` + repo + `}`, true},
		"replan with whitespace": {`{"action":"created","issue":` + pullRequestIssue + `,"comment":{"body":"  Kubechecks Again\r\n"},` + repo + `}`, true},
		"replan on an issue":     {`{"action":"created","issue":` + plainIssue + `,"comment":{"body":"kubechecks again"},` + repo + `}`, false},
		"other comment":          {`{"action":"created","issue":` + pullRequestIssue + `,"comment":{"body":"lgtm"},` + repo + `}`, false},
		"edited comment":         {`{"action":"edited","issue":` + pullRequestIssue + `,"comment":{"body":"kubechecks again"},` + repo + `}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			mockPR := githubMocks.NewMockPullRequestsServices(t)
			if tc.handled {
				mockPR.On("Get", mock.Anything, "owner", "repo", 9).Return(&github.PullRequest{
					Number: new(9),
					Head: &github.PullRequestBranch{
						SHA:  new("abc"),
						Repo: &github.Repository{Owner: &github.User{Login: new("owner")}},
					},
				}, nil, nil).Once()
			}
			c := &Client{
				cfg:          config.ServerConfig{ReplanCommentMessage: "kubechecks again"},
				googleClient: &GClient{PullRequests: mockPR},
			}

			pr, err := parseHook(t, c, "issue_comment", tc.body)
			if !tc.handled {
				assert.ErrorIs(t, err, vcs.ErrInvalidType)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 9, pr.CheckID)
		})
	}
}

// Webhook bodies past the size cap are refused instead of read into memory.
func TestVerifyHookCapsBodySize(t *testing.T) {
	c := &Client{}
	for _, secret := range []string{"", "s3cret"} {
		body := io.LimitReader(zeroReader{}, vcs.MaxWebhookPayloadBytes+1)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/hooks/github/project", body)
		req.Header.Set("Content-Type", "application/json")
		_, err := c.VerifyHook(req, secret)
		var tooLarge *http.MaxBytesError
		assert.ErrorAs(t, err, &tooLarge, "secret %q", secret)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// Adding the filter label checks the PR right away; other labels, and
// removing the filter label, don't.
func TestParseHook_FilterLabel(t *testing.T) {
	openPR := strings.Replace(hookPullRequest, `{"number":9,`, `{"number":9,"state":"open",`, 1)
	closedPR := strings.Replace(hookPullRequest, `{"number":9,`, `{"number":9,"state":"closed",`, 1)
	labeledPR := func(action, label, pr string) string {
		return `{"action":"` + action + `","label":{"name":"` + label + `"},"pull_request":` + pr + `}`
	}
	labeled := func(action, label string) string { return labeledPR(action, label, openPR) }
	for name, tc := range map[string]struct {
		body, filter string
		handled      bool
	}{
		"filter label added":        {labeled("labeled", "kubechecks:prod"), "prod", true},
		"other filter label added":  {labeled("labeled", "kubechecks:staging"), "prod", false},
		"unrelated label added":     {labeled("labeled", "bug"), "prod", false},
		"bare filter value added":   {labeled("labeled", "prod"), "prod", false},
		"label added, no filter":    {labeled("labeled", "kubechecks:"), "", false},
		"filter label removed":      {labeled("unlabeled", "kubechecks:prod"), "prod", false},
		"filter label on closed PR": {labeledPR("labeled", "kubechecks:prod", closedPR), "prod", false},
	} {
		t.Run(name, func(t *testing.T) {
			c := &Client{cfg: config.ServerConfig{LabelFilter: tc.filter}}
			pr, err := parseHook(t, c, "pull_request", tc.body)
			if !tc.handled {
				assert.ErrorIs(t, err, vcs.ErrInvalidType)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 9, pr.CheckID)
			assert.Equal(t, "abc", pr.SHA)
			assert.Equal(t, vcs.TriggerLabel, pr.Trigger)
		})
	}

	for action, want := range map[string]vcs.Trigger{"opened": vcs.TriggerOpened, "reopened": vcs.TriggerOpened, "synchronize": vcs.TriggerOther} {
		pr, err := parseHook(t, &Client{cfg: config.ServerConfig{LabelFilter: "prod"}}, "pull_request", `{"action":"`+action+`","pull_request":`+openPR+`}`)
		require.NoError(t, err)
		assert.Equal(t, want, pr.Trigger, action)
	}
}
