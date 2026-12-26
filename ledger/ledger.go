// Package ledger is the lossless record of an agent's conversation history.
//
// Every content block the conversation accumulates (a user's text, an
// assistant's text or tool call, a tool's result) becomes one Row with a stable
// id, a sequence number and a token size. Rows are append-only: nothing in this
// repo ever edits a stored row. Context policies (package policy) decide how
// each row is presented in a given model request, but they only project a view;
// the ledger keeps the original content.
package ledger

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/norma/llm"
)

// State is how a row is presented in one model request.
type State string

const (
	// StateFull sends the row's original content unchanged.
	StateFull State = "full"
	// StateMasked replaces the content with a short placeholder.
	StateMasked State = "masked"
	// StateSummary replaces the content with a summary.
	StateSummary State = "summary"
)

// Valid reports whether s is a known state.
func (s State) Valid() bool {
	switch s {
	case StateFull, StateMasked, StateSummary:
		return true
	}
	return false
}

// Kind is the type of content a row carries. It mirrors Norma's block types.
type Kind string

const (
	KindText       Kind = "text"
	KindThinking   Kind = "thinking"
	KindToolUse    Kind = "tool_use"
	KindToolResult Kind = "tool_result"
	KindOther      Kind = "other" // e.g. redacted thinking; always sent full
)

// Row is one content block of the conversation.
type Row struct {
	RunID string
	// ID is stable within a run ("r0", "r1", ...). (RunID, ID) is unique.
	ID string
	// Seq is the row's position in the run, starting at 0.
	Seq int
	// Msg is the index of the conversation message this block belongs to.
	// Several rows share a Msg when a message carries several blocks (for
	// example an assistant turn with text plus two tool calls).
	Msg int
	// Step is the model request that produced the row: 0 for the initial user
	// message, k for the assistant reply to request k and the tool results that
	// follow it. A row is visible to request k only when Step < k.
	Step     int
	Role     llm.Role
	Kind     Kind
	ToolName string // tool_use and tool_result rows
	CallID   string // tool_use id, or the tool_use id a tool_result answers
	// Tokens is the row's size as measured by the run's TokenCounter.
	Tokens    int
	Block     llm.ContentBlock // original content, kept losslessly
	CreatedAt time.Time
	// Origin is, for a row copied into this run from another run's ledger
	// (a fork's seed), that row's id in the source run. Empty for rows born
	// in this run.
	Origin string
	// Edit marks a row a fork's context edit changed or added: a
	// comma-separated list of EditReplaced, EditTruncated, EditNoted, or
	// EditInserted (a row the edit added, with no Origin). Empty for rows
	// copied unchanged and rows born in the run.
	Edit string
}

// Row edit markers (see Row.Edit).
const (
	EditReplaced  = "replaced"
	EditTruncated = "truncated"
	EditNoted     = "noted"
	EditInserted  = "inserted"
)

// RowID formats the stable id of the row at seq.
func RowID(seq int) string { return fmt.Sprintf("r%d", seq) }

// Text flattens the row's content to plain text, for display and counting.
func (r Row) Text() string { return BlockText(r.Block) }

// BlockText flattens a content block to plain text.
func BlockText(b llm.ContentBlock) string {
	switch b.Type {
	case llm.BlockText:
		return b.Text
	case llm.BlockThinking:
		return b.Thinking
	case llm.BlockToolUse:
		return b.Name + " " + string(b.Input)
	case llm.BlockToolResult:
		var sb strings.Builder
		for i, c := range b.Content {
			if i > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(BlockText(c))
		}
		return sb.String()
	case llm.BlockRedactedThinking:
		return b.Data
	}
	return ""
}

// KindOf maps a block type to a row kind.
func KindOf(b llm.ContentBlock) Kind {
	switch b.Type {
	case llm.BlockText:
		return KindText
	case llm.BlockThinking:
		return KindThinking
	case llm.BlockToolUse:
		return KindToolUse
	case llm.BlockToolResult:
		return KindToolResult
	}
	return KindOther
}

// TokenCounter sizes a content block.
type TokenCounter interface {
	Name() string
	Count(b llm.ContentBlock) int
}

// EstimateCounter is the default counter: characters divided by four, rounded
// up. It is an ESTIMATE, not a tokenizer. Per-call totals reported by the
// provider (when it reports them) are stored alongside it in the calls table.
type EstimateCounter struct{}

func (EstimateCounter) Name() string { return "estimate-chars/4" }

func (EstimateCounter) Count(b llm.ContentBlock) int {
	n := len(BlockText(b))
	if n == 0 {
		return 0
	}
	return (n + 3) / 4
}

// Builder turns conversation messages into rows, assigning ids, sequence
// numbers and message indexes. It is not safe for concurrent use.
type Builder struct {
	RunID   string
	Counter TokenCounter
	nextSeq int
	nextMsg int
	// toolNames remembers tool_use ids so tool_result rows carry the tool name.
	toolNames map[string]string
	now       func() time.Time
}

// NewBuilder returns a Builder for runID. A nil counter means EstimateCounter.
func NewBuilder(runID string, counter TokenCounter) *Builder {
	if counter == nil {
		counter = EstimateCounter{}
	}
	return &Builder{RunID: runID, Counter: counter, toolNames: map[string]string{}, now: time.Now}
}

// Messages returns how many messages have been added.
func (b *Builder) Messages() int { return b.nextMsg }

// Add converts one message into rows born at step. A message with no blocks
// becomes one empty text row so that every message has at least one row.
func (b *Builder) Add(m llm.Message, step int) []Row {
	blocks := m.Content
	if len(blocks) == 0 {
		blocks = []llm.ContentBlock{llm.TextBlock("")}
	}
	msg := b.nextMsg
	b.nextMsg++
	now := b.now().UTC()
	rows := make([]Row, 0, len(blocks))
	for _, blk := range blocks {
		r := Row{
			RunID:     b.RunID,
			ID:        RowID(b.nextSeq),
			Seq:       b.nextSeq,
			Msg:       msg,
			Step:      step,
			Role:      m.Role,
			Kind:      KindOf(blk),
			Tokens:    b.Counter.Count(blk),
			Block:     CloneBlock(blk), // never share memory with the caller's message
			CreatedAt: now,
		}
		switch blk.Type {
		case llm.BlockToolUse:
			r.ToolName, r.CallID = blk.Name, blk.ID
			b.toolNames[blk.ID] = blk.Name
		case llm.BlockToolResult:
			r.CallID = blk.ToolUseID
			r.ToolName = b.toolNames[blk.ToolUseID]
		}
		b.nextSeq++
		rows = append(rows, r)
	}
	return rows
}

// Seed copies rows from another run's ledger into this one. Call it before
// Add. Each copied row keeps its Role, Kind, ToolName, CallID, Block and
// Step, gets a fresh id, sequence number and message index in this run, has
// Origin set to its id in the source run, and is re-measured with this
// builder's counter. Consecutive rows that shared a message in the source
// share one here, so rows dropped from the source (for example thinking
// blocks) leave no gaps: ids stay contiguous and Origin maps back. A row
// with an empty id (one a context edit inserted) gets no Origin; Edit is
// kept.
func (b *Builder) Seed(rows []Row) []Row {
	now := b.now().UTC()
	out := make([]Row, 0, len(rows))
	lastSrcMsg := 0
	for i, src := range rows {
		if i == 0 || src.Msg != lastSrcMsg {
			b.nextMsg++
			lastSrcMsg = src.Msg
		}
		r := Row{
			RunID:     b.RunID,
			ID:        RowID(b.nextSeq),
			Seq:       b.nextSeq,
			Msg:       b.nextMsg - 1,
			Step:      src.Step,
			Role:      src.Role,
			Kind:      src.Kind,
			ToolName:  src.ToolName,
			CallID:    src.CallID,
			Tokens:    b.Counter.Count(src.Block),
			Block:     CloneBlock(src.Block),
			CreatedAt: now,
			Origin:    src.ID,
			Edit:      src.Edit,
		}
		if src.Block.Type == llm.BlockToolUse {
			b.toolNames[src.Block.ID] = src.Block.Name
		}
		b.nextSeq++
		out = append(out, r)
	}
	return out
}

// Messages rebuilds the conversation from rows (grouped by Msg, in order).
func Messages(rows []Row) []llm.Message {
	var out []llm.Message
	last := -1
	for _, r := range rows {
		if r.Msg != last {
			out = append(out, llm.Message{Role: r.Role})
			last = r.Msg
		}
		out[len(out)-1].Content = append(out[len(out)-1].Content, r.Block)
	}
	return out
}

// TotalTokens sums the token size of rows.
func TotalTokens(rows []Row) int {
	n := 0
	for _, r := range rows {
		n += r.Tokens
	}
	return n
}

// VisibleAt returns the rows a model request at step can see (Step < step).
// Rows are assumed to be in Seq order.
func VisibleAt(rows []Row, step int) []Row {
	for i, r := range rows {
		if r.Step >= step {
			return rows[:i]
		}
	}
	return rows
}

// CloneBlock returns a deep copy of b: the tool input bytes and nested content
// blocks are copied, so writing into the copy cannot change b.
func CloneBlock(b llm.ContentBlock) llm.ContentBlock {
	if b.Input != nil {
		b.Input = append(json.RawMessage(nil), b.Input...)
	}
	if b.Content != nil {
		content := make([]llm.ContentBlock, len(b.Content))
		for i, c := range b.Content {
			content[i] = CloneBlock(c)
		}
		b.Content = content
	}
	return b
}

// CloneRows returns a deep copy of rows (see CloneBlock).
func CloneRows(rows []Row) []Row {
	if rows == nil {
		return nil
	}
	out := make([]Row, len(rows))
	for i, r := range rows {
		r.Block = CloneBlock(r.Block)
		out[i] = r
	}
	return out
}

// MarshalBlock encodes a block losslessly for storage.
//
// encoding/json compacts a json.RawMessage and escapes <, > and & in it, so
// a tool input the model wrote as {"pattern": "a>b"} would come back as
// {"pattern":"a\u003eb"}: different bytes from what was sent to the model,
// and a different token count. When that would happen (or the input is not
// valid JSON at all), the exact bytes are kept in an extra top-level key,
// input_raw (a JSON string) or, for bytes that are not UTF-8, input_b64.
// llm.ContentBlock ignores both keys; UnmarshalBlock restores the bytes.
// Blocks whose input survives unchanged are stored exactly as before.
// Input is the only json.RawMessage in a block and nested content blocks
// carry only strings, which round-trip exactly.
func MarshalBlock(b llm.ContentBlock) (string, error) {
	raw := b.Input
	if len(raw) > 0 && !json.Valid(raw) {
		b.Input = nil
	}
	out, err := json.Marshal(b)
	if err != nil || len(raw) == 0 {
		return string(out), err
	}
	var back llm.ContentBlock
	if json.Unmarshal(out, &back) == nil && bytes.Equal(back.Input, raw) {
		return string(out), nil
	}
	key, val := "input_raw", []byte(nil)
	if utf8.Valid(raw) {
		val, err = json.Marshal(string(raw))
	} else {
		key = "input_b64"
		val, err = json.Marshal([]byte(raw)) // base64
	}
	if err != nil {
		return "", err
	}
	// out is a JSON object: put the key first.
	full := append([]byte(`{"`+key+`":`), val...)
	full = append(append(full, ','), out[1:]...)
	return string(full), nil
}

// UnmarshalBlock decodes a stored block (see MarshalBlock).
func UnmarshalBlock(s string) (llm.ContentBlock, error) {
	var b llm.ContentBlock
	if err := json.Unmarshal([]byte(s), &b); err != nil {
		return b, err
	}
	if !strings.Contains(s, `"input_raw"`) && !strings.Contains(s, `"input_b64"`) {
		return b, nil
	}
	var exact struct {
		Raw *string `json:"input_raw"`
		B64 []byte  `json:"input_b64"`
	}
	if err := json.Unmarshal([]byte(s), &exact); err != nil {
		return b, err
	}
	switch {
	case exact.Raw != nil:
		b.Input = json.RawMessage(*exact.Raw)
	case exact.B64 != nil:
		b.Input = json.RawMessage(exact.B64)
	}
	return b, nil
}

// Store persists rows. package store provides the SQLite implementation.
type Store interface {
	AppendRows(ctx context.Context, rows ...Row) error
	Rows(ctx context.Context, runID string) ([]Row, error)
}
