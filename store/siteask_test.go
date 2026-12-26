package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func askFor(site string) SiteAsk {
	return SiteAsk{Site: site, Why: "read the manual", Evidence: "https://example.org/a links to it"}
}

// askBench is a session with three claimed tasks, T1 to T3 by worker-1 to
// worker-3.
type askBench struct {
	*testing.T
	db *DB
}

func newAskBench(t *testing.T) askBench {
	db, _ := webDB(t, `{"sites":["example.org"]}`)
	b := askBench{t, db}
	for _, w := range []string{"worker-2", "worker-3"} {
		_, err := db.AddTask(context.Background(), Task{SessionID: "S1", Title: "for " + w}, 0, Actor{Agent: "planner"})
		b.must(err)
		b.claim(w)
	}
	return b
}

func (b askBench) must(err error) {
	b.Helper()
	if err != nil {
		b.Fatal(err)
	}
}

func (b askBench) claim(w string) string {
	b.Helper()
	t, ok, err := b.db.ClaimNextTask(context.Background(), "S1", w, Actor{Agent: w, RunID: "run-" + w})
	if !ok || err != nil {
		b.Fatal(ok, err)
	}
	return t.ID
}

// ask asks for a site; task "": as the planner.
func (b askBench) ask(site, w, task string) SiteReply {
	b.Helper()
	d, name := Decision{SessionID: "S1", TaskID: task, WaitUntil: time.Now().Add(time.Minute)}, w
	if task == "" {
		name = ""
	}
	r, err := b.db.AskSite(context.Background(), d, askFor(site), name, Actor{Agent: w, RunID: "run-" + w})
	b.must(err)
	return r
}

func (b askBench) answer(id, answer, note string) {
	b.Helper()
	_, err := b.db.AnswerDecision(context.Background(), "S1", id, answer, note, "Andy", Actor{Agent: "viewer"})
	b.must(err)
}

func (b askBench) timeOut(id string) {
	b.Helper()
	_, err := b.db.DefaultDecision(context.Background(), "S1", id, time.Now().Add(time.Hour), Actor{Agent: "runner"})
	b.must(err)
}

func (b askBench) status(tasks string, want ...string) {
	b.Helper()
	var got []string
	for _, id := range strings.Fields(tasks) {
		t, err := b.db.GetTask(context.Background(), "S1", id)
		b.must(err)
		got = append(got, t.Status)
	}
	if !slices.Equal(got, want) {
		b.Errorf("tasks %s are %v, want %v", tasks, got, want)
	}
}

func (b askBench) decisions(n int) []Decision {
	b.Helper()
	ds, err := b.db.SessionDecisions(context.Background(), "S1")
	b.must(err)
	if len(ds) != n {
		b.Fatalf("%d decisions, want %d: %+v", len(ds), n, ds)
	}
	return ds
}

// What happened in the session of 2026-12-26: a worker asks for
// login.microsoftonline.com and nobody answers in time; another worker then
// takes the task and asks for it again. The person sees one request, the
// second worker does not wait, and a late answer serves the whole team.
func TestASiteThatTimedOutIsNotAskedForAgain(t *testing.T) {
	const site = "login.microsoftonline.com"
	b := newAskBench(t)
	first := b.ask(site, "worker-1", "T1")
	if first.State != SiteAsked || first.Decision.ID != "D1" {
		t.Fatalf("%+v", first)
	}
	b.status("T1", TaskWaiting)
	b.timeOut("D1")
	b.status("T1", TaskOpen)
	if id := b.claim("worker-4"); id != "T1" {
		t.Fatal(id)
	}
	for range 2 {
		again := b.ask(site, "worker-4", "T1")
		if again.State != SiteUnanswered || again.Need != NeedHeld || again.Waits() || again.Decision.ID != "D1" || again.Decision.CreatedAt.IsZero() {
			t.Errorf("%+v", again)
		}
	}
	b.status("T1", TaskClaimed)
	d := b.decisions(1)[0]
	if d.Status != DecisionDefaulted || !d.Answerable() || len(d.Needs) != 0 || d.NewNeeds() != 0 {
		t.Errorf("%+v", d)
	}
	b.answer("D1", SiteAllow, "")
	b.status("T1", TaskClaimed) // nothing waited for it
	if r := b.ask(site, "worker-4", "T1"); r.State != SiteAllowed || r.Decision.ID != "D1" {
		t.Errorf("%+v", r)
	}
	if p := fetch(t, b.db, "S1", "https://"+site+"/x"); p.Refused != "" {
		t.Errorf("%+v", p)
	}
	b.decisions(1)
}

// needy asks for a site with a reason of the task's own.
func (b askBench) needy(site, w, task string) SiteReply {
	b.Helper()
	r, err := b.db.AskSite(context.Background(), Decision{SessionID: "S1", TaskID: task}, SiteAsk{Site: site, Why: "for " + task, Evidence: "found by " + w}, w, Actor{Agent: w, RunID: "run-" + w})
	b.must(err)
	return r
}

func needs(d Decision) (out []string) {
	for _, n := range d.Needs {
		out = append(out, n.TaskID+"/"+n.Agent+"/"+n.Why+"/"+n.Evidence)
	}
	return out
}

// While a request is open another task adds its need to it, once, and goes
// on without the site. A name below the site is the same request; one above it
// is another.
func TestNeedsOfAnOpenRequest(t *testing.T) {
	ctx := context.Background()
	b := newAskBench(t)
	b.ask("docs.test", "worker-1", "T1")
	if r := b.needy("docs.test", "worker-2", "T2"); r.State != SiteOpen || r.Need != NeedAdded || r.Waits() || r.Decision.ID != "D1" {
		t.Errorf("%+v", r)
	}
	if r := b.needy("www.docs.test", "worker-3", "T3"); r.State != SiteOpen || r.Need != NeedAdded || r.Decision.Site() != "docs.test" {
		t.Errorf("%+v", r)
	}
	for range 2 {
		if r := b.needy("docs.test", "worker-9", "T3"); r.Need != NeedHeld {
			t.Errorf("a task's second need: %+v", r)
		}
	}
	if r := b.ask("docs.test", "planner", ""); r.State != SiteOpen || r.Need != NeedAdded || !r.Decision.WantedBy("planner") {
		t.Errorf("%+v", r)
	}
	if r := b.ask("docs.test", "planner", ""); r.Need != NeedHeld {
		t.Errorf("%+v", r)
	}
	b.status("T1 T2 T3", TaskWaiting, TaskClaimed, TaskClaimed)
	d := b.decisions(1)[0]
	if got := needs(d); len(got) != 3 || got[0] != "T2/worker-2/for T2/found by worker-2" || got[1] != "T3/worker-3/for T3/found by worker-3" ||
		!slices.Equal(d.NeededBy(), []string{"T1", "T2", "T3"}) || !d.Concerns("T1") || !d.Concerns("T3") || d.Concerns("T4") || d.Concerns("") || d.NewNeeds() != 0 {
		t.Errorf("%q %+v", got, d)
	}
	if w, _ := b.db.WaitingDecisions(ctx); w["S1"] != 1 {
		t.Errorf("%v wait for the person", w)
	}
	// They came before the answer, so none is new to the person after it.
	b.answer("D1", SiteRefuse, "")
	if d := b.decisions(1)[0]; d.NewNeeds() != 0 || len(d.Needs) != 3 {
		t.Errorf("%+v", d)
	}
	b.status("T1 T2 T3", TaskOpen, TaskClaimed, TaskClaimed)
	if r := b.ask("deep.other.example", "planner", ""); r.State != SiteAsked {
		t.Errorf("%+v", r)
	}
	if r := b.ask("other.example", "planner", ""); r.State != SiteAsked {
		t.Errorf("the site above one asked for is more than was asked: %+v", r)
	}
}

// The task that asked first may go while others need the same site.
func TestRequestOutlivesItsTask(t *testing.T) {
	ctx, planner := context.Background(), Actor{Agent: "planner"}
	b := newAskBench(t)
	b.ask("docs.test", "worker-1", "T1")
	b.ask("docs.test", "worker-2", "T2")
	_, err := b.db.DropTask(ctx, "S1", "T1", "not needed", planner)
	b.must(err)
	b.status("T1 T2", TaskDropped, TaskClaimed)
	b.answer("D1", SiteRefuse, "")
	b.status("T1 T2", TaskDropped, TaskClaimed)
	// With nobody else in need it goes with its task, and may be asked again.
	b.ask("other.test", "worker-3", "T3")
	_, err = b.db.DropTask(ctx, "S1", "T3", "not needed", planner)
	b.must(err)
	if d := b.decisions(2)[1]; d.Status != DecisionCancelled {
		t.Errorf("%+v", d)
	}
	if r := b.ask("other.test", "planner", ""); r.State != SiteAsked {
		t.Errorf("%+v", r)
	}
}

// A refusal stands for the agents, who are told it at once with what the
// person said. More tasks may add their need, once each: the person is not
// asked again, and sees which came since their answer until they have had them
// before them.
func TestNeedsOfARefusedSite(t *testing.T) {
	ctx, viewer := context.Background(), Actor{Agent: "viewer"}
	b := newAskBench(t)
	b.ask("docs.test", "worker-1", "T1")
	b.needy("docs.test", "worker-2", "T2")
	b.answer("D1", SiteRefuse, "not one of ours")
	if u, err := b.db.SiteUpdates(ctx); err != nil || len(u) != 0 {
		t.Errorf("before any: %+v %v", u, err)
	}
	r := b.needy("www.docs.test", "worker-3", "T3")
	if r.State != SiteRefused || r.Need != NeedAdded || r.Waits() || r.Decision.Note != "not one of ours" || r.Decision.AnsweredAt.IsZero() {
		t.Errorf("%+v", r)
	}
	for _, x := range [][2]string{{"worker-3", "T3"}, {"worker-8", "T3"}, {"worker-2", "T2"}, {"worker-1", "T1"}} {
		if r := b.needy("docs.test", x[0], x[1]); r.State != SiteRefused || r.Need != NeedHeld {
			t.Errorf("%v: %+v", x, r)
		}
	}
	b.status("T1 T2 T3", TaskOpen, TaskClaimed, TaskClaimed)
	if w, _ := b.db.WaitingDecisions(ctx); w["S1"] != 0 {
		t.Errorf("%v wait for the person", w)
	}
	if p := fetch(t, b.db, "S1", "https://docs.test/"); p.Refused == "" {
		t.Errorf("%+v", p)
	}
	s, err := b.db.SessionSites(ctx, "S1")
	if err != nil || len(s.Refused) != 1 || s.Refused[0].Site != "docs.test" || s.Refused[0].Note != "not one of ours" || s.Refused[0].Tasks != 3 || len(s.Unanswered) != 0 {
		t.Errorf("%+v %v", s, err)
	}
	news := func(want int) {
		t.Helper()
		d := b.decisions(1)[0]
		u, err := b.db.SiteUpdates(ctx)
		if d.NewNeeds() != want || err != nil || want == 0 && len(u) != 0 || want > 0 && (len(u["S1"]) != 1 || u["S1"][0] != SiteUpdate{Decision: "D1", Site: "docs.test", Tasks: 1 + len(d.Needs), New: want}) {
			t.Errorf("%d new, want %d; %+v %v", d.NewNeeds(), want, u, err)
		}
	}
	see := func(n int) error {
		_, err := b.db.SeeSiteNeeds(ctx, "S1", "D1", n, "Andy", viewer)
		return err
	}
	news(1)
	for _, n := range []int{0, 3, -1} {
		if see(n) == nil {
			t.Errorf("%d of 2 needs were seen", n)
		}
	}
	b.must(see(1)) // the one from before the answer: nothing new was seen
	news(1)
	b.must(see(2))
	news(0)
	_, err = b.db.AddTask(ctx, Task{SessionID: "S1", Title: "more"}, 0, Actor{Agent: "planner"})
	b.must(err)
	b.needy("docs.test", "worker-4", "T4")
	b.must(see(2)) // a page from before it
	news(1)
	// It holds after the session has ended, and there too it can be seen.
	_, err = b.db.EndSession(ctx, "S1", "goal_met", "", viewer)
	b.must(err)
	news(1)
	b.must(see(3))
	news(0)
	if _, err := b.db.SeeSiteNeeds(ctx, "S1", "D9", 1, "Andy", viewer); !errors.Is(err, ErrNotFound) {
		t.Error(err)
	}
}

func TestNeedsAreCapped(t *testing.T) {
	ctx := context.Background()
	b := newAskBench(t)
	b.ask("docs.test", "planner", "")
	b.answer("D1", SiteRefuse, "")
	for i := range MaxSiteNeeds {
		if r := b.ask("docs.test", "helper-"+strings.Repeat("x", i), ""); r.Need != NeedAdded {
			t.Fatalf("%d: %+v", i, r)
		}
	}
	if r := b.needy("docs.test", "worker-1", "T1"); r.State != SiteRefused || r.Need != NeedFull || len(r.Decision.Needs) != MaxSiteNeeds {
		t.Errorf("%+v", r)
	}
	for _, ask := range []SiteAsk{{Site: "docs.test", Evidence: "x"}, {Site: "docs.test", Why: "x"}, {Site: "docs.test", Why: strings.Repeat("x", MaxSiteWhy+1), Evidence: "x"}} {
		if _, err := b.db.AskSite(ctx, Decision{SessionID: "S1", TaskID: "T2"}, ask, "worker-2", Actor{Agent: "worker-2"}); err == nil {
			t.Errorf("%+v was taken", ask)
		}
	}
}

// The person changes their mind as often as they like, while the session runs
// and after it has ended; every answer stays on record.
func TestThePersonChangesTheirAnswer(t *testing.T) {
	ctx, viewer := context.Background(), Actor{Agent: "viewer"}
	b := newAskBench(t)
	b.ask("docs.test", "worker-1", "T1")
	b.answer("D1", SiteRefuse, "not one of ours")
	b.needy("docs.test", "worker-2", "T2")
	may := func(want bool) {
		t.Helper()
		if p := fetch(t, b.db, "S1", "https://docs.test/"); (p.Refused == "") != want {
			t.Errorf("%+v", p)
		}
	}
	may(false)
	if _, err := b.db.AnswerDecision(ctx, "S1", "D1", SiteRefuse, "", "Andy", viewer); !errors.Is(err, ErrDecisionState) {
		t.Errorf("refused twice: %v", err)
	}
	b.answer("D1", SiteAllow, "looked at it again")
	if d := b.decisions(1)[0]; !d.SiteApproved() || !d.Changed() || d.Late() || d.NewNeeds() != 0 {
		t.Errorf("%+v", d)
	}
	may(true)
	if r := b.needy("docs.test", "worker-3", "T3"); r.State != SiteAllowed || r.Need != "" {
		t.Errorf("%+v", r)
	}
	b.answer("D1", SiteRefuse, "enough")
	may(false)
	if r := b.needy("docs.test", "worker-3", "T3"); r.State != SiteRefused || r.Need != NeedAdded || r.Decision.NewNeeds() != 1 || r.Decision.Note != "enough" {
		t.Errorf("%+v", r)
	}
	b.status("T1 T2 T3", TaskOpen, TaskClaimed, TaskClaimed)
	// Another kind of decision, once answered, stays so.
	q, err := b.db.AskDecision(ctx, Decision{SessionID: "S1", Kind: "planner_question", Question: "q", Options: []string{SiteRefuse, SiteAllow}, Default: SiteRefuse}, "", worker)
	b.must(err)
	b.answer(q.ID, SiteRefuse, "")
	if _, err := b.db.AnswerDecision(ctx, "S1", q.ID, SiteAllow, "", "Andy", viewer); !errors.Is(err, ErrDecisionState) {
		t.Error(err)
	}
	b.ask("open.test", "planner", "") // nobody answers this one
	_, err = b.db.EndSession(ctx, "S1", "goal_met", "", viewer)
	b.must(err)
	b.answer("D1", SiteAllow, "for the next goal")
	b.answer("D3", SiteAllow, "")
	if _, err := b.db.AnswerDecision(ctx, "S1", q.ID, SiteAllow, "", "Andy", viewer); !errors.Is(err, ErrSessionEnded) && !errors.Is(err, ErrDecisionState) {
		t.Error(err)
	}
	ds := b.decisions(3)
	var said []string
	for _, a := range ds[0].Answers {
		if a.At.IsZero() || a.By != "Andy" {
			t.Errorf("%+v", a)
		}
		said = append(said, a.Answer+": "+a.Note)
	}
	if want := []string{"refuse: not one of ours", "allow: looked at it again", "refuse: enough", "allow: for the next goal"}; !slices.Equal(said, want) {
		t.Errorf("%q", said)
	}
	if got := ApprovedSites(ds); !slices.Equal(got, []string{"docs.test", "open.test"}) {
		t.Errorf("%q", got)
	}
}

// Before schema version 14 a site could be asked for twice: the person's last
// answer is the one that holds, on whichever of the two they gave it.
func TestTwoOldRequestsForOneSite(t *testing.T) {
	ctx := context.Background()
	b := newAskBench(t)
	b.ask("docs.test", "planner", "")
	b.ask("other.test", "planner", "")
	_, err := b.db.db.ExecContext(ctx, `UPDATE board_decisions SET why = '', evidence = '', context = 'Site: docs.test
Reason: the manual is there'`)
	b.must(err)
	b.answer("D1", SiteAllow, "")
	b.answer("D2", SiteAllow, "")
	b.answer("D2", SiteRefuse, "")
	if got := ApprovedSites(b.decisions(2)); len(got) != 0 {
		t.Errorf("still allowed: %q", got)
	}
	if p := fetch(t, b.db, "S1", "https://docs.test/"); p.Refused == "" {
		t.Errorf("%+v", p)
	}
	b.answer("D1", SiteRefuse, "")
	b.answer("D1", SiteAllow, "")
	if got := ApprovedSites(b.decisions(2)); !slices.Equal(got, []string{"docs.test"}) {
		t.Errorf("%q", got)
	}
}

func TestSessionSites(t *testing.T) {
	ctx := context.Background()
	b := newAskBench(t)
	b.ask("open.test", "planner", "")
	b.ask("late.test", "planner", "")
	b.timeOut("D2")
	b.ask("yes.test", "planner", "")
	b.answer("D3", SiteAllow, "")
	b.ask("sub.wide.test", "planner", "")
	b.answer("D4", SiteRefuse, "")
	b.ask("wide.test", "planner", "")
	b.answer("D5", SiteAllow, "")
	s, err := b.db.SessionSites(ctx, "S1")
	if err != nil || !slices.Equal(s.Allowed, []string{"example.org", "yes.test", "wide.test"}) || len(s.Refused) != 0 || len(s.Unanswered) != 2 ||
		s.Unanswered[0].Site != "open.test" || s.Unanswered[1].Site != "late.test" || s.Unanswered[1].At.IsZero() {
		t.Errorf("%+v %v", s, err)
	}
}

// A request stored before schema version 14 has one reason, in its context.
func TestAnOldSiteRequest(t *testing.T) {
	ctx := context.Background()
	b := newAskBench(t)
	b.ask("docs.test", "planner", "")
	_, err := b.db.db.ExecContext(ctx, `UPDATE board_decisions SET why = '', evidence = '', context = 'Site: docs.test
Reason: the manual is there', question = 'planner asks to read the website docs.test'`)
	b.must(err)
	d := b.decisions(1)[0]
	if d.Site() != "docs.test" || d.Why != "" || d.SiteReason() != "the manual is there" {
		t.Errorf("%+v", d)
	}
	b.answer("D1", SiteAllow, "")
	if !b.decisions(1)[0].SiteApproved() {
		t.Error("it cannot be allowed")
	}
}

// A database of version 13 gets the two columns and keeps its requests: a site
// refused there in a session that has ended can be allowed, and the follow-on
// goal reads it.
func TestMigrateV13(t *testing.T) {
	ctx, viewer := context.Background(), Actor{Agent: "viewer"}
	path := filepath.Join(t.TempDir(), "af.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	webSession1(t, db, "S1", `{"sites":["example.org"]}`)
	_, err = db.AskSite(ctx, Decision{SessionID: "S1"}, askFor("docs.test"), "", worker)
	must(err)
	no := strings.Repeat("not one of ours ", 40)
	_, err = db.AnswerDecision(ctx, "S1", "D1", SiteRefuse, no, "Andy", viewer)
	must(err)
	_, err = db.EndSession(ctx, "S1", "goal_met", "", viewer)
	must(err)
	for _, q := range []string{`UPDATE board_decisions SET context = 'Site: docs.test
Reason: the manual is there', question = 'worker-1 asks to read the website docs.test'`,
		`ALTER TABLE board_decisions DROP COLUMN why`, `ALTER TABLE board_decisions DROP COLUMN evidence`, `ALTER TABLE findings DROP COLUMN headline`, `ALTER TABLE tasks DROP COLUMN uses_json`, `ALTER TABLE tasks DROP COLUMN used_json`, `ALTER TABLE session_reports DROP COLUMN uses_json`,
		`PRAGMA user_version = 13`} {
		_, err := db.db.ExecContext(ctx, q)
		must(err)
	}
	db.Close()
	db, err = Open(path)
	must(err)
	defer db.Close()
	d, err := db.GetDecision(ctx, "S1", "D1")
	if err != nil || d.Site() != "docs.test" || d.Why != "" || !d.SiteRefused() || !d.Changeable() {
		t.Fatalf("%+v %v", d, err)
	}
	d, err = db.AnswerDecision(ctx, "S1", "D1", SiteAllow, "", "Andy", viewer)
	must(err)
	_, err = db.AddGoal(ctx, "S1", "use the manual", "Andy", "", viewer)
	must(err)
	_, err = db.StartNextGoal(ctx, "S1", "Andy", viewer)
	must(err)
	db.UseWeb(&fakeWeb{})
	if p := fetch(t, db, "S1", "https://docs.test/"); p.Refused != "" || p.Status != 200 {
		t.Errorf("%+v", p)
	}
	d, err = db.GetDecision(ctx, "S1", "D1")
	if err != nil || len(d.Answers) != 2 || d.Answers[0].Answer != SiteRefuse || d.Answers[0].Note != strings.TrimSpace(no) || d.Answers[1].Answer != SiteAllow {
		t.Errorf("%+v %v", d.Answers, err)
	}
}
