package cmd

import (
	"testing"

	"github.com/rs/zerolog"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runVersion runs `kubechecks <args> version` and returns the logrus level
// logging was set up with.
func runVersion(t *testing.T, args ...string) logrus.Level {
	t.Helper()
	flags := RootCmd.PersistentFlags()
	prevLogrus, prevGlobal := logrus.StandardLogger().Level, zerolog.GlobalLevel()
	t.Cleanup(func() {
		for _, name := range []string{"log-level", "persist-log-level"} {
			f := flags.Lookup(name)
			_ = f.Value.Set(f.DefValue)
			f.Changed = false
		}
		logrus.StandardLogger().Level = prevLogrus
		zerolog.SetGlobalLevel(prevGlobal)
	})

	RootCmd.SetArgs(append(args, "version"))
	require.NoError(t, RootCmd.Execute())
	return logrus.StandardLogger().Level
}

// --log-level and --persist-log-level take effect from the command line and
// from the environment.
func TestPersistLogLevel(t *testing.T) {
	assert.Equal(t, logrus.ErrorLevel, runVersion(t, "--log-level", "debug"), "not persisted by default")
	assert.Equal(t, logrus.DebugLevel, runVersion(t, "--log-level", "debug", "--persist-log-level"))

	t.Setenv("KUBECHECKS_PERSIST_LOG_LEVEL", "true")
	assert.Equal(t, logrus.DebugLevel, runVersion(t, "--log-level", "debug"))
}
