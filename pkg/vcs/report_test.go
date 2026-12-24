package vcs

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zapier/kubechecks/pkg"
)

func TestIsOwnReport(t *testing.T) {
	tests := map[string]struct {
		author, body, identifier string
		want                     bool
	}{
		"own report":                                  {"kubechecks-bot", "## Kubechecks prod Report\n...", "prod", true},
		"own report, login case differs":              {"Kubechecks-Bot", "## Kubechecks prod Report\n...", "prod", true},
		"own continuation part":                       {"kubechecks-bot", "# Kubechecks prod Report (Part 2 of 3)\n", "prod", true},
		"own AI review":                               {"kubechecks-bot", "## Kubechecks prod Report — AI Review\n", "prod", true},
		"own report, empty identifier":                {"kubechecks-bot", "## Kubechecks  Report\n...", "", true},
		"user quoting the report":                     {"a-human", "> ## Kubechecks prod Report\nwhy?", "prod", false},
		"other instance, same bot":                    {"kubechecks-bot", "## Kubechecks staging Report\n...", "prod", false},
		"identified report, no identifier configured": {"kubechecks-bot", "## Kubechecks prod Report\n...", "", false},
		"bot comment without a report":                {"kubechecks-bot", "something else", "prod", false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsOwnReport(tt.author, tt.body, "kubechecks-bot", tt.identifier))
		})
	}
}

// The marker has to match what the report header prints, empty identifier included.
func TestReportMarkerMatchesHeader(t *testing.T) {
	for _, id := range []string{"", "prod"} {
		assert.Contains(t, fmt.Sprintf("## Kubechecks %s Report\n", id), ReportMarker(id))
	}
}

func TestStateEmojiCoversEveryState(t *testing.T) {
	for s := pkg.StateNone; s <= pkg.StatePanic; s++ {
		assert.NotEqual(t, defaultEmoji, StateEmoji(s), "state %d", s)
	}
	assert.Empty(t, StateEmoji(pkg.StateNone))
	assert.Equal(t, defaultEmoji, StateEmoji(pkg.StatePanic+1))
}

func TestWithReportMarker(t *testing.T) {
	notice := WithReportMarker("prod", "⚠️ queue full")
	assert.True(t, IsOwnReport("bot", notice, "bot", "prod"))
	assert.False(t, IsOwnReport("bot", notice, "bot", "staging"))
	assert.Contains(t, notice, "⚠️ queue full")

	report := "## Kubechecks prod Report\n..."
	assert.Equal(t, report, WithReportMarker("prod", report))
}

func TestStatusContext(t *testing.T) {
	assert.Equal(t, "kubechecks", StatusContext(""))
	assert.Equal(t, "kubechecks (prod)", StatusContext("prod"))
}
