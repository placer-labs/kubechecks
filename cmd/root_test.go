package cmd

import (
	"testing"

	"github.com/rs/zerolog"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --persist-log-level passes the log level down to the Argo CD libraries,
// whether given as a flag or as KUBECHECKS_PERSIST_LOG_LEVEL.
func TestPersistLogLevel(t *testing.T) {
	flags := RootCmd.PersistentFlags()
	prevLevel, prevLogrus, prevGlobal := flags.Lookup("log-level").Value.String(), logrus.StandardLogger().Level, zerolog.GlobalLevel()
	t.Cleanup(func() {
		_ = flags.Set("log-level", prevLevel)
		_ = flags.Set("persist-log-level", "false")
		flags.Lookup("persist-log-level").Changed = false
		logrus.StandardLogger().Level = prevLogrus
		zerolog.SetGlobalLevel(prevGlobal)
	})
	require.NoError(t, flags.Set("log-level", "debug"))

	setupLogOutput()
	assert.Equal(t, logrus.ErrorLevel, logrus.StandardLogger().Level, "not persisted by default")

	t.Run("flag", func(t *testing.T) {
		require.NoError(t, flags.Set("persist-log-level", "true"))
		t.Cleanup(func() {
			_ = flags.Set("persist-log-level", "false")
			flags.Lookup("persist-log-level").Changed = false
		})
		setupLogOutput()
		assert.Equal(t, logrus.DebugLevel, logrus.StandardLogger().Level)
	})

	t.Run("env", func(t *testing.T) {
		t.Setenv("KUBECHECKS_PERSIST_LOG_LEVEL", "true")
		setupLogOutput()
		assert.Equal(t, logrus.DebugLevel, logrus.StandardLogger().Level)
	})
}
