package scriptpolicy

import (
	"fmt"
	"regexp"
	"time"
	"unicode/utf8"

	"go.starlark.net/lib/json"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"
)

// Request is the plain data a script's decide(req) receives, and the wire
// format sent to the worker process.
type Request struct {
	Step       int    `json:"step"`
	Budget     Budget `json:"budget"`
	FullTokens int    `json:"full_tokens"`
	LastStep   int    `json:"last_step"`
	Rows       []Row  `json:"rows"`
}

// Budget mirrors policy.Budget. Zero means unknown.
type Budget struct {
	Target        int `json:"target"`
	ContextWindow int `json:"context_window"`
	Overhead      int `json:"overhead"`
}

// Row is one ledger row as a script sees it.
type Row struct {
	ID       string `json:"id"`
	Seq      int    `json:"seq"`
	Msg      int    `json:"msg"`
	Step     int    `json:"step"`
	Role     string `json:"role"`
	Kind     string `json:"kind"`
	ToolName string `json:"tool_name"`
	CallID   string `json:"call_id"`
	Tokens   int    `json:"tokens"`
	Text     string `json:"text"`
	// Input is a tool_use row's arguments (JSON text); empty otherwise.
	Input  string `json:"input"`
	Origin string `json:"origin"`
	// Truncated is true when Text was cut to the input limits.
	Truncated bool `json:"truncated"`
}

// Decision is one decision a script returned, checked for shape and size.
type Decision struct {
	Row    string `json:"row"`
	State  string `json:"state"`
	Text   string `json:"text"`
	Reason string `json:"reason"`
}

// Limits bound one evaluation.
type Limits struct {
	MaxSteps       uint64        `json:"max_steps"`
	Timeout        time.Duration `json:"timeout"`
	MaxDecisions   int           `json:"max_decisions"`
	MaxTextChars   int           `json:"max_text_chars"`
	MaxReasonChars int           `json:"max_reason_chars"`
	// MaxTotalTextBytes caps text plus reason across all decisions of one
	// evaluation, and MaxTextDecisions the number of decisions carrying
	// text. Decisions are stored per step, so these bound what one model
	// call can add to the database.
	MaxTotalTextBytes int `json:"max_total_text_bytes"`
	MaxTextDecisions  int `json:"max_text_decisions"`
}

// DefaultLimits are used by the script policy.
var DefaultLimits = Limits{
	MaxSteps:       5_000_000,
	Timeout:        2 * time.Second,
	MaxDecisions:   10_000,
	MaxTextChars:   4000,
	MaxReasonChars: 300,

	MaxTotalTextBytes: 256 << 10,
	MaxTextDecisions:  1000,
}

const (
	maxPatternChars = 1000
	maxPatterns     = 100
	maxFindAll      = 10_000
	maxErrorChars   = 1000
)

// fileOptions are Starlark's defaults, spelled out: no while loops, no
// recursion, no top-level control flow, no global reassignment, no set type.
var fileOptions = &syntax.FileOptions{}

// Eval runs src's decide(req) in this process and returns its decisions. It
// is what the worker process calls; the policy itself never calls it
// directly (see isolate.go), because Starlark cannot bound memory.
func Eval(src string, req Request, lim Limits) (ds []Decision, err error) {
	defer func() {
		if v := recover(); v != nil {
			ds, err = nil, fmt.Errorf("script evaluation panicked: %v", v)
		}
	}()
	thread := &starlark.Thread{
		Name:  "script-policy",
		Print: func(*starlark.Thread, string) {}, // print is accepted and discarded
		Load: func(*starlark.Thread, string) (starlark.StringDict, error) {
			return nil, fmt.Errorf("load() is not available to script policies")
		},
	}
	thread.SetMaxExecutionSteps(lim.MaxSteps)
	timer := time.AfterFunc(lim.Timeout, func() { thread.Cancel(fmt.Sprintf("timed out after %s", lim.Timeout)) })
	defer timer.Stop()

	h := &helpers{patterns: map[string]*regexp.Regexp{}}
	globals, err := starlark.ExecFileOptions(fileOptions, thread, "policy.star", src, h.predeclared())
	if err != nil {
		return nil, shorten(err)
	}
	fn, ok := globals["decide"].(*starlark.Function)
	if !ok {
		return nil, fmt.Errorf("the script must define a function decide(req)")
	}
	res, err := starlark.Call(thread, fn, starlark.Tuple{requestValue(req)}, nil)
	if err != nil {
		return nil, shorten(err)
	}
	return toDecisions(res, lim)
}

func shorten(err error) error {
	msg := err.Error()
	if ee, ok := err.(*starlark.EvalError); ok {
		msg = ee.Backtrace()
	}
	if len(msg) > maxErrorChars {
		msg = msg[:maxErrorChars] + "..."
	}
	return fmt.Errorf("script: %s", msg)
}

// requestValue converts req to frozen Starlark structs.
func requestValue(req Request) starlark.Value {
	rows := make([]starlark.Value, len(req.Rows))
	for i, r := range req.Rows {
		rows[i] = starlarkstruct.FromStringDict(starlark.String("row"), starlark.StringDict{
			"id": starlark.String(r.ID), "seq": starlark.MakeInt(r.Seq), "msg": starlark.MakeInt(r.Msg),
			"step": starlark.MakeInt(r.Step), "role": starlark.String(r.Role), "kind": starlark.String(r.Kind),
			"tool_name": starlark.String(r.ToolName), "call_id": starlark.String(r.CallID),
			"tokens": starlark.MakeInt(r.Tokens), "text": starlark.String(r.Text), "input": starlark.String(r.Input),
			"origin": starlark.String(r.Origin), "truncated": starlark.Bool(r.Truncated),
		})
	}
	v := starlarkstruct.FromStringDict(starlark.String("request"), starlark.StringDict{
		"step": starlark.MakeInt(req.Step),
		"budget": starlarkstruct.FromStringDict(starlark.String("budget"), starlark.StringDict{
			"target": starlark.MakeInt(req.Budget.Target), "context_window": starlark.MakeInt(req.Budget.ContextWindow),
			"overhead": starlark.MakeInt(req.Budget.Overhead),
		}),
		"full_tokens": starlark.MakeInt(req.FullTokens),
		"last_step":   starlark.MakeInt(req.LastStep),
		"rows":        starlark.NewList(rows),
	})
	v.Freeze()
	return v
}

var decisionKeys = map[string]bool{"row": true, "state": true, "text": true, "reason": true}

// toDecisions checks the script's result strictly: a list or tuple (or None)
// of dicts or structs with string fields row, state, text and reason.
func toDecisions(v starlark.Value, lim Limits) ([]Decision, error) {
	if v == starlark.None {
		return nil, nil
	}
	var items []starlark.Value
	switch x := v.(type) {
	case *starlark.List:
		if x.Len() > lim.MaxDecisions {
			return nil, fmt.Errorf("script returned %d decisions, the limit is %d", x.Len(), lim.MaxDecisions)
		}
		for i := 0; i < x.Len(); i++ {
			items = append(items, x.Index(i))
		}
	case starlark.Tuple:
		if len(x) > lim.MaxDecisions {
			return nil, fmt.Errorf("script returned %d decisions, the limit is %d", len(x), lim.MaxDecisions)
		}
		items = x
	default:
		return nil, fmt.Errorf("decide must return a list of decisions, got %s", v.Type())
	}
	out := make([]Decision, 0, len(items))
	for i, it := range items {
		fields := map[string]starlark.Value{}
		switch x := it.(type) {
		case *starlark.Dict:
			for _, kv := range x.Items() {
				k, ok := kv[0].(starlark.String)
				if !ok {
					return nil, fmt.Errorf("decision %d: key %s is not a string", i, kv[0].String())
				}
				fields[string(k)] = kv[1]
			}
		case *starlarkstruct.Struct:
			for _, name := range x.AttrNames() {
				val, _ := x.Attr(name)
				fields[name] = val
			}
		default:
			return nil, fmt.Errorf("decision %d is a %s, want a dict or struct", i, it.Type())
		}
		var d Decision
		for k, val := range fields {
			if !decisionKeys[k] {
				return nil, fmt.Errorf("decision %d: unknown field %q (allowed: row, state, text, reason)", i, k)
			}
			if val == starlark.None && (k == "text" || k == "reason") {
				continue
			}
			s, ok := val.(starlark.String)
			if !ok {
				return nil, fmt.Errorf("decision %d: field %s is a %s, want a string", i, k, val.Type())
			}
			switch k {
			case "row":
				d.Row = string(s)
			case "state":
				d.State = string(s)
			case "text":
				d.Text = string(s)
			case "reason":
				d.Reason = string(s)
			}
		}
		out = append(out, d)
	}
	if err := checkDecisions(out, lim); err != nil {
		return nil, err
	}
	return out, nil
}

// checkDecisions enforces the shape and size limits on decisions. The worker
// applies it to the script's result, and the policy again to what it reads
// back from the worker.
func checkDecisions(ds []Decision, lim Limits) error {
	if len(ds) > lim.MaxDecisions {
		return fmt.Errorf("script returned %d decisions, the limit is %d", len(ds), lim.MaxDecisions)
	}
	total, withText := 0, 0
	for i, d := range ds {
		switch {
		case d.Row == "":
			return fmt.Errorf("decision %d has no row", i)
		case d.State != "full" && d.State != "masked" && d.State != "summary":
			return fmt.Errorf("decision %d: state %q, want full, masked or summary", i, d.State)
		case d.State == "full" && d.Text != "":
			return fmt.Errorf("decision %d: text is only used with masked or summary, not full", i)
		case len(d.Text) > lim.MaxTextChars:
			return fmt.Errorf("decision %d: text of %d bytes, the limit is %d", i, len(d.Text), lim.MaxTextChars)
		case len(d.Reason) > lim.MaxReasonChars:
			return fmt.Errorf("decision %d: reason of %d bytes, the limit is %d", i, len(d.Reason), lim.MaxReasonChars)
		case !utf8.ValidString(d.Text) || !utf8.ValidString(d.Reason):
			return fmt.Errorf("decision %d: text or reason is not valid UTF-8", i)
		}
		if d.Text != "" {
			withText++
		}
		total += len(d.Text) + len(d.Reason)
	}
	if withText > lim.MaxTextDecisions {
		return fmt.Errorf("%d decisions carry text, the limit is %d", withText, lim.MaxTextDecisions)
	}
	if total > lim.MaxTotalTextBytes {
		return fmt.Errorf("decisions carry %d bytes of text and reasons, the limit is %d", total, lim.MaxTotalTextBytes)
	}
	return nil
}

// helpers is the small library predeclared for scripts.
type helpers struct {
	patterns map[string]*regexp.Regexp
}

func (h *helpers) predeclared() starlark.StringDict {
	return starlark.StringDict{
		"tokens":     starlark.NewBuiltin("tokens", h.tokens),
		"clip":       starlark.NewBuiltin("clip", h.clip),
		"re_search":  starlark.NewBuiltin("re_search", h.reSearch),
		"re_find":    starlark.NewBuiltin("re_find", h.reFind),
		"re_findall": starlark.NewBuiltin("re_findall", h.reFindAll),
		"json":       json.Module,
		"struct":     starlark.NewBuiltin("struct", starlarkstruct.Make),
	}
}

// tokens estimates text's size as the bench's default counter does
// (characters divided by four, rounded up).
func (h *helpers) tokens(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var s string
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &s); err != nil {
		return nil, err
	}
	return starlark.MakeInt((len(s) + 3) / 4), nil
}

// clip keeps the head and tail of text within n bytes, marking the cut.
func (h *helpers) clip(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var s string
	var n int
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 2, &s, &n); err != nil {
		return nil, err
	}
	return starlark.String(clipText(s, n)), nil
}

func clipText(s string, n int) string {
	if n < 0 {
		n = 0
	}
	if len(s) <= n {
		return s
	}
	head := s[:runeStart(s, n*2/3)]
	tail := s[runeStart(s, len(s)-n/3):]
	return fmt.Sprintf("%s [... %d characters left out ...] %s", head, len(s)-len(head)-len(tail), tail)
}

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

func (h *helpers) compile(pattern string) (*regexp.Regexp, error) {
	if re, ok := h.patterns[pattern]; ok {
		return re, nil
	}
	if len(pattern) > maxPatternChars {
		return nil, fmt.Errorf("pattern of %d bytes, the limit is %d", len(pattern), maxPatternChars)
	}
	if len(h.patterns) >= maxPatterns {
		return nil, fmt.Errorf("more than %d distinct patterns", maxPatterns)
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	h.patterns[pattern] = re
	return re, nil
}

func (h *helpers) reSearch(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var pattern, s string
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 2, &pattern, &s); err != nil {
		return nil, err
	}
	re, err := h.compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("%s: %v", b.Name(), err)
	}
	return starlark.Bool(re.MatchString(s)), nil
}

func (h *helpers) reFind(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var pattern, s string
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 2, &pattern, &s); err != nil {
		return nil, err
	}
	re, err := h.compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("%s: %v", b.Name(), err)
	}
	loc := re.FindStringIndex(s)
	if loc == nil {
		return starlark.None, nil
	}
	return starlark.String(s[loc[0]:loc[1]]), nil
}

func (h *helpers) reFindAll(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var pattern, s string
	limit := 100
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "pattern", &pattern, "text", &s, "limit?", &limit); err != nil {
		return nil, err
	}
	if limit < 0 || limit > maxFindAll {
		return nil, fmt.Errorf("%s: limit must be between 0 and %d", b.Name(), maxFindAll)
	}
	re, err := h.compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("%s: %v", b.Name(), err)
	}
	found := re.FindAllString(s, limit)
	vals := make([]starlark.Value, len(found))
	for i, f := range found {
		vals[i] = starlark.String(f)
	}
	return starlark.NewList(vals), nil
}
