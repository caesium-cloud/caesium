package jobdef

import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	"testing"
)

func TestApprovalGate(t *testing.T) {
	var step Step
	require.NoError(t, yaml.Unmarshal([]byte("name: deploy\ngate: {type: approval, approvers: ['@data'], timeout: 4h, on_timeout: skip}"), &step))
	require.NotNil(t, step.Gate)
	require.NoError(t, step.Gate.Validate())
	raw, err := json.Marshal(step)
	require.NoError(t, err)
	var roundTrip Step
	require.NoError(t, json.Unmarshal(raw, &roundTrip))
	require.Equal(t, step.Gate, roundTrip.Gate)
	for _, edit := range []func(*ApprovalGate){
		func(g *ApprovalGate) { g.Type = "delay" }, func(g *ApprovalGate) { g.Timeout = "0s" }, func(g *ApprovalGate) { g.OnTimeout = "approve" },
		func(g *ApprovalGate) { g.Approvers = nil }, func(g *ApprovalGate) { g.Approvers = []string{"*"} }, func(g *ApprovalGate) { g.Approvers = []string{"key:root"} },
	} {
		g := *step.Gate
		edit(&g)
		require.Error(t, g.Validate())
	}
}
