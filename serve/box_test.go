package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

type fakeShell struct{ box.Box }

func (fakeShell) Prepare(context.Context, box.Place) error { return nil }

func (fakeShell) Exec(_ context.Context, c box.Command) (box.Result, error) {
	return box.Result{ExitCode: 2, Output: "said " + c.Shell, Bytes: 7, Took: 1500 * time.Millisecond}, nil
}

// boxSession is a running session S-box that has run one command and been
// refused another.
func boxSession(t *testing.T, path string) *store.DB {
	t.Helper()
	ctx := context.Background()
	w, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	cfg := board.Defaults()
	cfg.Root = t.TempDir()
	cfg.SetBox(true)
	cfg.Box.MaxCommands = 1
	if cfg, err = cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	w.UseBox(fakeShell{}, cfg.Root)
	a := store.Actor{Agent: "worker-1", RunID: "run-1"}
	if _, err := board.CreateSession(ctx, w, "g", cfg, store.Session{ID: "S-box"}, a); err != nil {
		t.Fatal(err)
	}
	if err := w.StartSession(ctx, "S-box", nil, a); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"go test", "ls"} {
		id, err := w.StartCommand(ctx, "S-box", "", c, 0, a)
		if err != nil {
			t.Fatal(err)
		}
		for done := false; !done; time.Sleep(time.Millisecond) {
			if _, done, err = w.CommandResult(ctx, "S-box", id); err != nil {
				t.Fatal(err)
			}
		}
	}
	return w
}

func TestSessionPayloadHasTheCommands(t *testing.T) {
	_, h, path := newWriteServer(t)
	seedBoard(t, path)
	boxSession(t, path)
	var d struct {
		Commands *sessionCommandsJSON `json:"commands"`
		Events   []struct {
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		} `json:"events"`
	}
	getJSON(t, h, "/api/board/sessions/S-box", &d)
	c := d.Commands
	if c == nil || !c.Enabled || c.Max != 1 || c.Timeout != 60 || c.Sent != 1 || c.Nonzero != 1 || c.Refused != 1 || c.Truncated || len(c.Commands) != 2 ||
		c.Commands[0].Output != "said go test" || c.Commands[0].MS != 1500 || !strings.Contains(c.Commands[1].Refused, "all of its 1 commands") {
		t.Errorf("%+v", c)
	}
	n := 0
	for _, e := range d.Events {
		if e.Type == store.EventCommand {
			if n++; strings.Contains(string(e.Data), "said go test") {
				t.Errorf("the output is in the event list too: %s", e.Data)
			}
		}
	}
	if n != 2 {
		t.Errorf("%d events", n)
	}
	d.Commands = nil
	getJSON(t, h, "/api/board/sessions/S1", &d)
	if d.Commands != nil {
		t.Errorf("a session without the box: %+v", d.Commands)
	}
}

func TestExportHasTheCommands(t *testing.T) {
	_, _, path := newWriteServer(t)
	seedBoard(t, path)
	w := boxSession(t, path)
	for id, want := range map[string]string{"S-box": `"output": "said go test"`, "S1": "null"} {
		dir, err := ExportSession(context.Background(), ExportOptions{DB: w, DBPath: path, Out: filepath.Join(t.TempDir(), "out")}, id)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "commands.json"))
		if err != nil || !strings.Contains(string(b), want) {
			t.Errorf("%s: %s %v", id, b, err)
		}
	}
}

// Where there is no box the draft form says so and does not turn it on, a
// draft that has it on still runs, and the jobs that plan are told.
func TestTheDraftFormAndTheBox(t *testing.T) {
	for _, with := range []bool{false, true} {
		t.Run(fmt.Sprint(with), func(t *testing.T) {
			s, h, path := newWriteServer(t, func(o *Options) {
				if with {
					o.Box, o.Proxy = fakeShell{}, &web.Proxy{F: &web.Fetcher{}}
				}
			})
			var fields []string
			help := ""
			for _, g := range s.settingsGroups(board.Defaults()) {
				for _, f := range g.Fields {
					if strings.HasPrefix(f.Key, "box.") {
						fields = append(fields, f.Key+" "+f.Kind)
						if f.Max != nil {
							fields[len(fields)-1] += fmt.Sprint(" ", *f.Max)
						}
					}
					if f.Key == "box.enabled" {
						help = f.Help
					}
					if f.Key == "box.network" && (f.Label != "Commands may reach the listed sites" ||
						strings.Contains(f.Help, "Not possible here") == with || with && !strings.Contains(f.Help, "also somewhere data can be sent")) {
						t.Errorf("%+v", f)
					}
				}
			}
			if !slices.Equal(fields, []string{"box.enabled bool", "box.network bool", "box.max_download_mb number 5000", "box.max_connections number 10000", "box.max_commands number 2000", "box.timeout_seconds number 600", "box.keep bool"}) {
				t.Errorf("%q", fields)
			}
			if strings.Contains(help, "Not possible here") == with {
				t.Errorf("%s", help)
			}
			w, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			fakeBoardCommands(t, w)
			d := newDraft(t, w, corpusRoot(t, s), func(*board.Config) {})
			rec := send(h, http.MethodPut, "/api/board/sessions/"+d.ID+"/settings", `{"settings":{"box.enabled":true}}`,
				withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json"))
			code, out := rec.Code, rec.Body.String()
			if with && code != http.StatusOK || !with && (code != http.StatusBadRequest || !strings.Contains(out, "only the app container has one") || !strings.Contains(out, "box.enabled")) {
				t.Errorf("%d %s", code, out)
			}
			rec = send(h, http.MethodPut, "/api/board/sessions/"+d.ID+"/settings", `{"settings":{"box.enabled":true,"web.sites":["example.org"],"box.network":true}}`,
				withHeader("Origin", testOrigin), withHeader("Content-Type", "application/json"))
			if code, out := rec.Code, rec.Body.String(); with != (code == http.StatusOK) {
				t.Errorf("box.network: %d %s", code, out)
			}
			cfg := board.Defaults()
			cfg.Root = corpusRoot(t, s)
			cfg.SetSites([]string{"example.org"})
			cfg.SetBox(true)
			cfg.Box.Network = true
			if _, field, err := s.checkDraftSettings(cfg, []string{"box.network"}); (err != nil) == with || !with && field != "box.network" {
				t.Errorf("turning on box.network: %s %v", field, err)
			}
			if _, field, err := s.checkDraftSettings(cfg, nil); field == "box.enabled" {
				t.Errorf("a draft with it on cannot be run: %v", err)
			}
			for _, job := range []string{"chat", "board", "run"} {
				told := slices.Contains(s.boxEnv(LaunchSpec{Subcommand: job, Env: []string{"A=1"}}).Env, box.EnvOff+"=1")
				if told != (!with && job != "run") {
					t.Errorf("%s: told %v", job, told)
				}
			}
		})
	}
}
