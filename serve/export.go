package serve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// A session written out as files (af board export): what it was asked, what
// it did and what it answered, readable without af. No key or token is in
// it: every text is searched for the ones that can be found (hiderOf).

// ExportOptions says where a session is read from and written to.
type ExportOptions struct {
	DB       *store.DB
	DBPath   string // its file, beside which the viewer token may be
	Settings string // the settings file, for prices and the names of keys
	Getenv   func(string) string
	Out      string // the folder the sessions' folders are made in
}

var plainName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,150}$`)

// exportName is the folder a session is written to. An id is whatever its
// creator chose, so one that is not a plain name is replaced by one that is.
func exportName(id string) string {
	if plainName.MatchString(id) {
		return id
	}
	var b strings.Builder
	for _, c := range id {
		if c < 128 && (unicode.IsLetter(c) || unicode.IsDigit(c)) && b.Len() < 40 {
			b.WriteRune(c)
		}
	}
	h := sha256.Sum256([]byte(id))
	return "session-" + b.String() + "-" + hex.EncodeToString(h[:6])
}

// ExportSession writes one session to its own new folder in o.Out and
// returns the folder. An existing one is not written to.
//
//	report.md      the goals with their reports and answers
//	board.json     tasks, findings, decisions, directions, goals, reports
//	runs.json      its runs with their usage and estimated cost
//	refusals.json  what it was refused
//	web.json       the websites it could read and every page it asked for
//	commands.json  what its team ran in the box, with the start and end of each output
//	settings.json  the settings and the brief it ran with
func ExportSession(ctx context.Context, o ExportOptions, id string) (string, error) {
	st, err := board.LoadStatus(ctx, o.DB, id, 0)
	if err != nil {
		return "", err
	}
	b, err := o.DB.GetBoard(ctx, id)
	if err != nil {
		return "", err
	}
	reports := map[int][]store.Report{}
	for _, g := range st.Goals {
		if reports[g.N], err = o.DB.Reports(ctx, id, g.N); err != nil {
			return "", err
		}
	}
	runs, err := o.runs(ctx, id)
	if err != nil {
		return "", err
	}
	refusals, err := o.DB.Refusals(ctx, id, 100_000)
	if err != nil {
		return "", err
	}
	pages, err := sessionWeb(ctx, o.DB, id, 0)
	if err != nil {
		return "", err
	}
	webJSON, err := json.Marshal(pages)
	if err != nil {
		return "", err
	}
	ran, err := sessionCommands(ctx, o.DB, id, 0)
	if err != nil {
		return "", err
	}
	commandsJSON, err := json.Marshal(ran)
	if err != nil {
		return "", err
	}
	brief := json.RawMessage("{}")
	if br, err := board.LoadBrief(ctx, o.DB, b.Session); err == nil {
		brief = rawObject(br.JSON())
	}
	all := []store.Report{}
	for _, g := range st.Goals {
		all = append(all, reports[g.N]...)
	}
	files := []struct {
		name string
		v    any
	}{
		{"report.md", reportText(st, reports)},
		{"board.json", map[string]any{"session": b.Session, "tasks": b.Tasks, "findings": b.Findings, "decisions": b.Decisions,
			"directions": b.Directions, "goals": st.Goals, "reports": all}},
		{"runs.json", runs},
		{"refusals.json", refusalsJSON(refusals)},
		{"web.json", json.RawMessage(webJSON)},
		{"commands.json", json.RawMessage(commandsJSON)},
		{"settings.json", map[string]any{"config": rawObject(b.Session.ConfigJSON), "brief": brief}},
	}
	hide := hiderOf(o.Getenv, filepath.Dir(o.DBPath), o.Settings)
	if err := os.MkdirAll(o.Out, 0o700); err != nil {
		return "", err
	}
	dir := filepath.Join(o.Out, exportName(id))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	for _, f := range files {
		text, ok := f.v.(string)
		if !ok {
			b, err := json.MarshalIndent(plainJSON(reflect.ValueOf(f.v)), "", "  ")
			if err != nil {
				return dir, fmt.Errorf("%s: %w", f.name, err)
			}
			text = string(b) + "\n"
		}
		w, err := os.OpenFile(filepath.Join(dir, f.name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return dir, err
		}
		_, err = w.WriteString(hide(text))
		if cerr := w.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return dir, err
		}
	}
	return dir, nil
}

// runs is a session's runs with what each and all of them cost.
func (o ExportOptions) runs(ctx context.Context, id string) (any, error) {
	list, err := o.DB.SessionRuns(ctx, id, 1<<20)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(list))
	for i, r := range list {
		ids[i] = r.ID
	}
	used, err := o.DB.RunsUsage(ctx, ids)
	if err != nil {
		return nil, err
	}
	total, err := o.DB.SessionsUsage(ctx, []string{id})
	if err != nil {
		return nil, err
	}
	getenv := o.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	var ps prices
	basis := "the prices in the settings file at the time of this export"
	st := &settingsStore{path: o.Settings, getenv: getenv}
	if f, err := st.load(); err == nil {
		ps = pricesOf(st, f)
	} else {
		basis = "a fallback price: the settings file could not be read"
	}
	type runOut struct {
		Run   store.RunSummary
		Usage []store.Usage
		Cost  costJSON
	}
	out := []runOut{}
	for _, r := range list {
		out = append(out, runOut{r, used[r.ID], ps.cost(used[r.ID])})
	}
	return map[string]any{"runs": out, "usage": total[id], "cost": ps.cost(total[id]), "cost_basis": basis}, nil
}

// reportText is the session's result as markdown.
func reportText(st board.Status, reports map[int][]store.Report) string {
	var b strings.Builder
	s := st.Session
	state := "not ended when this was written"
	switch {
	case s.Draft:
		state = "a draft, never run"
	case !s.EndedAt.IsZero():
		state = "ended " + s.EndedAt.UTC().Format(time.RFC3339) + ", outcome " + s.Outcome
	}
	fmt.Fprintf(&b, "# Session %s\n\nStarted %s, %s.\n", s.ID, s.StartedAt.UTC().Format(time.RFC3339), state)
	for _, g := range st.Goals {
		fmt.Fprintf(&b, "\n## Goal %d\n\n%s\n", g.N, strings.TrimSpace(g.Text))
		if g.Outcome != "" {
			fmt.Fprintf(&b, "\nOutcome: %s\n", g.Outcome)
		}
		if g.Answer != "" {
			fmt.Fprintf(&b, "\n### Answer\n\n%s\n", strings.TrimSpace(g.Answer))
		} else if g.LastProposed != "" {
			fmt.Fprintf(&b, "\n### Last answer proposed (not approved)\n\n%s\n", strings.TrimSpace(g.LastProposed))
		}
		if rs := reports[g.N]; len(rs) > 0 {
			r := rs[len(rs)-1]
			fmt.Fprintf(&b, "\n### Report, version %d\n\n%s\n", r.Version, strings.TrimSpace(r.Text))
		}
		if g.Answer == "" && g.LastProposed == "" && len(reports[g.N]) == 0 {
			b.WriteString("\nNo report and no answer.\n")
		}
	}
	return b.String()
}

var timeType = reflect.TypeFor[time.Time]()

// plainJSON turns the store's records into maps with every field, named in
// snake case. A zero time is null, and a text that holds JSON (a name ending
// in JSON) is that JSON.
func plainJSON(v reflect.Value) any {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return nil
		}
		return plainJSON(v.Elem())
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return v.Interface()
		}
		out := make([]any, v.Len())
		for i := range out {
			out[i] = plainJSON(v.Index(i))
		}
		return out
	case reflect.Map:
		out := map[string]any{}
		for _, k := range v.MapKeys() {
			out[fmt.Sprint(k)] = plainJSON(v.MapIndex(k))
		}
		return out
	case reflect.Struct:
		if v.Type() == timeType {
			if t := v.Interface().(time.Time); !t.IsZero() {
				return t.UTC().Format(time.RFC3339Nano)
			}
			return nil
		}
		out := map[string]any{}
		for i := range v.NumField() {
			f := v.Type().Field(i)
			if !f.IsExported() {
				continue
			}
			if tag := f.Tag.Get("json"); tag != "" {
				// It has a JSON form of its own.
				b, _ := json.Marshal(v.Interface())
				return json.RawMessage(b)
			}
			x := v.Field(i)
			if f.Anonymous && x.Kind() == reflect.Struct {
				for k, e := range plainJSON(x).(map[string]any) {
					out[k] = e
				}
				continue
			}
			name := f.Name
			if x.Kind() == reflect.String && strings.HasSuffix(name, "JSON") {
				name = strings.TrimSuffix(name, "JSON")
				if s := x.String(); json.Valid([]byte(s)) {
					out[snake(name)] = json.RawMessage(s)
					continue
				}
			}
			out[snake(name)] = plainJSON(x)
		}
		return out
	}
	return v.Interface()
}

func snake(s string) string {
	var b strings.Builder
	rs := []rune(s)
	for i, c := range rs {
		if unicode.IsUpper(c) && i > 0 && (!unicode.IsUpper(rs[i-1]) || i+1 < len(rs) && unicode.IsLower(rs[i+1])) {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(c))
	}
	return b.String()
}
