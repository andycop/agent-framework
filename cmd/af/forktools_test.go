package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/adapter"
	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/fork"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/tools"
)

// recorder answers with a read_file call, then text, keeping each request.
type recorder struct{ reqs []llm.CompletionRequest }

func (r *recorder) Stream(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	r.reqs = append(r.reqs, req)
	n := len(r.reqs)
	return func(yield func(llm.StreamEvent, error) bool) {
		evs := []llm.StreamEvent{{Type: llm.SETextDelta, Text: "done"}, {Type: llm.SEMessageDelta, StopReason: "end_turn"}, {Type: llm.SEMessageStop}}
		if n == 1 {
			evs = []llm.StreamEvent{{Type: llm.SEToolUseStart, ToolID: "c1", ToolName: "read_file"},
				{Type: llm.SEToolInputJSON, Text: `{"path":"a.txt"}`}, {Type: llm.SEMessageDelta, StopReason: "tool_use"}, {Type: llm.SEMessageStop}}
		}
		for _, ev := range evs {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func (r *recorder) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, errors.New("not used")
}

// A worker run of the board and a chat run fork in step mode with exactly
// the tool definitions they sent; forward mode is refused.
func TestForkBoardAndChatRuns(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "af.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := tools.NewRoot(dir, tools.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	rootJSON, _ := json.Marshal(dir)
	cfg, err := board.ParseConfig(`{"root":` + string(rootJSON) + `}`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSession(ctx, store.Session{ID: "s1", Goal: "g", ConfigJSON: cfg.JSON(), StartedAt: time.Now()}, store.Actor{}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, role := range []string{board.RoleWorker, board.RoleChat} {
		wait := time.Duration(0)
		if role == board.RoleChat {
			wait = 45 * time.Second
		}
		bt, err := board.ToolSchemas(role, cfg, wait)
		if err != nil {
			t.Fatal(err)
		}
		ft, _ := board.FileTools(root, []string{"read_file", "grep"})
		ts := append(ft, bt...)
		rec := &recorder{}
		c := adapter.Config{Provider: rec, Model: "m", Store: db, Tools: ts, Task: "t", MaxTurns: 5, System: []string{"sys"},
			AgentRole: role, AgentName: role + "-1"}
		if role == board.RoleChat {
			// As af chat records them: the board configuration as JSON, and
			// the wait limit, which appears in wait_session's description.
			c.Extra = map[string]any{"board_config": json.RawMessage(cfg.JSON()), "chat_max_wait": board.Duration(wait)}
		} else {
			c.SessionID = "s1"
		}
		res, err := adapter.Run(ctx, c)
		if err != nil || res.Err != nil {
			t.Fatalf("%s parent: %v %v", role, err, res.Err)
		}
		ids = append(ids, res.RunID)
		parent, _ := db.FindRun(ctx, res.RunID)
		rows, _ := db.Rows(ctx, res.RunID)
		plan, err := fork.NewPlan(fork.Spec{From: parent.ID, At: 2, Mode: adapter.ModeStep, Repeats: 1, Control: true, MaxRuns: 4},
			parent, rows, "http://gw/v1")
		if err != nil {
			t.Fatal(err)
		}
		// The recorded definitions are sent as they are; a run recorded
		// before they were kept has its tools rebuilt, which here gives the
		// same bytes.
		jsonOf := func(v any) string { raw, _ := json.Marshal(v); return string(raw) }
		want := rec.reqs[1].Tools
		if len(plan.Config.ToolSchemas) != len(want) {
			t.Fatalf("%s: the parent recorded %d tool definitions", role, len(plan.Config.ToolSchemas))
		}
		for _, recorded := range []bool{true, false} {
			p := plan
			if !recorded {
				p.Config.ToolSchemas = nil
			}
			got, err := forkTools(ctx, db, p, root)
			if err != nil {
				t.Fatalf("%s: %v", role, err)
			}
			if jsonOf(tool.NewRegistry(got...).Schemas()) != jsonOf(want) {
				t.Fatalf("%s (recorded %v): tool definitions differ:\n%+v\n%+v", role, recorded, tool.NewRegistry(got...).Schemas(), want)
			}
			if d := toolDrift(got, plan.Config.ToolSchemas); d != "" {
				t.Fatalf("%s: drift reported for identical tools: %s", role, d)
			}
			if recorded {
				if _, err := got[0].Call(ctx, json.RawMessage(`{}`), nil); err == nil {
					t.Fatalf("%s: a recorded tool ran", role)
				}
			}
		}
		// A definition that changed since the parent ran is reported.
		changed := append([]llm.ToolSchema(nil), plan.Config.ToolSchemas...)
		changed[len(changed)-1].Description += " (default 60, at most 45)"
		rebuilt, _ := forkTools(ctx, db, plan, root)
		if d := toolDrift(rebuilt, changed); !strings.Contains(d, "is defined differently from the parent's") {
			t.Fatalf("%s: drift %q", role, d)
		}
		plan.Spec.Mode = adapter.ModeForward
		if err := boardForkable(plan); err == nil || !strings.Contains(err.Error(), "only --mode step") {
			t.Fatalf("%s forward: %v", role, err)
		}
	}
	db.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"next"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	t.Setenv("AF_BASE_URL", srv.URL+"/v1")
	for _, id := range ids {
		if err := run(ctx, []string{"fork", "--from", id, "--at", "2", "--mode", "forward", "--root", dir, "--dry-run", "--db", dbPath}, io.Discard); err == nil ||
			!strings.Contains(err.Error(), "only --mode step") {
			t.Fatalf("forward fork of %s: %v", id, err)
		}
		var out strings.Builder
		if err := run(ctx, []string{"fork", "--from", id, "--at", "2", "--db", dbPath}, &out); err != nil ||
			!strings.Contains(out.String(), "reason=step_complete  prime=stateless  view=same") {
			t.Fatalf("step fork of %s: %v\n%s", id, err, out.String())
		}
	}
}
