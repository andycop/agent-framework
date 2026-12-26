package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/store"
)

// The worked example from the report: replace a tool result and add a
// user hint after it.
const exampleEdit = `{
  "name": "quiet-listing",
  "note": "What if the listing had shown nothing?",
  "ops": [
    {"op": "replace_text", "row": "r2", "text": "./\n  (empty)"},
    {"op": "insert_user", "after": "r2", "text": "The folder looks empty; say so if you cannot count."},
    {"op": "task_note", "text": "Answer in one sentence."}
  ]
}`

func counts(t *testing.T, dbPath string) string {
	t.Helper()
	db, err := store.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, total, _ := db.ListRuns(context.Background(), 1, 0, 0)
	groups, _ := db.ListGroups(context.Background())
	return strings.Repeat("r", total) + strings.Repeat("g", len(groups))
}

func TestForkEditFlag(t *testing.T) {
	dbPath, id, _ := forkFixture(t)
	editPath := filepath.Join(t.TempDir(), "quiet.json")
	if err := os.WriteFile(editPath, []byte(exampleEdit), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Zero."},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	t.Setenv("AF_BASE_URL", srv.URL+"/v1")
	ctx := context.Background()

	// A dry run shows the edit's effect and writes nothing.
	before := counts(t, dbPath)
	info, _ := os.Stat(dbPath)
	var out strings.Builder
	if err := run(ctx, []string{"fork", "--from", id, "--at", "2", "--control", "--edit", editPath, "--dry-run", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	o := out.String()
	if !strings.Contains(o, "edit quiet-listing (sha256 ") || !strings.Contains(o, "replaced r2; inserted 1 user text after r2; noted the task; tokens ") ||
		!strings.Contains(o, "edit=quiet-listing") || !strings.Contains(o, "edit=none") {
		t.Fatalf("dry run:\n%s", o)
	}
	after, _ := os.Stat(dbPath)
	if counts(t, dbPath) != before || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		t.Fatal("the dry run wrote to the database")
	}

	// A bad edit is refused before anything is created, naming the op.
	bad := filepath.Join(t.TempDir(), "bad.json")
	os.WriteFile(bad, []byte(`{"name":"bad","ops":[{"op":"drop","rows":["r1"]}]}`), 0o644)
	err := run(ctx, []string{"fork", "--from", id, "--at", "2", "--edit", bad, "--db", dbPath}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "edit bad op 1 (drop): row r1 is a tool_use; dropping it without row r2") {
		t.Fatalf("bad edit: %v", err)
	}
	if counts(t, dbPath) != before {
		t.Fatal("a refused edit wrote to the database")
	}

	out.Reset()
	if err := run(ctx, []string{"fork", "--from", id, "--at", "2", "--control", "--edit", editPath, "--db", dbPath}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	o = out.String()
	if !strings.Contains(o, "control=no  edit=quiet-listing  reason=step_complete  prime=stateless  view=edits only") ||
		!strings.Contains(o, "control=yes  edit=none  reason=step_complete  prime=stateless  view=same") {
		t.Fatalf("fork:\n%s", o)
	}
	var group string
	for _, line := range strings.Split(o, "\n") {
		if g, ok := strings.CutPrefix(line, "group: "); ok {
			group = g
		}
	}
	out.Reset()
	if err := run(ctx, []string{"group", group, "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if g := out.String(); !strings.Contains(g, "context edits (proof of concept):\n  quiet-listing: replaced r2; inserted 1 user text after r2; noted the task") ||
		!strings.Contains(g, "edits only") {
		t.Fatalf("group:\n%s", g)
	}
}

// A run whose final reply is empty says so in af run, af show and af runs.
func TestEmptyFinalReplyIsShown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	t.Setenv("AF_BASE_URL", srv.URL+"/v1")
	t.Setenv("AF_MODEL", "m")
	dbPath := filepath.Join(t.TempDir(), "af.db")
	ctx := context.Background()
	var out strings.Builder
	if err := run(ctx, []string{"run", "--task", "t", "--root", t.TempDir(), "--db", dbPath, "--non-streaming"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "reason:   completed\n"+emptyReplyNote) {
		t.Fatalf("af run:\n%s", out.String())
	}
	id := field(out.String(), "run:")
	out.Reset()
	if err := run(ctx, []string{"show", id, "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), emptyReplyNote) {
		t.Fatalf("af show:\n%s", out.String())
	}
	out.Reset()
	if err := run(ctx, []string{"runs", "--db", dbPath}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "completed (empty reply)") {
		t.Fatalf("af runs:\n%s", out.String())
	}
}
