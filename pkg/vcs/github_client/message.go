package github_client

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/rs/zerolog/log"
	"github.com/shurcooL/githubv4"

	"github.com/zapier/kubechecks/pkg/msg"
	"github.com/zapier/kubechecks/pkg/vcs"
	"github.com/zapier/kubechecks/telemetry"
)

const MaxCommentLength = 64 * 1024

// a long report is many calls, each with its own retries
const updateMessageTimeout = 10 * time.Minute

func (c *Client) MaxCommentLength() int { return MaxCommentLength }

func (c *Client) PostMessage(ctx context.Context, pr vcs.PullRequest, message string) (*msg.Message, error) {
	ctx, span := tracer.Start(ctx, "PostMessageToMergeRequest")
	defer span.End()

	if len(message) > MaxCommentLength {
		log.Warn().Int("original_length", len(message)).Msg("trimming the comment size")
		message = msg.CutAtRune(message, MaxCommentLength)
	}

	log.Debug().Caller().Msgf("Posting message to PR %d in repo %s", pr.CheckID, pr.FullName)
	comment, _, err := c.googleClient.Issues.CreateComment(
		ctx,
		pr.Owner,
		pr.Name,
		pr.CheckID,
		github.IssueCommentRequest{Body: message},
	)

	if err != nil {
		telemetry.SetError(span, err, "Create Pull Request comment")
		return nil, fmt.Errorf("could not post message to PR: %w", err)
	}

	m := msg.NewMessage(pr.FullName, pr.CheckID, int(comment.GetID()), c)
	m.URL = comment.GetHTMLURL()
	return m, nil
}

func (c *Client) UpdateMessage(ctx context.Context, pr vcs.PullRequest, noteID int, chunks []string) error {
	ctx, span := tracer.Start(ctx, "UpdateMessage")
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, updateMessageTimeout)
	defer cancel()

	log.Info().Int("chunks", len(chunks)).Msgf("Updating message for PR %d in repo %s", pr.CheckID, pr.FullName)
	rc := c.commentRetry.withDefaults(3, 2*time.Second, 30*time.Second)

	for i, chunk := range chunks {
		if len(chunk) > MaxCommentLength {
			log.Warn().Int("original_length", len(chunk)).Msg("trimming the comment size")
			chunk = msg.CutAtRune(chunk, MaxCommentLength)
		}

		// a create that failed late may still have landed, doing it again would post the chunk twice
		edit := i == 0

		err := rc.do(ctx, "posting comment", edit, func() (*github.Response, error) {
			if edit {
				_, resp, err := c.googleClient.Issues.UpdateComment(ctx, pr.Owner, pr.Name, int64(noteID), github.IssueCommentRequest{Body: chunk})
				return resp, err
			}
			_, resp, err := c.googleClient.Issues.CreateComment(ctx, pr.Owner, pr.Name, pr.CheckID, github.IssueCommentRequest{Body: chunk})
			return resp, err
		})
		if err != nil {
			telemetry.SetError(span, err, "Update Pull Request comment")
			log.Error().Err(err).Int("chunk", i+1).Msg("could not update message to PR")
			if ctx.Err() == context.DeadlineExceeded {
				return fmt.Errorf("gave up after %s, posting comment %d of %d: %w", updateMessageTimeout, i+1, len(chunks), err)
			}
			return fmt.Errorf("posting comment %d of %d: %w", i+1, len(chunks), err)
		}
	}

	return nil
}

func (c *Client) isOwnComment(comment *github.IssueComment) bool {
	if c.loginUnknown {
		return strings.Contains(comment.GetBody(), vcs.ReportMarker(c.cfg.Identifier))
	}
	return vcs.IsOwnReport(comment.GetUser().GetLogin(), comment.GetBody(), c.username, c.cfg.Identifier)
}

func (c *Client) DeleteMessage(ctx context.Context, pr vcs.PullRequest, noteID int) error {
	ctx, span := tracer.Start(ctx, "DeleteMessage")
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, updateMessageTimeout)
	defer cancel()

	log.Debug().Caller().Msgf("Deleting comment %d from PR %d in repo %s", noteID, pr.CheckID, pr.FullName)

	rc := c.commentRetry.withDefaults(3, 2*time.Second, 30*time.Second)
	err := rc.do(ctx, "deleting comment", true, func() (*github.Response, error) {
		resp, err := c.googleClient.Issues.DeleteComment(ctx, pr.Owner, pr.Name, int64(noteID))
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			// already gone, for instance by an earlier attempt that failed late
			return resp, nil
		}
		return resp, err
	})
	if err != nil {
		telemetry.SetError(span, err, "Delete Pull Request comment")
		return fmt.Errorf("could not delete comment from PR: %w", err)
	}

	return nil
}

// Pull all comments for the specified PR, and delete any comments that already exist from the bot
// This is different from updating an existing message, as this will delete comments from previous runs of the bot
// Whereas updates occur mid-execution
func (c *Client) pruneOldComments(ctx context.Context, pr vcs.PullRequest, comments []*github.IssueComment) error {
	ctx, span := tracer.Start(ctx, "pruneOldComments")
	defer span.End()

	log.Debug().Caller().Msgf("Pruning messages from PR %d in repo %s", pr.CheckID, pr.FullName)

	for _, comment := range comments {
		if c.isOwnComment(comment) {
			_, err := c.googleClient.Issues.DeleteComment(ctx, pr.Owner, pr.Name, comment.GetID())
			if err != nil {
				return fmt.Errorf("failed to delete comment: %w", err)
			}
		}
	}

	return nil
}

const minimizedLookupBatch = 100

// minimizedComments reports which of the given comment node IDs are already minimized.
// The REST API does not expose this, so it is looked up over GraphQL.
func (c *Client) minimizedComments(ctx context.Context, nodeIDs []string) (map[string]bool, error) {
	minimized := make(map[string]bool, len(nodeIDs))

	for start := 0; start < len(nodeIDs); start += minimizedLookupBatch {
		end := min(start+minimizedLookupBatch, len(nodeIDs))

		ids := make([]githubv4.ID, 0, end-start)
		for _, id := range nodeIDs[start:end] {
			ids = append(ids, githubv4.ID(id))
		}

		var q struct {
			Nodes []struct {
				IssueComment struct {
					ID          githubv4.ID
					IsMinimized githubv4.Boolean
				} `graphql:"... on IssueComment"`
			} `graphql:"nodes(ids: $ids)"`
		}
		if err := c.shurcoolClient.Query(ctx, &q, map[string]any{"ids": ids}); err != nil {
			return nil, fmt.Errorf("query comment minimized state: %w", err)
		}

		for _, node := range q.Nodes {
			if id, ok := node.IssueComment.ID.(string); ok && bool(node.IssueComment.IsMinimized) {
				minimized[id] = true
			}
		}
	}

	return minimized, nil
}

func (c *Client) hideOutdatedMessages(ctx context.Context, pr vcs.PullRequest, comments []*github.IssueComment) error {
	ctx, span := tracer.Start(ctx, "hideOutdatedComments")
	defer span.End()

	log.Debug().Caller().Msgf("Hiding kubecheck messages in PR %d in repo %s", pr.CheckID, pr.FullName)

	var candidates []string
	for _, comment := range comments {
		if c.isOwnComment(comment) && comment.GetNodeID() != "" {
			candidates = append(candidates, comment.GetNodeID())
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	minimized, err := c.minimizedComments(ctx, candidates)
	if err != nil {
		return err
	}

	for _, nodeID := range candidates {
		if minimized[nodeID] {
			continue
		}

		// Github API does not expose minimizeComment API. IT's only available from the GraphQL API
		// https://docs.github.com/en/graphql/reference/mutations#minimizecomment
		var m struct {
			MinimizeComment struct {
				MinimizedComment struct {
					IsMinimized       githubv4.Boolean
					MinimizedReason   githubv4.String
					ViewerCanMinimize githubv4.Boolean
				}
			} `graphql:"minimizeComment(input:$input)"`
		}
		input := githubv4.MinimizeCommentInput{
			Classifier: githubv4.ReportedContentClassifiersOutdated,
			SubjectID:  nodeID,
		}
		if err := c.shurcoolClient.Mutate(ctx, &m, input, nil); err != nil {
			return fmt.Errorf("minimize comment %s: %w", nodeID, err)
		}
	}

	return nil

}

func (c *Client) TidyOutdatedComments(ctx context.Context, pr vcs.PullRequest) error {
	ctx, span := tracer.Start(ctx, "TidyOutdatedComments")
	defer span.End()

	var allComments []*github.IssueComment
	opts := &github.IssueListCommentsOptions{
		Sort:      new("created"),
		Direction: new("asc"),
		PerPage:   100,
	}

	for comment, err := range c.googleClient.Issues.ListCommentsIter(ctx, pr.Owner, pr.Name, pr.CheckID, opts) {
		if err != nil {
			telemetry.SetError(span, err, "Get Issue Comments failed")
			return fmt.Errorf("failed listing comments: %w", err)
		}
		allComments = append(allComments, comment)
	}

	if strings.ToLower(c.cfg.TidyOutdatedCommentsMode) == "delete" {
		return c.pruneOldComments(ctx, pr, allComments)
	}
	return c.hideOutdatedMessages(ctx, pr, allComments)
}
