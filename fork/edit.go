package fork

// Context edits (proof of concept): a fork's copied history can be changed
// by a declarative edit before its first call. The parent's ledger is never
// touched; the edit is data, applied to the in-memory seed, and recorded on
// the fork (rows.edit markers, axes_json "edit", config_json, and the
// group's group_edits row) so the grid can show edited runs beside the
// unedited control.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/ledger"
)

// Edit operations.
const (
	// OpDrop removes rows. A tool_use and its tool_result must be dropped
	// together, in the same operation (or use OpDropPair). The task row
	// cannot be dropped.
	OpDrop = "drop"
	// OpDropPair removes a tool call and its result, given either row.
	OpDropPair = "drop_pair"
	// OpReplaceText replaces the text of a text or tool_result row.
	OpReplaceText = "replace_text"
	// OpTruncate cuts a text or tool_result row to Chars characters and
	// adds a marker saying how much was kept.
	OpTruncate = "truncate"
	// OpInsertUser inserts a user text block right after a row (see
	// ApplyEdit for where that is allowed).
	OpInsertUser = "insert_user"
	// OpTaskNote appends a note to the task (the first row).
	OpTaskNote = "task_note"
)

// NoEdit is the edit axis value of a run whose seed is not edited.
const NoEdit = "none"

// Limits on an edit file.
const (
	maxEditBytes = 1 << 20
	maxEditOps   = 200
	maxEditText  = 100_000
)

var editName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Edit is a context edit: a name (the edit axis value), a note for people,
// and operations applied in order to the seed, addressing rows by the
// PARENT's row ids.
type Edit struct {
	Name string   `json:"name"`
	Note string   `json:"note,omitempty"`
	Ops  []EditOp `json:"ops"`

	// Raw is the edit file's bytes and SHA256 their hex digest.
	Raw    []byte `json:"-"`
	SHA256 string `json:"-"`
}

// EditOp is one operation. Which fields apply depends on Op.
type EditOp struct {
	Op    string   `json:"op"`
	Row   string   `json:"row,omitempty"`   // drop_pair, replace_text, truncate
	Rows  []string `json:"rows,omitempty"`  // drop
	After string   `json:"after,omitempty"` // insert_user
	Text  string   `json:"text,omitempty"`  // replace_text, insert_user, task_note
	Chars int      `json:"chars,omitempty"` // truncate
}

// ParseEdit reads an edit file. Unknown fields are refused so a misspelt
// key cannot silently do nothing.
func ParseEdit(raw []byte) (Edit, error) {
	if len(raw) > maxEditBytes {
		return Edit{}, fmt.Errorf("edit: file is %d bytes, at most %d", len(raw), maxEditBytes)
	}
	var e Edit
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		return Edit{}, fmt.Errorf("edit: %w", err)
	}
	if dec.More() {
		return Edit{}, errors.New("edit: more than one JSON value in the file")
	}
	switch {
	case !editName.MatchString(e.Name):
		return Edit{}, fmt.Errorf("edit: name %q must be 1 to 64 letters, digits, dots, dashes or underscores", e.Name)
	case e.Name == NoEdit:
		return Edit{}, fmt.Errorf("edit: the name %q is reserved for runs without an edit", NoEdit)
	case len(e.Ops) == 0:
		return Edit{}, fmt.Errorf("edit %s: no operations", e.Name)
	case len(e.Ops) > maxEditOps:
		return Edit{}, fmt.Errorf("edit %s: %d operations, at most %d", e.Name, len(e.Ops), maxEditOps)
	}
	for i, op := range e.Ops {
		if err := op.check(); err != nil {
			return Edit{}, fmt.Errorf("edit %s op %d (%s): %w", e.Name, i+1, op.Op, err)
		}
	}
	e.Raw = append([]byte(nil), raw...)
	sum := sha256.Sum256(raw)
	e.SHA256 = hex.EncodeToString(sum[:])
	return e, nil
}

// check validates an operation's fields, before it meets a seed.
func (op EditOp) check() error {
	need := func(cond bool, what string) error {
		if !cond {
			return errors.New(what)
		}
		return nil
	}
	textOK := func() error {
		switch {
		case strings.TrimSpace(op.Text) == "":
			return errors.New("text is empty")
		case len(op.Text) > maxEditText:
			return fmt.Errorf("text is %d bytes, at most %d", len(op.Text), maxEditText)
		case !utf8.ValidString(op.Text):
			return errors.New("text is not UTF-8")
		}
		return nil
	}
	unused := func(fields ...bool) error {
		for _, f := range fields {
			if f {
				return errors.New("has a field this operation does not use")
			}
		}
		return nil
	}
	switch op.Op {
	case OpDrop:
		return errors.Join(need(len(op.Rows) > 0, `"rows" is required`), unused(op.Row != "", op.After != "", op.Text != "", op.Chars != 0))
	case OpDropPair:
		return errors.Join(need(op.Row != "", `"row" is required`), unused(len(op.Rows) > 0, op.After != "", op.Text != "", op.Chars != 0))
	case OpReplaceText:
		return errors.Join(need(op.Row != "", `"row" is required`), textOK(), unused(len(op.Rows) > 0, op.After != "", op.Chars != 0))
	case OpTruncate:
		return errors.Join(need(op.Row != "", `"row" is required`), need(op.Chars > 0, `"chars" must be at least 1`),
			unused(len(op.Rows) > 0, op.After != "", op.Text != ""))
	case OpInsertUser:
		return errors.Join(need(op.After != "", `"after" is required`), textOK(), unused(len(op.Rows) > 0, op.Row != "", op.Chars != 0))
	case OpTaskNote:
		return errors.Join(textOK(), unused(len(op.Rows) > 0, op.Row != "", op.After != "", op.Chars != 0))
	case "":
		return errors.New(`"op" is required`)
	}
	return fmt.Errorf("unknown operation (known: %s)", strings.Join([]string{OpDrop, OpDropPair, OpReplaceText, OpTruncate, OpInsertUser, OpTaskNote}, ", "))
}

// EditEffect is what an edit did to a seed.
type EditEffect struct {
	Dropped   []string // parent row ids
	Replaced  []string
	Truncated []string
	// InsertedAfter lists, per inserted row, the parent row it follows.
	InsertedAfter []string
	Noted         bool
	// TokensBefore and TokensAfter are the seed's estimated size.
	TokensBefore, TokensAfter int
}

// Summary renders the effect in one line.
func (e EditEffect) Summary() string {
	var parts []string
	if len(e.Dropped) > 0 {
		parts = append(parts, "dropped "+strings.Join(e.Dropped, ", "))
	}
	if len(e.Replaced) > 0 {
		parts = append(parts, "replaced "+strings.Join(e.Replaced, ", "))
	}
	if len(e.Truncated) > 0 {
		parts = append(parts, "truncated "+strings.Join(e.Truncated, ", "))
	}
	if len(e.InsertedAfter) > 0 {
		parts = append(parts, fmt.Sprintf("inserted %d user text after %s", len(e.InsertedAfter), strings.Join(e.InsertedAfter, ", ")))
	}
	if e.Noted {
		parts = append(parts, "noted the task")
	}
	parts = append(parts, fmt.Sprintf("tokens %d -> %d (%+d)", e.TokensBefore, e.TokensAfter, e.TokensAfter-e.TokensBefore))
	return strings.Join(parts, "; ")
}

// truncMarker follows truncated text.
const truncMarkerF = "\n[truncated by a context edit: %d of %d characters kept]"

// ApplyEdit returns seed changed by e, without touching seed. Rows keep the
// parent's ids (Builder.Seed later records them as Origin); a changed row is
// marked in Edit; an inserted row has no id and Edit "inserted".
//
// After the operations, consecutive rows of the same role form one message
// (so dropping a tool exchange joins the assistant turns around it), and
// the result must be a history the API accepts:
//   - it starts with the task (a user message) and ends with a user message;
//   - every tool_use in an assistant message is answered by a tool_result in
//     the very next message, which is a user message, and every tool_result
//     answers a tool_use in the message just before it;
//   - in a user message, tool_result blocks come before any text.
//
// So a user text can be inserted after the task, after the last tool_result
// of a turn, or after an assistant text that is not followed by tool calls'
// results in the same exchange; not between a tool call and its result.
// Errors name the operation and row.
func ApplyEdit(seed []ledger.Row, e Edit, counter ledger.TokenCounter) ([]ledger.Row, EditEffect, error) {
	if counter == nil {
		counter = ledger.EstimateCounter{}
	}
	eff := EditEffect{TokensBefore: tokensOf(seed, counter)}
	rows := ledger.CloneRows(seed)
	index := map[string]int{}
	for i, r := range rows {
		index[r.ID] = i
	}
	dropped := map[string]int{} // row id -> op number that dropped it
	// inserted[i] are the rows inserted after rows[i], in order.
	inserted := map[int][]ledger.Row{}
	fail := func(i int, op EditOp, format string, args ...any) error {
		return fmt.Errorf("edit %s op %d (%s): %s", e.Name, i+1, op.Op, fmt.Sprintf(format, args...))
	}
	find := func(i int, op EditOp, id string) (int, error) {
		at, ok := index[id]
		if !ok {
			return 0, fail(i, op, "no row %s before the fork step", id)
		}
		if by, ok := dropped[id]; ok {
			return 0, fail(i, op, "row %s was dropped by op %d", id, by)
		}
		return at, nil
	}
	partner := func(r ledger.Row) (string, bool) {
		var call string
		switch r.Kind {
		case ledger.KindToolUse:
			call = r.Block.ID
		case ledger.KindToolResult:
			call = r.Block.ToolUseID
		default:
			return "", false
		}
		for _, o := range rows {
			if o.ID != r.ID && (o.Kind == ledger.KindToolUse && o.Block.ID == call || o.Kind == ledger.KindToolResult && o.Block.ToolUseID == call) {
				return o.ID, true
			}
		}
		return "", false
	}
	mark := func(at int, m string) {
		if rows[at].Edit == "" {
			rows[at].Edit = m
		} else if !strings.Contains(","+rows[at].Edit+",", ","+m+",") {
			rows[at].Edit += "," + m
		}
	}
	textRow := func(i int, op EditOp, at int) error {
		switch rows[at].Kind {
		case ledger.KindText, ledger.KindToolResult:
			return nil
		}
		return fail(i, op, "row %s is a %s row; only text and tool_result rows have text to change", rows[at].ID, rows[at].Kind)
	}
	setText := func(at int, text string) {
		b := rows[at].Block
		if rows[at].Kind == ledger.KindToolResult {
			b.Content = []llm.ContentBlock{llm.TextBlock(text)}
		} else {
			b.Text = text
		}
		rows[at].Block = b
	}

	for i, op := range e.Ops {
		switch op.Op {
		case OpDrop:
			set := map[string]bool{}
			for _, id := range op.Rows {
				if _, err := find(i, op, id); err != nil {
					return nil, eff, err
				}
				set[id] = true
			}
			for _, id := range op.Rows {
				r := rows[index[id]]
				if index[id] == 0 {
					return nil, eff, fail(i, op, "row %s is the task and cannot be dropped (use task_note or replace_text)", id)
				}
				if p, ok := partner(r); ok && !set[p] {
					if _, gone := dropped[p]; !gone {
						return nil, eff, fail(i, op, "row %s is a %s; dropping it without row %s would break the tool call's pairing: list both or use drop_pair", id, r.Kind, p)
					}
				}
			}
			for _, id := range op.Rows {
				dropped[id] = i + 1
				eff.Dropped = append(eff.Dropped, id)
			}
		case OpDropPair:
			at, err := find(i, op, op.Row)
			if err != nil {
				return nil, eff, err
			}
			p, ok := partner(rows[at])
			if !ok {
				return nil, eff, fail(i, op, "row %s is a %s row, not a tool_use or tool_result with a partner", op.Row, rows[at].Kind)
			}
			if _, err := find(i, op, p); err != nil {
				return nil, eff, err
			}
			for _, id := range []string{op.Row, p} {
				dropped[id] = i + 1
				eff.Dropped = append(eff.Dropped, id)
			}
		case OpReplaceText:
			at, err := find(i, op, op.Row)
			if err != nil {
				return nil, eff, err
			}
			if err := textRow(i, op, at); err != nil {
				return nil, eff, err
			}
			setText(at, op.Text)
			mark(at, ledger.EditReplaced)
			eff.Replaced = append(eff.Replaced, op.Row)
		case OpTruncate:
			at, err := find(i, op, op.Row)
			if err != nil {
				return nil, eff, err
			}
			if err := textRow(i, op, at); err != nil {
				return nil, eff, err
			}
			text := rows[at].Text()
			n := utf8.RuneCountInString(text)
			if n <= op.Chars {
				return nil, eff, fail(i, op, "row %s has %d characters, not more than %d: nothing to truncate", op.Row, n, op.Chars)
			}
			setText(at, string([]rune(text)[:op.Chars])+fmt.Sprintf(truncMarkerF, op.Chars, n))
			mark(at, ledger.EditTruncated)
			eff.Truncated = append(eff.Truncated, op.Row)
		case OpInsertUser:
			at, err := find(i, op, op.After)
			if err != nil {
				return nil, eff, err
			}
			after := rows[at]
			inserted[at] = append(inserted[at], ledger.Row{Step: after.Step, Role: llm.RoleUser, Kind: ledger.KindText,
				Block: llm.TextBlock(op.Text), Edit: ledger.EditInserted})
			eff.InsertedAfter = append(eff.InsertedAfter, op.After)
		case OpTaskNote:
			if rows[0].Role != llm.RoleUser || rows[0].Kind != ledger.KindText {
				return nil, eff, fail(i, op, "the first row %s is not a user text, so there is no task to note", rows[0].ID)
			}
			setText(0, rows[0].Block.Text+"\n\n"+op.Text)
			mark(0, ledger.EditNoted)
			eff.Noted = true
		}
	}

	// Rebuild the sequence, joining consecutive rows of one role into one
	// message.
	var out []ledger.Row
	msg, lastRole := -1, llm.Role("")
	add := func(r ledger.Row) {
		if r.Role != lastRole {
			msg++
			lastRole = r.Role
		}
		r.Msg = msg
		out = append(out, r)
	}
	for i, r := range rows {
		if _, gone := dropped[r.ID]; !gone {
			add(r)
		}
		for _, ins := range inserted[i] {
			add(ins)
		}
	}
	if err := checkEditedHistory(out); err != nil {
		return nil, eff, fmt.Errorf("edit %s: %w", e.Name, err)
	}
	eff.TokensAfter = tokensOf(out, counter)
	return out, eff, nil
}

// checkEditedHistory enforces the API's rules on an edited seed (see
// ApplyEdit). Rows are in message order with Msg set.
func checkEditedHistory(rows []ledger.Row) error {
	if len(rows) == 0 {
		return errors.New("nothing is left of the history")
	}
	if rows[0].Role != llm.RoleUser {
		return fmt.Errorf("the history must start with the task, a user message; it starts with %s row %s", rows[0].Role, rowName(rows[0]))
	}
	if last := rows[len(rows)-1]; last.Role != llm.RoleUser {
		return fmt.Errorf("the history must end with a user message (the task or tool results) for the fork's call to answer; it ends with %s row %s", last.Role, rowName(last))
	}
	type message struct {
		role llm.Role
		rows []ledger.Row
	}
	var msgs []message
	for _, r := range rows {
		if len(msgs) == 0 || msgs[len(msgs)-1].rows[0].Msg != r.Msg {
			msgs = append(msgs, message{role: r.Role})
		}
		msgs[len(msgs)-1].rows = append(msgs[len(msgs)-1].rows, r)
	}
	for i, m := range msgs {
		switch m.role {
		case llm.RoleAssistant:
			calls := map[string]string{} // call id -> row
			for _, r := range m.rows {
				if r.Kind == ledger.KindToolUse {
					calls[r.Block.ID] = rowName(r)
				}
			}
			if len(calls) == 0 {
				continue
			}
			answered := map[string]bool{}
			if i+1 < len(msgs) {
				for _, r := range msgs[i+1].rows {
					if r.Kind == ledger.KindToolResult {
						answered[r.Block.ToolUseID] = true
					}
				}
			}
			for id, row := range calls {
				if !answered[id] {
					return fmt.Errorf("tool call %s (row %s) is not answered in the next message; a user text may not come between a tool call and its result", id, row)
				}
			}
		case llm.RoleUser:
			prev := map[string]bool{}
			if i > 0 {
				for _, r := range msgs[i-1].rows {
					if r.Kind == ledger.KindToolUse {
						prev[r.Block.ID] = true
					}
				}
			}
			seenText := false
			for _, r := range m.rows {
				switch r.Kind {
				case ledger.KindToolResult:
					if !prev[r.Block.ToolUseID] {
						return fmt.Errorf("tool_result row %s does not answer a tool call in the message just before it", rowName(r))
					}
					if seenText {
						return fmt.Errorf("tool_result row %s comes after text in its message; insert user text after a turn's last tool_result, not before it", rowName(r))
					}
				default:
					seenText = true
				}
			}
		}
	}
	return nil
}

func rowName(r ledger.Row) string {
	if r.ID == "" {
		return "(inserted)"
	}
	return r.ID
}

func tokensOf(rows []ledger.Row, counter ledger.TokenCounter) int {
	n := 0
	for _, r := range rows {
		n += counter.Count(r.Block)
	}
	return n
}
