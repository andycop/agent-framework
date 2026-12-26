package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/fork"
	"github.com/andycop/agent-framework/store"
)

func TestStartedBy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	t.Setenv("AF_BASE_URL", srv.URL+"/v1")
	t.Setenv("AF_MODEL", "m")
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "af.db")
	base := []string{"run", "--task", "t", "--root", t.TempDir(), "--db", dbPath, "--non-streaming"}

	for _, bad := range []string{"viewer;rm", "line\nbreak", "tab\there", "naïve", strings.Repeat("x", 81)} {
		err := run(ctx, append(append([]string{}, base...), "--started-by", bad), io.Discard)
		if err == nil || !strings.Contains(err.Error(), "--started-by") {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	var out strings.Builder
	if err := run(ctx, append(append([]string{}, base...), "--started-by", "viewer:agent:Ann B_1.x-y"), &out); err != nil {
		t.Fatal(err)
	}
	id := field(out.String(), "run:")
	out.Reset()
	if err := run(ctx, []string{"show", id, "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "started by: viewer:agent:Ann B_1.x-y\n") {
		t.Fatalf("af show:\n%s", out.String())
	}

	// A run without the flag records nothing.
	out.Reset()
	if err := run(ctx, base, &out); err != nil {
		t.Fatal(err)
	}
	plain := field(out.String(), "run:")

	// A fork records it on the group and on every run.
	if err := run(ctx, []string{"fork", "--from", id, "--at", "1", "--control", "--model", "m,n", "--started-by", "viewer",
		"--db", dbPath}, io.Discard); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	gs, _ := db.ListGroups(ctx)
	if len(gs) != 1 || fork.ParseStartedBy(gs[0].SpecJSON) != "viewer" {
		t.Fatalf("groups %+v", gs)
	}
	sums, _, _ := db.ListRuns(ctx, 100, 0, 0)
	for _, s := range sums {
		want := "viewer"
		switch s.ID {
		case id:
			want = "viewer:agent:Ann B_1.x-y"
		case plain:
			want = ""
		}
		if s.StartedBy != want {
			t.Fatalf("run %s: StartedBy %q, want %q", s.ID, s.StartedBy, want)
		}
	}
	db.Close()
	out.Reset()
	if err := run(ctx, []string{"group", gs[0].ID, "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "started by: viewer\n") || strings.Count(out.String(), "started by:") != 1 {
		t.Fatalf("af group:\n%s", out.String())
	}
	// A run that joins the group without the label is listed apart.
	if err := run(ctx, []string{"fork", "--from", id, "--at", "1", "--group", gs[0].ID, "--db", dbPath}, io.Discard); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := run(ctx, []string{"group", gs[0].ID, "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "started by: viewer\n") || !strings.Contains(out.String(), " started by: -\n") {
		t.Fatalf("af group after a join:\n%s", out.String())
	}
}
