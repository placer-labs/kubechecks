package events

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	vcsmocks "github.com/zapier/kubechecks/mocks/vcs/mocks"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/container"
	"github.com/zapier/kubechecks/pkg/msg"
	"github.com/zapier/kubechecks/pkg/vcs"
)

func TestIsSuperseded(t *testing.T) {
	headReadInterval = time.Millisecond
	type read struct {
		sha string
		err error
	}
	tests := map[string]struct {
		reads []read
		want  bool
	}{
		"head still at the checked commit": {reads: []read{{sha: "abc"}}, want: false},
		"head moved on":                    {reads: []read{{sha: "def"}, {sha: "def"}}, want: true},
		"first read lagged":                {reads: []read{{sha: "old"}, {sha: "abc"}}, want: false},
		"second read fails":                {reads: []read{{sha: "def"}, {err: errors.New("boom")}}, want: false},
		"empty head":                       {reads: []read{{sha: ""}}, want: false},
		"lookup fails":                     {reads: []read{{err: errors.New("boom")}}, want: false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			client := vcsmocks.NewMockClient(t) // strict: no read past the listed ones
			for _, r := range tt.reads {
				client.On("GetPullRequestHeadSHA", mock.Anything, mock.Anything).Return(r.sha, r.err).Once()
			}

			ce := &CheckEvent{
				logger:      zerolog.Nop(),
				pullRequest: vcs.PullRequest{SHA: "abc"},
				ctr:         container.Container{VcsClient: client},
			}
			assert.Equal(t, tt.want, ce.isSuperseded(context.Background()))
		})
	}
}

// A check whose PR moved on while it ran, for example through a push handled
// by another replica, posts no results: they would cover the newer check's.
// Its own comments stop saying it is running, since the newer check may have
// tidied comments before they were posted.
func TestPublishSkipsResultsOfSupersededCheck(t *testing.T) {
	client := vcsmocks.NewMockClient(t) // strict: no results or status may be posted
	headReadInterval = time.Millisecond
	client.On("GetPullRequestHeadSHA", mock.Anything, mock.Anything).Return("def", nil).Twice()
	// its "running" comments say the check was dropped, with nothing else
	retired := mock.MatchedBy(func(chunks []string) bool {
		return len(chunks) == 1 && strings.Contains(chunks[0], "newer commit") && strings.Contains(chunks[0], "abc")
	})
	client.On("UpdateMessage", mock.Anything, mock.Anything, 42, retired).Return(nil).Once()
	client.On("UpdateMessage", mock.Anything, mock.Anything, 43, retired).Return(nil).Once()
	ce := &CheckEvent{
		logger:      zerolog.Nop(),
		pullRequest: vcs.PullRequest{SHA: "abc"},
		ctr:         container.Container{VcsClient: client, Config: config.ServerConfig{AnnounceNoChanges: true}},
		vcsNote:     msg.NewMessage("repo", 1, 42, client),
		aiNote:      &msg.Message{NoteID: 43},
	}
	before := testutil.ToFloat64(checksSupersededAtPublish)
	require.NoError(t, ce.publish(context.Background(), time.Now()))
	assert.True(t, ce.superseded)
	assert.InDelta(t, before+1, testutil.ToFloat64(checksSupersededAtPublish), 0, "counted")
	require.NoError(t, ce.settle(context.Background(), nil), "settle sets no status either")
}

// With announce-no-changes off, a superseded check's comments are deleted;
// one that can't be is updated instead.
func TestSupersededCheckDeletesCommentsWhenQuiet(t *testing.T) {
	client := vcsmocks.NewMockClient(t)
	client.On("DeleteMessage", mock.Anything, mock.Anything, 42).Return(nil).Once()
	client.On("DeleteMessage", mock.Anything, mock.Anything, 43).Return(errors.New("bad gateway")).Once()
	client.On("UpdateMessage", mock.Anything, mock.Anything, 43, mock.Anything).Return(nil).Once()
	ce := &CheckEvent{
		logger:      zerolog.Nop(),
		pullRequest: vcs.PullRequest{SHA: "abc"},
		ctr:         container.Container{VcsClient: client},
		vcsNote:     msg.NewMessage("repo", 1, 42, client),
		aiNote:      &msg.Message{NoteID: 43},
	}
	ce.retirePlaceholders(context.Background())
}
