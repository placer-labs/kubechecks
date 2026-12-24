package gitlab_client

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	gitlabMocks "github.com/zapier/kubechecks/mocks/gitlab_client/mocks"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/vcs"
	gitlab "gitlab.com/gitlab-org/api/client-go"
)

func TestCustomGitURLParsing(t *testing.T) {
	testcases := []struct {
		giturl, expected string
	}{
		{
			// subproject
			giturl:   "git@gitlab.com:zapier/project.git",
			expected: "zapier/project",
		},
		{
			// subproject
			giturl:   "git@gitlab.com:zapier/subteam/project.git",
			expected: "zapier/subteam/project",
		},
		{
			giturl:   "https://gitlab.com/zapier/argo-cd-configs.git",
			expected: "zapier/argo-cd-configs",
		},
		{
			// custom domain
			giturl:   "git@git.mycompany.com:k8s/namespaces/security",
			expected: "k8s/namespaces/security",
		},
	}

	for _, tc := range testcases {
		t.Run(tc.giturl, func(t *testing.T) {
			actual, err := parseRepoName(tc.giturl)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, actual)
		})
	}
}

func TestClient_GetHookByUrl(t *testing.T) {
	type fields struct {
		c        *GLClient
		cfg      config.ServerConfig
		username string
		email    string
	}
	type args struct {
		ctx        context.Context
		repoName   string
		webhookUrl string
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    *vcs.WebHookConfig
		wantErr assert.ErrorAssertionFunc
	}{
		{
			name: "normal ok",
			fields: fields{
				c: MockGitLabProjects("ListProjectHooks",
					[]any{
						[]*gitlab.ProjectHook{
							{
								URL:                 "https://dummywebhooks.local",
								MergeRequestsEvents: true,
								NoteEvents:          true,
							},
						},
						&gitlab.Response{
							Response: &http.Response{StatusCode: http.StatusOK},
						},
						nil,
					}),
				cfg:      config.ServerConfig{},
				username: "",
				email:    "",
			},
			args: args{
				ctx:        context.TODO(),
				repoName:   "test",
				webhookUrl: "https://dummywebhooks.local",
			},
			want: &vcs.WebHookConfig{
				Url:    "https://dummywebhooks.local",
				Events: []string{"merge_request", "note"},
			},
			wantErr: assert.NoError,
		},
		{
			name: "gl client err",
			fields: fields{
				c: MockGitLabProjects("ListProjectHooks",
					[]any{
						nil,
						&gitlab.Response{
							Response: &http.Response{StatusCode: http.StatusInternalServerError},
						},
						fmt.Errorf("dummy error"),
					}),
				cfg:      config.ServerConfig{},
				username: "",
				email:    "",
			},
			args: args{
				ctx:        context.TODO(),
				repoName:   "test",
				webhookUrl: "https://dummywebhooks.local",
			},
			want:    nil,
			wantErr: assert.Error,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{
				c:        tt.fields.c,
				cfg:      tt.fields.cfg,
				username: tt.fields.username,
				email:    tt.fields.email,
			}
			got, err := c.GetHookByUrl(tt.args.ctx, tt.args.repoName, tt.args.webhookUrl)
			if !tt.wantErr(t, err, fmt.Sprintf("GetHookByUrl(%v, %v, %v)", tt.args.ctx, tt.args.repoName, tt.args.webhookUrl)) {
				return
			}
			assert.Equalf(t, tt.want, got, "GetHookByUrl(%v, %v, %v)", tt.args.ctx, tt.args.repoName, tt.args.webhookUrl)
		})
	}
}

// MockGitLabProjects is a generic function to mock Gitlab MergeRequest client methods
func MockGitLabProjects(methodName string, returns []any) *GLClient {
	mockClient := new(gitlabMocks.MockProjectsServices)
	mockClient.On(methodName, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(returns...)

	return &GLClient{
		Projects: mockClient,
	}
}

func TestClient_CreateHook(t *testing.T) {
	type fields struct {
		c        *GLClient
		cfg      config.ServerConfig
		username string
		email    string
	}
	type args struct {
		ctx           context.Context
		repoName      string
		webhookUrl    string
		webhookSecret string
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		wantErr assert.ErrorAssertionFunc
	}{
		{
			name: "normal ok",
			fields: fields{
				c: MockGitLabProjects("AddProjectHook",
					[]any{
						&gitlab.ProjectHook{
							URL:                 "https://dummywebhooks.local",
							MergeRequestsEvents: true,
							NoteEvents:          true,
						},
						&gitlab.Response{Response: &http.Response{StatusCode: http.StatusOK}},
						nil,
					}),
				cfg:      config.ServerConfig{},
				username: "",
				email:    "",
			},
			args: args{
				ctx:           context.TODO(),
				repoName:      "main",
				webhookUrl:    "https://dummywebhooks.local",
				webhookSecret: "",
			},
			wantErr: assert.NoError,
		},
		{
			name: "gitlab error",
			fields: fields{
				c: MockGitLabProjects("AddProjectHook",
					[]any{
						nil,
						&gitlab.Response{Response: &http.Response{StatusCode: http.StatusInternalServerError}},
						fmt.Errorf("dummy error"),
					}),
				cfg:      config.ServerConfig{},
				username: "",
				email:    "",
			},
			args: args{
				ctx:           context.TODO(),
				repoName:      "main",
				webhookUrl:    "https://dummywebhooks.local",
				webhookSecret: "",
			},
			wantErr: assert.Error,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{
				c:        tt.fields.c,
				cfg:      tt.fields.cfg,
				username: tt.fields.username,
				email:    tt.fields.email,
			}
			tt.wantErr(t, c.CreateHook(tt.args.ctx, tt.args.repoName, tt.args.webhookUrl, tt.args.webhookSecret), fmt.Sprintf("CreateHook(%v, %v, %v, %v)", tt.args.ctx, tt.args.repoName, tt.args.webhookUrl, tt.args.webhookSecret))
		})
	}
}

func TestClient_SimpleGetters(t *testing.T) {
	c := &Client{
		cfg:      config.ServerConfig{},
		username: "test-user",
		email:    "test@example.com",
	}

	assert.Equal(t, "test-user", c.Username())
	assert.Equal(t, "test@example.com", c.Email())
	assert.Equal(t, "test-user", c.CloneUsername())
	assert.Equal(t, "gitlab", c.GetName())
}

func TestClient_VerifyHook(t *testing.T) {
	tests := []struct {
		name        string
		secret      string
		headerToken string
		wantErr     bool
		errMsg      string
	}{
		{
			name:        "valid secret",
			secret:      "my-secret",
			headerToken: "my-secret",
			wantErr:     false,
		},
		{
			name:        "invalid secret",
			secret:      "my-secret",
			headerToken: "wrong-secret",
			wantErr:     true,
			errMsg:      "invalid secret",
		},
		{
			name:        "no secret configured",
			secret:      "",
			headerToken: "any-token",
			wantErr:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{}
			req := &http.Request{
				Header: http.Header{
					GitlabTokenHeader: []string{tt.headerToken},
				},
				Body: io.NopCloser(strings.NewReader("test body")),
			}

			body, err := c.VerifyHook(req, tt.secret)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errMsg)
			} else {
				require.NoError(t, err)
				assert.Equal(t, "test body", string(body))
			}
		})
	}
}

// Note: buildRepoFromEvent and buildRepoFromComment use complex GitLab SDK structs
// that have embedded anonymous structs which are difficult to mock properly.
// These functions are best tested via integration tests or by testing ParseHook
// which calls them internally.

func TestClient_checkMRReadiness(t *testing.T) {
	tests := []struct {
		name               string
		projectID          any
		mrIID              int
		httpStatusCode     int
		expectedStatus     MRReadinessStatus
		expectedDetailed   string
		expectedReasonPart string // substring to check in reason
	}{
		{
			name:               "MR is ready - HTTP 200",
			projectID:          "test-org/test-repo",
			mrIID:              123,
			httpStatusCode:     http.StatusOK,
			expectedStatus:     mrReady,
			expectedDetailed:   "mergeable",
			expectedReasonPart: "HTTP 200",
		},
		{
			name:               "MR has conflicts - HTTP 400",
			projectID:          "test-org/test-repo",
			mrIID:              123,
			httpStatusCode:     http.StatusBadRequest,
			expectedStatus:     mrFailed,
			expectedDetailed:   "not_mergeable",
			expectedReasonPart: "HTTP 400",
		},
		{
			name:               "Merge ref not ready - HTTP 404",
			projectID:          "test-org/test-repo",
			mrIID:              123,
			httpStatusCode:     http.StatusNotFound,
			expectedStatus:     mrTransient,
			expectedDetailed:   "merge_ref_not_ready",
			expectedReasonPart: "HTTP 404",
		},
		{
			name:               "Rate limited - HTTP 429",
			projectID:          "test-org/test-repo",
			mrIID:              123,
			httpStatusCode:     http.StatusTooManyRequests,
			expectedStatus:     mrTransient,
			expectedDetailed:   "rate_limited",
			expectedReasonPart: "HTTP 429",
		},
		{
			name:               "Other HTTP error - HTTP 500",
			projectID:          "test-org/test-repo",
			mrIID:              123,
			httpStatusCode:     http.StatusInternalServerError,
			expectedStatus:     mrFailed,
			expectedDetailed:   "http_500",
			expectedReasonPart: "HTTP 500",
		},
		{
			name:               "Project ID with slashes gets encoded",
			projectID:          "org/subteam/project",
			mrIID:              456,
			httpStatusCode:     http.StatusOK,
			expectedStatus:     mrReady,
			expectedDetailed:   "mergeable",
			expectedReasonPart: "HTTP 200",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a test HTTP server that returns the desired status code
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Verify the request path (note: URL path is decoded by the HTTP server)
				expectedPath := fmt.Sprintf("/api/v4/projects/%s/merge_requests/%d/merge_ref",
					fmt.Sprintf("%v", tt.projectID),
					tt.mrIID)

				assert.Equal(t, expectedPath, r.URL.Path, "Request path should match expected format")
				assert.Equal(t, "GET", r.Method, "Request method should be GET")

				// Return the configured status code
				w.WriteHeader(tt.httpStatusCode)
				if tt.httpStatusCode == http.StatusOK {
					// Return a minimal valid response for 200 OK
					_, _ = w.Write([]byte(`{"commit_id":"abc123"}`))
				}
			})

			server := httptest.NewServer(handler)
			defer server.Close()

			// Create a GitLab client pointing to the test server
			// no retries: the 5xx cases would otherwise back off for seconds each
			glClient, err := gitlab.NewClient("test-token", gitlab.WithBaseURL(server.URL+"/api/v4"), gitlab.WithCustomRetryMax(0))
			require.NoError(t, err, "Failed to create GitLab client")

			// Wrap in our Client struct
			client := &Client{
				c: &GLClient{
					Client: glClient,
				},
				cfg: config.ServerConfig{},
			}

			// Call checkMRReadiness
			ctx := context.Background()
			result := client.checkMRReadiness(ctx, tt.projectID, tt.mrIID)

			// Verify results
			assert.Equal(t, tt.expectedStatus, result.Status, "Status should match")
			assert.Equal(t, tt.expectedDetailed, result.DetailedStatus, "Detailed status should match")
			assert.Contains(t, result.Reason, tt.expectedReasonPart, "Reason should contain expected substring")
		})
	}
}

// Note: ParseHook testing requires actual GitLab webhook JSON payloads
// and is best tested via integration tests with real webhook data.

// MockMergeRequestsService is a simple mock for testing
type MockMergeRequestsService struct {
	mock.Mock
}

func (m *MockMergeRequestsService) GetMergeRequestDiffVersions(pid any, mergeRequest int64, opt *gitlab.GetMergeRequestDiffVersionsOptions, options ...gitlab.RequestOptionFunc) ([]*gitlab.MergeRequestDiffVersion, *gitlab.Response, error) {
	args := m.Called(pid, mergeRequest, opt, options)
	if args.Get(0) == nil {
		return nil, args.Get(1).(*gitlab.Response), args.Error(2)
	}
	return args.Get(0).([]*gitlab.MergeRequestDiffVersion), args.Get(1).(*gitlab.Response), args.Error(2)
}

func (m *MockMergeRequestsService) ListMergeRequestDiffs(pid any, mergeRequest int64, opt *gitlab.ListMergeRequestDiffsOptions, options ...gitlab.RequestOptionFunc) ([]*gitlab.MergeRequestDiff, *gitlab.Response, error) {
	args := m.Called(pid, mergeRequest, opt, options)
	if args.Get(0) == nil {
		return nil, args.Get(1).(*gitlab.Response), args.Error(2)
	}
	return args.Get(0).([]*gitlab.MergeRequestDiff), args.Get(1).(*gitlab.Response), args.Error(2)
}

func (m *MockMergeRequestsService) UpdateMergeRequest(pid any, mergeRequest int64, opt *gitlab.UpdateMergeRequestOptions, options ...gitlab.RequestOptionFunc) (*gitlab.MergeRequest, *gitlab.Response, error) {
	args := m.Called(pid, mergeRequest, opt, options)
	if args.Get(0) == nil {
		return nil, args.Get(1).(*gitlab.Response), args.Error(2)
	}
	return args.Get(0).(*gitlab.MergeRequest), args.Get(1).(*gitlab.Response), args.Error(2)
}

func (m *MockMergeRequestsService) ListProjectMergeRequests(pid any, opt *gitlab.ListProjectMergeRequestsOptions, options ...gitlab.RequestOptionFunc) ([]*gitlab.BasicMergeRequest, *gitlab.Response, error) {
	args := m.Called(pid, opt, options)
	if args.Get(0) == nil {
		return nil, args.Get(1).(*gitlab.Response), args.Error(2)
	}
	return args.Get(0).([]*gitlab.BasicMergeRequest), args.Get(1).(*gitlab.Response), args.Error(2)
}

func (m *MockMergeRequestsService) GetMergeRequest(pid any, mergeRequest int64, opt *gitlab.GetMergeRequestsOptions, options ...gitlab.RequestOptionFunc) (*gitlab.MergeRequest, *gitlab.Response, error) {
	args := m.Called(pid, mergeRequest, opt, options)
	if args.Get(0) == nil {
		return nil, args.Get(1).(*gitlab.Response), args.Error(2)
	}
	return args.Get(0).(*gitlab.MergeRequest), args.Get(1).(*gitlab.Response), args.Error(2)
}

func TestClient_GetPullRequestFiles(t *testing.T) {
	// Mock the MergeRequests service
	mockMR := new(MockMergeRequestsService)
	mockMR.On("ListMergeRequestDiffs",
		mock.Anything,
		mock.Anything,
		mock.Anything,
		mock.Anything).Return(
		[]*gitlab.MergeRequestDiff{
			{
				OldPath: "old-file.txt",
				NewPath: "new-file.txt",
			},
			{
				OldPath: "deleted-file.txt",
				NewPath: "/dev/null",
			},
			{
				OldPath: "/dev/null",
				NewPath: "added-file.txt",
			},
		},
		&gitlab.Response{},
		nil,
	)

	c := &Client{
		c: &GLClient{
			MergeRequests: mockMR,
		},
		cfg:      config.ServerConfig{},
		username: "test-user",
		email:    "test@example.com",
	}

	pr := vcs.PullRequest{
		FullName: "test/repo",
		CheckID:  123,
	}

	files, err := c.GetPullRequestFiles(context.Background(), pr)
	require.NoError(t, err)
	assert.Contains(t, files, "new-file.txt")
	assert.Contains(t, files, "deleted-file.txt")
	assert.Contains(t, files, "added-file.txt")
	assert.NotContains(t, files, "/dev/null")
}

func TestClient_LoadHook(t *testing.T) {
	tests := []struct {
		name    string
		id      string
		wantErr bool
	}{
		{
			name:    "invalid format - missing !",
			id:      "org/repo/123",
			wantErr: true,
		},
		{
			name:    "invalid format - invalid number",
			id:      "org/repo!abc",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{
				c:        &GLClient{},
				cfg:      config.ServerConfig{},
				username: "test-user",
				email:    "test@example.com",
			}

			_, err := c.LoadHook(context.Background(), tt.id)
			if tt.wantErr {
				assert.Error(t, err)
			}
		})
	}
}

func TestCreateGitlabClient_NoToken(t *testing.T) {
	_, err := CreateGitlabClient(context.Background(), config.ServerConfig{
		VcsToken: "",
	})
	assert.Equal(t, ErrNoToken, err)
}

func parseGitlabHook(t *testing.T, c *Client, eventType, body string) (vcs.PullRequest, error) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/hook", strings.NewReader(body))
	req.Header.Set("X-Gitlab-Event", eventType)
	return c.ParseHook(context.Background(), req, []byte(body))
}

const forkMergeEvent = `{"object_kind":"merge_request","event_type":"merge_request",
	"project":{"id":1,"name":"repo","path_with_namespace":"upstream/repo","git_http_url":"https://gitlab.com/upstream/repo.git","default_branch":"main"},
	"object_attributes":{"iid":12,"action":"open","source_branch":"main","target_branch":"main","source_project_id":2,"target_project_id":1,
		"last_commit":{"id":"forksha"}}}`

func TestParseHook_ForkMergeRequestTargetsTargetProject(t *testing.T) {
	_, err := parseGitlabHook(t, &Client{}, "Merge Request Hook", forkMergeEvent)
	require.ErrorIs(t, err, vcs.ErrInvalidType, "fork merge requests are ignored unless allowed")

	pr, err := parseGitlabHook(t, &Client{cfg: config.ServerConfig{AllowForkPullRequests: true}}, "Merge Request Hook", forkMergeEvent)
	require.NoError(t, err)

	assert.Equal(t, "upstream/repo", pr.FullName)
	assert.Equal(t, "https://gitlab.com/upstream/repo.git", pr.CloneURL)
	assert.Equal(t, "main", pr.BaseRef)
	assert.Equal(t, "forksha", pr.HeadRef)
	assert.Equal(t, "forksha", pr.SHA)
	assert.Equal(t, 12, pr.CheckID)
}

func TestParseHook_SameProjectMergeRequestKeepsBranch(t *testing.T) {
	body := strings.Replace(forkMergeEvent, `"source_project_id":2`, `"source_project_id":1`, 1)
	body = strings.Replace(body, `"source_branch":"main"`, `"source_branch":"feature"`, 1)

	pr, err := parseGitlabHook(t, &Client{}, "Merge Request Hook", body)
	require.NoError(t, err)

	assert.Equal(t, "feature", pr.HeadRef)
	assert.Equal(t, "forksha", pr.SHA)
}

func TestParseHook_ForkMergeRequestCommentIsGated(t *testing.T) {
	body := `{"object_kind":"note","event_type":"note",
		"project":{"id":1,"name":"repo","path_with_namespace":"upstream/repo","git_http_url":"https://gitlab.com/upstream/repo.git","default_branch":"main"},
		"object_attributes":{"note":"kubechecks again","noteable_type":"MergeRequest","action":"create"},
		"merge_request":{"iid":12,"source_branch":"patch-1","target_branch":"main","source_project_id":2,"target_project_id":1,"last_commit":{"id":"forksha"}}}`
	cfg := config.ServerConfig{ReplanCommentMessage: "kubechecks again"}

	_, err := parseGitlabHook(t, &Client{cfg: cfg}, "Note Hook", body)
	require.ErrorIs(t, err, vcs.ErrInvalidType)

	cfg.AllowForkPullRequests = true
	pr, err := parseGitlabHook(t, &Client{cfg: cfg}, "Note Hook", body)
	require.NoError(t, err)

	assert.Equal(t, "https://gitlab.com/upstream/repo.git", pr.CloneURL)
	assert.Equal(t, "forksha", pr.HeadRef)
}

func TestClient_LoadHook_ForkUsesHeadSHA(t *testing.T) {
	projects := new(gitlabMocks.MockProjectsServices)
	projects.On("GetProject", "upstream/repo", mock.Anything, mock.Anything).Return(&gitlab.Project{
		Name:              "repo",
		PathWithNamespace: "upstream/repo",
		HTTPURLToRepo:     "https://gitlab.com/upstream/repo.git",
		DefaultBranch:     "main",
	}, &gitlab.Response{}, nil)

	mrs := new(MockMergeRequestsService)
	mrs.On("GetMergeRequest", "upstream/repo", int64(12), mock.Anything, mock.Anything).Return(&gitlab.MergeRequest{
		IID:             12,
		SourceBranch:    "main",
		TargetBranch:    "main",
		SourceProjectID: 2,
		TargetProjectID: 1,
		SHA:             "forksha",
	}, &gitlab.Response{}, nil)

	c := &Client{c: &GLClient{Projects: projects, MergeRequests: mrs}}
	pr, err := c.LoadHook(context.Background(), "upstream/repo!12")
	require.NoError(t, err)

	assert.Equal(t, "https://gitlab.com/upstream/repo.git", pr.CloneURL)
	assert.Equal(t, "main", pr.BaseRef)
	assert.Equal(t, "forksha", pr.HeadRef)
	assert.Equal(t, "forksha", pr.SHA)
}

// Webhook bodies past the size cap are refused instead of read into memory.
func TestVerifyHookCapsBodySize(t *testing.T) {
	c := &Client{}
	body := io.LimitReader(zeroReader{}, vcs.MaxWebhookPayloadBytes+1)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/hooks/gitlab/project", body)
	_, err := c.VerifyHook(req, "")
	var tooLarge *http.MaxBytesError
	assert.ErrorAs(t, err, &tooLarge)
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// The MR page is kept, so the report note can be linked from the status.
func TestBuildRepoKeepsTheMRPage(t *testing.T) {
	c := &Client{}
	const page = "https://gitlab.com/org/repo/-/merge_requests/1"

	var event gitlab.MergeEvent
	event.ObjectAttributes.URL = page
	assert.Equal(t, page, c.buildRepoFromEvent(&event).URL)

	var comment gitlab.MergeCommentEvent
	comment.MergeRequest.URL = page
	assert.Equal(t, page, c.buildRepoFromComment(&comment).URL)
}

// Adding the filter label checks the MR right away; other label changes, and
// removing the filter label, don't.
func TestParseHook_FilterLabel(t *testing.T) {
	update := func(changes string) string {
		return `{"object_kind":"merge_request","event_type":"merge_request",
	"project":{"id":1,"name":"repo","path_with_namespace":"group/repo","git_http_url":"https://gitlab.com/group/repo.git","default_branch":"main"},
	"object_attributes":{"iid":12,"action":"update","state":"opened","source_branch":"feature","target_branch":"main","source_project_id":1,"target_project_id":1,
		"last_commit":{"id":"sha1"}},
	"labels":[{"title":"kubechecks:prod"}],
	"changes":` + changes + `}`
	}
	labels := func(previous, current string) string {
		return `{"labels":{"previous":[` + previous + `],"current":[` + current + `]}}`
	}
	const (
		prod    = `{"title":"kubechecks:prod"}`
		staging = `{"title":"kubechecks:staging"}`
		bug     = `{"title":"bug"}`
	)
	for name, tc := range map[string]struct {
		body, filter string
		handled      bool
	}{
		"filter label added":         {update(labels(bug, bug+","+prod)), "prod", true},
		"filter label added first":   {update(labels("", prod)), "prod", true},
		"other filter label added":   {update(labels("", staging)), "prod", false},
		"unrelated label added":      {update(labels(prod, prod+","+bug)), "prod", false},
		"filter label removed":       {update(labels(prod, "")), "prod", false},
		"label added, no filter":     {update(labels("", `{"title":"kubechecks:"}`)), "", false},
		"title changed":              {update(`{"title":{"previous":"a","current":"b"}}`), "prod", false},
		"no label change, no oldrev": {update(`{}`), "prod", false},
		"filter label on closed MR":  {strings.Replace(update(labels("", prod)), `"state":"opened"`, `"state":"closed"`, 1), "prod", false},
	} {
		t.Run(name, func(t *testing.T) {
			c := &Client{cfg: config.ServerConfig{LabelFilter: tc.filter}}
			pr, err := parseGitlabHook(t, c, "Merge Request Hook", tc.body)
			if !tc.handled {
				assert.ErrorIs(t, err, vcs.ErrInvalidType)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 12, pr.CheckID)
			assert.Equal(t, "sha1", pr.SHA)
			assert.Equal(t, vcs.TriggerLabel, pr.Trigger)
		})
	}

	// A push is not a label trigger, even when it comes with the label.
	push := strings.Replace(update(labels("", prod)), `"action":"update",`, `"action":"update","oldrev":"sha0",`, 1)
	pr, err := parseGitlabHook(t, &Client{cfg: config.ServerConfig{LabelFilter: "prod"}}, "Merge Request Hook", push)
	require.NoError(t, err)
	assert.Equal(t, vcs.TriggerOther, pr.Trigger)

	opened := strings.Replace(update(`{}`), `"action":"update",`, `"action":"open",`, 1)
	pr, err = parseGitlabHook(t, &Client{cfg: config.ServerConfig{LabelFilter: "prod"}}, "Merge Request Hook", opened)
	require.NoError(t, err)
	assert.Equal(t, vcs.TriggerOpened, pr.Trigger)
}

// A renamed file is reported under both names, so the app that lost it is
// checked too.
func TestClient_GetPullRequestFiles_Renames(t *testing.T) {
	mockMR := new(MockMergeRequestsService)
	mockMR.On("ListMergeRequestDiffs", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(
		[]*gitlab.MergeRequestDiff{
			{OldPath: "apps/a/values.yaml", NewPath: "apps/b/values.yaml", RenamedFile: true},
			{OldPath: "apps/c/x.yaml", NewPath: "apps/c/x.yaml"},
			{OldPath: "apps/c/x.yaml", NewPath: "apps/d/x.yaml", RenamedFile: true},
			{OldPath: "apps/e/gone.yaml", NewPath: "apps/e/gone.yaml", DeletedFile: true},
		},
		&gitlab.Response{}, nil,
	)
	c := &Client{c: &GLClient{MergeRequests: mockMR}}

	files, err := c.GetPullRequestFiles(context.Background(), vcs.PullRequest{FullName: "test/repo", CheckID: 1})
	require.NoError(t, err)
	assert.Equal(t, []string{"apps/b/values.yaml", "apps/a/values.yaml", "apps/c/x.yaml", "apps/d/x.yaml", "apps/e/gone.yaml"}, files)
}

func noteEvent(note, state string) string {
	return fmt.Sprintf(`{"object_kind":"note","event_type":"note",
		"project":{"id":1,"name":"repo","path_with_namespace":"group/repo","git_http_url":"https://gitlab.com/group/repo.git","default_branch":"main"},
		"object_attributes":{"note":%q,"noteable_type":"MergeRequest","action":"create"},
		"merge_request":{"iid":12,"state":%q,"source_branch":"patch-1","target_branch":"main","source_project_id":1,"target_project_id":1,"last_commit":{"id":"sha"}}}`, note, state)
}

// The replan comment is matched as on GitHub: case-insensitively and
// ignoring surrounding space, on open merge requests only.
func TestParseHook_ReplanComment(t *testing.T) {
	c := &Client{cfg: config.ServerConfig{ReplanCommentMessage: "Kubechecks Again"}}
	for name, tc := range map[string]struct {
		note, state string
		handled     bool
	}{
		"exact":          {"Kubechecks Again", "opened", true},
		"other case":     {"kubechecks again", "opened", true},
		"surrounding ws": {"  kubechecks again\n", "opened", true},
		"other text":     {"kubechecks again please", "opened", false},
		"closed":         {"kubechecks again", "closed", false},
		"merged":         {"kubechecks again", "merged", false},
	} {
		t.Run(name, func(t *testing.T) {
			pr, err := parseGitlabHook(t, c, "Note Hook", noteEvent(tc.note, tc.state))
			if !tc.handled {
				require.ErrorIs(t, err, vcs.ErrInvalidType)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 12, pr.CheckID)
		})
	}
}

// The hook is found on any page of the project's hooks.
func TestClient_GetHookByUrl_Paginated(t *testing.T) {
	projects := new(gitlabMocks.MockProjectsServices)
	projects.On("ListProjectHooks", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(
		[]*gitlab.ProjectHook{{URL: "https://other.local"}},
		&gitlab.Response{Response: &http.Response{StatusCode: http.StatusOK}, NextPage: 2}, nil,
	).Once()
	projects.On("ListProjectHooks", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(
		[]*gitlab.ProjectHook{{URL: "https://kubechecks.local", MergeRequestsEvents: true}},
		&gitlab.Response{Response: &http.Response{StatusCode: http.StatusOK}}, nil,
	).Once()
	c := &Client{c: &GLClient{Projects: projects}}

	hook, err := c.GetHookByUrl(context.Background(), "https://gitlab.com/group/repo.git", "https://kubechecks.local")
	require.NoError(t, err)
	assert.Equal(t, "https://kubechecks.local", hook.Url)
}
