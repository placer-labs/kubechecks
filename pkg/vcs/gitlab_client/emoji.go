package gitlab_client

import (
	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/vcs"
)

// ToEmoji returns a string representation of this state for use in the request
func (c *Client) ToEmoji(s pkg.CommitState) string {
	return vcs.StateEmoji(s)
}
