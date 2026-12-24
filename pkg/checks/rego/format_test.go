package rego

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/open-policy-agent/conftest/output"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zapier/kubechecks/pkg"
)

var update = flag.Bool("update", false, "rewrite golden files")

type textEmoji struct{}

func (textEmoji) ToEmoji(s pkg.CommitState) string { return "[" + s.BareString() + "]" }

func TestFormatConftestResultsGolden(t *testing.T) {
	results := []output.CheckResult{
		{
			FileName:   "deploy.yaml",
			Exceptions: []output.Result{{Message: "exempted"}},
			Warnings:   []output.Result{{Message: "image tag is latest"}},
			Skipped:    []output.Result{{Message: "skipped rule"}},
			Failures:   []output.Result{{Message: "runs as root"}},
			Successes:  1,
		},
		{FileName: "svc.yaml", Failures: []output.Result{{Message: "a much longer failure message"}}},
	}
	var buf bytes.Buffer
	require.NoError(t, formatConftestResults(&buf, results, textEmoji{}))

	golden := filepath.Join("testdata", "conftest_table.golden")
	if *update {
		require.NoError(t, os.WriteFile(golden, buf.Bytes(), 0o644))
	}
	want, err := os.ReadFile(golden)
	require.NoError(t, err)
	assert.Equal(t, string(want), buf.String())

	buf.Reset()
	require.NoError(t, formatConftestResults(&buf, nil, textEmoji{}))
	assert.Empty(t, buf.String(), "no results render nothing")
}
