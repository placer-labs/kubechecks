package pkg

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDirSize(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a"), make([]byte, 10), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "b"), make([]byte, 5), 0o644))

	size, err := dirSize(dir)
	require.NoError(t, err)
	assert.Equal(t, int64(15), size)

	_, err = dirSize(filepath.Join(dir, "missing"))
	require.Error(t, err)

	assert.Equal(t, int64(30), TotalDirSize([]string{dir, filepath.Join(dir, "missing"), dir}, "test"), "an unreadable dir is left out")
}
