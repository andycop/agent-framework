package serve

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

type fakePages struct{}

func (fakePages) Fetch(_ context.Context, r web.Request) (web.Page, error) {
	return web.Page{URL: r.URL, FinalURL: r.URL, Status: 200, Type: "text/plain", Bytes: 5, Text: "hello"}, nil
}

func (fakePages) Lookup(_ context.Context, r web.LookupRequest) (out []web.NameAnswer, err error) {
	for _, n := range r.Names {
		out = append(out, web.NameAnswer{Name: n, Missing: true})
	}
	return out, nil
}

func (fakePages) Check(_ context.Context, r web.CheckRequest) (out []web.HostReport, err error) {
	for _, h := range r.Hosts {
		out = append(out, web.HostReport{Host: h, HTTPS: web.Answer{Status: 200}})
	}
	return out, nil
}

// webSession is a running session S-web that lists example.org and has read
// one page of it, been refused another, and asked for other.test (D1).
func webSession(t *testing.T, path string) *store.DB {
	t.Helper()
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	w.UseWeb(fakePages{})
	cfg := board.Defaults()
	cfg.Root = t.TempDir()
	cfg.SetSites([]string{"example.org"})
	if cfg, err = cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	a := store.Actor{Agent: "worker-1", RunID: "run-1"}
	if _, err := board.CreateSession(ctx, w, "g", cfg, store.Session{ID: "S-web"}, a); err != nil {
		t.Fatal(err)
	}
	if err := w.StartSession(ctx, "S-web", nil, a); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"https://example.org/a", "https://evil.test/"} {
		id, err := w.StartWebFetch(ctx, "S-web", "", u, a)
		if err != nil {
			t.Fatal(err)
		}
		for done := false; !done; time.Sleep(time.Millisecond) {
			if _, done, err = w.WebFetchResult(ctx, "S-web", id); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := w.AskSite(ctx, store.Decision{SessionID: "S-web"}, store.SiteAsk{Site: "other.test", Why: "read the dates", Evidence: "https://example.org/a links to it"}, "", a); err != nil {
		t.Fatal(err)
	}
	return w
}

func TestSessionPayloadHasTheWeb(t *testing.T) {
	ctx := context.Background()
	_, h, path := newWriteServer(t)
	seedBoard(t, path)
	w := webSession(t, path)
	var d struct {
		Web *struct {
			Sites    []string             `json:"sites"`
			Approved []store.SiteApproval `json:"approved"`
			Max      int                  `json:"max_fetches"`
			Fetched  int                  `json:"fetched"`
			Refused  int                  `json:"refused"`
			Fetches  []store.WebFetch     `json:"fetches"`
		} `json:"web"`
	}
	getJSON(t, h, "/api/board/sessions/S-web", &d)
	if d.Web == nil || !slices.Equal(d.Web.Sites, []string{"example.org"}) || d.Web.Approved == nil || len(d.Web.Approved) != 0 || d.Web.Max != 200 ||
		d.Web.Fetched != 1 || d.Web.Refused != 1 || len(d.Web.Fetches) != 2 || d.Web.Fetches[0].Status != 200 || !strings.Contains(d.Web.Fetches[1].Refused, "evil.test") {
		t.Errorf("%+v", d.Web)
	}
	if _, err := w.AnswerDecision(ctx, "S-web", "D1", store.SiteAllow, "", "Andy", store.Actor{Agent: "person"}); err != nil {
		t.Fatal(err)
	}
	getJSON(t, h, "/api/board/sessions/S-web", &d)
	if len(d.Web.Approved) != 1 || d.Web.Approved[0].Site != "other.test" || d.Web.Approved[0].By != "Andy" {
		t.Errorf("%+v", d.Web.Approved)
	}
	d.Web = nil
	getJSON(t, h, "/api/board/sessions/S1", &d)
	if d.Web != nil {
		t.Errorf("a session without sites: %+v", d.Web)
	}
}

// The payload and the export have the lookups and the checks of hosts, with
// their counts.
func TestPayloadHasLookupsAndChecks(t *testing.T) {
	ctx := context.Background()
	_, h, path := newWriteServer(t)
	seedBoard(t, path)
	w := webSession(t, path)
	a := store.Actor{Agent: "worker-1", RunID: "run-1"}
	if _, err := w.StartLookup(ctx, "S-web", "", []string{"no.example.org", "evil.test"}, nil, a); err != nil {
		t.Fatal(err)
	}
	if _, err := w.StartHostCheck(ctx, "S-web", "", []string{"www.example.org"}, a); err != nil {
		t.Fatal(err)
	}
	var d struct{ Web sessionWebJSON }
	for range 500 {
		getJSON(t, h, "/api/board/sessions/S-web", &d)
		if len(d.Web.Lookups)+len(d.Web.Checks) == 2 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if n := d.Web.Names; n.Max != web.DefaultMaxLookups || n.Sent != 1 || n.Missing != 1 || n.Refused != 1 || len(d.Web.Lookups) != 1 ||
		!slices.Contains(d.Web.Lookups[0].Rows, "no.example.org: does not exist") || d.Web.LookupsTruncated || d.Web.ChecksTruncated {
		t.Errorf("%+v %+v", n, d.Web.Lookups)
	}
	if n := d.Web.Hosts; n.Answered != 1 || n.Fetches != 2 || d.Web.Sent != 3 || len(d.Web.Checks) != 1 {
		t.Errorf("%+v %d %+v", n, d.Web.Sent, d.Web.Checks)
	}
	dir, err := ExportSession(ctx, ExportOptions{DB: w, DBPath: path, Out: filepath.Join(t.TempDir(), "out")}, "S-web")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "web.json"))
	if err != nil || !strings.Contains(string(b), "no.example.org: does not exist") || !strings.Contains(string(b), "www.example.org: https 200") {
		t.Errorf("%s %v", b, err)
	}
}

func TestExportHasTheFetches(t *testing.T) {
	_, _, path := newWriteServer(t)
	seedBoard(t, path)
	w := webSession(t, path)
	for id, want := range map[string]string{"S-web": `"url": "https://example.org/a"`, "S1": "null"} {
		dir, err := ExportSession(context.Background(), ExportOptions{DB: w, DBPath: path, Out: filepath.Join(t.TempDir(), "out")}, id)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "web.json"))
		if err != nil || !strings.Contains(string(b), want) {
			t.Errorf("%s: %s %v", id, b, err)
		}
	}
}

// Which websites a team may read is the person's to answer: a caller that
// says it is an agent is refused on both routes that take an answer.
func TestAgentsDoNotAnswerSiteRequests(t *testing.T) {
	s, h, path := namedServer(t)
	seedBoard(t, path)
	w := webSession(t, path)
	ran := 0
	old := boardStopCommand
	t.Cleanup(func() { boardStopCommand = old })
	boardStopCommand = func(ctx context.Context, _ string, args, _ []string) (string, error) {
		ran++
		_, err := w.AnswerDecision(ctx, args[2], args[3], store.SiteAllow, "", "person", store.Actor{Agent: "af board decide"})
		return "", err
	}
	post := func(target, body string, opts ...reqOpt) (int, string) {
		rec := send(h, http.MethodPost, target, body, append([]reqOpt{withHeader(TokenHeader, tokenOf(h)), withHeader("Origin", testOrigin),
			withHeader("Content-Type", "application/json")}, opts...)...)
		return rec.Code, rec.Body.String()
	}
	agent := []reqOpt{withHeader(ActorHeader, "agent"), withHeader(AgentHeader, "tour")}
	const answer = "/api/board/sessions/S-web/decisions/D1/answer"
	if code, body := post(answer, `{"answer":"allow"}`, agent...); code != http.StatusForbidden || !strings.Contains(body, "for the person to answer") {
		t.Errorf("%d %s", code, body)
	}
	if code, body := post("/api/chat/send", fmt.Sprintf(`{"message":"m","root":%q,"decision":{"session":"S-web","id":"D1","answer":"allow"}}`, corpusRoot(t, s)), agent...); code == http.StatusAccepted || !strings.Contains(body, "for the person to answer") {
		t.Errorf("%d %s", code, body)
	}
	if ran != 0 {
		t.Fatal("an agent's answer was recorded")
	}
	if code, body := post(answer, `{"answer":"allow"}`); code != http.StatusOK || ran != 1 {
		t.Errorf("the person's answer: %d %s", code, body)
	}
}

// The draft form offers the sites, and holds the count to this server's
// ceiling, on a change and when a draft is run.
func TestWebSettingCeiling(t *testing.T) {
	s, _, _ := newWriteServer(t)
	var fields []string
	for _, g := range s.settingsGroups(board.Defaults()) {
		for _, f := range g.Fields {
			if strings.HasPrefix(f.Key, "web.") {
				fields = append(fields, fmt.Sprint(f.Key, " ", f.Kind, " ", *f.Max))
			}
		}
	}
	if !slices.Equal(fields, []string{"web.sites list 50", fmt.Sprintf("web.max_fetches number %d", ceilWebFetches), "web.max_lookups number 20000", "web.site_failures number 100", "web.max_site_requests_per_task number 2000", "web.timeout_seconds number 120", "web.site_delay_seconds text 4000"}) {
		t.Errorf("%q", fields)
	}
	if ceilWebFetches >= web.MaxFetchesCeiling {
		t.Error("the server's ceiling is not below the board's")
	}
}

// A server that can fetch nothing says so to the chats it starts.
func TestChatIsToldThereIsNoWeb(t *testing.T) {
	for _, with := range []bool{false, true} {
		s, _, _ := newWriteServer(t, func(o *Options) {
			if with {
				o.Web = fakePages{}
			}
		})
		if s.noWeb == with {
			t.Errorf("with a fetcher %v: noWeb %v", with, s.noWeb)
		}
		has := slices.Contains(s.webEnv(LaunchSpec{Subcommand: "chat", Env: []string{"A=1"}}).Env, web.EnvOff+"=1")
		if has == with {
			t.Errorf("with a fetcher %v: told %v", with, has)
		}
	}
}

// An endpoint on the fetcher's port would open the fetcher to the jobs.
func TestFetcherPortIsNoEndpoints(t *testing.T) {
	s, _, _ := newWriteServer(t)
	saveEndpoints(t, s, "http://gw.test:47799/v1")
	if err := s.CheckFetcherPort(47799); err == nil || !strings.Contains(err.Error(), "the web fetcher") {
		t.Errorf("%v", err)
	}
	if err := s.CheckFetcherPort(47798); err != nil {
		t.Errorf("%v", err)
	}
}
