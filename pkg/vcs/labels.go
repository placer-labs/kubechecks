package vcs

// FilterLabelPrefix starts the label that opts a PR/MR in to an instance
// running with a label filter: kubechecks:<label-filter>.
const FilterLabelPrefix = "kubechecks:"

// Trigger says what made a check run, where the queue needs to know.
type Trigger int

const (
	TriggerOther   Trigger = iota // a push, a base change or a replan comment
	TriggerOpened                 // the PR/MR was opened or reopened
	TriggerLabel                  // the label filter's label was added
	TriggerCatchUp                // the startup catch-up found no result for the commit
)

// IsFilterLabel reports whether label is the one that opts a PR/MR in to an
// instance with this label filter. With no filter there is no such label.
func IsFilterLabel(label, filter string) bool {
	return filter != "" && label == FilterLabelPrefix+filter
}
