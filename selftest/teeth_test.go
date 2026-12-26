package selftest

// These tests prove that checks have teeth: each swaps a deliberately broken
// implementation in through the target hooks and requires the check to FAIL
// (not PASS, not SKIP, not hang). The real packages are never edited.

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/adapter"
	"github.com/andycop/agent-framework/serve"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/tools"
)

// runBroken runs one check against tgt and returns its result.
func runBroken(t *testing.T, name string, tgt *target) Result {
	t.Helper()
	rep, err := Run(context.Background(), Options{Only: []string{name}, TempParent: t.TempDir(), target: tgt, Timeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Results) != 2 || rep.Results[0].Name != name {
		t.Fatalf("results = %+v", rep.Results)
	}
	return rep.Results[0]
}

func wantFail(t *testing.T, r Result, contains string) {
	t.Helper()
	if r.Status != Fail || !strings.Contains(r.Detail, contains) {
		t.Fatalf("%s with a broken implementation: expected FAIL mentioning %q, got %s: %s", r.Name, contains, r.Status, r.Detail)
	}
	t.Logf("%s FAIL as expected: %s", r.Name, r.Detail)
}

// naiveTools has one read_file that does what a careless implementation
// would: join the path to the root and read it, following links, opening
// FIFOs blocking, with no cap, and with OS errors (host paths) passed on.
func naiveTools(dir string, _ tools.Limits) (*Toolset, error) {
	rf := tool.Build(tool.Spec{
		Name: "read_file",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":   map[string]any{"type": "string"},
				"offset": map[string]any{"type": "integer"},
				"limit":  map[string]any{"type": "integer"},
			},
			"required": []string{"path"},
		},
		ReadOnly:   func(json.RawMessage) bool { return true },
		Concurrent: func(json.RawMessage) bool { return true },
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: func(_ context.Context, raw json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			var in struct{ Path string }
			json.Unmarshal(raw, &in)
			p := in.Path
			if !filepath.IsAbs(p) {
				p = filepath.Join(dir, p)
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return tool.Errorf(err.Error()), nil
			}
			var sb strings.Builder
			for i, l := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
				sb.WriteString(strings.Join([]string{itoa(i + 1), l}, "\t") + "\n")
			}
			return tool.Text(sb.String()), nil
		},
	})
	return &Toolset{Tools: map[string]tool.CoreTool{"read_file": rf}}, nil
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// rewrittenTools wraps the real tools and rewrites every output with fn.
func rewrittenTools(fn func(dir, out string) string) func(string, tools.Limits) (*Toolset, error) {
	return func(dir string, lim tools.Limits) (*Toolset, error) {
		ts, err := realTools(dir, lim)
		if err != nil {
			return nil, err
		}
		for name, ct := range ts.Tools {
			ts.Tools[name] = rewritten{ct, dir, fn}
		}
		return ts, nil
	}
}

type rewritten struct {
	tool.CoreTool
	dir string
	fn  func(dir, out string) string
}

func (r rewritten) Call(ctx context.Context, in json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
	res, err := r.CoreTool.Call(ctx, in, tc)
	if err != nil {
		return res, err
	}
	out := r.fn(r.dir, res.Flatten())
	if res.IsError {
		return tool.Errorf(out), nil
	}
	return tool.Text(out), nil
}

func TestTeethConfinement(t *testing.T) {
	wantFail(t, runBroken(t, "confine-escape", &target{openTools: naiveTools}), "returned the outside file's content")
	wantFail(t, runBroken(t, "confine-symlink", &target{openTools: naiveTools}), "lnk-out-file")
}

func TestTeethFIFOHang(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no FIFOs")
	}
	start := time.Now()
	r := runBroken(t, "confine-fifo", &target{openTools: naiveTools})
	wantFail(t, r, "hung")
	if time.Since(start) > 20*time.Second {
		t.Fatalf("the hang was not cut short: %s", time.Since(start))
	}
}

func TestTeethCaps(t *testing.T) {
	wantFail(t, runBroken(t, "cap-read-file", &target{openTools: naiveTools}), "under a 20-line cap")
	wantFail(t, runBroken(t, "cap-long-line", &target{openTools: naiveTools}), "line truncated")
	// A grep that drops its truncation note.
	quiet := rewrittenTools(func(_, out string) string {
		var keep []string
		for _, l := range strings.Split(out, "\n") {
			if !strings.Contains(l, "stopped at") {
				keep = append(keep, l)
			}
		}
		return strings.Join(keep, "\n")
	})
	wantFail(t, runBroken(t, "cap-grep-results", &target{openTools: quiet}), "truncation noted: true")
	wantFail(t, runBroken(t, "cap-listing", &target{openTools: quiet}), "stopped at 10 results")
}

func TestTeethHostPathAndSlashes(t *testing.T) {
	leak := rewrittenTools(func(dir, out string) string { return out + " (root " + dir + ")" })
	wantFail(t, runBroken(t, "tools-each", &target{openTools: leak}), "contains the host path")
	wantFail(t, runBroken(t, "tools-error-paths", &target{openTools: leak}), "contains the host path")
	wantFail(t, runBroken(t, "tools-error-paths", &target{openTools: naiveTools}), "contains the host path")
	back := rewrittenTools(func(_, out string) string { return strings.ReplaceAll(out, "/", `\`) })
	wantFail(t, runBroken(t, "tools-each", &target{openTools: back}), "")
}

func TestTeethStorePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("not asserted on Windows")
	}
	wide := func(path string) (*store.DB, error) {
		db, err := store.Open(path)
		if err == nil {
			os.Chmod(path, 0o644)
		}
		return db, err
	}
	wantFail(t, runBroken(t, "store-permissions", &target{openStore: wide}), "has mode 0644")
}

func TestTeethRuns(t *testing.T) {
	noTools := func(ctx context.Context, cfg adapter.Config) (adapter.Result, error) {
		cfg.Tools = nil
		return adapter.Run(ctx, cfg)
	}
	wantFail(t, runBroken(t, "run-end-to-end", &target{adapterRun: noTools}), "")

	stepIgnored := func(ctx context.Context, cfg adapter.Config) (adapter.Result, error) {
		if cfg.Mode == adapter.ModeStep {
			cfg.Mode = adapter.ModeForward
		}
		return adapter.Run(ctx, cfg)
	}
	wantFail(t, runBroken(t, "run-fork-step", &target{adapterRun: stepIgnored}), "exactly 1 model call")

	forkDrifts := func(ctx context.Context, cfg adapter.Config) (adapter.Result, error) {
		if len(cfg.Seed) > 0 {
			cfg.System = append([]string{"drift"}, cfg.System...)
		}
		return adapter.Run(ctx, cfg)
	}
	wantFail(t, runBroken(t, "run-fork-step", &target{adapterRun: forkDrifts}), "differs in: system prompt")

	noDeadline := func(ctx context.Context, cfg adapter.Config) (adapter.Result, error) {
		cfg.MaxDuration = 0
		return adapter.Run(ctx, cfg)
	}
	wantFail(t, runBroken(t, "run-max-duration", &target{adapterRun: noDeadline}), "still running")
}

func TestTeethViewer(t *testing.T) {
	// A handler in front of the viewer that launders the Host header, as if
	// the Host check were missing.
	launder := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
				r.Host = a.String()
			}
			h.ServeHTTP(w, r)
		})
	}
	wantFail(t, runBroken(t, "viewer-foreign-host", &target{wrapViewer: launder}), "expected 403, got 200")
	// One that turns writes into reads, as if non-GET were let through.
	writes := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Method = http.MethodGet
			h.ServeHTTP(w, r)
		})
	}
	wantFail(t, runBroken(t, "viewer-readonly", &target{wrapViewer: writes}), "expected 405, got 200")
	// One that supplies the token to every request, as if /api/ were open.
	var token string
	opened := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if t := r.Header.Get(serve.TokenHeader); len(t) == 64 {
				token = t // the right one arrives on the first, positive-control request
			}
			if token != "" {
				r.Header.Set(serve.TokenHeader, token)
			}
			h.ServeHTTP(w, r)
		})
	}
	wantFail(t, runBroken(t, "viewer-token", &target{wrapViewer: opened}), "expected 401, got 200")
	// And the unbroken wrapper path passes, so the failures above are the
	// breakage and not the wrapper.
	pass := func(h http.Handler) http.Handler { return h }
	for _, name := range []string{"viewer-foreign-host", "viewer-readonly", "viewer-page", "viewer-token"} {
		if r := runBroken(t, name, &target{wrapViewer: pass}); r.Status != Pass {
			t.Fatalf("%s with a pass-through wrapper: %s %s", name, r.Status, r.Detail)
		}
	}
}
