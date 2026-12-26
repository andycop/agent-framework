package board

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/ledger"
)

// Window-aware reading. A board role's run knows its model's context
// window (the role's context_window, or the model's facts), and from each
// model call it learns how full the context is (the provider's reported
// input tokens, or failing that the bench's estimate scaled by the
// model's ratio). A file read that would not fit in what is left, after a
// reserve for the reply, is cut to the lines that fit, and the agent is
// told so plainly instead of the server truncating its context silently.

// EventContextTruncated marks a model call whose reported input stayed
// flat or fell while what was sent grew: the server most likely cut the
// context to fit its window without saying so.
const EventContextTruncated = "context_truncated_by_server"

// EventReadShortened marks a file read the guard cut to the lines that
// fit: which file, the lines shown and of how many, and the room left, so
// the viewer can show "shown lines A to M of N". A read is never cut
// without one.
const EventReadShortened = "read_shortened"

// DefaultReplyReserve is the room kept for the reply when the role sets
// no max_tokens.
const DefaultReplyReserve = 4096

// Truncation is noticed when what was sent grew by at least
// truncGrowth estimated tokens and the reported input grew by less than
// truncFlat of that (tokens per estimated token are 1 or more on every
// model measured, so near-flat means the server dropped part of it).
const (
	truncGrowth = 256
	truncFlat   = 0.25
	// maxTruncEvents bounds the events one run records: a run near its
	// window is cut on every call from then on.
	maxTruncEvents = 10
)

// callSeen is one model call as the run's provider wrapper saw it.
type callSeen struct {
	sentEst  int // the whole request, estimated (four characters to a token)
	reported int // reported input tokens, cache reads and writes included; 0 when none
	output   int
}

// windowState is a run's view of its context, kept on its runInfo.
type windowState struct {
	window  int     // tokens; 0 when unknown (no guard)
	most    int     // the most one call may send when the window is unknown; 0: no limit
	reserve int     // tokens kept for the reply
	ratio   float64 // actual tokens per estimated token in use now
	from    string  // where ratio came from (facts, an earlier run, this run, none)
	calls   int
	last    callSeen
	pending int // tokens of tool results returned since the last call
	truncs  int // suspected truncations reported (at most maxTruncEvents)
	// onTruncated records a suspected silent truncation (the session's
	// event and planner note).
	onTruncated func(data map[string]any)
	// onShortened records a read the guard cut (EventReadShortened).
	onShortened func(data map[string]any)
}

// estimateRequest estimates a request's size the way the ledger does.
func estimateRequest(req llm.CompletionRequest) int {
	var c ledger.EstimateCounter
	n := 0
	for _, s := range req.System {
		n += (len(s) + 3) / 4
	}
	for _, m := range req.Messages {
		for _, b := range m.Content {
			n += c.Count(b)
		}
	}
	if len(req.Tools) > 0 {
		b, _ := json.Marshal(req.Tools)
		n += (len(b) + 3) / 4
	}
	return n
}

// errOverWindow refuses a model call that would not fit in the context.
var errOverWindow = errors.New("board: the conversation no longer fits in the model's context window")

// fits refuses a request larger than the run's context window, or than the
// most the runner may send when the window is unknown. The model server
// would refuse it, or cut it without saying so; and a session's calls times
// its windows is what is set aside for it before it starts, so a window set
// lower than the model's own holds too. The size is what the server last
// reported plus what was added since, else the estimate.
func (ri *runInfo) fits(sentEst int) error {
	ri.mu.Lock()
	defer ri.mu.Unlock()
	w := ri.win
	limit := w.window
	if limit <= 0 {
		limit = w.most
	}
	if limit <= 0 {
		return nil
	}
	ratio := w.ratio
	if ratio <= 0 {
		ratio = 1
	}
	size := int(math.Ceil(float64(sentEst) * ratio))
	if added := sentEst - w.last.sentEst; w.last.reported > 0 && added >= 0 {
		size = w.last.reported + int(math.Ceil(float64(added)*ratio))
	}
	if size <= limit {
		return nil
	}
	return fmt.Errorf("%w: about %d tokens, and the window is %d", errOverWindow, size, limit)
}

// callStarted resets what this turn's tool results added: the request
// carries them now.
func (ri *runInfo) callStarted(int) {
	ri.mu.Lock()
	defer ri.mu.Unlock()
	ri.win.pending = 0
}

// callEnded takes a call's reported usage: it calibrates the ratio and
// checks for a silent truncation against the previous call.
func (ri *runInfo) callEnded(sentEst int, u llm.Usage) {
	reported := u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
	ri.mu.Lock()
	prev := ri.win.last
	cur := callSeen{sentEst: sentEst, reported: reported, output: u.OutputTokens}
	ri.win.calls++
	var trunc map[string]any
	switch {
	case reported <= 0 || sentEst <= 0:
	case prev.reported > 0 && sentEst-prev.sentEst >= truncGrowth &&
		float64(reported-prev.reported) < truncFlat*float64(sentEst-prev.sentEst):
		trunc = map[string]any{"call": ri.win.calls, "sent_estimate": sentEst, "sent_estimate_before": prev.sentEst,
			"reported_input": reported, "reported_input_before": prev.reported}
		if ri.win.window > 0 {
			trunc["context_window"] = ri.win.window
		}
		// The reported figure is short of what was sent: keep the ratio
		// as it was.
	default:
		ri.win.ratio, ri.win.from = float64(reported)/float64(sentEst), "this run"
	}
	ri.win.last, ri.win.pending = cur, 0
	report := ri.win.onTruncated
	if trunc != nil {
		if ri.win.truncs++; ri.win.truncs > maxTruncEvents {
			trunc = nil
		}
	}
	ri.mu.Unlock()
	if trunc != nil && report != nil {
		report(trunc)
	}
}

// room is about how many more tokens fit in the context: the window less
// what the last call held (its input, as reported or estimated, whichever
// is larger, since a server that cut the context reports less), its
// reply, the tool results returned since, and the reserve. ok is false
// when the window is unknown.
func (ri *runInfo) room() (tokens int, ratio float64, ok bool) {
	ri.mu.Lock()
	defer ri.mu.Unlock()
	w := ri.win
	if w.window <= 0 {
		return 0, w.ratio, false
	}
	ratio = w.ratio
	if ratio <= 0 {
		ratio = 1
	}
	used := max(w.last.reported, int(math.Ceil(float64(w.last.sentEst)*ratio))) + w.last.output + w.pending
	return w.window - used - w.reserve, ratio, true
}

// added counts a tool result towards the context until the next call.
func (ri *runInfo) added(tokens int) {
	ri.mu.Lock()
	defer ri.mu.Unlock()
	ri.win.pending += tokens
}

// windowTool counts a file tool's results towards the context and, for
// read_file and read_lines (guard), cuts a read that would not fit in the
// context to the lines that do.
type windowTool struct {
	inner tool.CoreTool
	guard bool
	// counter reads a file's line count (read_file past the end); nil
	// when the role has no read_file.
	counter tool.CoreTool
}

// withWindow wraps the role's reading tools; the guard acts only in runs
// whose window is known.
func withWindow(ts []tool.CoreTool) []tool.CoreTool {
	var counter tool.CoreTool
	for _, t := range ts {
		if t.Name() == "read_file" {
			counter = t
		}
	}
	out := make([]tool.CoreTool, len(ts))
	for i, t := range ts {
		guard := t.Name() == "read_file" || t.Name() == "read_lines"
		out[i] = &windowTool{inner: t, guard: guard, counter: counter}
	}
	return out
}

func (t *windowTool) Name() string                              { return t.inner.Name() }
func (t *windowTool) Description() string                       { return t.inner.Description() }
func (t *windowTool) Prompt() string                            { return t.inner.Prompt() }
func (t *windowTool) InputSchema() map[string]any               { return t.inner.InputSchema() }
func (t *windowTool) IsReadOnly(in json.RawMessage) bool        { return t.inner.IsReadOnly(in) }
func (t *windowTool) IsConcurrencySafe(in json.RawMessage) bool { return t.inner.IsConcurrencySafe(in) }
func (t *windowTool) Unwrap() tool.CoreTool                     { return t.inner }
func (t *windowTool) AcceptsRawInput() bool {
	r, ok := t.inner.(interface{ AcceptsRawInput() bool })
	return ok && r.AcceptsRawInput()
}
func (t *windowTool) CheckPermissions(ctx context.Context, in json.RawMessage, pc permission.Context) permission.Decision {
	return t.inner.CheckPermissions(ctx, in, pc)
}

// numbered is a line as read_file and read_lines show it: "N\ttext".
var numbered = regexp.MustCompile(`^(\d+)\t`)

// fileLines is read_file's own answer past the end of a file.
var fileLines = regexp.MustCompile(`the file has (\d+) lines`)

// minShown is the least room, in tokens, worth showing lines in.
const minShown = 200

func (t *windowTool) Call(ctx context.Context, in json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
	res, err := t.inner.Call(ctx, in, tc)
	ri := runFrom(ctx)
	if err != nil || res.IsError || ri == nil {
		return res, err
	}
	text := res.Flatten()
	room, ratio, ok := ri.room()
	cost := int(math.Ceil(float64((len(text)+3)/4) * ratio))
	if !ok || !t.guard || cost <= room {
		ri.added(cost)
		return res, nil
	}
	var args struct {
		Path string `json:"path"`
	}
	json.Unmarshal(in, &args)
	total := t.lineCount(ctx, args.Path, tc)
	// Keep whole numbered lines while they fit.
	budget := int(float64(max(room, 0)) / ratio * 4) // characters
	var kept strings.Builder
	first, last := 0, 0
	if room >= minShown {
		for _, line := range strings.SplitAfter(text, "\n") {
			m := numbered.FindStringSubmatch(line)
			if m == nil {
				continue // read_file's own trailer
			}
			if kept.Len()+len(line) > budget {
				break
			}
			n, _ := strconv.Atoi(m[1])
			if first == 0 {
				first = n
			}
			last = n
			kept.WriteString(line)
		}
	}
	has := "this file"
	if total > 0 {
		has = fmt.Sprintf("this file has %d lines", total)
	}
	var note string
	if first == 0 {
		note = fmt.Sprintf("(%s; you were shown none of it because your context has room for about %d more tokens; "+
			"use grep or count_matches to find what you need, or finish with what you have)", has, max(room, 0))
	} else {
		note = fmt.Sprintf("(%s; you were shown lines %d to %d because your context has room for about %d more tokens; "+
			"use grep or read a range: read_file with offset and limit)", has, first, last, room)
	}
	out := kept.String() + note + "\n"
	ri.added(int(math.Ceil(float64((len(out)+3)/4) * ratio)))
	ri.mu.Lock()
	record := ri.win.onShortened
	ri.mu.Unlock()
	if record != nil {
		data := map[string]any{"tool": t.inner.Name(), "path": clipText(args.Path, 300), "shown_from": first, "shown_to": last,
			"room_tokens": max(room, 0), "result_tokens": cost}
		if total > 0 {
			data["lines"] = total
		}
		if tc != nil && tc.ToolUseID != "" {
			data["tool_use_id"] = tc.ToolUseID
		}
		record(data)
	}
	return tool.Text(out), nil
}

// lineCount asks read_file for a line past any file's end, which it
// answers with the file's line count; 0 when unknown.
func (t *windowTool) lineCount(ctx context.Context, path string, tc *tool.ToolContext) int {
	if t.counter == nil || path == "" {
		return 0
	}
	in, _ := json.Marshal(map[string]any{"path": path, "offset": math.MaxInt32, "limit": 1})
	res, err := t.counter.Call(ctx, in, tc)
	if err != nil || res.IsError {
		return 0
	}
	if m := fileLines.FindStringSubmatch(res.Flatten()); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}
