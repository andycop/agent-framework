package serve

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/store"
)

// The fake af: launches in tests run this test binary again with
// fakeAFEnv set, and TestMain turns it into a stand-in for "af run" that
// never calls a model. What it does depends on the task text:
//
//	"sleep"       print "started" and wait; exit 0 on SIGTERM
//	"stubborn"    like sleep but ignore SIGTERM (only a kill stops it)
//	"grandchild"  start a sleeping child of its own, print its pid, wait
//	"orphan"      start a child that ignores SIGTERM; exit 0 on SIGTERM
//	"fail"        print to stderr and exit 4
//	"spam"        print 200 KiB
//	anything else record a finished run with that task and one call of 1000
//	              tokens in -db (none for "idle"), print what it received,
//	              and exit 0
//
// "af board run S-... -detach" (fakeDetach) runs that draft over its channel
// and starts its runner (fakeRunner) as board.ExecLauncher does: in its own
// session, with the runner's channel. For S-detached it then waits, and exits
// 0 on SIGTERM; for an id with "unstarted" it does not run the draft.
//
// It parses only the flags af run defines (see TestRunFlagsMatchAfRun), so
// a misspelt flag fails the launch.
//
// "af fork" (fakeFork) parses af fork's flags (TestForkFlagsMatchAfFork). A
// dry run prints a plan; a label containing "toomany" is refused the way af
// fork refuses a plan over --max-runs; otherwise it creates a group of two
// finished runs forked from -from, printing "group: ID" first.
//
// "af chat" (fakeChat) records a finished chat run with one call; when the
// message contains "post", it also posts a board session labelled with
// -started-by and records a session run with two calls, then exits
// leaving the session running, as a detached runner would.
const fakeAFEnv = "SERVE_TEST_FAKE_AF"

func TestMain(m *testing.M) {
	if os.Getenv(fakeAFEnv) == "1" {
		os.Exit(fakeAFMain(os.Args[1:]))
	}
	os.Setenv(fakeAFEnv, "1") // inherited by launched children only
	os.Exit(m.Run())
}

func fakeAF(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func fakeAFMain(args []string) int {
	if len(args) > 0 && args[0] == "fake-sleeper" {
		if len(args) > 1 && args[1] == "ignore-term" {
			signal.Ignore(syscall.SIGTERM)
			fmt.Println("ready")
		}
		time.Sleep(time.Minute)
		return 0
	}
	if len(args) > 0 && args[0] == "fork" {
		return fakeFork(args[1:])
	}
	if len(args) > 0 && args[0] == "chat" {
		return fakeChat(args[1:])
	}
	if len(args) > 1 && args[0] == "board" && args[1] == "run" && slices.Contains(args, "--session") {
		// The detached session runner board.ExecLauncher starts: it
		// outlives the job that started it.
		return fakeRunner(args[slices.Index(args, "--session")+1])
	}
	if len(args) > 2 && args[0] == "board" && args[1] == "run" && strings.HasPrefix(args[2], "S-") {
		return fakeDetach(args)
	}
	if len(args) > 0 && args[0] == "board" {
		return fakeBoard(args[1:]) // draft_api_test.go
	}
	if len(args) == 0 || args[0] != "run" {
		fmt.Fprintf(os.Stderr, "fake af: unknown subcommand %q\n", args)
		return 2
	}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	task := fs.String("task", "", "")
	root := fs.String("root", "", "")
	pol := fs.String("policy", "none", "")
	fs.Int("max-turns", 30, "")
	fs.Duration("max-duration", 15*time.Minute, "")
	fs.Int("window", 0, "")
	fs.Int("target-tokens", 0, "")
	addFakeAdvanced(fs)
	toolList := fs.String("tools", "", "")
	temp := fs.String("temperature", "", "")
	dbPath := fs.String("db", "", "")
	fs.String("started-by", "", "")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	fmt.Printf("args=%q\n", args)
	fmt.Printf("base=%s model=%s key-len=%d\n", os.Getenv(envBaseURL), os.Getenv(envModel), len(os.Getenv(envKey)))
	fmt.Println(fakeEndpointEnv())
	fmt.Printf("task=%q root=%s policy=%s tools=%s temperature=%s\n", *task, *root, *pol, *toolList, *temp)
	switch {
	case strings.Contains(*task, "stubborn"):
		signal.Ignore(syscall.SIGTERM)
		fmt.Println("started")
		time.Sleep(time.Minute)
		return 0
	case strings.Contains(*task, "sleep"):
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM)
		fmt.Println("started")
		select {
		case <-ch:
			fmt.Println("interrupted")
			return 0
		case <-time.After(time.Minute):
			return 0
		}
	case strings.Contains(*task, "orphan"):
		// The job ends at the first SIGTERM, leaving a child that ignores
		// it: only the launcher's kill of the group may end that child.
		exe, _ := os.Executable()
		c := exec.Command(exe, "fake-sleeper", "ignore-term")
		c.Env = os.Environ()
		out, _ := c.StdoutPipe()
		if err := c.Start(); err != nil {
			fmt.Println("grandchild failed:", err)
			return 1
		}
		ready := make([]byte, 6)
		if _, err := io.ReadFull(out, ready); err != nil {
			fmt.Println("grandchild not ready:", err)
			return 1
		}
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM)
		fmt.Printf("grandchild=%d\n", c.Process.Pid)
		fmt.Println("started")
		<-ch
		return 0
	case strings.Contains(*task, "grandchild"):
		exe, _ := os.Executable()
		c := exec.Command(exe, "fake-sleeper")
		c.Env = os.Environ()
		if err := c.Start(); err != nil {
			fmt.Println("grandchild failed:", err)
			return 1
		}
		signal.Ignore(syscall.SIGTERM) // only the group kill may end us both
		fmt.Printf("grandchild=%d\n", c.Process.Pid)
		fmt.Println("started")
		c.Wait()
		return 0
	case strings.Contains(*task, "fail"):
		fmt.Fprintln(os.Stderr, "fake af: failing on purpose")
		return 4
	case strings.Contains(*task, "spam"):
		line := strings.Repeat("x", 1023) + "\n"
		for i := 0; i < 200; i++ {
			fmt.Print(line)
		}
		fmt.Println("end of spam")
		return 0
	}
	db, err := store.Open(*dbPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake af:", err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	id := fmt.Sprintf("fake-%d", time.Now().UnixNano())
	now := time.Now()
	if err := db.CreateRun(ctx, store.Run{ID: id, StartedAt: now, Task: *task, Model: os.Getenv(envModel), Policy: *pol, TokenCounter: "est"}); err != nil {
		fmt.Fprintln(os.Stderr, "fake af:", err)
		return 1
	}
	if !strings.Contains(*task, "idle") {
		in, out := 1000, 0
		if err := db.RecordCall(ctx, store.Call{RunID: id, Step: 1, StartedAt: now, InputTokens: &in, OutputTokens: &out}); err != nil {
			fmt.Fprintln(os.Stderr, "fake af:", err)
			return 1
		}
	}
	if err := db.FinishRun(ctx, id, time.Now(), "completed", "", "fake answer"); err != nil {
		fmt.Fprintln(os.Stderr, "fake af:", err)
		return 1
	}
	fmt.Printf("run:      %s\n", id)
	return 0
}

// advancedFlags are the flags af run and af fork share (cmd/af/policyflags.go
// and --aux-model).
var advancedFlags = []string{"summarise-max-tokens", "summarise-min-tokens", "summarise-input-chars", "summarise-max-calls",
	"curate-max-rows", "curate-preview-chars", "curate-aim-percent"}

func addFakeAdvanced(fs *flag.FlagSet) {
	fs.String("aux-model", "", "")
	for _, name := range advancedFlags {
		fs.Int(name, 0, "")
	}
}

func fakeDetach(args []string) int {
	id, db := args[2], argValue(args, "db")
	if !strings.Contains(id, "unstarted") && id != "S-detached" {
		c, err := jobstore.Inherited()
		if err == nil {
			err = c.RunDraft(context.Background(), id, "", store.Actor{})
		}
		if err != nil {
			fmt.Println("run the draft:", err)
			return 1
		}
	}
	exe, _ := os.Executable()
	ch, err := jobstore.RunnerChannel()
	if err != nil {
		fmt.Println("runner channel:", err)
		return 1
	}
	pid, _, err := board.ExecLauncher{Executable: exe, DBPath: db, LogDir: filepath.Dir(db), Channel: ch}.Launch(id)
	if err != nil {
		fmt.Println("runner failed:", err)
		return 1
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	fmt.Printf("runner=%d\nstarted\n", pid)
	if id == "S-detached" {
		<-sig
	}
	return 0
}

// fakeRunner is that session's runner, by the session's id: one with
// "works" starts it and says nothing more, one with "lives-on" starts it,
// makes one call, ends it and stays, with a child, ignoring SIGTERM. Any
// other only waits.
func fakeRunner(id string) int {
	ctx, me := context.Background(), store.Actor{Agent: "runner"}
	works, on := strings.Contains(id, "works"), strings.Contains(id, "lives-on")
	if works || on {
		c, err := jobstore.Inherited()
		if err == nil {
			err = c.StartSession(ctx, id, nil, me)
		}
		if err == nil && on {
			in, out := 1000, 0
			c.CreateRunWith(ctx, store.Run{ID: "R" + id, RunLinks: store.RunLinks{SessionID: id, AgentRole: "planner", AgentName: "planner"}}, store.Provenance{})
			c.RecordCall(ctx, store.Call{RunID: "R" + id, Step: 1, InputTokens: &in, OutputTokens: &out})
			signal.Ignore(syscall.SIGTERM)
			exe, _ := os.Executable()
			exec.Command(exe, "fake-sleeper", "ignore-term").Start()
			err = c.FinishSession(ctx, id, "goal_met", "", me)
		}
		if err != nil {
			fmt.Println("fake runner:", err)
			return 1
		}
	}
	time.Sleep(time.Minute)
	return 0
}

func fakeFork(args []string) int {
	fs := flag.NewFlagSet("fork", flag.ContinueOnError)
	dbPath := fs.String("db", "", "")
	from := fs.String("from", "", "")
	at := fs.Int("at", 0, "")
	mode := fs.String("mode", "step", "")
	fs.Int("repeats", 1, "")
	fs.Int("parallel", 1, "")
	maxRuns := fs.Int("max-runs", 12, "")
	pol := fs.String("policy", "", "")
	models := fs.String("model", "", "")
	fs.String("base-url", "", "")
	fs.String("pairs", "", "")
	fs.String("temperature", "", "")
	fs.String("target-tokens", "", "")
	fs.String("context-window", "", "")
	fs.Bool("control", false, "")
	label := fs.String("label", "", "")
	root := fs.String("root", "", "")
	dry := fs.Bool("dry-run", false, "")
	fs.Int("max-turns", 0, "")
	fs.Duration("max-duration", 0, "")
	fs.String("started-by", "", "")
	addFakeAdvanced(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	fmt.Printf("args=%q\n", args)
	fmt.Printf("base=%s model=%s key-len=%d\n", os.Getenv(envBaseURL), os.Getenv(envModel), len(os.Getenv(envKey)))
	fmt.Println(fakeEndpointEnv())
	if strings.Contains(*label, "toomany") {
		fmt.Fprintf(os.Stderr, "af fork: fork: too many runs planned: %d planned, --max-runs is %d\n", *maxRuns+2, *maxRuns)
		return 1
	}
	fmt.Printf("fork of %s at call %d: 2 runs planned, mode %s, sequential\n", *from, *at, *mode)
	if *dry {
		fmt.Printf("#1  policy=%s model=%s root=%s\n#2  policy=%s model=%s\n", *pol, *models, *root, *pol, *models)
		fmt.Println("dry run: nothing was called or written")
		return 0
	}
	db, err := store.Open(*dbPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake af:", err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	now := time.Now()
	gid := fmt.Sprintf("fg-%d", now.UnixNano())
	if err := db.CreateGroup(ctx, store.Group{ID: gid, CreatedAt: now, Label: *label, ParentRunID: *from, ForkStep: *at}); err != nil {
		fmt.Fprintln(os.Stderr, "fake af:", err)
		return 1
	}
	fmt.Printf("group: %s\n", gid)
	for i := 1; i <= 2; i++ {
		id := fmt.Sprintf("%s-%02d", gid, i)
		axes := fmt.Sprintf(`{"policy":%q,"repeat":%d}`, *pol, i)
		if err := db.CreateRun(ctx, store.Run{ID: id, StartedAt: now.Add(time.Duration(i) * time.Millisecond), Task: "forked", Model: "m", Policy: *pol,
			TokenCounter: "est", RunLinks: store.RunLinks{ParentRunID: *from, ForkStep: *at, GroupID: gid, AxesJSON: axes, Mode: *mode}}); err != nil {
			fmt.Fprintln(os.Stderr, "fake af:", err)
			return 1
		}
		if err := db.FinishRun(ctx, id, time.Now(), "completed", "", ""); err != nil {
			fmt.Fprintln(os.Stderr, "fake af:", err)
			return 1
		}
		fmt.Printf("%s  reason=completed  same=-  next: (no reply recorded)\n", id)
	}
	return 0
}

func fakeChat(args []string) int {
	val := func(name string) string {
		v := ""
		for _, a := range args {
			if x, ok := strings.CutPrefix(a, "-"+name+"="); ok {
				v = x
			}
		}
		return v
	}
	fmt.Printf("args=%q\n", args)
	fmt.Printf("base=%s model=%s key-len=%d\n", os.Getenv(envBaseURL), os.Getenv(envModel), len(os.Getenv(envKey)))
	fmt.Println(fakeEndpointEnv())
	db, err := store.Open(val("db"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake af chat:", err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	now := time.Now()
	id := fmt.Sprintf("fakechat-%d", now.UnixNano())
	call := func(run string, n int) error {
		for i := 0; i < n; i++ {
			in := 1000
			if err := db.RecordCall(ctx, store.Call{RunID: run, Step: i + 1, StartedAt: time.Now(), InputTokens: &in}); err != nil {
				return err
			}
		}
		return nil
	}
	if err := db.CreateRun(ctx, store.Run{ID: id, StartedAt: now, Task: val("message"), Model: "m", Policy: "none", TokenCounter: "est"}); err != nil {
		fmt.Fprintln(os.Stderr, "fake af chat:", err)
		return 1
	}
	if err := call(id, 1); err != nil {
		fmt.Fprintln(os.Stderr, "fake af chat:", err)
		return 1
	}
	if strings.Contains(val("message"), "post") {
		sid := "FS" + id
		if err := db.CreateSession(ctx, store.Session{ID: sid, Goal: "posted", StartedBy: val("started-by")}, store.Actor{RunID: id, Agent: "chat"}); err != nil {
			fmt.Fprintln(os.Stderr, "fake af chat:", err)
			return 1
		}
		wid := "w1" + sid
		if err := db.CreateRun(ctx, store.Run{ID: wid, StartedAt: time.Now(), Task: "work", Model: "m", Policy: "none", TokenCounter: "est",
			RunLinks: store.RunLinks{SessionID: sid, AgentRole: "worker", AgentName: "worker-1"}}); err != nil {
			fmt.Fprintln(os.Stderr, "fake af chat:", err)
			return 1
		}
		if err := call(wid, 2); err != nil {
			fmt.Fprintln(os.Stderr, "fake af chat:", err)
			return 1
		}
		fmt.Printf("session: %s\n", sid)
	}
	db.FinishRun(ctx, id, time.Now(), "completed", "", "ok")
	return 0
}

// fakeEndpointEnv describes every other model variable the fake af was
// given (isModelVar, besides AF_BASE_URL, AF_MODEL and AF_API_KEY), sorted:
// names and URLs as they are, keys by length only.
func fakeEndpointEnv() string {
	var parts []string
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if !isModelVar(k) || k == envBaseURL || k == envModel || k == envKey {
			continue
		}
		if strings.HasSuffix(k, "_KEY") || strings.HasPrefix(k, keyEnvPrefix) {
			v = fmt.Sprintf("len%d", len(v))
		}
		parts = append(parts, k+"="+v)
	}
	sort.Strings(parts)
	return "endpoint-env=[" + strings.Join(parts, " ") + "]"
}
