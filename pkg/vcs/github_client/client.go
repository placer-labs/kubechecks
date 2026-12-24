package github_client

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bradleyfalzon/ghinstallation/v2"
	giturls "github.com/chainguard-dev/git-urls"
	"github.com/google/go-github/v93/github"
	"github.com/pkg/errors"
	"github.com/rs/zerolog/log"
	"github.com/shurcooL/githubv4"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"golang.org/x/oauth2"

	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/vcs"
)

var tracer = otel.Tracer("pkg/vcs/github_client")

// installationTokenSource fetches a fresh installation token. Implemented by
// *ghinstallation.Transport in production; stubbed in tests to exercise the App auth
// branch of GetAuthHeaders without spinning up a real JWT signer.
type installationTokenSource interface {
	Token(ctx context.Context) (string, error)
}

type Client struct {
	shurcoolClient *githubv4.Client
	googleClient   *GClient
	cfg            config.ServerConfig
	// apiBaseURL is the REST API root, with a trailing slash, as go-github
	// normalized it. Empty means github.com.
	apiBaseURL string

	// appTokenSource is set when the client is authenticated as a GitHub App. It is used
	// by GetAuthHeaders to fetch a fresh installation token for archive downloads, since
	// the archive downloader uses a separate http.Client and must attach the auth header
	// itself rather than going through the SDK's authenticated transport.
	appTokenSource installationTokenSource

	// archiveRetry overrides retry parameters for DownloadArchive. Zero value uses defaults.
	archiveRetry retryConfig
	// commentRetry does the same for UpdateMessage.
	commentRetry retryConfig
	// statusRetry does the same for CommitStatus.
	statusRetry retryConfig
	// statusTimeout overrides defaultStatusTimeout.
	statusTimeout time.Duration
	// readRetry does the same for reading a pull request.
	readRetry retryConfig
	// webhookReadTimeout overrides defaultWebhookReadTimeout.
	webhookReadTimeout time.Duration

	username, email string
	// loginUnknown is set when the bot's login could not be looked up, so
	// username is a fallback that may not match the comments it posts.
	loginUnknown bool
}

// GClient is a struct that holds the services for the GitHub client
type GClient struct {
	PullRequests PullRequestsServices
	Repositories RepositoriesServices
	Issues       IssuesServices
}

// newAPIClients creates the REST and GraphQL clients. GitHub Enterprise needs
// both the base and upload URLs; otherwise github.com is used.
func newAPIClients(cfg config.ServerConfig, httpClient *http.Client) (*github.Client, *githubv4.Client, error) {
	if cfg.VcsBaseUrl == "" || cfg.VcsUploadUrl == "" {
		rest, err := github.NewClient(github.WithHTTPClient(httpClient))
		if err != nil {
			return nil, nil, errors.Wrap(err, "failed to create github client")
		}
		return rest, githubv4.NewClient(httpClient), nil
	}

	rest, err := github.NewClient(github.WithHTTPClient(httpClient), github.WithEnterpriseURLs(cfg.VcsBaseUrl, cfg.VcsUploadUrl))
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to create github enterprise client")
	}
	return rest, githubv4.NewEnterpriseClient(graphqlURL(rest.BaseURL()), httpClient), nil
}

// graphqlURL derives the GraphQL endpoint from a normalized REST base URL:
// https://HOST/api/v3/ serves GraphQL at https://HOST/api/graphql, and an
// api.HOST base (GHE.com) at https://api.HOST/graphql.
func graphqlURL(restBase string) string {
	if host, ok := strings.CutSuffix(restBase, "api/v3/"); ok {
		return host + "api/graphql"
	}
	return restBase + "graphql"
}

// CreateGithubClient creates a new GitHub client using the auth token provided
func CreateGithubClient(ctx context.Context, cfg config.ServerConfig) (*Client, error) {
	ctx, span := tracer.Start(ctx, "CreateGithubClient")
	defer span.End()

	var (
		err            error
		googleClient   *github.Client
		shurcoolClient *githubv4.Client
	)

	githubClient, appTransport, err := createHttpClient(cfg)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create github http client")
	}

	googleClient, shurcoolClient, err = newAPIClients(cfg, githubClient)
	if err != nil {
		return nil, err
	}

	client := &Client{
		cfg: cfg,
		googleClient: &GClient{
			PullRequests: PullRequestsService{googleClient.PullRequests},
			Repositories: RepositoriesService{googleClient.Repositories},
			Issues:       IssuesService{googleClient.Issues},
		},
		shurcoolClient: shurcoolClient,
		apiBaseURL:     googleClient.BaseURL(),
		username:       cfg.VcsUsername,
		email:          cfg.VcsEmail,
	}
	if appTransport != nil {
		client.appTokenSource = appTransport
	}

	if cfg.IsGithubApp() {
		if client.username == "" {
			login, err := appBotLogin(ctx, cfg)
			if err != nil {
				log.Warn().Err(err).Msg("failed to resolve GitHub App bot login")
			} else {
				client.username = login
			}
		}
	} else if client.username == "" || client.email == "" {
		user, _, err := googleClient.Users.Get(ctx, "")
		if err == nil {
			if user.Login != nil {
				client.username = *user.Login
			}

			if user.Email != nil {
				client.email = *user.Email
			}
		}
	}

	if client.username == "" {
		log.Warn().Msg("could not look up the bot's GitHub login; outdated reports are matched by their marker alone")
		client.username = vcs.DefaultVcsUsername
		client.loginUnknown = true
	}
	if client.email == "" {
		client.email = vcs.DefaultVcsEmail
	}

	return client, nil
}

// appBotLogin returns the login GitHub attributes the App's activity to. Installation
// tokens cannot read /user, so the slug is fetched with an app JWT instead.
func appBotLogin(ctx context.Context, cfg config.ServerConfig) (string, error) {
	appsTransport, err := ghinstallation.NewAppsTransport(otelhttp.NewTransport(http.DefaultTransport), cfg.GithubAppID, []byte(cfg.GithubPrivateKey))
	if err != nil {
		return "", errors.Wrap(err, "failed to create github app jwt transport")
	}

	opts := []github.ClientOptionsFunc{github.WithTransport(appsTransport)}
	if cfg.VcsBaseUrl != "" && cfg.VcsUploadUrl != "" {
		opts = append(opts, github.WithEnterpriseURLs(cfg.VcsBaseUrl, cfg.VcsUploadUrl))
	}
	appsClient, err := github.NewClient(opts...)
	if err != nil {
		return "", errors.Wrap(err, "failed to create github apps client")
	}

	app, _, err := appsClient.Apps.Get(ctx, "")
	if err != nil {
		return "", errors.Wrap(err, "failed to get github app")
	}
	if app.GetSlug() == "" {
		return "", errors.New("github app has no slug")
	}

	return app.GetSlug() + "[bot]", nil
}

// createHttpClient returns the authenticated http.Client used by the go-github SDK.
// For GitHub App auth it also returns the underlying ghinstallation.Transport so callers
// can fetch installation tokens directly (used by GetAuthHeaders for archive downloads).
// For PAT auth the second return value is nil.
func createHttpClient(cfg config.ServerConfig) (*http.Client, *ghinstallation.Transport, error) {
	// Initialize the GitHub client with app key if provided
	if cfg.IsGithubApp() {
		appTransport, err := ghinstallation.New(
			otelhttp.NewTransport(http.DefaultTransport), cfg.GithubAppID, cfg.GithubInstallationID, []byte(cfg.GithubPrivateKey),
		)
		if err != nil {
			return nil, nil, errors.Wrap(err, "failed to create github app transport")
		}
		if cfg.VcsBaseUrl != "" && cfg.VcsUploadUrl != "" {
			enterprise, err := github.NewClient(github.WithEnterpriseURLs(cfg.VcsBaseUrl, cfg.VcsUploadUrl))
			if err != nil {
				return nil, nil, errors.Wrap(err, "failed to parse github enterprise urls")
			}
			appTransport.BaseURL = strings.TrimSuffix(enterprise.BaseURL(), "/")
		}

		return &http.Client{Transport: appTransport}, appTransport, nil
	}

	// Initialize the GitHub client with access token if app key is not provided
	vcsToken := cfg.VcsToken
	if vcsToken != "" {
		log.Debug().Caller().Msgf("Token Length - %d", len(vcsToken))
		ts := oauth2.StaticTokenSource(
			&oauth2.Token{AccessToken: vcsToken},
		)
		return &http.Client{Transport: &oauth2.Transport{
			Source: oauth2.ReuseTokenSource(nil, ts),
			Base:   otelhttp.NewTransport(http.DefaultTransport),
		}}, nil, nil
	}

	return nil, nil, errors.New("Either GitHub token or GitHub App credentials (App ID, Installation ID, Private Key) must be set")
}

func (c *Client) Username() string { return c.username }
func (c *Client) Email() string    { return c.email }
func (c *Client) GetName() string {
	return "github"
}

func (c *Client) CloneUsername() string {
	if c.cfg.IsGithubApp() {
		return "x-access-token"
	} else {
		return c.username
	}
}

// gitToken returns the secret used to authenticate git-over-HTTPS operations and archive
// downloads. For GitHub App auth it fetches a fresh installation token from the underlying
// transport (ghinstallation caches and refreshes it); for PAT auth it returns the static
// VcsToken. These paths bypass the SDK's authenticated transport, so the token must be
// resolved explicitly here.
func (c *Client) gitToken(ctx context.Context) (string, error) {
	if c.appTokenSource != nil {
		t, err := c.appTokenSource.Token(ctx)
		if err != nil {
			return "", errors.Wrap(err, "failed to fetch GitHub App installation token")
		}
		return t, nil
	}
	return c.cfg.VcsToken, nil
}

// GetAuthHeaders returns HTTP headers needed for authenticated archive downloads.
// For GitHub App auth it fetches a fresh installation token from the underlying transport;
// for PAT auth it returns the configured token. GitHub accepts both `Bearer <token>` and
// `token <token>`; Bearer is the modern form.
func (c *Client) GetAuthHeaders(ctx context.Context) (map[string]string, error) {
	token, err := c.gitToken(ctx)
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, errors.New("no GitHub credentials configured for archive download")
	}
	return map[string]string{
		"Authorization": fmt.Sprintf("Bearer %s", token),
	}, nil
}

// GitCredentials returns HTTP basic-auth credentials for git-over-HTTPS operations
// (cloning policy and schema repositories). In GitHub App mode the username must be
// "x-access-token" and the password is a short-lived installation token, so it is
// resolved per call.
func (c *Client) GitCredentials(ctx context.Context) (string, string, error) {
	token, err := c.gitToken(ctx)
	if err != nil {
		return "", "", err
	}
	return c.CloneUsername(), token, nil
}

var nilPr vcs.PullRequest

func (c *Client) buildRepo(pullRequest *github.PullRequest) vcs.PullRequest {
	repo := pullRequest.GetBase().GetRepo()

	var labels []string
	for _, label := range pullRequest.Labels {
		labels = append(labels, label.GetName())
	}

	return vcs.PullRequest{
		BaseRef:       pullRequest.GetBase().GetRef(),
		HeadRef:       headRevision(pullRequest),
		DefaultBranch: repo.GetDefaultBranch(),
		CloneURL:      repo.GetCloneURL(),
		FullName:      repo.GetFullName(),
		Owner:         repo.GetOwner().GetLogin(),
		Name:          repo.GetName(),
		CheckID:       pullRequest.GetNumber(),
		SHA:           pullRequest.GetHead().GetSHA(),
		Username:      c.username,
		Email:         c.email,
		Labels:        labels,
		Title:         pullRequest.GetTitle(),
		Description:   pullRequest.GetBody(),
		URL:           pullRequest.GetHTMLURL(),

		Config: c.cfg,
	}
}

// headRevision names the PR head in the base repository. A fork's branch name
// means nothing there, so fork PRs are identified by their head SHA instead.
func headRevision(pr *github.PullRequest) string {
	if isFork(pr) {
		return pr.GetHead().GetSHA()
	}
	return pr.GetHead().GetRef()
}

func isFork(pr *github.PullRequest) bool {
	return !strings.EqualFold(pr.GetHead().GetRepo().GetFullName(), pr.GetBase().GetRepo().GetFullName())
}

func (c *Client) rejectFork(pr *github.PullRequest) bool {
	if c.cfg.AllowForkPullRequests || !isFork(pr) {
		return false
	}
	log.Info().Int("pr", pr.GetNumber()).Msg("ignoring pull request from a fork; set allow-fork-pull-requests to check it")
	return true
}

func (c *Client) buildRepoFromEvent(event *github.PullRequestEvent) vcs.PullRequest {
	return c.buildRepo(event.PullRequest)
}

// buildRepoFromComment builds a vcs.PullRequest from a github.IssueCommentEvent
func (c *Client) buildRepoFromComment(context context.Context, comment *github.IssueCommentEvent) (vcs.PullRequest, error) {
	owner := comment.GetRepo().GetOwner().GetLogin()
	repoName := comment.GetRepo().GetName()
	prNumber := comment.GetIssue().GetNumber()

	log.Info().Str("owner", owner).Str("repo", repoName).Int("number", prNumber).Msg("getting pr")
	ctx, cancel := c.webhookReadContext(context)
	defer cancel()
	pr, err := c.getPullRequest(ctx, owner, repoName, prNumber)
	if err != nil {
		return nilPr, errors.Wrap(err, "failed to get pull request")
	}
	if c.rejectFork(pr) {
		return nilPr, vcs.ErrInvalidType
	}

	return c.buildRepo(pr), nil
}

func parseRepo(cloneUrl string) (string, string, error) {
	result, err := giturls.Parse(cloneUrl)
	if err != nil {
		return "", "", fmt.Errorf("%s: %w", cloneUrl, err)
	}

	path := result.Path
	path = strings.TrimPrefix(path, "/")
	path = strings.TrimSuffix(path, ".git")
	parts := strings.Split(path, "/")
	if len(parts) != 2 {
		return "", "", fmt.Errorf("%s: invalid path", cloneUrl)
	}

	owner := parts[0]
	repoName := strings.TrimSuffix(parts[1], ".git")
	return owner, repoName, nil
}

func unPtr[T interface{ string | int }](ps *T) T {
	if ps == nil {
		var t T
		return t
	}
	return *ps
}

const maxListedPullRequestFiles = 3000

// GetPullRequestFiles returns the list of files changed in a pull request
func (c *Client) GetPullRequestFiles(ctx context.Context, pr vcs.PullRequest) ([]string, error) {
	ctx, span := tracer.Start(ctx, "GetPullRequestFiles")
	defer span.End()

	log.Debug().
		Caller().
		Str("repo", pr.FullName).
		Int("pr_number", pr.CheckID).
		Msg("fetching PR files from GitHub API")

	// List files changed in the PR
	var allFiles []string

	for file, err := range c.googleClient.PullRequests.ListFilesIter(ctx, pr.Owner, pr.Name, pr.CheckID, &github.ListOptions{PerPage: 100}) {
		if err != nil {
			return nil, errors.Wrap(err, "failed to list PR files")
		}
		if file.GetFilename() != "" {
			allFiles = append(allFiles, file.GetFilename())
		}
	}

	if len(allFiles) >= maxListedPullRequestFiles {
		ghPR, err := c.getPullRequest(ctx, pr.Owner, pr.Name, pr.CheckID)
		if err != nil {
			return nil, errors.Wrap(err, "failed to get PR changed file count")
		}
		if ghPR.GetChangedFiles() > len(allFiles) {
			return nil, fmt.Errorf("PR changes %d files but GitHub only lists the first %d", ghPR.GetChangedFiles(), len(allFiles))
		}
	}

	log.Debug().
		Caller().
		Str("repo", pr.FullName).
		Int("pr_number", pr.CheckID).
		Int("file_count", len(allFiles)).
		Msg("fetched PR files from GitHub API")

	return allFiles, nil
}
