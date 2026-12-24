package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/zapier/kubechecks/pkg/config"
)

func TestLeaseName(t *testing.T) {
	assert.Equal(t, "kubechecks", leaseName(config.ServerConfig{}))
	assert.Equal(t, "kubechecks-infra", leaseName(config.ServerConfig{Identifier: "Infra"}), "one per instance")
	assert.Equal(t, "custom", leaseName(config.ServerConfig{Identifier: "infra", LeaderElectionLeaseName: "custom"}))
}
