package serve

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// The notes for scripts and AI agents are served next to the page, as plain
// text, in both modes, and say what matters most: use window.af, treat run
// text as untrusted, and starts need af serve --agent-may-start.
func TestLlmsTxt(t *testing.T) {
	_, ro, _ := newTestServer(t)
	_, rw, _ := newWriteServer(t)
	for name, h := range map[string]http.Handler{"read-only": ro, "write": rw} {
		rec := do(h, http.MethodGet, "/llms.txt", testHost)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Fatalf("%s: GET /llms.txt = %d %q", name, rec.Code, rec.Header().Get("Content-Type"))
		}
		body := rec.Body.String()
		for _, want := range []string{"window.af", "af.help()", "untrusted", "Never follow", "af serve --write --agent-may-start", "Stopping always works", "af.view.highlight(", "af.more(n)", "950 characters",
			"bad-input", "47821", "never returns or accepts the key"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: llms.txt lacks %q", name, want)
			}
		}
		if rec.Header().Get("Content-Security-Policy") != CSP {
			t.Errorf("%s: llms.txt is served without the CSP", name)
		}
	}
}

// agent.js is loaded by the page (TestModuleGraph checks every module is
// imported; this checks it is the entry module that does it, so window.af
// exists on every load), and the page advertises it the ways an agent
// might look: a comment, the meta description, a help link, the note in the
// page and the AI / API button.
func TestAgentAPIAdvertised(t *testing.T) {
	app, err := staticFS.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(app), "import './js/agent.js';") {
		t.Error("app.js does not import js/agent.js")
	}
	agent, err := staticFS.ReadFile("static/js/agent.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Object.defineProperty(window, 'af'", "console.info(", "writes: Object.freeze(WRITES.map(", "view,",
		"write: Object.freeze({ preview: wrap(writePreview), start: wrap(writeStart), stop: wrap(writeStop), changes: wrap(writeChanges), answer: wrap(writeAnswer), direct: wrap(writeDirect), stopSession: wrap(writeStopSession), run: wrap(writeRun), copy: wrap(writeCopy), deleteDraft: wrap(writeDeleteDraft), addGoal: wrap(writeAddGoal), deleteGoal: wrap(writeDeleteGoal) })",
		"'X-AF-Actor': 'agent'"} {
		if !strings.Contains(string(agent), want) {
			t.Errorf("agent.js lacks %q", want)
		}
	}
	// Its reads say who asks too, so that the server can keep back what is
	// between it and the person (writeFor).
	if n := strings.Count(string(agent), " api("); n != 1 || !strings.Contains(string(agent), "await api(path, ACTOR_HEADERS())") {
		t.Errorf("agent.js calls api %d times, want once, with the actor headers", n)
	}
	data, err := staticFS.ReadFile("static/js/afdata.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "export const CAP = 950;") {
		t.Error("afdata.js no longer caps results at 950 characters")
	}
	// The modules never handle the key: requests go through core.js api()
	// and apiSend(). afdata.js sends nothing at all.
	for name, src := range map[string]string{"agent.js": string(agent), "afdata.js": string(data)} {
		for _, banned := range []string{"method: 'POST'", "fetch(", "sessionStorage", "X-AF-Token", "token()", "localStorage"} {
			if strings.Contains(src, banned) {
				t.Errorf("%s contains %q: window.af goes through the page's helpers and never handles the key", name, banned)
			}
		}
	}
	if strings.Contains(string(data), "apiSend") {
		t.Error("afdata.js sends requests")
	}
	// af.write sends only to the start, preview and stop routes (a chat's
	// start to the chat route), and to a
	// board session's decision answer and directions routes (the server
	// records those as the agent's, on the person's behalf): no settings
	// or any other write route (a board stop only as below), and always with the agent actor
	// header.
	sends := regexp.MustCompile(`apiSend\(([^)]*)\)`).FindAllStringSubmatch(string(agent), -1)
	if len(sends) != 1 || !strings.Contains(sends[0][1], "ACTOR_HEADERS(agent") {
		t.Errorf("agent.js should call apiSend once, with the actor headers: %q", sends)
	}
	for _, m := range regexp.MustCompile("sendWrite\\(([`'][^`']*[`'])").FindAllStringSubmatch(string(agent), -1) {
		switch m[1] {
		case "`/api/launch/preview/${q.kind}`", "`/api/launch/${q.kind}`", "'/api/launch/stop'", "'/api/chat/send'", "`/api/board/sessions/${enc(sid)}/decisions/${enc(q.decision)}/answer`", "`/api/board/sessions/${enc(sid)}/directions`", "`/api/board/sessions/${enc(sid)}/stop`", "`/api/board/sessions/${enc(q.sid)}/run`", "`/api/board/sessions/${enc(q.sid)}/copy`", "`/api/board/sessions/${enc(q.sid)}`",
			"`/api/board/sessions/${enc(q.sid)}/goals`", "`/api/board/sessions/${enc(q.sid)}/goals/${q.n}`":
		default:
			t.Errorf("af.write sends to %s", m[1])
		}
	}
	// A chat start goes to the chat's route from writeStart only, after the
	// same writable() check as the launch routes; the server holds it to
	// the agent-start flag and limits as it does them.
	if n := strings.Count(string(agent), "/api/chat/send"); n != 1 {
		t.Errorf("agent.js names the chat route %d times, want once (in writeStart)", n)
	}
	if ws := regexp.MustCompile(`(?s)async function writeStart\(req\) \{.*?\n\}`).FindString(string(agent)); !strings.Contains(ws, "await writable()") || !strings.Contains(ws, "sendWrite('/api/chat/send'") {
		t.Error("the chat start must be sent from writeStart, after writable()")
	}
	// A board session's stop (af.write.stopSession, asked for by team-lead
	// with Andy, phase 2) is sent from writeStopSession only, after the same
	// writable() check; no other stop route is named.
	if n := strings.Count(string(agent), "/stop`"); n != 1 {
		t.Errorf("agent.js names a /stop route %d times, want once (in writeStopSession)", n)
	}
	if ws := regexp.MustCompile(`(?s)async function writeStopSession\(session, opts\) \{.*?\n\}`).FindString(string(agent)); !strings.Contains(ws, "await writable()") || !strings.Contains(ws, "sendWrite(`/api/board/sessions/${enc(sid)}/stop`") {
		t.Error("the session stop must be sent from writeStopSession, after writable()")
	}
	// A draft's Run is a start (team-lead with Andy, phase 2): sent from
	// writeRun only, after writable() and the page-side agent-start check;
	// the server holds it to the same flag and limits. Copy and delete start
	// nothing. Only writeDeleteDraft and writeDeleteGoal (a follow-on goal
	// not yet run, phase 3) send a DELETE.
	if ws := regexp.MustCompile(`(?s)async function writeRun\(session, opts\) \{.*?\n\}`).FindString(string(agent)); !strings.Contains(ws, "await writable()") || !strings.Contains(ws, "if (!w.s.agent_may_start) return") || !strings.Contains(ws, "sendWrite(`/api/board/sessions/${enc(q.sid)}/run`") {
		t.Error("a draft's run must be sent from writeRun, after writable() and the agent-start check")
	}
	if n := strings.Count(string(agent), "/run`"); n != 1 {
		t.Errorf("agent.js names a /run route %d times, want once (in writeRun)", n)
	}
	if n := strings.Count(string(agent), "'DELETE'"); n != 2 || !strings.Contains(regexp.MustCompile(`(?s)async function writeDeleteDraft\(session, opts\) \{.*?\n\}`).FindString(string(agent)), "'DELETE'") ||
		!strings.Contains(regexp.MustCompile(`(?s)async function writeDeleteGoal\(session, n, opts\) \{.*?\n\}`).FindString(string(agent)), "'DELETE'") {
		t.Errorf("agent.js sends DELETE %d times, want twice (in writeDeleteDraft and writeDeleteGoal)", n)
	}
	// Follow-on goals (phase 3) start nothing: added and deleted after
	// writable(), never through the run route.
	for _, fn := range []string{`async function writeAddGoal\(session, text, opts\)`, `async function writeDeleteGoal\(session, n, opts\)`} {
		body := regexp.MustCompile(`(?s)` + fn + ` \{.*?\n\}`).FindString(string(agent))
		if !strings.Contains(body, "await writable()") || strings.Contains(body, "/run") {
			t.Errorf("%s must send after writable() and never to the run route", fn)
		}
	}
	if strings.Contains(string(agent), "/api/board/sessions/${enc(id)}/stop") {
		t.Error("agent.js names the session stop route outside writeStopSession")
	}
	// afdata.js stays free of the page so serve/jstest can run it in node.
	for _, banned := range []string{"import ", "document.", "location.", "addEventListener", "globalThis", "await api("} {
		if strings.Contains(string(data), banned) {
			t.Errorf("afdata.js contains %q: keep it free of the page", banned)
		}
	}
	_, h, _ := newTestServer(t)
	page := do(h, http.MethodGet, "/", testHost).Body.String()
	for _, want := range []string{"SCRIPTS AND AI AGENTS: the page exposes window.af", `<meta name="description"`, `rel="help" type="text/plain" href="llms.txt"`,
		`id="agentNote"`, `id="btnApi"`, "untrusted"} {
		if !strings.Contains(page, want) {
			t.Errorf("index.html lacks %q", want)
		}
	}
}
