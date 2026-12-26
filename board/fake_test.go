package board

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/jobstore/jobtest"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/tools"
)

// turn is what a scripted agent does next. A nil turn fails the model call;
// blockTurn waits until the request is cancelled.
type turn []llm.StreamEvent

var blockTurn = turn{{Type: "block"}}

type tc struct{ name, input string }

func tools_(calls ...tc) turn {
	evs := turn{{Type: llm.SEMessageStart}}
	for i, c := range calls {
		evs = append(evs,
			llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: fmt.Sprintf("c%d", i+1), ToolName: c.name, ToolIndex: i},
			llm.StreamEvent{Type: llm.SEToolInputJSON, Text: c.input})
	}
	return append(evs, llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "tool_use"}, llm.StreamEvent{Type: llm.SEMessageStop})
}

func text(s string) turn {
	return turn{{Type: llm.SETextDelta, Text: s}, {Type: llm.SEMessageDelta, StopReason: "end_turn"}, {Type: llm.SEMessageStop}}
}

// script decides one agent's next turn from the first message of its run
// (which carries the goal, task or wake), how many replies it has made so
// far, and the request.
type script func(first string, n int, req llm.CompletionRequest) turn

// fake is a scripted llm.Provider for every role of a session. It picks the
// role's script from the system prompt, so concurrent runs each follow their
// own script whatever the interleaving.
type fake struct {
	planner, worker, reviewer, chat script
	delay                           time.Duration

	mu          sync.Mutex
	inflight    int
	maxInflight int
	calls       int
	systems     []string
}

func roleOf(sys []string) string {
	s := strings.Join(sys, "\n")
	switch {
	case strings.Contains(s, "You are the PLANNER"):
		return RolePlanner
	case strings.Contains(s, "You are a WORKER"):
		return RoleWorker
	case strings.Contains(s, "You are the REVIEWER"):
		return RoleReviewer
	case strings.Contains(s, "You are the CHAT"):
		return RoleChat
	}
	return ""
}

func (f *fake) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		f.mu.Lock()
		f.inflight++
		f.calls++
		f.maxInflight = max(f.maxInflight, f.inflight)
		f.systems = append(f.systems, strings.Join(req.System, "\n"))
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			f.inflight--
			f.mu.Unlock()
		}()
		if f.delay > 0 {
			select {
			case <-time.After(f.delay):
			case <-ctx.Done():
				yield(llm.StreamEvent{}, ctx.Err())
				return
			}
		}
		var sc script
		switch roleOf(req.System) {
		case RolePlanner:
			sc = f.planner
		case RoleWorker:
			sc = f.worker
		case RoleReviewer:
			sc = f.reviewer
		case RoleChat:
			sc = f.chat
		}
		if sc == nil {
			yield(llm.StreamEvent{}, errors.New("fake: no script for this role"))
			return
		}
		n := 0
		for _, m := range req.Messages {
			if m.Role == llm.RoleAssistant {
				n++
			}
		}
		evs := sc(req.Messages[0].Text(), n, req)
		if evs == nil {
			yield(llm.StreamEvent{}, errors.New("fake: scripted model failure"))
			return
		}
		if len(evs) == 1 && evs[0].Type == "block" {
			<-ctx.Done()
			yield(llm.StreamEvent{}, ctx.Err())
			return
		}
		for _, ev := range evs {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func (f *fake) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, errors.New("fake: Complete not used")
}

// roleCalls counts the model calls made with role's system prompt.
func (f *fake) roleCalls(role string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, s := range f.systems {
		if roleOf([]string{s}) == role {
			n++
		}
	}
	return n
}

func (f *fake) stats() (calls, maxInflight int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.maxInflight
}

var (
	wakeRe = regexp.MustCompile(`This is wake (\d+) of`)
	taskRe = regexp.MustCompile(`YOUR TASK \((T\d+)\)`)
)

func wakeOf(first string) int {
	m := wakeRe.FindStringSubmatch(first)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

func taskOf(first string) string {
	m := taskRe.FindStringSubmatch(first)
	if m == nil {
		return ""
	}
	return m[1]
}

// diligentWorker reads the log, posts a finding and completes its task.
func diligentWorker(first string, n int, _ llm.CompletionRequest) turn {
	id := taskOf(first)
	switch n {
	case 0:
		return tools_(tc{"read_file", `{"path":"api.log","limit":5}`})
	case 1:
		return tools_(tc{"post_finding", fmt.Sprintf(`{"headline":"a fact","text":"finding for %s","refs":["%s"]}`, id, id)})
	case 2:
		return tools_(tc{"complete_task", fmt.Sprintf(`{"status":"done","result":"result of %s"}`, id)})
	}
	return text("done")
}

func addTasks(titles ...string) turn { return addTasksOf(10, titles...) }

// addTasksOf adds tasks of the given number of calls each.
func addTasksOf(share int, titles ...string) turn {
	var calls []tc
	for _, t := range titles {
		calls = append(calls, tc{"add_task", fmt.Sprintf(`{"title":%q,"detail":"look at api.log","calls":%d}`, t, share)})
	}
	return tools_(calls...)
}

type env struct {
	t    *testing.T
	chat store.JobStore
	db   *store.DB
	path string
	root *tools.Root
	dir  string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	var sb strings.Builder
	for i := 1; i <= 50; i++ {
		lvl := "INFO"
		if i%7 == 0 {
			lvl = "ERROR"
		}
		fmt.Fprintf(&sb, "2026-12-01T10:%02d:00Z %s request id=%d\n", i, lvl, i)
	}
	if err := os.WriteFile(filepath.Join(dir, "api.log"), []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := tools.NewRoot(dir, tools.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "af.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(); root.Close() })
	return &env{t: t, db: db, path: path, root: root, dir: dir}
}

// remoteEnv, when set, makes every runner, tool and chat under test use the
// job store channel (package jobstore) in place of the database, with the
// scope af serve would give that job. TestSuiteOverJobStore sets it.
const remoteEnv = "AF_BOARD_TEST_REMOTE"

func overJobStore() bool { return os.Getenv(remoteEnv) != "" }

// runnerDB is the store of a runner of this session.
func (e *env) runnerDB(sessionID string) store.JobStore {
	if !overJobStore() {
		return e.db
	}
	return jobtest.Connect(e.t, e.db, jobstore.RunnerScope("test runner", sessionID))
}

// runningDB is the store of a runner that has started this session, for a
// test that calls what the runner does itself.
func (e *env) runningDB(sessionID string) store.JobStore {
	e.t.Helper()
	db := e.runnerDB(sessionID)
	if err := db.StartSession(context.Background(), sessionID, nil, store.Actor{Agent: RunnerAgent}); err != nil {
		e.t.Fatal(err)
	}
	return db
}

// chatDB is the store of the chat turns of one test.
func (e *env) chatDB() store.JobStore {
	if !overJobStore() {
		return e.db
	}
	if e.chat == nil {
		e.chat = jobtest.Connect(e.t, e.db, jobstore.ChatScope("test chat", "").Drafts(20).
			Message("Now find where X is handled. And more. Try that again with grep, again.", SeedGoals))
	}
	return e.chat
}

// chatRun records the run of a chat turn whose tools a test calls itself.
func (e *env) chatRun(id string) {
	e.t.Helper()
	if err := e.chatDB().CreateRunWith(context.Background(), store.Run{ID: id, StartedAt: time.Now(), RunLinks: store.RunLinks{AgentRole: RoleChat}}, store.Provenance{}); err != nil {
		e.t.Fatal(err)
	}
}

// staleAfter sets the silence after which a runner's session may be taken
// over, which over the job store is the server's to say.
func (e *env) staleAfter(d time.Duration) time.Duration {
	if overJobStore() {
		jobtest.Server(e.t, e.db).SetStaleAfter(d)
	}
	return d
}

// chatDBFrom is the store of a chat job started to continue a run.
func (e *env) chatDBFrom(runID string) store.JobStore {
	if !overJobStore() {
		return e.db
	}
	return jobtest.Connect(e.t, e.db, jobstore.ChatScope("test chat", runID))
}

// TestSuiteOverJobStore runs this package's tests again with every job over
// the channel: the board must behave the same.
func TestSuiteOverJobStore(t *testing.T) {
	if overJobStore() {
		t.Skip("this is that run")
	}
	if !jobstore.Supported {
		t.Skip("no job channel here")
	}
	if testing.Short() {
		t.Skip("short")
	}
	if f := flag.Lookup("test.run"); f != nil && f.Value.String() != "" && !strings.Contains(f.Value.String(), "TestSuiteOverJobStore") {
		t.Skip("only some tests were asked for")
	}
	cmd := exec.Command(os.Args[0], "-test.count=1", "-test.timeout=5m")
	cmd.Env = append(os.Environ(), remoteEnv+"=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("over the job store: %v\n%s", err, out)
	}
}

func (e *env) factory(p llm.Provider) Factory {
	return func(role string, rc RoleConfig) (AgentSpec, error) {
		ts, err := FileTools(e.root, rc.Tools)
		if err != nil {
			return AgentSpec{}, err
		}
		pol, err := policy.ByName(rc.Policy, policy.Options{MaskKeep: rc.MaskKeep})
		if err != nil {
			return AgentSpec{}, err
		}
		return AgentSpec{Provider: p, Model: "fake-" + role, Endpoint: "http://fake:1/v1", Policy: pol, Tools: ts,
			ToolsIn: func(folder string) ([]tool.CoreTool, func(), error) {
				sub, err := e.root.Sub(folder)
				if err != nil {
					return nil, nil, err
				}
				ts, err := FileTools(sub, rc.Tools)
				return ts, func() { sub.Close() }, err
			}}, nil
	}
}

func (e *env) config(mod func(*Config)) Config {
	c := Defaults()
	c.Root = e.dir
	c.WakeSettle = Duration(20 * time.Millisecond) // the new_facts settle window, short for tests
	if mod != nil {
		mod(&c)
	}
	return c
}

// run creates a session for goal with cfg and runs it.
func (e *env) run(t *testing.T, ctx context.Context, f *fake, goal string, cfg Config) (Result, store.Session) {
	t.Helper()
	sess, err := CreateSession(ctx, e.db, goal, cfg, store.Session{}, store.Actor{Agent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	// A guard, so a scheduling bug fails the test instead of hanging it.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := (&Runner{DB: e.runnerDB(sess.ID), Factory: e.factory(f)}).Run(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("session hit the 30s test guard: %+v", res)
	}
	return res, sess
}

func (e *env) eventTypes(t *testing.T, session string) []string {
	t.Helper()
	evs, err := e.db.SessionEvents(context.Background(), session, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		out = append(out, ev.Type)
	}
	return out
}

func count(xs []string, x string) int {
	n := 0
	for _, v := range xs {
		if v == x {
			n++
		}
	}
	return n
}
