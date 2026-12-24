package events

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"

	vcsmocks "github.com/zapier/kubechecks/mocks/vcs/mocks"
	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/container"
	"github.com/zapier/kubechecks/pkg/msg"
	"github.com/zapier/kubechecks/pkg/vcs"
)

// A check cancelled because the PR moved on, or because kubechecks is
// shutting down, fails to fetch or validate the archive only because of
// that. It must not post an archive or conflict comment: on shutdown the
// only comment is the restart note, and a superseded check posts nothing.
func TestCancelledCheckPostsNoArchiveComment(t *testing.T) {
	for name, cause := range map[string]error{
		"superseded":    pkg.ErrCheckSuperseded,
		"shutting down": pkg.ErrShuttingDown,
	} {
		for stage, archiveFails := range map[string]bool{"validate": true, "download": false} {
			t.Run(name+"/"+stage, func(t *testing.T) {
				pr := vcs.PullRequest{Name: "repo", CheckID: 1, SHA: "abc", CloneURL: "https://github.com/org/repo.git"}
				client := vcsmocks.NewMockClient(t)
				client.EXPECT().CommitStatus(mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
				if archiveFails {
					client.EXPECT().GetArchive(mock.Anything, mock.Anything).Return(vcs.Archive{}, context.Canceled)
				} else {
					client.EXPECT().GetArchive(mock.Anything, mock.Anything).Return(vcs.Archive{
						SHA:  "merge",
						Link: func(ctx context.Context) (vcs.ArchiveLink, error) { return vcs.ArchiveLink{}, context.Cause(ctx) },
					}, nil)
				}
				client.EXPECT().PostMessage(mock.Anything, mock.Anything, mock.Anything).
					RunAndReturn(func(_ context.Context, _ vcs.PullRequest, message string) (*msg.Message, error) {
						if !strings.Contains(message, "restarted") {
							t.Errorf("posted %q", message)
						}
						return &msg.Message{}, nil
					}).Maybe()

				cfg := config.ServerConfig{Identifier: "test", ArchiveCacheDir: t.TempDir(), ReplanCommentMessage: "kubechecks again"}
				ctr := container.Container{Config: cfg, VcsClient: client, ArchiveManager: newArchiveManager(t, cfg, client)}
				ce := NewCheckEvent(pr, ctr, nil, nil, nil)

				ctx, cancel := context.WithCancelCause(context.Background())
				cancel(cause)
				_ = ce.Process(ctx)
			})
		}
	}
}
