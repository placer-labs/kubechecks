package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zapier/kubechecks/pkg"
	"github.com/zapier/kubechecks/pkg/config"
	"github.com/zapier/kubechecks/pkg/container"
)

// The runner caps every result at its processor's WorstState, so a diff entry
// without one turned a failed diff into a passing check.
func TestDiffProcessorKeepsErrors(t *testing.T) {
	cfg, err := config.New()
	require.NoError(t, err)
	require.Equal(t, pkg.StatePanic, cfg.WorstDiffState)

	procs, err := getProcessors(container.Container{Config: cfg})
	require.NoError(t, err)
	require.NotEmpty(t, procs)

	diffEntry := procs[0]
	require.Equal(t, "generating diff for app", diffEntry.Name)
	assert.Equal(t, pkg.StateError, pkg.BestState(pkg.StateError, diffEntry.WorstState))
	assert.Equal(t, pkg.StatePanic, pkg.BestState(pkg.StatePanic, diffEntry.WorstState))
}
