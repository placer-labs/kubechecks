package preupgrade

import (
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/kubepug/kubepug/pkg/results"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var update = flag.Bool("update", false, "rewrite golden files")

func TestAPITableGolden(t *testing.T) {
	next, err := nextKubernetesVersion("1.24.3")
	require.NoError(t, err)
	apis := []results.ResultItem{
		{Group: "policy", Version: "v1beta1", Kind: "PodSecurityPolicy", Items: []results.Item{{ObjectName: "restricted"}, {ObjectName: "privileged"}}},
		{Group: "batch", Version: "v1beta1", Kind: "CronJob", Items: []results.Item{{ObjectName: "nightly"}}},
	}
	got := apiTable(zerolog.Nop(), apis, next)

	golden := filepath.Join("testdata", "api_table.golden")
	if *update {
		require.NoError(t, os.WriteFile(golden, []byte(got), 0o644))
	}
	want, err := os.ReadFile(golden)
	require.NoError(t, err)
	assert.Equal(t, string(want), got)
}
