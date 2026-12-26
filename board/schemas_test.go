package board

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/tool"
)

func TestToolSchemasMatchTheLiveTools(t *testing.T) {
	e := newEnv(t)
	cfg := e.config(func(c *Config) { c.WorkersMayAddTasks = true })
	b := &Board{DB: e.runnerDB("S"), SessionID: "S", Config: cfg}
	chat := &Chat{DB: e.chatDB(), Config: cfg, MaxWait: 90 * time.Second}
	live := map[string][]tool.CoreTool{
		RolePlanner:  b.PlannerTools(&Agent{Role: RolePlanner, Name: RolePlanner, RunID: "r1"}),
		RoleWorker:   b.WorkerTools(&Agent{Role: RoleWorker, Name: "worker-1", RunID: "r2", TaskID: "T1"}),
		RoleReviewer: b.ReviewerTools(&Agent{Role: RoleReviewer, Name: RoleReviewer, RunID: "r3"}),
		RoleChat:     chat.ChatTools(&Agent{Role: RoleChat, Name: RoleChat, RunID: "r4"}),
	}
	for role, want := range live {
		got, err := ToolSchemas(role, cfg, 90*time.Second)
		if err != nil || len(got) != len(want) {
			t.Fatalf("%s: %d tools, want %d (%v)", role, len(got), len(want), err)
		}
		for i := range want {
			ws, _ := json.Marshal(want[i].InputSchema())
			gs, _ := json.Marshal(got[i].InputSchema())
			if got[i].Name() != want[i].Name() || got[i].Description() != want[i].Description() || got[i].Prompt() != want[i].Prompt() ||
				string(gs) != string(ws) || got[i].IsReadOnly(nil) != want[i].IsReadOnly(nil) {
				t.Errorf("%s tool %d differs: %s vs %s", role, i, got[i].Name(), want[i].Name())
			}
			if _, err := got[i].Call(context.Background(), json.RawMessage(`{}`), nil); err == nil {
				t.Errorf("%s: schema-only %s ran", role, got[i].Name())
			}
		}
	}
	// The default wait in the description differs from 90s: the recorded
	// value matters.
	def, _ := ToolSchemas(RoleChat, cfg, 0)
	if def[3].Description() == live[RoleChat][3].Description() {
		t.Fatal("wait_session description does not depend on chat_max_wait")
	}
	// The stated default never exceeds the cap.
	for maxWait, want := range map[time.Duration]string{45 * time.Second: "(default 45, at most 45)", 90 * time.Second: "(default 60, at most 90)"} {
		ts, _ := ToolSchemas(RoleChat, cfg, maxWait)
		if !strings.Contains(ts[3].Description(), want) {
			t.Errorf("chat_max_wait %s: %q, want %q", maxWait, ts[3].Description(), want)
		}
	}
	if _, err := ToolSchemas("janitor", cfg, 0); err == nil {
		t.Fatal("unknown role accepted")
	}
}
