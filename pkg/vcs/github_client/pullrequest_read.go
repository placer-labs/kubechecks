package github_client

import (
	"cmp"
	"context"
	"time"

	"github.com/google/go-github/v93/github"
)

// defaultReadTimeout bounds reading one pull request, retries included. It
// stays under the 10s GitHub waits for a webhook answer, since a replan
// comment reads the PR while GitHub waits.
const defaultReadTimeout = 8 * time.Second

// getPullRequest reads a pull request, retrying a GitHub hiccup (a 5xx, a
// dropped connection or a short rate limit). A 4xx such as a 404 fails the
// same way every time, so it is returned at once.
func (c *Client) getPullRequest(ctx context.Context, owner, repo string, number int) (*github.PullRequest, error) {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(c.readTimeout, defaultReadTimeout))
	defer cancel()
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
