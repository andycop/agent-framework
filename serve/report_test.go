package serve

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// The planner's report in the payloads: each goal's own, in full in the
// session detail and clipped in the list, with its version and time, and
// every version through the reports route.
func TestGoalReportPayload(t *testing.T) {
	s, h, path, _ := limitServer(t)
	root := corpusRoot(t, s)
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	cfg := settingsBase()
	cfg.Root = root
	sess, err := board.CreateSession(ctx, w, "map the repo", cfg, store.Session{}, store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/board/sessions/" + sess.ID
	var detail boardDetailJSON
	getJSON(t, h, base, &detail)
	if g := detail.Session.Goals[0]; g.Report != "" || g.ReportVersion != 0 || g.ReportUpdated != "" {
		t.Fatalf("before any report: %+v", g)
	}
	v0 := detail.Version

	a := store.Actor{Agent: board.RolePlanner, RunID: "p1"}
	long := "## Findings\n" + strings.Repeat("F1 is established. ", 60)
	for i, text := range []string{"first", long} {
		if _, err := w.AddReport(ctx, store.Report{SessionID: sess.ID, Text: text, Wake: i + 1, Closing: i == 1}, a); err != nil {
			t.Fatal(err)
		}
	}
	getJSON(t, h, base, &detail)
	if g := detail.Session.Goals[0]; g.Report != strings.TrimSpace(long) || g.ReportVersion != 2 || g.ReportUpdated == "" {
		t.Fatalf("detail %+v", g)
	}
	if detail.Version == v0 {
		t.Error("a new report did not change the session's version")
	}
	var list struct {
		Sessions []sessionListItemJSON `json:"sessions"`
	}
	getJSON(t, h, "/api/board/sessions", &list)
	if g := list.Sessions[0].Goals[0]; len([]rune(g.Report)) > 320 || !strings.HasPrefix(g.Report, "## Findings") || g.ReportVersion != 2 {
		t.Fatalf("list %+v", g)
	}

	var hist struct {
		Goal    int              `json:"goal"`
		Reports []goalReportJSON `json:"reports"`
	}
	getJSON(t, h, base+"/goals/1/reports", &hist)
	if rs := hist.Reports; hist.Goal != 1 || len(rs) != 2 || rs[0].Text != "first" || rs[0].Run != "p1" || rs[0].Wake != 1 || rs[0].Closing || !rs[1].Closing || rs[1].At == "" {
		t.Fatalf("history %+v", hist)
	}
	for target, want := range map[string]int{base + "/goals/2/reports": http.StatusNotFound, base + "/goals/x/reports": http.StatusBadRequest,
		"/api/board/sessions/S-none/goals/1/reports": http.StatusNotFound} {
		if rec := do(h, http.MethodGet, target, testHost); rec.Code != want {
			t.Errorf("%s = %d, want %d", target, rec.Code, want)
		}
	}
}

// The closing turn's allowance is a setting with this server's ceiling.
func TestClosingCallsSetting(t *testing.T) {
	s, _, _, _ := limitServer(t)
	for _, g := range s.settingsGroups(settingsBase()) {
		for _, f := range g.Fields {
			if f.Key == "limits.closing_calls" {
				if f.Max == nil || *f.Max != ceilClosingCalls || f.Min == nil || *f.Min != 0 || f.Default != board.DefaultClosingCalls || f.Help == "" {
					t.Fatalf("field %+v", f)
				}
				return
			}
		}
	}
	t.Fatal("no limits.closing_calls in the settings")
}
