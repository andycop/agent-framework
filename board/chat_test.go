package board

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/store"
)

// TestMain lets the test binary stand in for af in ExecLauncher tests: run
// with BOARD_HELPER_OUT set, it writes its arguments there and exits.
func TestMain(m *testing.M) {
	if out := os.Getenv("BOARD_HELPER_OUT"); out != "" {
		os.WriteFile(out, []byte(strings.Join(os.Args[1:], "\n")), 0o600)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// lastUserText is the text of the newest user message that has text (the
// person's message, not tool results).
func lastUserText(req llm.CompletionRequest) (string, int) {
	after := 0
	for i := len(req.Messages) - 1; i >= 0; i-- {
		m := req.Messages[i]
		if m.Role == llm.RoleAssistant {
			after++
		}
		if m.Role == llm.RoleUser && strings.TrimSpace(m.Text()) != "" {
			return m.Text(), after
		}
	}
	return "", after
}

// runAsPerson does what the person does with a draft: runs it (as af board
// run SESSION does), here to the end in this goroutine.
func runAsPerson(t *testing.T, e *env, f *fake, id string) Result {
	t.Helper()
	if err := RunDraft(context.Background(), e.db, id, "person (test)", store.Actor{Agent: "test"}); err != nil {
		t.Fatal(err)
	}
	res, err := (&Runner{DB: e.runnerDB(id), Factory: e.factory(f)}).Run(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// draftIDs returns the drafts among the sessions, newest first.
func draftIDs(t *testing.T, e *env) []string {
	t.Helper()
	list, _, err := e.db.ListSessions(context.Background(), 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range list {
		if s.Draft {
			out = append(out, s.ID)
		}
	}
	return out
}

func TestChatPostsADraftThePersonRuns(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	var sessionID string
	var mu sync.Mutex
	var turn2Saw, turn1Wait, turn2System string
	f := &fake{planner: plannerPlanThenFinish("a"), worker: diligentWorker}
	f.chat = func(_ string, _ int, req llm.CompletionRequest) turn {
		msg, n := lastUserText(req)
		switch {
		case strings.Contains(msg, "count the errors"):
			switch n {
			case 0:
				return tools_(tc{"post_goal", `{"goal":"Count the ERROR lines in api.log","workers":1}`})
			case 1:
				for _, res := range toolResults(req) {
					if m := regexp.MustCompile(`DRAFT session (S\S+):`).FindStringSubmatch(res); m != nil {
						mu.Lock()
						sessionID = m[1]
						mu.Unlock()
					}
				}
				mu.Lock()
				id := sessionID
				mu.Unlock()
				// Waiting on a draft returns at once: nothing runs.
				return tools_(tc{"wait_session", `{"session_id":"` + id + `","seconds":20}`})
			case 2:
				mu.Lock()
				turn1Wait = strings.Join(toolResults(req), "\n")
				mu.Unlock()
			}
			return text("The draft is ready for you to review and run.")
		case strings.Contains(msg, "how did it go"):
			mu.Lock()
			turn2System = strings.Join(req.System, "\n")
			id := sessionID
			mu.Unlock()
			if n == 0 {
				return tools_(tc{"wait_session", `{"session_id":"` + id + `","seconds":20}`})
			}
			return text("The team found: 7 ERROR lines.")
		case strings.Contains(msg, "which session"):
			var all []string
			for _, m := range req.Messages {
				all = append(all, m.Text())
			}
			mu.Lock()
			turn2Saw = strings.Join(all, "\n")
			mu.Unlock()
			return text("It was " + sessionID)
		}
		return text("?")
	}
	cfg := e.config(func(c *Config) { c.Decomposition = DecomposeCoarse })
	chat := &Chat{DB: e.chatDB(), Config: cfg, Endpoint: "lab", Poll: 10 * time.Millisecond}
	ct := &ChatTurn{DB: e.chatDB(), Chat: chat, Spec: AgentSpec{Provider: f, Model: "fake-chat", Endpoint: "fake:1"}}

	r1, err := ct.RunTurn(ctx, "", "please count the errors")
	if err != nil {
		t.Fatal(err)
	}
	// post_goal made a draft: nothing ran, no model call but the chat's.
	if r1.Text != "The draft is ready for you to review and run." || sessionID == "" {
		t.Fatalf("turn 1: %+v, session %q", r1, sessionID)
	}
	if !strings.Contains(turn1Wait, "is a DRAFT: nothing runs until the person runs it") {
		t.Fatalf("wait_session on a draft: %q", turn1Wait)
	}
	sess, _ := e.db.GetSession(ctx, sessionID)
	got, _ := ParseConfig(sess.ConfigJSON)
	if !sess.Draft || !sess.EndedAt.IsZero() || got.Workers != 1 || got.Decomposition != DecomposeCoarse || got.Endpoint != "lab" {
		t.Fatalf("draft %+v", sess)
	}
	if runs, _ := e.db.SessionRuns(ctx, sessionID, 0); len(runs) != 0 {
		t.Fatalf("a draft ran %d agents", len(runs))
	}
	if n := f.roleCalls(RolePlanner) + f.roleCalls(RoleWorker) + f.roleCalls(RoleReviewer); n != 0 {
		t.Fatalf("%d model calls by the team for a draft", n)
	}
	if st, _ := StateOf(ctx, e.db, sess); st != StateDraft {
		t.Fatalf("state %q", st)
	}
	if running, _ := e.db.RunningSessions(ctx); len(running) != 0 {
		t.Fatalf("a draft counts as running: %v", running)
	}
	evs := e.eventTypes(t, sessionID)
	if count(evs, EventGoalPosted) != 1 || count(evs, EventRunnerLaunched) != 0 || count(evs, store.EventSessionStarted) != 0 {
		t.Fatalf("events %v", evs)
	}

	// The person runs it; the next turn is told, and can wait for it.
	if res := runAsPerson(t, e, f, sessionID); res.Outcome != OutcomeGoalMet {
		t.Fatalf("run: %+v", res)
	}
	r1b, err := ct.RunTurn(ctx, r1.RunID, "how did it go?")
	if err != nil || r1b.Text != "The team found: 7 ERROR lines." {
		t.Fatalf("turn after the run: %+v %v", r1b, err)
	}
	if !strings.Contains(turn2System, "NOTE FROM THE VIEWER") || !strings.Contains(turn2System, sessionID) ||
		!strings.Contains(turn2System, "person (test)") {
		t.Fatalf("the turn was not told of the run:\n%s", turn2System)
	}
	sess, _ = e.db.GetSession(ctx, sessionID)
	if sess.Draft || sess.Outcome != OutcomeGoalMet || sess.Goal != "Count the ERROR lines in api.log" {
		t.Fatalf("session after the run %+v", sess)
	}
	run1, _ := e.db.FindRun(ctx, r1.RunID)
	if run1.AgentRole != RoleChat || run1.SessionID != "" || run1.ParentRunID != "" {
		t.Fatalf("chat run %+v", run1)
	}
	if bc, ok := ChatBoardConfig(run1); !ok || bc.Decomposition != DecomposeCoarse || bc.Root != e.dir {
		t.Fatalf("board config not recorded on the chat run: %+v %v", bc, ok)
	}

	r2, err := ct.RunTurn(ctx, r1b.RunID, "which session was that?")
	if err != nil {
		t.Fatal(err)
	}
	if r2.Text != "It was "+sessionID {
		t.Fatalf("turn 2: %+v", r2)
	}
	if !strings.Contains(turn2Saw, "please count the errors") || !strings.Contains(turn2Saw, "The team found") {
		t.Fatalf("turn 2 was not seeded with the conversation:\n%s", turn2Saw)
	}
	run2, _ := e.db.FindRun(ctx, r2.RunID)
	if run2.ParentRunID != r1b.RunID || run2.Task != "which session was that?" || run2.AgentRole != RoleChat {
		t.Fatalf("turn 2 run %+v", run2)
	}
	conv, err := ChatConversation(ctx, e.db, r2.RunID)
	if err != nil || len(conv) != 3 || conv[0].ID != r1.RunID || conv[2].ID != r2.RunID {
		t.Fatalf("conversation %+v %v", conv, err)
	}
	if _, err := ct.RunTurn(ctx, "nope", "x"); err == nil {
		t.Fatal("continued an unknown run")
	}
	runs, _ := e.db.SessionRuns(ctx, sessionID, 50)
	ct.DB = e.chatDBFrom(runs[0].ID)
	if _, err := ct.RunTurn(ctx, runs[0].ID, "x"); err == nil || !strings.Contains(err.Error(), "not a chat run") {
		t.Fatalf("continued a planner run: %v", err)
	}
}

func TestChatSeedTrimsAnUnpairedToolCall(t *testing.T) {
	b := ledger.NewBuilder("r", ledger.EstimateCounter{})
	var rows []ledger.Row
	add := func(m llm.Message, step int) { rows = append(rows, b.Add(m, step)...) }
	add(llm.UserText("hello"), 0)
	add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("hi")}}, 1)
	add(llm.UserText("post it"), 1)
	add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: "tool_use", ID: "c1", Name: "post_goal", Input: []byte(`{}`)}}}, 2)
	// The unpaired call goes, and so does the message it answered: the
	// seed must end with a reply for the next message to follow it.
	seed := ChatSeed(rows)
	if len(seed) != 2 || seed[len(seed)-1].Text() != "hi" {
		t.Fatalf("seed %d rows, last %q", len(seed), seed[len(seed)-1].Text())
	}
	if len(ChatSeed(rows[:2])) != 2 {
		t.Fatal("a complete conversation was trimmed")
	}
	// A turn that timed out after a tool result ends with a user message.
	add(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText("c1", "Posted.", false)}}, 2)
	if seed := ChatSeed(rows); len(seed) != 2 || seed[1].Text() != "hi" {
		t.Fatalf("after a tool result: %d rows", len(seed))
	}
	// A first turn that never replied leaves nothing.
	if seed := ChatSeed(rows[:1]); seed != nil {
		t.Fatalf("seed from an unanswered message: %d rows", len(seed))
	}
}

func TestWaitSessionIsBounded(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	sess, _ := CreateSession(ctx, e.db, "g", e.config(nil), store.Session{}, store.Actor{})
	chat := &Chat{DB: e.chatDB(), Config: e.config(nil), MaxWait: 300 * time.Millisecond, Poll: 20 * time.Millisecond}
	wait := find(chat.ChatTools(&Agent{Role: RoleChat, Name: "chat"}), "wait_session")
	start := time.Now()
	out, isErr := call(t, wait, `{"session_id":"`+sess.ID+`","seconds":3600}`)
	if isErr || !strings.Contains(out, "Still running") || !strings.Contains(out, "not yet picked up") {
		t.Fatalf("wait: %v %q", isErr, out)
	}
	if el := time.Since(start); el < 250*time.Millisecond || el > 3*time.Second {
		t.Fatalf("waited %s, cap 300ms", el)
	}
	if out, isErr = call(t, wait, `{"session_id":"nope"}`); !isErr || !strings.Contains(out, `no session "nope"`) {
		t.Fatalf("unknown session: %q", out)
	}
	// An ended session returns at once with its outcome.
	e.db.FinishSession(ctx, sess.ID, OutcomeNoProgress, "x", store.Actor{})
	start = time.Now()
	out, _ = call(t, wait, `{"session_id":"`+sess.ID+`"}`)
	if !strings.Contains(out, "outcome no_progress") || time.Since(start) > time.Second {
		t.Fatalf("ended session: %q", out)
	}
	status := find(chat.ChatTools(&Agent{Role: RoleChat, Name: "chat"}), "session_status")
	if out, _ = call(t, status, `{"session_id":"`+sess.ID+`"}`); !strings.Contains(out, "Tasks: 0") {
		t.Fatalf("status: %q", out)
	}
}

func TestPostGoalMakesADraftAndValidates(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	chat := &Chat{DB: e.chatDB(), Config: e.config(nil)}
	e.chatRun("run-c")
	tools := chat.ChatTools(&Agent{Role: RoleChat, Name: "chat", RunID: "run-c"})
	for _, tl := range tools {
		if n := tl.Name(); strings.Contains(n, "run") || strings.Contains(n, "start") {
			t.Fatalf("the chat agent has a tool that could run a session: %s", n)
		}
	}
	post := find(tools, "post_goal")
	out, isErr := call(t, post, `{"goal":"g"}`)
	if isErr || !strings.Contains(out, "DRAFT session") || !strings.Contains(out, "do not say the team has started") {
		t.Fatalf("post: %q", out)
	}
	list, _, _ := e.db.ListSessions(ctx, 10, 0)
	if len(list) != 1 || !list[0].Draft || !list[0].EndedAt.IsZero() {
		t.Fatalf("sessions %+v", list)
	}
	for in, want := range map[string]string{`{"goal":""}`: "goal is required", `{"goal":"g","workers":50}`: "workers must be 1 to 8",
		`{"goal":"g","decomposition":"huge"}`: "decomposition must be one of"} {
		if out, isErr := call(t, post, in); !isErr || !strings.Contains(out, want) {
			t.Errorf("%s: %q", in, out)
		}
	}
	// Bad session config is caught when posting, not later in the child.
	bad := &Chat{DB: e.chatDB(), Config: Config{}}
	if out, isErr := call(t, find(bad.ChatTools(&Agent{Role: RoleChat}), "post_goal"), `{"goal":"g"}`); !isErr || !strings.Contains(out, "root is required") {
		t.Fatalf("no root: %q", out)
	}
}

func TestExecLauncherStartsDetachedChild(t *testing.T) {
	if runtime.GOOS == "js" || runtime.GOOS == "wasip1" {
		t.Skip("no processes")
	}
	dir := t.TempDir()
	argsOut := filepath.Join(dir, "args.txt")
	l := ExecLauncher{
		Executable: os.Args[0], DBPath: "rel/af.db", LogDir: dir,
		Env: append(os.Environ(), "BOARD_HELPER_OUT="+argsOut),
	}
	pid, logPath, err := l.Launch("S1-x/../y")
	if err != nil || pid == 0 {
		t.Fatal(pid, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	var got []byte
	for time.Now().Before(deadline) {
		if got, err = os.ReadFile(argsOut); err == nil && len(got) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	abs, _ := filepath.Abs("rel/af.db")
	want := strings.Join([]string{"board", "run", "--session", "S1-x/../y", "--db", abs, "--detached-log", logPath}, "\n")
	if string(got) != want {
		t.Fatalf("child args\n got %q\nwant %q", got, want)
	}
	if filepath.Dir(logPath) != dir || strings.Contains(filepath.Base(logPath), "/") || !strings.HasPrefix(filepath.Base(logPath), "af-board-S1-x_.._y") {
		t.Fatalf("log path %s", logPath)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(logPath)
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("log file mode %v %v", st.Mode(), err)
		}
	}
	if _, _, err := (ExecLauncher{Executable: filepath.Join(dir, "missing"), DBPath: "x", LogDir: dir}).Launch("S2"); err == nil {
		t.Fatal("missing executable started")
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "af-board-S2*")); len(m) != 0 {
		t.Fatalf("failed launch left a log: %v", m)
	}
	// Without LogDir the logs go in a private folder beside the database.
	dbDir := t.TempDir()
	_, logPath, err = (ExecLauncher{Executable: os.Args[0], DBPath: filepath.Join(dbDir, "af.db"),
		Env: append(os.Environ(), "BOARD_HELPER_OUT="+filepath.Join(dir, "args2.txt"))}).Launch("S3")
	if err != nil || filepath.Dir(logPath) != filepath.Join(dbDir, "logs") {
		t.Fatalf("default log folder: %s %v", logPath, err)
	}
}
