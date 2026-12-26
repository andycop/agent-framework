package policy

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/ledger"
)

// This file holds what the reducing policies (window, summarise, curate)
// share: which rows they may touch, placeholders, notes, and the helpers that
// keep untrusted row content bounded and clearly fenced in aux prompts.
//
// The rules every reducing policy keeps:
//   - The first user message (the task) is never touched.
//   - The most recent turn (every row of the highest Step present) is never
//     touched. Steps group an assistant reply with the tool results that
//     follow it.
//   - The most recent user-authored message (the latest user message with a
//     text row, as opposed to tool results, and not one of Norma's own
//     continuation nudges, see harnessNudges) is never touched. In a plain run
//     that is the task; in a chat continuation it is the question the agent
//     is still answering, however many tool turns that takes.
//   - Only text and tool_result rows are reduced. tool_use rows must stay
//     full (Validate), "other" rows (redacted thinking) must stay full
//     (Validate), and thinking rows are left full by choice: Project would
//     turn a masked thinking block into visible assistant text, providers
//     already drop or elide earlier turns' reasoning themselves, and some
//     need it present in tool-call turns.

// harnessNudges identify the user text messages that Norma's agent loop
// writes itself (../Norma/harness/query.go), so they are not mistaken for
// the user's latest question. Each is matched by its fixed opening and, for
// the formatted one, a fixed middle part; the full strings are not repeated
// here.
var harnessNudges = []struct{ prefix, contains string }{
	// handleMaxOutputTokens: the recovery after a reply is cut off at the
	// output token limit.
	{prefix: "Output token limit hit. Resume directly"},
	// checkBudgetContinue: the keep-working nudge under a token budget.
	{prefix: "You have used ", contains: "% of your token budget for this task ("},
}

// isHarnessNudge reports whether text is one of Norma's own nudges.
func isHarnessNudge(text string) bool {
	for _, n := range harnessNudges {
		if strings.HasPrefix(text, n.prefix) && strings.Contains(text, n.contains) {
			return true
		}
	}
	return false
}

// layout classifies the rows of one request.
type layout struct {
	rows         []ledger.Row
	firstUserMsg int
	lastUserMsg  int // latest user message carrying a text row
	lastStep     int
	total        int
	args         map[string]string // tool_use id -> its arguments
	pos          map[string]int    // row id -> index in rows
}

func newLayout(rows []ledger.Row) layout {
	l := layout{rows: rows, firstUserMsg: -1, lastUserMsg: -1, args: map[string]string{}, pos: make(map[string]int, len(rows))}
	for i, r := range rows {
		l.pos[r.ID] = i
		if l.firstUserMsg < 0 && r.Role == llm.RoleUser {
			l.firstUserMsg = r.Msg
		}
		if r.Role == llm.RoleUser && r.Kind == ledger.KindText && !isHarnessNudge(r.Text()) {
			l.lastUserMsg = r.Msg
		}
		if r.Step > l.lastStep {
			l.lastStep = r.Step
		}
		if r.Kind == ledger.KindToolUse {
			l.args[r.CallID] = string(r.Block.Input)
		}
		l.total += r.Tokens
	}
	return l
}

// sortDecisions orders ds by row position, keeping the order of decisions
// on the same row.
func (l layout) sortDecisions(ds []Decision) {
	sort.SliceStable(ds, func(i, j int) bool { return l.pos[ds[i].RowID] < l.pos[ds[j].RowID] })
}

// reducible reports whether a policy may mask or summarise r.
func (l layout) reducible(r ledger.Row) bool {
	if r.Msg == l.firstUserMsg || r.Msg == l.lastUserMsg || r.Step == l.lastStep {
		return false
	}
	return r.Kind == ledger.KindText || r.Kind == ledger.KindToolResult
}

// task returns the text of the first user message.
func (l layout) task() string {
	var parts []string
	for _, r := range l.rows {
		if r.Msg == l.firstUserMsg {
			parts = append(parts, r.Text())
		}
	}
	return strings.Join(parts, "\n")
}

// describe names a row for a placeholder or an aux prompt, without content.
func (l layout) describe(r ledger.Row, argChars int) string {
	switch r.Kind {
	case ledger.KindToolResult:
		name := r.ToolName
		if name == "" {
			name = "a tool"
		}
		if args := oneLine(l.args[r.CallID], argChars); args != "" {
			return fmt.Sprintf("result of %s %s", name, args)
		}
		return "result of " + name
	case ledger.KindText:
		return fmt.Sprintf("%s message", r.Role)
	}
	return string(r.Kind)
}

// maskText is the placeholder a reducing policy puts in place of r.
func (l layout) maskText(r ledger.Row) string {
	if r.Kind == ledger.KindToolResult {
		return fmt.Sprintf("[masked: %s, about %d tokens. Call the tool again if you need it.]", l.describe(r, maxArgChars), r.Tokens)
	}
	return fmt.Sprintf("[masked: earlier %s, about %d tokens]", l.describe(r, 0), r.Tokens)
}

// replacedTokens is the estimated size of r once replaced by d. Like Mask,
// it uses the estimate counter, as a policy does not know the run's counter.
func replacedTokens(r ledger.Row, d Decision) int {
	return ledger.EstimateCounter{}.Count(replacement(r, d))
}

// mask returns a masked decision for r and the tokens it saves. ok is false
// when the placeholder would not be smaller than the row.
func (l layout) mask(r ledger.Row, reason string) (d Decision, saved int, ok bool) {
	d = Decision{RowID: r.ID, State: ledger.StateMasked, Text: l.maskText(r), Reason: reason}
	n := replacedTokens(r, d)
	if n >= r.Tokens {
		return Decision{}, 0, false
	}
	return d, r.Tokens - n, true
}

// maskOldest masks reducible rows from the oldest on, skipping rows in skip,
// until view is at most target. It returns the decisions and the new view.
func (l layout) maskOldest(view, target int, skip map[string]bool, reason string) ([]Decision, int) {
	var out []Decision
	for _, r := range l.rows {
		if view <= target {
			break
		}
		if !l.reducible(r) || skip[r.ID] {
			continue
		}
		if d, saved, ok := l.mask(r, reason); ok {
			out = append(out, d)
			view -= saved
		}
	}
	return out, view
}

// minView is the view if every reducible row were masked.
func (l layout) minView() int {
	view := l.total
	for _, r := range l.rows {
		if l.reducible(r) {
			if _, saved, ok := l.mask(r, ""); ok {
				view -= saved
			}
		}
	}
	return view
}

// note is how a policy says something about a request as a whole: an
// explicit full decision, with the message as its reason, on the first row
// (the task, which no policy reduces). It changes nothing in the view.
func note(rows []ledger.Row, format string, args ...any) []Decision {
	if len(rows) == 0 {
		return nil
	}
	return []Decision{{RowID: rows[0].ID, State: ledger.StateFull, Reason: fmt.Sprintf(format, args...)}}
}

func noTarget(name string, rows []ledger.Row) []Decision {
	return note(rows, "%s: no target set (budget unknown), sending everything full", name)
}

// rowTarget is the size the row view must fit: Target minus Overhead (the
// system prompt and tool definitions sent with every request). It may be
// zero or negative, which no view can meet. Call it only when Target > 0.
func rowTarget(b Budget) int {
	if b.Overhead > 0 {
		return b.Target - b.Overhead
	}
	return b.Target
}

func unreachable(name string, rows []ledger.Row, b Budget, view int) []Decision {
	if b.Overhead > 0 {
		return note(rows, "%s: target of %d tokens not reachable, overhead of about %d leaves %d for the rows and the row view is still about %d tokens (the task, latest user message, tool calls, reasoning and latest turn stay full)", name, b.Target, b.Overhead, rowTarget(b), view)
	}
	return note(rows, "%s: target of %d tokens not reachable, view is still about %d tokens (the task, latest user message, tool calls, reasoning and latest turn stay full)", name, b.Target, view)
}

// fence wraps untrusted content between markers that the content cannot
// forge: the marker carries a digest of the content itself. It is
// deterministic, so identical content gives an identical prompt.
func fence(label, content string) string {
	sum := sha256.Sum256([]byte(content))
	marker := "DATA-" + hex.EncodeToString(sum[:6])
	content = strings.ReplaceAll(content, marker, "DATA-xxxxxxxxxxxx")
	return fmt.Sprintf("<<<BEGIN %s %s>>>\n%s\n<<<END %s %s>>>", label, marker, content, label, marker)
}

// clip shortens s to at most n bytes (on rune boundaries), keeping the head
// and the tail and saying how much was left out.
func clip(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	headN, tailN := n*2/3, n/3
	head := s[:runeStart(s, headN)]
	tail := s[runeStart(s, len(s)-tailN):]
	return fmt.Sprintf("%s\n[... %d characters left out ...]\n%s", head, len(s)-len(head)-len(tail), tail)
}

// runeStart moves i back to the start of the rune containing it.
func runeStart(s string, i int) int {
	if i <= 0 {
		return 0
	}
	if i >= len(s) {
		return len(s)
	}
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

// oneLine collapses whitespace and control characters to single spaces and
// cuts the result to n bytes. n <= 0 means no text at all.
func oneLine(s string, n int) string {
	if n <= 0 {
		return ""
	}
	var sb strings.Builder
	space := false
	for _, c := range s {
		if unicode.IsSpace(c) || unicode.IsControl(c) || c == utf8.RuneError {
			space = true
			continue
		}
		if space && sb.Len() > 0 {
			sb.WriteByte(' ')
		}
		space = false
		sb.WriteRune(c)
		if sb.Len() > n {
			break
		}
	}
	out := sb.String()
	if len(out) > n {
		out = out[:runeStart(out, n)] + "..."
	}
	return out
}

// cleanReply strips control characters (keeping newlines and tabs) from a
// model reply and cuts it to n bytes.
func cleanReply(s string, n int) string {
	s = strings.Map(func(c rune) rune {
		if c == '\n' || c == '\t' {
			return c
		}
		if unicode.IsControl(c) || c == utf8.RuneError {
			return -1
		}
		return c
	}, s)
	s = strings.TrimSpace(s)
	if len(s) > n {
		s = strings.TrimSpace(s[:runeStart(s, n)]) + " ..."
	}
	return s
}

// digest identifies a prompt for caching.
func digest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s;", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// shortErr renders an error for a decision reason, bounded and on one line.
func shortErr(err error) string { return oneLine(err.Error(), 160) }

// positive returns v when it is above zero, else def.
func positive(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}
