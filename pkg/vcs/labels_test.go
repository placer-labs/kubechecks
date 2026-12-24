package vcs

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsFilterLabel(t *testing.T) {
	assert.True(t, IsFilterLabel("kubechecks:prod", "prod"))
	assert.False(t, IsFilterLabel("kubechecks:staging", "prod"))
	assert.False(t, IsFilterLabel("prod", "prod"))
	assert.False(t, IsFilterLabel("kubechecks:", ""), "no filter, no opt-in label")
}
