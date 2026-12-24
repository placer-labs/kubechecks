package github_client

import (
	"cmp"
	"context"
	"time"

	"github.com/google/go-github/v93/github"
)

// defaultWebhookReadTimeout bounds reading the pull request for a replan
// comment, retries included. GitHub waits 10s for the webhook answer.
const defaultWebhookReadTimeout = 8 * time.Second

// webhookReadContext bounds a pull request read made while GitHub waits on
// the webhook.
func (c *Client) webhookReadContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, cmp.Or(c.webhookReadTimeout, defaultWebhookReadTimeout))
}

// getPullRequest reads a pull request, retrying a GitHub hiccup (a 5xx, a
// dropped connection or a short rate limit) until ctx ends. A 4xx such as a
// 404 fails the same way every time, so it is returned at once.
func (c *Client) getPullRequest(ctx context.Context, owner, repo string, number int) (*github.PullRequest, error) {
	rc := c.readRetry.withDefaults(3, 500*time.Millisecond, 4*time.Second)
	var pr *github.PullRequest
	err := rc.do(ctx, "reading the pull request", true, func() (*github.Response, error) {
		var resp *github.Response
		var err error
		pr, resp, err = c.googleClient.PullRequests.Get(ctx, owner, repo, number)
		return resp, err
	})
	if err != nil {
		return nil, err
	}
	return pr, nil
}
