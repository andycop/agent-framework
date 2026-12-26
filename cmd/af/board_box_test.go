//go:build linux

package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/serve"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

// --box and its limits go into the session's settings. A session run from a
// shell has no box: it goes on without the tool.
func TestBoardBoxFlags(t *testing.T) {
	ctx := context.Background()
	root, dbPath, _ := boardEnv(t, simpleTeam)
	base := []string{"board", "run", "--goal", "count the errors", "--root", root, "--db", dbPath, "--non-streaming", "--box"}
	for _, bad := range [][]string{{"--max-commands", "2001"}, {"--command-timeout", "601"}, {"--max-commands", "0"}} {
		if err := run(ctx, append(slices.Clone(base), bad...), &strings.Builder{}); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
	var out strings.Builder
	if err := run(ctx, append(slices.Clone(base), "--max-commands", "7", "--command-timeout", "30", "--keep-box"), &out); err != nil {
		t.Fatal(err, out.String())
	}
	if !strings.Contains(out.String(), "there is no box here, so the team runs no commands") {
		t.Errorf("run:\n%s", out.String())
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ss, _, err := db.ListSessions(ctx, 1, 0)
	if err != nil || len(ss) != 1 {
		t.Fatal(ss, err)
	}
	cfg, err := board.ParseConfig(ss[0].ConfigJSON)
	if err != nil || cfg.Box != (box.Settings{Enabled: true, MaxCommands: 7, TimeoutSeconds: 30, Keep: true}) || !cfg.HasBox(board.RoleWorker) {
		t.Errorf("%+v %v", cfg.Box, err)
	}
	out.Reset()
	if err := run(ctx, []string{"board", "show", ss[0].ID, "--db", dbPath}, &out); err != nil || !strings.Contains(out.String(), "commands: 0 ended with 0, 0 with another code") {
		t.Errorf("show: %v\n%s", err, out.String())
	}
}

// A whole session as af serve runs it: its jobs reach the box only through
// the server, a worker's command runs on a copy of the session's folder, what
// it printed reaches the board, and the files are gone once the runner is,
// unless they are to be kept. With no box there, nothing is offered.
func TestASessionRunsCommands(t *testing.T) {
	for _, x := range []struct {
		name          string
		jailed, noBox bool
		keep          bool
	}{{name: "plain"}, {name: "sandboxed", jailed: true}, {name: "kept", keep: true}, {name: "no box", noBox: true}} {
		t.Run(x.name, func(t *testing.T) {
			ctx := context.Background()
			var mu sync.Mutex
			results := ""
			b := newJobBench(t, x.jailed, func(role, first string, n int, last string) (string, [][2]string) {
				if role != board.RoleWorker {
					return simpleTeam(role, first, n, last)
				}
				mu.Lock()
				defer mu.Unlock()
				results += last + "\n"
				switch n {
				case 0:
					return "", [][2]string{{board.CommandTool, `{"command":"grep -c ERROR *.log; echo changed >added.txt; ls added.txt"}`}}
				case 1:
					return "", [][2]string{{"complete_task", `{"status":"done","result":"printed: ` + strings.Join(strings.Fields(strings.ReplaceAll(last, `"`, "")), " ") + `"}`}}
				}
				return "done", nil
			})
			work := t.TempDir()
			env := b.env()
			if x.noBox {
				env = append(env, box.EnvOff+"=1")
			} else {
				a, err := box.NewAgent(box.AgentOptions{Corpus: b.root, Work: work, OneUser: true})
				if err != nil {
					t.Fatal(err)
				}
				b.box = a
			}
			w, err := store.Open(b.dbPath)
			if err != nil {
				t.Fatal(err)
			}
			cfg := board.Defaults()
			cfg.Root, cfg.NonStreaming, cfg.Workers = b.root, true, 1
			cfg.SetBox(true)
			cfg.Box.Keep = x.keep
			d, err := board.CreateDraft(ctx, w, "count", cfg, store.Session{BriefSetBy: "test"}, store.Actor{Agent: "test"})
			w.Close()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := b.l.Start(serve.LaunchSpec{Subcommand: "board", Args: []string{"run", d.ID, "-db=" + b.dbPath, "-detach"}, Session: d.ID, Root: b.root, Env: env}); err != nil {
				t.Fatal(err)
			}
			if in := b.wait(); in.State != "exited" {
				t.Fatalf("%+v", in)
			}
			b.ended(d.ID)
			cs, err := b.db.Commands(ctx, d.ID, 0)
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			said := results
			mu.Unlock()
			if x.noBox {
				if len(cs) != 0 || !strings.Contains(strings.ToLower(said), "run_command") {
					t.Errorf("%+v\n%s", cs, said)
				}
				return
			}
			if len(cs) == 0 || cs[0].ExitCode != 0 || !strings.Contains(cs[0].Output, "added.txt") || !strings.HasPrefix(cs[0].Agent, "worker-") || !strings.Contains(said, "C1: exit code 0") {
				t.Fatalf("%+v\n%s", cs, said)
			}
			bs, err := b.db.GetBoard(ctx, d.ID)
			if err != nil || !strings.Contains(bs.Tasks[0].Result, "added.txt") {
				t.Errorf("%+v %v", bs.Tasks, err)
			}
			if _, err := os.Stat(filepath.Join(b.root, "added.txt")); err == nil {
				t.Error("the original folder was changed")
			}
			kept := func() bool {
				_, err := os.Stat(filepath.Join(work, d.ID, cs[0].Agent, "files", "added.txt"))
				return err == nil
			}
			for range 200 {
				if !kept() {
					break
				}
				if x.keep {
					// Long enough for the runner to have gone.
					time.Sleep(10 * time.Millisecond)
					continue
				}
				time.Sleep(50 * time.Millisecond)
			}
			if kept() != x.keep {
				t.Errorf("the files are there: %v", kept())
			}
			b.quiet()
		})
	}
}

// --box-network and the limits go into the settings, and need --box and a
// site.
func TestBoardNetworkFlags(t *testing.T) {
	ctx := context.Background()
	root, dbPath, _ := boardEnv(t, simpleTeam)
	base := []string{"board", "run", "--goal", "count the errors", "--root", root, "--db", dbPath, "--non-streaming", "--box-network"}
	for _, bad := range [][]string{nil, {"--box"}, {"--site", "example.org"}, {"--box", "--site", "example.org", "--max-download-mb", "5001"}, {"--box", "--site", "example.org", "--max-connections", "10001"},
		{"--box", "--site", "example.org", "--site-delay", "0"}, {"--box", "--site", "example.org", "--fetch-timeout", "121"}} {
		if err := run(ctx, append(slices.Clone(base), bad...), &strings.Builder{}); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
	var out strings.Builder
	if err := run(ctx, append(slices.Clone(base), "--box", "--site", "example.org", "--max-download-mb", "7", "--max-connections", "9", "--site-delay", "example.org=5,2", "--fetch-timeout", "60"), &out); err != nil {
		t.Fatal(err, out.String())
	}
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ss, _, err := db.ListSessions(ctx, 1, 0)
	if err != nil || len(ss) != 1 {
		t.Fatal(ss, err)
	}
	cfg, err := board.ParseConfig(ss[0].ConfigJSON)
	if err != nil || !cfg.HasNet() || cfg.Box.MaxDownloadMB != 7 || cfg.Box.MaxConnections != 9 || cfg.Web.Delay.String() != "2, example.org=5" || cfg.Web.TimeoutSeconds != 60 {
		t.Errorf("%+v %+v %v", cfg.Box, cfg.Web, err)
	}
}

// A whole session whose worker's command goes to a listed site with curl: it
// arrives through the proxy, another site is refused, and both are on the
// board, in board show and in the export, without the key.
func TestASessionsCommandsReachItsSites(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("no curl here")
	}
	for _, jailed := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "sandboxed"}[jailed], func(t *testing.T) {
			ctx := context.Background()
			var mu sync.Mutex
			said := ""
			b := newJobBench(t, jailed, func(role, first string, n int, last string) (string, [][2]string) {
				if role == board.RolePlanner && n == 0 && strings.Contains(first, "TASKS: none yet") {
					return "", [][2]string{{"add_task", `{"title":"read the pages","calls":6}`}}
				}
				if role != board.RoleWorker {
					return simpleTeam(role, first, n, last)
				}
				mu.Lock()
				defer mu.Unlock()
				said += last + "\n"
				switch n {
				case 0:
					return "", [][2]string{{board.CommandTool, `{"command":"for i in 1 2; do curl -sS http://www.example.org/$i; done; curl -sS http://other.test/; curl -sS https://other.test/; env | grep http_proxy"}`}}
				case 1:
					return "", [][2]string{{"complete_task", `{"status":"done","result":"read it"}`}}
				}
				return "done", nil
			})
			site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, "page %s of %s\n", r.URL.Path, r.Host) }))
			defer site.Close()
			p := &web.Proxy{F: &web.Fetcher{Every: time.Millisecond,
				Resolve: func(context.Context, string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
				},
				Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, site.Listener.Addr().String())
				}}}
			front := httptest.NewServer(p)
			defer front.Close()
			a, err := box.NewAgent(box.AgentOptions{Corpus: b.root, Work: t.TempDir(), OneUser: true, Proxy: front.Listener.Addr().String()})
			if err != nil {
				t.Fatal(err)
			}
			b.box, b.proxy = a, p
			w, err := store.Open(b.dbPath)
			if err != nil {
				t.Fatal(err)
			}
			cfg := board.Defaults()
			cfg.Root, cfg.NonStreaming, cfg.Workers = b.root, true, 1
			cfg.SetSites([]string{"example.org"})
			cfg.SetBox(true)
			cfg.Box.Network = true
			d, err := board.CreateDraft(ctx, w, "count", cfg, store.Session{BriefSetBy: "test"}, store.Actor{Agent: "test"})
			w.Close()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := b.l.Start(serve.LaunchSpec{Subcommand: "board", Args: []string{"run", d.ID, "-db=" + b.dbPath, "-detach"}, Session: d.ID, Root: b.root, Env: b.env()}); err != nil {
				t.Fatal(err)
			}
			if in := b.wait(); in.State != "exited" {
				t.Fatalf("%+v", in)
			}
			b.ended(d.ID)
			var cs []store.WebConnection
			for range 400 { // the box is flushed once the runner has gone
				if cs, err = b.db.WebConnections(ctx, d.ID, 0); err != nil {
					t.Fatal(err)
				}
				if len(cs) == 4 {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, want := range []string{"page /1 of www.example.org", "page /2 of www.example.org", "refused: other.test is not one of this session's sites", "403", "http_proxy=http://af:[proxy key]@"} {
				if !strings.Contains(said, want) {
					t.Errorf("the worker did not see %q in\n%s", want, said)
				}
			}
			if len(cs) != 4 {
				t.Fatalf("%+v", cs)
			}
			for i, want := range []string{"www.example.org:80", "www.example.org:80", "other.test:80", "other.test:443"} {
				if c := cs[i]; c.Host+":"+c.Port != want || (c.Refused != "") != (i > 1) || c.Failed != "" || !strings.HasPrefix(c.Agent, "worker-") || c.TaskID != "T1" || i < 2 && c.Down == 0 {
					t.Errorf("%d: %+v", i, c)
				}
			}
			var out strings.Builder
			if err := run(ctx, []string{"board", "show", d.ID, "--db", b.dbPath}, &out); err != nil || !strings.Contains(out.String(), "connects: commands made 2 connections, 2 refused, 0 failed; 2 of at most 2000 used") ||
				!strings.Contains(out.String(), "other.test:443 [refused: ") {
				t.Errorf("show: %v\n%s", err, out.String())
			}
			dir, err := serve.ExportSession(ctx, serve.ExportOptions{DB: b.db, DBPath: b.dbPath, Out: filepath.Join(t.TempDir(), "out")}, d.ID)
			if err != nil {
				t.Fatal(err)
			}
			if js, err := os.ReadFile(filepath.Join(dir, "web.json")); err != nil || strings.Count(string(js), `"host": `) != 4 {
				t.Errorf("export: %v %s", err, js)
			}
			b.quiet()
		})
	}
}
