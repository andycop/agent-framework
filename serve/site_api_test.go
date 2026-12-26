package serve

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

type sitePayload struct {
	Web           sessionWebJSON      `json:"web"`
	Decisions     []boardDecisionJSON `json:"decisions"`
	SiteUpdates   int                 `json:"site_updates"`
	WaitingForYou int                 `json:"waiting_for_you"`
}

// A request for a website comes in its three parts, in the payload and in the
// export, with the tasks that need it too and what the person said. Needs that
// come after the answer are counted, and are no prompt.
func TestSiteRequestInThePayload(t *testing.T) {
	ctx := context.Background()
	_, h, path := newWriteServer(t)
	seedBoard(t, path)
	w := webSession(t, path)
	need := func(agent, want string) {
		t.Helper()
		if r, err := w.AskSite(ctx, store.Decision{SessionID: "S-web"}, store.SiteAsk{Site: "www.other.test", Why: "x of " + agent, Evidence: "y"}, "", store.Actor{Agent: agent}); err != nil || r.State != want || r.Need != store.NeedAdded {
			t.Fatalf("%+v %v", r, err)
		}
	}
	need("planner", store.SiteOpen)
	var d sitePayload
	getJSON(t, h, "/api/board/sessions/S-web", &d)
	x := d.Decisions[0]
	if len(d.Decisions) != 1 || x.Site != "other.test" || x.Why != "read the dates" || x.Evidence != "https://example.org/a links to it" || x.Reason != "" || x.AskedBy != "worker-1" ||
		len(x.Entries) != 1 || x.Entries[0].Agent != "planner" || x.Entries[0].Why != "x of planner" || x.Entries[0].New || x.NewSinceAnswer != 0 || x.Changeable || !x.Answerable {
		t.Errorf("%+v", x)
	}
	if _, err := w.AnswerDecision(ctx, "S-web", "D1", store.SiteRefuse, "not ours", "Andy", store.Actor{Agent: "person"}); err != nil {
		t.Fatal(err)
	}
	need("reviewer", store.SiteRefused)
	need("helper", store.SiteRefused)
	if _, err := w.EndSession(ctx, "S-web", "goal_met", "", store.Actor{Agent: "runner"}); err != nil {
		t.Fatal(err)
	}
	getJSON(t, h, "/api/board/sessions/S-web", &d)
	x = d.Decisions[0]
	if !x.Changeable || x.Note != "not ours" || x.Answerable || x.NewSinceAnswer != 2 || x.Entries[0].New || !x.Entries[1].New || !x.Entries[2].New || len(x.Answers) != 1 || x.Answers[0].By != "Andy" || d.SiteUpdates != 1 || d.WaitingForYou != 0 {
		t.Errorf("%+v", d)
	}
	var waiting boardWaitingJSON
	getJSON(t, h, "/api/board/waiting", &waiting)
	if waiting.Total != 0 || slices.ContainsFunc(waiting.Sessions, func(s boardWaitingSessionJSON) bool { return s.ID == "S-web" }) ||
		len(waiting.Updated) != 1 || waiting.Updated[0].ID != "S-web" || waiting.Updated[0].Requests[0].Site != "other.test" || waiting.Updated[0].Requests[0].New != 2 {
		t.Errorf("%+v", waiting)
	}
	dir, err := ExportSession(ctx, ExportOptions{DB: w, DBPath: path, Out: filepath.Join(t.TempDir(), "out")}, "S-web")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "board.json"))
	for _, want := range []string{"read the dates", "https://example.org/a links to it", "other.test", "not ours", "x of reviewer"} {
		if err != nil || !strings.Contains(string(b), want) {
			t.Errorf("the export lacks %q: %v", want, err)
		}
	}
}

// The person changes their answer on a website and says what they have seen,
// also after the session has ended, and opens a closed site: an agent can do
// none of it.
func TestSiteAnswersAreThePersons(t *testing.T) {
	ctx := context.Background()
	_, h, path := newWriteServer(t)
	seedBoard(t, path)
	w := webSession(t, path)
	person := store.Actor{Agent: "person"}
	if _, err := w.AnswerDecision(ctx, "S-web", "D1", store.SiteRefuse, "not ours", "Andy", person); err != nil {
		t.Fatal(err)
	}
	if _, err := w.AskSite(ctx, store.Decision{SessionID: "S-web"}, store.SiteAsk{Site: "other.test", Why: "x", Evidence: "y"}, "", store.Actor{Agent: "planner"}); err != nil {
		t.Fatal(err)
	}
	var ran []string
	old := boardStopCommand
	t.Cleanup(func() { boardStopCommand = old })
	boardStopCommand = func(ctx context.Context, _ string, args, _ []string) (string, error) {
		ran = args
		get := func(name string) string {
			for _, a := range args {
				if v, ok := strings.CutPrefix(a, name+"="); ok {
					return v
				}
			}
			return ""
		}
		var err error
		switch args[1] {
		case "reopen-site":
			err = w.ReopenSite(ctx, args[2], args[3], get("--by"), person)
		case "seen":
			n, _ := strconv.Atoi(get("--entries"))
			_, err = w.SeeSiteNeeds(ctx, args[2], args[3], n, get("--by"), person)
		default:
			_, err = w.AnswerDecision(ctx, args[2], args[3], get("--answer"), "", get("--by"), person)
		}
		return "", err
	}
	post := func(target, body string, opts ...reqOpt) (int, string) {
		rec := send(h, http.MethodPost, target, body, append([]reqOpt{withHeader(TokenHeader, tokenOf(h)), withHeader("Origin", testOrigin),
			withHeader("Content-Type", "application/json")}, opts...)...)
		return rec.Code, rec.Body.String()
	}
	agent := []reqOpt{withHeader(ActorHeader, "agent"), withHeader(AgentHeader, "tour")}
	const answer, seen = "/api/board/sessions/S-web/decisions/D1/answer", "/api/board/sessions/S-web/decisions/D1/seen"
	news := func(want int) {
		t.Helper()
		if d, err := w.GetDecision(ctx, "S-web", "D1"); err != nil || d.NewNeeds() != want {
			t.Errorf("%d new, want %d: %v", d.NewNeeds(), want, err)
		}
	}
	for _, c := range []struct {
		target, body string
		opts         []reqOpt
		want         int
	}{
		{answer, `{"answer":"allow"}`, agent, http.StatusForbidden}, {answer, `{"answer":"refuse"}`, nil, http.StatusConflict},
		{seen, `{"entries":1}`, agent, http.StatusForbidden}, {seen, `{"entries":0}`, nil, http.StatusBadRequest}, {seen, `{"entries":2}`, nil, http.StatusBadRequest},
		{"/api/board/sessions/S-web/decisions/D9/seen", `{"entries":1}`, nil, http.StatusNotFound}, {"/api/board/sessions/S-web/decisions/--x/seen", `{"entries":1}`, nil, http.StatusBadRequest},
	} {
		if code, body := post(c.target, c.body, c.opts...); code != c.want {
			t.Errorf("%s %s: %d %s", c.target, c.body, code, body)
		}
	}
	if ran != nil {
		t.Fatalf("ran %q", ran)
	}
	news(1)

	// Five failures close example.org.
	w.UseWeb(downPages{})
	for range 5 {
		id, err := w.StartWebFetch(ctx, "S-web", "", "https://example.org/", store.Actor{Agent: "worker-1", RunID: "run-1"})
		if err != nil {
			t.Fatal(err)
		}
		for done := false; !done; time.Sleep(time.Millisecond) {
			if _, done, err = w.WebFetchResult(ctx, "S-web", id); err != nil {
				t.Fatal(err)
			}
		}
	}
	var d sitePayload
	getJSON(t, h, "/api/board/sessions/S-web", &d)
	if c := d.Web.Closed; len(c) != 1 || c[0].Host != "example.org" || c[0].Failures != 5 || d.Web.SiteFailures != 5 || d.Web.PerTask != 40 {
		t.Fatalf("%+v", d.Web.WebUse)
	}
	ran = nil
	const reopen = "/api/board/sessions/S-web/sites/example.org/reopen"
	for target, want := range map[string]int{"/api/board/sessions/S-web/sites/www.example.org/reopen": http.StatusConflict,
		"/api/board/sessions/S-web/sites/--force/reopen": http.StatusBadRequest, "/api/board/sessions/S-none/sites/example.org/reopen": http.StatusNotFound} {
		if code, body := post(target, `{}`); code != want {
			t.Errorf("%s: %d %s", target, code, body)
		}
	}
	if code, body := post(reopen, `{}`, agent...); code != http.StatusForbidden || !strings.Contains(body, "for the person to decide") {
		t.Errorf("an agent: %d %s", code, body)
	}
	if ran != nil {
		t.Fatalf("ran %q", ran)
	}
	if code, body := post(reopen, `{}`); code != http.StatusOK || !slices.Equal(ran, []string{"board", "reopen-site", "S-web", "example.org", "--db=" + path, "--by=person (viewer)"}) {
		t.Errorf("%d %s %q", code, body, ran)
	}
	getJSON(t, h, "/api/board/sessions/S-web", &d)
	if len(d.Web.Closed) != 0 {
		t.Errorf("%+v", d.Web.Closed)
	}

	// The rest is after the session has ended.
	if _, err := w.EndSession(ctx, "S-web", "goal_met", "", store.Actor{Agent: "runner"}); err != nil {
		t.Fatal(err)
	}
	if code, body := post(seen, `{"entries":1}`); code != http.StatusOK || !slices.Equal(ran, []string{"board", "seen", "S-web", "D1", "--entries=1", "--db=" + path, "--by=person (viewer)"}) {
		t.Errorf("%d %s %q", code, body, ran)
	}
	news(0)
	if code, body := post(answer, `{"answer":"allow"}`, agent...); code != http.StatusForbidden {
		t.Errorf("an agent: %d %s", code, body)
	}
	if code, body := post(answer, `{"answer":"allow"}`); code != http.StatusOK || !strings.Contains(body, `"note":"not ours"`) || !strings.Contains(body, `"answer":"allow"`) {
		t.Errorf("the person: %d %s", code, body)
	}
	if code, body := post(answer, `{"answer":"allow"}`); code != http.StatusConflict {
		t.Errorf("allowed twice: %d %s", code, body)
	}
	if code, body := post(answer, `{"answer":"refuse"}`); code != http.StatusOK {
		t.Errorf("withdrawn: %d %s", code, body)
	}
}

// downPages is a fetcher on an internet that is down.
type downPages struct{ fakePages }

func (downPages) Fetch(_ context.Context, r web.Request) (web.Page, error) {
	return web.Page{URL: r.URL, FinalURL: r.URL, Failed: "the connection to the site failed", Down: true}, nil
}
