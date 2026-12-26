package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/capability"
)

// Definitions read back from config_json are described as recorded, never
// as built in, and the gate would refuse them.
func TestRecordedSchemasAreNotBuiltin(t *testing.T) {
	schemas := []llm.ToolSchema{
		{Name: "read_file", Description: "from the database", InputSchema: map[string]any{"type": "object"}},
		{Name: "add_task", Description: "from the database", InputSchema: map[string]any{"type": "object"}},
	}
	for _, ct := range describeRecorded(recordedTools(schemas), nil, true) {
		b, ok := capability.Describe(ct)
		if !ok || b.Descriptor.Provenance != capability.Recorded || len(b.Descriptor.SHA256) != 64 {
			t.Fatalf("%s: %+v %v", ct.Name(), b, ok)
		}
		g := capability.Guard(ct, capability.Default{}, capability.CallInfo{})
		res, err := g.Call(context.Background(), json.RawMessage(`{}`), nil)
		if err != nil || !res.IsError || !strings.Contains(res.Flatten(), "recorded tool definition") {
			t.Fatalf("%s: %q %v", ct.Name(), res.Flatten(), err)
		}
	}
}
