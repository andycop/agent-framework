// Package jobstore is the private channel between af serve and a job it
// started. The job holds one end of a socket pair, inherited as a file
// descriptor, and makes every store read and write through it (Client);
// the server holds the other end, knows which job it gave it to, checks
// each request against what that job owns (Scope) and applies it to the
// database (Serve). A job started this way never opens the database file.
//
// The protocol, on a stream socket:
//
//   - each message is a 4-byte big-endian length and that many bytes of JSON;
//   - a request is {id, method, args}, a response {id, results, error};
//   - the method is a name of store.JobStore, and args are its arguments
//     after the context; there is no other request, and none carries SQL;
//   - requests on one channel are applied one at a time in the order they
//     arrive; callers in the job may send together, and a response is
//     matched to its caller by id;
//   - end of file in either direction ends the channel for good.
package jobstore

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"unicode/utf8"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/store"
)

// Errors of the channel itself.
var (
	// ErrRefused is wrapped by the server's refusal of a request that
	// touches what the job does not own. The request was not applied.
	ErrRefused = errors.New("refused by the server")
	// ErrServerGone is wrapped by every call once the channel is broken:
	// af serve stopped, or closed the job's channel.
	ErrServerGone = errors.New("job store: the server is gone")
)

// What one message may cost. The largest thing a job sends is a ledger row
// holding one tool result, which the tools cap at 20,000 characters: about
// 500 KB if every one of them needed an escape. A client sends an append of
// many rows in parts (Client.AppendRows). A call's view and a policy's
// decisions name every row of the ledger, one small object each.
const (
	maxRequest  = 4 << 20
	maxResponse = 128 << 20
	// maxValues is how many list elements and object fields a request may
	// hold. A few bytes of JSON can decode into a struct of hundreds, so the
	// length alone does not bound the memory a request takes.
	maxValues = 100_000
	// maxRecords is how many records over bigRecord bytes in memory (ledger
	// rows, events) one list may hold, whatever is written of each. A client
	// sends up to partRows rows at a time.
	maxRecords = 1000
	bigRecord  = 100
)

type request struct {
	ID     uint64            `json:"id"`
	Method string            `json:"method"`
	Args   []json.RawMessage `json:"args"`
	Fix    []fix             `json:"fix,omitempty"`
}

type response struct {
	ID      uint64            `json:"id"`
	Results []json.RawMessage `json:"results,omitempty"`
	Fix     []fix             `json:"fix,omitempty"`
	Error   *wireError        `json:"error,omitempty"`
}

// fix restores a string that is not valid UTF-8, which JSON cannot carry:
// the I-th string of the values, in walkStrings order, is exactly B. Tool
// output is stored as it was read, so the record must not change on the way.
type fix struct {
	I int    `json:"i"`
	B []byte `json:"b"`
}

// wireError is an error's text and the names of the store errors it is.
type wireError struct {
	Text string   `json:"text"`
	Is   []string `json:"is,omitempty"`
}

// sentinels are the errors a caller may test with errors.Is, by the name
// they travel under. A test checks that no store error is missing.
var sentinels = map[string]error{
	"ErrRefused":        ErrRefused,
	"ErrSessionEnded":   store.ErrSessionEnded,
	"ErrTaskLimit":      store.ErrTaskLimit,
	"ErrTaskState":      store.ErrTaskState,
	"ErrSessionStarted": store.ErrSessionStarted,
	"ErrDecisionState":  store.ErrDecisionState,
	"ErrDirection":      store.ErrDirection,
	"ErrDraft":          store.ErrDraft,
	"ErrNotDraft":       store.ErrNotDraft,
	"ErrDraftChanged":   store.ErrDraftChanged,
	"ErrScorerHeld":     store.ErrScorerHeld,
	"ErrGoalCap":        store.ErrGoalCap,
	"ErrGoalStarted":    store.ErrGoalStarted,
	"ErrNoReadyGoal":    store.ErrNoReadyGoal,
	"ErrNotResumable":   store.ErrNotResumable,
	"ErrNotFound":       store.ErrNotFound,
	"ErrReportSize":     store.ErrReportSize,
	"ErrNoWeb":          store.ErrNoWeb,
	"ErrNoBox":          store.ErrNoBox,
	"ErrSchemaTooOld":   store.ErrSchemaTooOld,
}

func toWireError(err error) *wireError {
	if err == nil {
		return nil
	}
	w := &wireError{Text: clip(err.Error(), maxErrorText)}
	for name, s := range sentinels {
		if errors.Is(err, s) {
			w.Is = append(w.Is, name)
		}
	}
	return w
}

// remoteError is an error the server returned: the same text, and the same
// answers to errors.Is, as the store gave there.
type remoteError struct {
	text string
	is   []error
}

func (e *remoteError) Error() string { return e.text }

func (e *remoteError) Is(target error) bool {
	for _, s := range e.is {
		if s == target {
			return true
		}
	}
	return false
}

func (w *wireError) err() error {
	if w == nil {
		return nil
	}
	e := &remoteError{text: w.Text}
	for _, name := range w.Is {
		if s := sentinels[name]; s != nil {
			e.is = append(e.is, s)
		}
	}
	return e
}

// writeFrame sends one message.
func writeFrame(w io.Writer, v any, limit int) error {
	b, err := frame(v, limit)
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

// errTooLarge is a message over its limit; nothing was sent.
var errTooLarge = errors.New("job store: the message is too large")

func frame(v any, limit int) ([]byte, error) {
	var buf bytes.Buffer
	buf.Write(make([]byte, 4))
	if err := encodeJSON(&buf, v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	n := len(b) - 4
	if n > limit {
		return nil, fmt.Errorf("%w (%d bytes, at most %d)", errTooLarge, n, limit)
	}
	binary.BigEndian.PutUint32(b, uint32(n))
	return b, nil
}

// countElements counts the elements of a JSON array, at most one too many.
func countElements(b []byte) int {
	n, depth, quoted := 1, 0, false
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case quoted && c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case quoted:
		case c == '[' || c == '{':
			depth++
		case c == ']' || c == '}':
			depth--
		case c == ',' && depth == 1:
			n++
		}
	}
	return n
}

// readFrame reads one message into v.
func readFrame(r io.Reader, v any, limit int) error {
	n, err := readHead(r, limit)
	if err != nil {
		return err
	}
	b, err := readBody(r, n)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// readHead reads a message's length.
func readHead(r io.Reader, limit int) (int, error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, err
	}
	n := int64(binary.BigEndian.Uint32(head[:]))
	if n > int64(limit) {
		return 0, fmt.Errorf("%w (%d bytes, at most %d)", errTooLarge, n, limit)
	}
	return int(n), nil
}

// readBody reads a message of n bytes, a length readHead has held to its
// limit. The buffer is made whole: grown as bytes came, it left several times
// the message behind as garbage.
func readBody(r io.Reader, n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return b, nil
}

// parseRequest decodes a request, unless it holds too many values.
func parseRequest(b []byte) (request, error) {
	var q request
	if n := countValues(b); n > maxValues {
		return q, fmt.Errorf("job store: a request of %d values, at most %d", n, maxValues)
	}
	err := json.Unmarshal(b, &q)
	return q, err
}

// countValues counts the commas and opening brackets of a JSON text outside
// its strings: at least the number of elements and fields it holds.
func countValues(b []byte) int {
	n, quoted := 0, false
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case quoted && c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case !quoted && (c == ',' || c == '[' || c == '{'):
			n++
		}
	}
	return n
}

func encodeJSON(buf *bytes.Buffer, v any) error {
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// wireRow is a ledger row with its content in the ledger's own lossless
// form (a tool call's exact input bytes), as the database stores it.
type wireRow struct {
	Row   ledger.Row
	Block string
}

var (
	rowsType = reflect.TypeFor[[]ledger.Row]()
	dataType = reflect.TypeFor[map[string]any]()
)

// encodeValues turns arguments or results into their wire form.
func encodeValues(vs []reflect.Value) ([]json.RawMessage, []fix, error) {
	out := make([]json.RawMessage, len(vs))
	for i, v := range vs {
		x := v.Interface()
		if rows, ok := x.([]ledger.Row); ok && rows != nil {
			ws := make([]wireRow, len(rows))
			for j, r := range rows {
				b, err := ledger.MarshalBlock(r.Block)
				if err != nil {
					return nil, nil, fmt.Errorf("job store: row %s: %w", r.ID, err)
				}
				r.Block = ledger.Row{}.Block
				ws[j] = wireRow{Row: r, Block: b}
			}
			x = ws
		}
		var buf bytes.Buffer
		if err := encodeJSON(&buf, x); err != nil {
			return nil, nil, fmt.Errorf("job store: %w", err)
		}
		out[i] = bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	}
	var fixes []fix
	n := 0
	for _, v := range vs {
		walkStrings(v, func(s reflect.Value) {
			if str := s.String(); !utf8.ValidString(str) {
				fixes = append(fixes, fix{I: n, B: []byte(str)})
			}
			n++
		})
	}
	return out, fixes, nil
}

// decodeValues is encodeValues' inverse, for values of the given types.
func decodeValues(raw []json.RawMessage, fixes []fix, types []reflect.Type) ([]reflect.Value, error) {
	if len(raw) != len(types) {
		return nil, fmt.Errorf("job store: %d values, want %d", len(raw), len(types))
	}
	out := make([]reflect.Value, len(types))
	for i, t := range types {
		p := reflect.New(t)
		switch t {
		case rowsType:
			var ws []wireRow
			if err := json.Unmarshal(raw[i], &ws); err != nil {
				return nil, fmt.Errorf("job store: %w", err)
			}
			if ws != nil {
				rows := make([]ledger.Row, len(ws))
				for j, w := range ws {
					b, err := ledger.UnmarshalBlock(w.Block)
					if err != nil {
						return nil, fmt.Errorf("job store: row %s: %w", w.Row.ID, err)
					}
					rows[j] = w.Row
					rows[j].Block = b
				}
				p.Elem().Set(reflect.ValueOf(rows))
			}
		case dataType:
			// Kept as the sender wrote them: the store encodes these values
			// as JSON again, and a number or an object's order must not
			// change on the way.
			var m map[string]json.RawMessage
			if err := json.Unmarshal(raw[i], &m); err != nil {
				return nil, fmt.Errorf("job store: %w", err)
			}
			if m != nil {
				kv := make(map[string]any, len(m))
				for k, v := range m {
					kv[k] = v
				}
				p.Elem().Set(reflect.ValueOf(kv))
			}
		default:
			if err := json.Unmarshal(raw[i], p.Interface()); err != nil {
				return nil, fmt.Errorf("job store: %w", err)
			}
		}
		out[i] = p.Elem()
	}
	if len(fixes) == 0 {
		return out, nil
	}
	at := make(map[int][]byte, len(fixes))
	for _, f := range fixes {
		at[f.I] = f.B
	}
	n := 0
	for _, v := range out {
		walkStrings(v, func(s reflect.Value) {
			if b, ok := at[n]; ok {
				s.SetString(string(b))
				delete(at, n)
			}
			n++
		})
	}
	if len(at) > 0 {
		return nil, errors.New("job store: a fix names no string")
	}
	return out, nil
}

// walkStrings visits every string in v in a fixed order: fields in order,
// elements in order, through pointers. Maps are skipped (their values are
// JSON by the time they are stored). Both sides see the same shape, so the
// same position is the same string.
func walkStrings(v reflect.Value, visit func(reflect.Value)) {
	switch v.Kind() {
	case reflect.String:
		visit(v)
	case reflect.Pointer:
		if !v.IsNil() {
			walkStrings(v.Elem(), visit)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				walkStrings(v.Field(i), visit)
			}
		}
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return
		}
		for i := range v.Len() {
			walkStrings(v.Index(i), visit)
		}
	}
}
