package serve

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// seedHold adds session S4 (hold): T1 waits on held decision D1 and the
// session is parked; and session S5 (default_after): D1 defaulted and was
// then answered late with a note, reopening T1.
func seedHold(t *testing.T, path string) {
	t.Helper()
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	runner := store.Actor{Agent: board.RunnerAgent}
	for _, id := range []string{"S4", "S5"} {
		cfg := board.Defaults()
		cfg.Root = t.TempDir()
		cfg.Escalation.Kinds = []string{board.EscTaskFailed}
		cfg.Escalation.Unanswered = board.UnansweredHold
		if id == "S5" {
			cfg.Escalation.Unanswered = board.UnansweredDefaultAfter
		}
		if _, err := board.CreateSession(ctx, w, "count "+id, cfg, store.Session{ID: id, BriefSetBy: "test"}, store.Actor{Agent: "chat"}); err != nil {
			t.Fatal(err)
		}
		w.StartSession(ctx, id, map[string]any{"pid": 1}, runner)
		w.AddTask(ctx, store.Task{SessionID: id, Title: "count"}, 0, store.Actor{Agent: "planner"})
		w.ClaimTask(ctx, id, "T1", "worker-1", store.Actor{Agent: "worker-1"})
		d := store.Decision{SessionID: id, TaskID: "T1", Kind: board.KindTaskFailed, Question: "T1 failed: retry?",
			Options: []string{board.OptionLeaveFailed, board.OptionTryAgain}, Default: board.OptionLeaveFailed, FailOption: board.OptionLeaveFailed}
		if id == "S5" {
			d.WaitUntil = time.Now().Add(-time.Second)
		}
		if _, err := w.AskDecision(ctx, d, "worker-1", runner); err != nil {
			t.Fatal(err)
		}
	}
	w.AppendEvent(ctx, store.Event{SessionID: "S4", Agent: board.RunnerAgent, Type: store.EventSessionParked, DataJSON: `{}`})
	if _, err := w.DefaultDecision(ctx, "S5", "D1", time.Now(), runner); err != nil {
		t.Fatal(err)
	}
	if _, err := w.AnswerDecision(ctx, "S5", "D1", board.OptionTryAgain, "use grep to search", board.ChatBy("R9"), store.Actor{Agent: "chat"}); err != nil {
		t.Fatal(err)
	}
}

func TestBoardAPIWaitingParkedAndLate(t *testing.T) {
	_, h, path := newWriteServer(t)
	seedBoard(t, path)
	seedHold(t, path)

	var wt boardWaitingJSON
	getJSON(t, h, "/api/board/waiting", &wt)
	if wt.Total != 1 || len(wt.Sessions) != 1 || wt.Sessions[0].ID != "S4" || wt.Sessions[0].Waiting != 1 || !wt.Sessions[0].Parked ||
		wt.Sessions[0].RunnerGone || wt.Sessions[0].Goal != "count S4" {
		t.Fatalf("waiting %+v", wt)
	}

	var list struct {
		Sessions []sessionListItemJSON `json:"sessions"`
	}
	getJSON(t, h, "/api/board/sessions", &list)
	found := 0
	for _, s := range list.Sessions {
		switch s.ID {
		case "S4":
			found++
			if s.WaitingForYou != 1 || !s.Parked {
				t.Fatalf("S4 in the list %+v", s)
			}
		case "S5":
			found++
			if s.WaitingForYou != 0 || s.Parked {
				t.Fatalf("S5 in the list %+v", s)
			}
		}
	}
	if found != 2 {
		t.Fatalf("list %+v", list.Sessions)
	}

	var d boardDetailJSON
	getJSON(t, h, "/api/board/sessions/S4", &d)
	if !d.Park.Parked || d.Park.Since == "" || d.Park.RunnerGone || d.WaitingForYou != 1 || d.Settings.Unanswered != board.UnansweredHold {
		t.Fatalf("S4 park %+v waiting %d settings %+v", d.Park, d.WaitingForYou, d.Settings)
	}
	if d1 := d.Decisions[0]; !d1.Held || d1.WaitUntil != "" || !d1.Answerable || d1.Late {
		t.Fatalf("S4 D1 %+v", d1)
	}

	getJSON(t, h, "/api/board/sessions/S5", &d)
	if d.Park.Parked || d.WaitingForYou != 0 || d.Settings.Unanswered != board.UnansweredDefaultAfter {
		t.Fatalf("S5 park %+v waiting %d settings %+v", d.Park, d.WaitingForYou, d.Settings)
	}
	d1 := d.Decisions[0]
	if d1.Held || !d1.Late || d1.DefaultedAt == "" || d1.Answerable || !d1.AnsweredByChat || d1.Note != "use grep to search" || !strings.Contains(d1.State, "late") {
		t.Fatalf("S5 D1 %+v", d1)
	}
	var t1 boardTaskJSON
	for _, tk := range d.Tasks {
		if tk.ID == "T1" {
			t1 = tk
		}
	}
	if t1.Status != store.TaskOpen || len(t1.PersonSaid) != 1 || !strings.Contains(t1.PersonSaid[0], "use grep to search") {
		t.Fatalf("S5 T1 %+v", t1)
	}
}

// The chat send carries the unanswered setting as one fixed argument.
func TestChatUnansweredArgument(t *testing.T) {
	s, h, path := namedServer(t)
	root := corpusRoot(t, s)
	seedBoard(t, path)
	rec := writeReq(t, h, http.MethodPost, "/api/chat/send", map[string]any{"message": "m", "root": root, "unanswered": "default_after"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("chat = %d %s", rec.Code, rec.Body.String())
	}
	waitJob(t, h, ended)
	if out := decode[jobOut](t, rec); !slices.Contains(out.Job.Args, "-unanswered=default_after") {
		t.Fatalf("args %q", out.Job.Args)
	}
	for _, v := range []any{"sometimes", "hold -max-model-calls=9", 3} {
		if rec := writeReq(t, h, http.MethodPost, "/api/chat/send", map[string]any{"message": "m", "root": root, "unanswered": v}); rec.Code != http.StatusBadRequest {
			t.Errorf("unanswered %v = %d %s", v, rec.Code, rec.Body.String())
		}
	}
}
