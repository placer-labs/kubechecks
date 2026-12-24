package aiproviders

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestToolDef_JSONSchema(t *testing.T) {
	schema := json.RawMessage(`{
		"type": "object",
		"properties": {
			"query": {"type": "string", "description": "PromQL expression"},
			"duration": {"type": "string", "description": "Range like 7d"}
		},
		"required": ["query"]
	}`)

	td := ToolDef{
		Name:        "query_prometheus",
		Description: "Execute a PromQL query",
		Parameters:  schema,
	}

	assert.Equal(t, "query_prometheus", td.Name)
	assert.Contains(t, string(td.Parameters), "PromQL")
}

func TestMessage_Roles(t *testing.T) {
	assert.Equal(t, RoleUser, Role("user"))
	assert.Equal(t, RoleAssistant, Role("assistant"))
}

func TestStopReason_Values(t *testing.T) {
	assert.Equal(t, StopReasonEndTurn, StopReason(0))
	assert.Equal(t, StopReasonToolUse, StopReason(1))
	assert.Equal(t, StopReasonMaxTokens, StopReason(2))
}
