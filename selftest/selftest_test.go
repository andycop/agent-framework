package selftest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestAllChecksPass runs every check against the real implementations, the
// same way "af selftest" does.
func TestAllChecksPass(t *testing.T) {
	rep, err := Run(context.Background(), Options{TempParent: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rep.Results {
		t.Logf("%s %s (%.2fs): %s", r.Status, r.Name, r.Seconds, r.Detail)
		if r.Status == Fail {
			t.Errorf("%s failed: %s\n%s", r.Name, r.Detail, r.Stack)
		}
	}
	if len(rep.Results) != len(Checks())+1 {
		t.Errorf("expected %d results (every check plus cleanup), got %d", len(Checks())+1, len(rep.Results))
	}
	if rep.OS == "" || rep.Arch == "" || rep.GoVersion == "" {
		t.Errorf("report lacks platform: %+v", rep)
	}
}

func TestSelect(t *testing.T) {
	cs, err := Select([]string{"viewer", "store-permissions"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range cs {
		names = append(names, c.Name)
	}
	got := strings.Join(names, ",")
	if !strings.Contains(got, "store-permissions,viewer-page") || strings.Contains(got, "confine") || len(cs) != 8 {
		t.Fatalf("Select = %s", got)
	}
	if _, err := Select([]string{"nope"}); err == nil {
		t.Fatal("unknown name accepted")
	}
	seen := map[string]bool{}
	for _, c := range Checks() {
		if seen[c.Name] || c.Doc == "" || c.Run == nil {
			t.Errorf("check %q duplicated or incomplete", c.Name)
		}
		seen[c.Name] = true
	}
}

// A check that panics is a FAIL with the panic in the detail, and the run
// goes on; a check that hangs is a FAIL after its timeout.
func TestRunnerTurnsPanicsAndHangsIntoFailures(t *testing.T) {
	e := &Env{Dir: t.TempDir()}
	r, hung := runOne(context.Background(), Check{Name: "boom", Run: func(context.Context, *Env) error { panic("kaboom") }}, e, time.Second)
	if r.Status != Fail || !strings.Contains(r.Detail, "kaboom") || r.Stack == "" || hung {
		t.Fatalf("panic: %+v hung=%v", r, hung)
	}
	block := make(chan struct{})
	defer close(block)
	start := time.Now()
	r, hung = runOne(context.Background(), Check{Name: "stuck", Run: func(context.Context, *Env) error { <-block; return nil }}, e, 200*time.Millisecond)
	if r.Status != Fail || !strings.Contains(r.Detail, "hung") || !hung || time.Since(start) > 200*time.Millisecond+hangGrace+2*time.Second {
		t.Fatalf("hang: %+v hung=%v after %s", r, hung, time.Since(start))
	}
	r, _ = runOne(context.Background(), Check{Name: "skip", Run: func(context.Context, *Env) error { return skipf("no reason") }}, e, time.Second)
	if r.Status != Skip || r.Detail != "no reason" {
		t.Fatalf("skip: %+v", r)
	}
	r, _ = runOne(context.Background(), Check{Name: "fail", Run: func(context.Context, *Env) error { return errors.New("bad") }}, e, time.Second)
	if r.Status != Fail || r.Detail != "bad" {
		t.Fatalf("fail: %+v", r)
	}
}
