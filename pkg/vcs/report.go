package vcs

import (
	"fmt"
	"strings"

	"github.com/zapier/kubechecks/pkg"
)

// ReportMarker is the text every kubechecks report comment carries in its
// header, unique to the instance identifier.
func ReportMarker(identifier string) string {
	return fmt.Sprintf("Kubechecks %s Report", identifier)
}

// IsOwnReport reports whether a comment is a report posted by this kubechecks
// instance: written by the bot and carrying this identifier's marker. Requiring
// both leaves alone reports quoted by other users and reports from other
// instances that share the bot account.
func IsOwnReport(author, body, botUsername, identifier string) bool {
	return strings.EqualFold(author, botUsername) && strings.Contains(body, ReportMarker(identifier))
}

// WithReportMarker returns body carrying the identifier's marker, adding it as
// a hidden HTML comment if absent. Every comment the bot posts then counts as a
// report of this instance, so notices such as "queue full" are tidied too.
func WithReportMarker(identifier, body string) string {
	marker := ReportMarker(identifier)
	if strings.Contains(body, marker) {
		return body
	}
	return fmt.Sprintf("<!-- %s -->\n%s", marker, body)
}

var stateEmoji = map[pkg.CommitState]string{
	pkg.StateNone:    "",
	pkg.StateSkip:    ":fast_forward:",
	pkg.StateSuccess: ":white_check_mark:",
	pkg.StateQueued:  ":hourglass:",
	pkg.StateRunning: ":runner:",
	pkg.StateWarning: ":warning:",
	pkg.StateFailure: ":red_circle:",
	pkg.StateError:   ":exclamation:",
	pkg.StatePanic:   ":skull:",
}

const defaultEmoji = ":interrobang:"

// StateEmoji returns the emoji shortcode shown for a state in comments and
// statuses. GitHub and GitLab render the same shortcodes.
func StateEmoji(s pkg.CommitState) string {
	if emoji, ok := stateEmoji[s]; ok {
		return emoji
	}
	return defaultEmoji
}

// StatusContext names the commit status an instance sets: "kubechecks", or
// "kubechecks (<identifier>)" when it has an identifier, so that several
// instances checking the same repository don't overwrite each other's status.
func StatusContext(identifier string) string {
	if identifier == "" {
		return "kubechecks"
	}
	return fmt.Sprintf("kubechecks (%s)", identifier)
}
