package vcs

// FilterLabelPrefix starts the label that opts a PR/MR in to an instance
// running with a label filter: kubechecks:<label-filter>.
const FilterLabelPrefix = "kubechecks:"

// IsFilterLabel reports whether label is the one that opts a PR/MR in to an
// instance with this label filter. With no filter there is no such label.
func IsFilterLabel(label, filter string) bool {
	return filter != "" && label == FilterLabelPrefix+filter
}
