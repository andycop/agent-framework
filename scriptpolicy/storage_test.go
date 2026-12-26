package scriptpolicy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
)

// manyTurns: the task, then n turns of one tool call and its result.
func manyTurns(n int) []ledger.Row {
	b := ledger.NewBuilder("run", nil)
	rows := b.Add(llm.UserText("task"), 0)
	for step := 1; step <= n; step++ {
		id := fmt.Sprintf("c%d", step)
		rows = append(rows, b.Add(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: id, Name: "read_file", Input: json.RawMessage(`{"path":"x"}`)},
		}}, step)...)
		rows = append(rows, b.Add(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultText(id, "result", false)}}, step)...)
	}
	return rows
}

// fillScript masks every older tool result; the first withText of them get
// text of textLen bytes, every one a reason of reasonLen bytes.
func fillScript(withText, textLen, reasonLen int) string {
	return fmt.Sprintf(`
def decide(req):
    out = []
    n = 0
    for r in req.rows:
        if r.kind != "tool_result" or r.step == req.last_step:
            continue
        d = {"row": r.id, "state": "masked", "reason": "r" * %d}
        if n < %d:
            d["text"] = "t" * %d
        n += 1
        out.append(d)
    return out
`, reasonLen, withText, textLen)
}

// storedBytes records ds for one step in a fresh database and returns how
// much the database grew.
func storedBytes(t *testing.T, ds []policy.Decision) int64 {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "af.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateRun(ctx, store.Run{ID: "run", StartedAt: time.Now(), Task: "t", Model: "m", Policy: "p", TokenCounter: "e"}); err != nil {
		t.Fatal(err)
	}
	db.Close()
	before := dirBytes(t, path)
	if db, err = store.Open(path); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordDecisions(ctx, "run", 1, ds); err != nil {
		t.Fatal(err)
	}
	db.Close()
	return dirBytes(t, path) - before
}

func dirBytes(t *testing.T, path string) int64 {
	var n int64
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if st, err := os.Stat(p); err == nil {
			n += st.Size()
		}
	}
	return n
}

// TestStoredSizePerCallIsBounded measures what one evaluation can add to the
// database, under the earlier limits and under the current ones.
func TestStoredSizePerCallIsBounded(t *testing.T) {
	rows := manyTurns(2500) // 2499 older tool results
	req := policy.Request{RunID: "run", Step: 2501, Rows: rows, FullTokens: ledger.TotalTokens(rows)}
	decideWith := func(lim Limits, src string) ([]policy.Decision, error) {
		p, err := New(src)
		if err != nil {
			t.Fatal(err)
		}
		p.limits = lim
		ds, err := p.Decide(context.Background(), req)
		if err == nil {
			err = policy.Validate(rows, ds)
		}
		return ds, err
	}
	// Before the total caps, the worker's 4 MiB output cap was the only
	// bound: with every older result given a maximal reason, 750 of them
	// can also carry maximal text and still fit.
	worst := fillScript(750, DefaultLimits.MaxTextChars, DefaultLimits.MaxReasonChars)

	old := DefaultLimits
	old.MaxTotalTextBytes, old.MaxTextDecisions = 1<<40, 1<<30
	ds, err := decideWith(old, worst)
	if err != nil {
		t.Fatal(err)
	}
	beforeBytes := storedBytes(t, ds)

	if _, err := decideWith(DefaultLimits, worst); err == nil || !strings.Contains(err.Error(), "bytes of text and reasons, the limit is 262144") {
		t.Fatalf("worst case under the current limits: %v", err)
	}
	// The largest result the current limits accept: 1000 decisions with
	// text filling the total, and every other older result masked.
	per := DefaultLimits.MaxTotalTextBytes / DefaultLimits.MaxTextDecisions
	ds, err = decideWith(DefaultLimits, fillScript(DefaultLimits.MaxTextDecisions, per, 0))
	if err != nil {
		t.Fatal(err)
	}
	afterBytes := storedBytes(t, ds)
	t.Logf("stored for one call over %d rows: %d bytes with the earlier limits, %d bytes with the current ones", len(rows), beforeBytes, afterBytes)
	if afterBytes > 1<<20 || beforeBytes < 3<<20 {
		t.Fatalf("before %d, after %d", beforeBytes, afterBytes)
	}
}

func TestTextLimits(t *testing.T) {
	rows := manyTurns(100) // 99 older tool results
	cases := map[string]struct{ src, want string }{
		"total text":     {fillScript(100, 3000, 0), "bytes of text and reasons, the limit is 262144"},
		"total reasons":  {strings.Replace(fillScript(0, 0, 0), `"r" * 0`, `"r" * 300`, 1), ""},
		"text on full":   {"def decide(req):\n    return [{'row': 'r2', 'state': 'full', 'text': 'kept'}]\n", "only used with masked or summary"},
		"text decisions": {fillScript(99, 10, 0), ""},
	}
	for name, tc := range cases {
		p, err := New(tc.src)
		if err != nil {
			t.Fatal(err)
		}
		_, err = p.Decide(context.Background(), request(rows))
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	// The count cap, at a size that fits the fixture.
	lim := DefaultLimits
	lim.MaxTextDecisions = 5
	if _, err := Eval(fillScript(6, 10, 0), toRequest(request(rows)), lim); err == nil || !strings.Contains(err.Error(), "6 decisions carry text, the limit is 5") {
		t.Fatalf("count cap: %v", err)
	}
	// The policy checks again what it reads back from the worker.
	big := make([]Decision, 70)
	for i := range big {
		big[i] = Decision{Row: fmt.Sprintf("r%d", i), State: "masked", Text: strings.Repeat("t", 4000)}
	}
	if err := checkDecisions(big, DefaultLimits); err == nil {
		t.Fatal("oversized worker result accepted")
	}
}
