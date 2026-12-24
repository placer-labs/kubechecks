package cachedir

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A process's directory survives another process starting on the same base
// directory, and is removed by the next one once it is released or its
// process is gone.
func TestClaim(t *testing.T) {
	base := t.TempDir()
	legacy := filepath.Join(base, strings.Repeat("a", 64))
	other := filepath.Join(base, "keep")
	require.NoError(t, os.MkdirAll(legacy, 0o700))
	require.NoError(t, os.MkdirAll(other, 0o700))

	first, err := Claim(base, func(name string) bool { return len(name) == 64 })
	require.NoError(t, err)
	assert.NoDirExists(t, legacy)
	assert.DirExists(t, other)
	require.NoError(t, os.WriteFile(filepath.Join(first.Path, "file"), nil, 0o600))

	second, err := Claim(base, nil)
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(first.Path, "file"), "a live process's directory was removed")
	assert.NotEqual(t, first.Path, second.Path)

	// the first process dies without releasing: its lock goes with it
	require.NoError(t, first.lock.Close())
	third, err := Claim(base, nil)
	require.NoError(t, err)
	assert.NoDirExists(t, first.Path)
	assert.DirExists(t, second.Path)

	second.Release()
	third.Release()
	assert.NoDirExists(t, second.Path)
	assert.NoDirExists(t, third.Path)
}
