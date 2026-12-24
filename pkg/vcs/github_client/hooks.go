package github_client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/go-github/v93/github"
	"github.com/rs/zerolog/log"

	"github.com/zapier/kubechecks/pkg/vcs"
)

func (c *Client) VerifyHook(r *http.Request, secret string) ([]byte, error) {
	r.Body = http.MaxBytesReader(nil, r.Body, vcs.MaxWebhookPayloadBytes)
	// GitHub provides the SHA256 of the secret + payload body, so we extract the body and compare
	// We have to split it like this as the ValidatePayload method consumes the request
	if secret != "" {
		return github.ValidatePayload(r, []byte(secret))
	} else {
		// No secret provided, so we just grab the body
		return io.ReadAll(r.Body)
	}
}

func (c *Client) ParseHook(ctx context.Context, r *http.Request, request []byte) (vcs.PullRequest, error) {
	payload, err := github.ParseWebHook(github.WebHookType(r), request)
	if err != nil {
		return nilPr, err
	}

	switch p := payload.(type) {
	case *github.PullRequestEvent:
		if c.rejectFork(p.GetPullRequest()) {
			return nilPr, vcs.ErrInvalidType
		}
		switch p.GetAction() {
		case "opened", "reopened":
			log.Info().Str("action", p.GetAction()).Msg("handling Github event from PR")
			pr := c.buildRepoFromEvent(p)
			pr.Trigger = vcs.TriggerOpened
			return pr, nil
		case "synchronize":
			log.Info().Str("action", p.GetAction()).Msg("handling Github event from PR")
			return c.buildRepoFromEvent(p), nil
		case "edited":
			if p.GetChanges().GetBase() == nil {
				log.Info().Str("action", p.GetAction()).Msg("ignoring Github pull request edit that did not change the base branch")
				return nilPr, vcs.ErrInvalidType
			}
			log.Info().Str("action", p.GetAction()).Msg("handling Github base branch change from PR")
			return c.buildRepoFromEvent(p), nil
		case "labeled":
			// Adding the filter label opts the PR in, so check it now
			// rather than at the next push. Removing it (unlabeled) makes
			// the PR fail the filter, and other labels change nothing.
			if !vcs.IsFilterLabel(p.GetLabel().GetName(), c.cfg.LabelFilter) {
				log.Info().Str("action", p.GetAction()).Msg("ignoring Github pull request label that is not the label filter")
				return nilPr, vcs.ErrInvalidType
			}
			if p.GetPullRequest().GetState() != "open" {
				log.Info().Str("action", p.GetAction()).Msg("ignoring Github label filter added to a closed PR")
				return nilPr, vcs.ErrInvalidType
			}
			log.Info().Str("action", p.GetAction()).Str("label", p.GetLabel().GetName()).Msg("handling Github label filter added to PR")
			pr := c.buildRepoFromEvent(p)
			pr.Trigger = vcs.TriggerLabel
			return pr, nil
		default:
			log.Info().Str("action", p.GetAction()).Msg("ignoring Github pull request event due to non commit based action")
			return nilPr, vcs.ErrInvalidType
		}
	case *github.IssueCommentEvent:
		switch p.GetAction() {
		case "created":
			if !p.GetIssue().IsPullRequest() {
				log.Info().Msg("ignoring Github issue comment event on an issue that is not a pull request")
				return nilPr, vcs.ErrInvalidType
			}
			if strings.EqualFold(strings.TrimSpace(p.GetComment().GetBody()), strings.TrimSpace(c.cfg.ReplanCommentMessage)) {
				log.Info().Msgf("Got %s comment, Running again", c.cfg.ReplanCommentMessage)
				return c.buildRepoFromComment(ctx, p)
			} else {
				log.Info().Str("action", p.GetAction()).Msg("ignoring Github issue comment event due to non matching string")
				return nilPr, vcs.ErrInvalidType
			}
		default:
			log.Info().Str("action", p.GetAction()).Msg("ignoring Github issue comment due to invalid action")
			return nilPr, vcs.ErrInvalidType
		}
	default:
		log.Error().Msg("invalid event provided to Github client")
		return nilPr, vcs.ErrInvalidType
	}
}

func (c *Client) GetHookByUrl(ctx context.Context, ownerAndRepoName, webhookUrl string) (*vcs.WebHookConfig, error) {
	owner, repoName, err := parseRepo(ownerAndRepoName)
	if err != nil {
		return nil, fmt.Errorf("failed to parse repo url: %w", err)
	}
	for item, err := range c.googleClient.Repositories.ListHooksIter(ctx, owner, repoName, &github.ListOptions{PerPage: 100}) {
		if err != nil {
			return nil, fmt.Errorf("failed to list hooks: %w", err)
		}
		if hookPayloadURL := item.GetConfig().GetURL(); hookPayloadURL == webhookUrl {
			return &vcs.WebHookConfig{
				Url:    hookPayloadURL,
				Events: item.Events, // TODO: translate GH specific event names to VCS agnostic
			}, nil
		}
	}
	return nil, vcs.ErrHookNotFound
}

func (c *Client) CreateHook(ctx context.Context, ownerAndRepoName, webhookUrl, webhookSecret string) error {
	owner, repoName, err := parseRepo(ownerAndRepoName)
	if err != nil {
		return fmt.Errorf("failed to parse repo url: %w", err)
	}
	_, resp, err := c.googleClient.Repositories.CreateHook(ctx, owner, repoName, &github.Hook{
		Active: new(true),
		Config: &github.HookConfig{
			ContentType: new("json"),
			InsecureSSL: new("0"),
			URL:         new(webhookUrl),
			Secret:      new(webhookSecret),
		},
		Events: []string{
			"pull_request", "issue_comment",
		},
		Name: new("web"),
	})
	// go-github returns an error for any non-2xx status.
	if err != nil {
		statusCode := 0
		if resp != nil {
			statusCode = resp.StatusCode
		}
		return fmt.Errorf("failed to create hook, statuscode: %d: %w", statusCode, err)
	}
	return nil
}

var rePullRequest = regexp.MustCompile(`(.*)/(.*)#(\d+)`)

func (c *Client) LoadHook(ctx context.Context, id string) (vcs.PullRequest, error) {
	m := rePullRequest.FindStringSubmatch(id)
	if len(m) != 4 {
		return nilPr, errors.New("must be in format OWNER/REPO#PR")
	}

	ownerName := m[1]
	repoName := m[2]
	prNumber, err := strconv.ParseInt(m[3], 10, 32)
	if err != nil {
		return nilPr, fmt.Errorf("failed to parse int: %w", err)
	}

	repoInfo, _, err := c.googleClient.Repositories.Get(ctx, ownerName, repoName)
	if err != nil {
		return nilPr, fmt.Errorf("failed to get repo: %w", err)
	}

	pullRequest, err := c.getPullRequest(ctx, ownerName, repoName, int(prNumber))
	if err != nil {
		return nilPr, fmt.Errorf("failed to get pull request: %w", err)
	}

	var labels []string
	for _, label := range pullRequest.Labels {
		labels = append(labels, label.GetName())
	}

	var (
		baseRef                    string
		headRef, headSha           string
		login, userName, userEmail string
	)

	if pullRequest.Base != nil {
		baseRef = unPtr(pullRequest.Base.Ref)
		headRef = headRevision(pullRequest)
	}

	if repoInfo.Owner != nil {
		login = unPtr(repoInfo.Owner.Login)
	} else {
		login = "kubechecks"
	}

	if pullRequest.Head != nil {
		headSha = unPtr(pullRequest.Head.SHA)
	}

	if pullRequest.User != nil {
		userName = unPtr(pullRequest.User.Name)
		userEmail = unPtr(pullRequest.User.Email)
	}

	// these are required for `git merge` later on
	if userName == "" {
		userName = "kubechecks"
	}
	if userEmail == "" {
		userEmail = "kubechecks@github.com"
	}

	return vcs.PullRequest{
		BaseRef:       baseRef,
		HeadRef:       headRef,
		DefaultBranch: unPtr(repoInfo.DefaultBranch),
		CloneURL:      unPtr(repoInfo.CloneURL),
		FullName:      repoInfo.GetFullName(),
		Owner:         login,
		Name:          repoInfo.GetName(),
		CheckID:       int(prNumber),
		SHA:           headSha,
		Username:      userName,
		Email:         userEmail,
		Labels:        labels,
		Title:         pullRequest.GetTitle(),
		Description:   pullRequest.GetBody(),

		Config: c.cfg,
	}, nil
}
