package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

// How this instance differs from its known state: a folder the person keeps
// (settings.json, optionally af.db), which nothing here writes but af state
// save. The report describes and does not judge: a difference may be the
// person's own change, and a refusal a bug or a retry.
//
//	GET /api/state   the report, for the person only

func init() {
	addWriteRoutes(route{"GET /api/state", (*Server).handleState})
}

// ContainerKnownDir is where ./run app up mounts the known state, read-only.
const ContainerKnownDir = "/app/known"

const (
	knownSettings = "settings.json"
	knownDatabase = "af.db"

	maxStateDiffs   = 300
	maxStateFiles   = 200
	maxStateChanges = 100
	maxStateRecent  = 50
	maxStateNames   = 100
	maxStateValue   = 300 // bytes of a value shown
)

// SettingDiff is one setting that differs. Old and New are empty for a
// secret, of which only What is said.
type SettingDiff struct {
	Field string `json:"field"`
	What  string `json:"what"` // added, removed or changed; for a secret set, removed or changed
	Old   string `json:"old,omitempty"`
	New   string `json:"new,omitempty"`
	// ChangedBy is who last changed it through the viewer ("person" or
	// "agent NAME"); empty when no such change is on record.
	ChangedBy string `json:"changed_by,omitempty"`
}

// StateFile is something in the data folder that af did not put there.
type StateFile struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"` // file, folder, link or other
	Size     int64  `json:"size"`
	Modified string `json:"modified"`
}

// SettingsChangeJSON is one change of the settings through the viewer.
type SettingsChangeJSON struct {
	At      string        `json:"at"`
	By      string        `json:"by"`
	Changes []SettingDiff `json:"changes"`
}

// RefusalTotal is how much one session or agent was refused. Name is empty
// where the server did not know it.
type RefusalTotal struct {
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// StateReport is the whole report.
type StateReport struct {
	Verdict string `json:"verdict"`
	At      string `json:"at"`
	// KnownSet: there is a known state. KnownDatabase: it has a database.
	KnownSet      bool   `json:"known_set"`
	KnownDir      string `json:"known_dir,omitempty"`
	KnownDatabase bool   `json:"known_database"`

	Settings        []SettingDiff        `json:"settings"`
	SettingsProblem string               `json:"settings_problem,omitempty"`
	Files           []StateFile          `json:"files"`
	FilesProblem    string               `json:"files_problem,omitempty"`
	Changes         []SettingsChangeJSON `json:"settings_changes"`
	// Refusals is the total; the lists are its parts.
	Refusals        int            `json:"refusals"`
	BySession       []RefusalTotal `json:"refusals_by_session"`
	ByAgent         []RefusalTotal `json:"refusals_by_agent"`
	Recent          []refusalJSON  `json:"recent_refusals"`
	DatabaseProblem string         `json:"database_problem,omitempty"`
	// Cut names the lists that were cut to their limit.
	Cut []string `json:"cut,omitempty"`
}

// StateOptions says what to report on.
type StateOptions struct {
	DB       string
	Settings string
	Known    string // "" or a missing folder: no known state
	Getenv   func(string) string
	// Store is an open handle to use in place of opening DB; may be nil.
	Store *store.DB
}

// State makes the report.
func State(ctx context.Context, o StateOptions) StateReport {
	r := StateReport{At: timeJSON(time.Now()), Settings: []SettingDiff{}, Files: []StateFile{}, Changes: []SettingsChangeJSON{},
		BySession: []RefusalTotal{}, ByAgent: []RefusalTotal{}, Recent: []refusalJSON{}}
	hide := hiderOf(o.Getenv, filepath.Dir(o.DB), o.Settings, filepath.Join(o.Known, knownSettings))

	compared := false
	if o.Known != "" {
		if _, err := os.Stat(filepath.Join(o.Known, knownSettings)); err == nil {
			r.KnownSet, r.KnownDir = true, o.Known
			_, err := os.Stat(filepath.Join(o.Known, knownDatabase))
			r.KnownDatabase = err == nil
			if r.Settings, err = diffSettingsFiles(filepath.Join(o.Known, knownSettings), o.Settings); err != nil {
				r.SettingsProblem = err.Error()
			} else {
				compared = true
				finishDiffs(r.Settings, hide)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			r.SettingsProblem = err.Error()
		}
	}
	var err error
	if r.Files, err = unexpectedFiles(o.DB, o.Settings); err != nil {
		r.FilesProblem = err.Error()
	}
	if err := r.readDatabase(ctx, o); err != nil {
		r.DatabaseProblem = err.Error()
	}
	differ := len(r.Settings)
	r.Verdict = r.verdict(compared, differ)

	r.Settings = cutTo(&r, "settings", r.Settings, maxStateDiffs)
	r.Files = cutTo(&r, "files", r.Files, maxStateFiles)
	r.BySession = cutTo(&r, "refusals_by_session", r.BySession, maxStateNames)
	r.ByAgent = cutTo(&r, "refusals_by_agent", r.ByAgent, maxStateNames)
	for _, c := range r.Changes {
		finishDiffs(c.Changes, hide)
	}
	for i := range r.Files {
		r.Files[i].Name = hide(r.Files[i].Name)
	}
	for i := range r.Recent {
		x := &r.Recent[i]
		x.Method, x.Reason = hide(x.Method), hide(x.Reason)
	}
	r.SettingsProblem, r.FilesProblem, r.DatabaseProblem = hide(r.SettingsProblem), hide(r.FilesProblem), hide(r.DatabaseProblem)
	return r
}

func cutTo[T any](r *StateReport, name string, xs []T, n int) []T {
	if len(xs) <= n {
		return xs
	}
	r.Cut = append(r.Cut, name)
	return xs[:n]
}

func (r *StateReport) readDatabase(ctx context.Context, o StateOptions) error {
	db := o.Store
	if db == nil {
		if _, err := os.Stat(o.DB); errors.Is(err, fs.ErrNotExist) {
			return nil // nothing has run yet
		}
		var err error
		if db, err = store.OpenReadOnly(o.DB); err != nil {
			return err
		}
		defer db.Close()
	}
	totals := func(cs []store.RefusalCount) []RefusalTotal {
		out := []RefusalTotal{}
		for _, c := range cs {
			out = append(out, RefusalTotal{Kind: c.Kind, Name: c.Name, Count: c.Count})
		}
		return out
	}
	cs, err := db.RefusalsBySession(ctx)
	if err != nil {
		return err
	}
	r.BySession = totals(cs)
	for _, c := range cs {
		r.Refusals += c.Count
	}
	if cs, err = db.RefusalsByAgent(ctx); err != nil {
		return err
	}
	r.ByAgent = totals(cs)
	rs, err := db.Refusals(ctx, "", maxStateRecent)
	if err != nil {
		return err
	}
	r.Recent = refusalsJSON(rs)
	changes, err := db.SettingsChanges(ctx, maxStateChanges)
	if err != nil {
		return err
	}
	for _, c := range changes {
		x := SettingsChangeJSON{At: timeJSON(c.At), By: c.By, Changes: []SettingDiff{}}
		json.Unmarshal([]byte(c.ChangesJSON), &x.Changes)
		r.Changes = append(r.Changes, x)
	}
	for i := range r.Settings {
		d := &r.Settings[i]
	find:
		for _, c := range r.Changes { // newest first
			for _, x := range c.Changes {
				if x.Field == d.Field {
					// Only if it is the value that is there now.
					if x.New == d.New {
						d.ChangedBy = c.By
					}
					break find
				}
			}
		}
	}
	return nil
}

func counted(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

// verdict describes the report in one line. It does not say what any of it
// means.
func (r *StateReport) verdict(compared bool, differ int) string {
	var out []string
	switch {
	case !r.KnownSet && r.SettingsProblem == "":
		out = append(out, "no known state set")
	case !compared:
		out = append(out, "settings could not be compared with the known state")
	case differ == 0:
		out = append(out, "settings match the known state")
	default:
		out = append(out, counted(differ, "setting differs", "settings differ"))
	}
	switch {
	case r.FilesProblem != "":
		out = append(out, "the data folder could not be listed")
	case len(r.Files) > 0:
		out = append(out, counted(len(r.Files), "unexpected file", "unexpected files"))
	}
	if r.DatabaseProblem != "" {
		return strings.Join(append(out, "refusals could not be read"), "; ")
	}
	t := counted(r.Refusals, "refusal", "refusals")
	sessions, in := map[string]bool{}, 0
	for _, c := range r.BySession {
		if c.Name != "" {
			sessions[c.Name] = true
			in += c.Count
		}
	}
	if len(sessions) > 0 {
		if in < r.Refusals {
			t += ", " + strconv.Itoa(in)
		}
		t += " in " + counted(len(sessions), "session", "sessions")
	}
	return strings.Join(append(out, t), "; ")
}

// Text is the report for a terminal.
func (r StateReport) Text() string {
	var b strings.Builder
	p := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	line := func(s string) string { return strings.Join(strings.Fields(cleanLine(s)), " ") }
	p("%s", r.Verdict)
	if r.KnownSet {
		p("known state: %s", r.KnownDir)
	}
	if r.SettingsProblem != "" {
		p("settings: %s", line(r.SettingsProblem))
	}
	if len(r.Settings) > 0 {
		p("\nSettings that differ (known state, then now):")
		for _, d := range r.Settings {
			by := "no change of it through the viewer is on record"
			if d.ChangedBy != "" {
				by = "changed by " + d.ChangedBy
			}
			p("  %s (%s)", line(d.words()), by)
		}
	}
	if r.FilesProblem != "" {
		p("data folder: %s", line(r.FilesProblem))
	}
	if len(r.Files) > 0 {
		p("\nIn the data folder and not af's:")
		for _, f := range r.Files {
			p("  %s (%s, %d bytes, %s)", line(f.Name), f.Kind, f.Size, f.Modified)
		}
	}
	if len(r.Changes) > 0 {
		p("\nSettings changed through the viewer, newest first:")
		for _, c := range r.Changes {
			var ds []string
			for _, d := range c.Changes {
				ds = append(ds, d.words())
			}
			p("  %s by %s: %s", c.At, line(c.By), line(strings.Join(ds, "; ")))
		}
	}
	if r.DatabaseProblem != "" {
		p("database: %s", line(r.DatabaseProblem))
	}
	if r.Refusals > 0 {
		name := func(c RefusalTotal) string {
			if c.Name == "" {
				return "(not known)"
			}
			return line(c.Name)
		}
		p("\nRefused, by session:")
		for _, c := range r.BySession {
			p("  %6d  %s (%s)", c.Count, name(c), c.Kind)
		}
		p("Refused, by agent:")
		for _, c := range r.ByAgent {
			p("  %6d  %s (%s)", c.Count, name(c), c.Kind)
		}
		p("The latest, newest first:")
		for _, x := range r.Recent {
			n := ""
			if x.Count > 1 {
				n = fmt.Sprintf(" (%d requests)", x.Count)
			}
			p("  %s %s %s: %s%s", x.At, line(cmpOr(x.Agent, x.JobKind, "?")), line(x.Method), line(x.Reason), n)
		}
	}
	if len(r.Cut) > 0 {
		p("\nCut to their limits: %s", strings.Join(r.Cut, ", "))
	}
	return b.String()
}

// cleanLine drops what could steer a terminal.
func cleanLine(s string) string {
	return strings.Map(func(c rune) rune {
		if c == '\n' || c == '\t' {
			return ' '
		}
		if c < 32 || c >= 0x7f && c < 0xa0 || c >= 0x200b && c <= 0x200f || c >= 0x202a && c <= 0x202e || c >= 0x2060 && c <= 0x2069 || c == 0xfeff {
			return -1
		}
		return c
	}, s)
}

func (d SettingDiff) words() string {
	switch {
	case d.Old == "" && d.New == "":
		return d.Field + " " + d.What
	case d.Old == "":
		return d.Field + " added: " + d.New
	case d.New == "":
		return d.Field + " removed: was " + d.Old
	}
	return d.Field + " changed: " + d.Old + " to " + d.New
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if fromAgent(r) {
		writeCode(w, http.StatusForbidden, "person_only", "only the person may see this")
		return
	}
	o := StateOptions{DB: s.path, Settings: s.settings.path, Known: s.knownDir, Getenv: s.getenv}
	o.Store, _ = s.store() // without one, State says what is wrong
	writeJSON(w, http.StatusOK, State(r.Context(), o))
}

// recordSettings keeps a change made through the viewer, and prints it with
// the audit lines.
func (s *Server) recordSettings(r *http.Request, before, after settingsFile) {
	ds := diffSettings(settingsMap(before), settingsMap(after))
	if len(ds) == 0 {
		return
	}
	finishDiffs(ds, s.hider())
	var words []string
	for _, d := range ds {
		words = append(words, cleanLine(d.words()))
	}
	by := "person"
	if actor, agent := actorOf(r); actor == actorAgent {
		by = "agent " + cmpOr(agent, "unnamed")
	}
	now := s.now()
	s.logf("%s settings changed by=%s: %s", now.UTC().Format(time.RFC3339), strconv.Quote(by), clipRunes(strings.Join(words, "; "), 1000))
	b, _ := json.Marshal(ds)
	ctx, cancel := context.WithTimeout(store.Unmetered(context.WithoutCancel(r.Context())), refusalWrite)
	defer cancel()
	db, err := s.writer()
	if err == nil {
		err = db.AddSettingsChange(ctx, store.SettingsChange{At: now, By: by, ChangesJSON: string(b)})
	}
	if err != nil && !errors.Is(err, errNoDB) {
		s.logf("that change of settings is not in the database: %v", err)
	}
}

func settingsMap(f settingsFile) map[string]any {
	b, _ := json.Marshal(f)
	m, _ := decodeSettings(b)
	return m
}

func decodeSettings(b []byte) (map[string]any, error) {
	m := map[string]any{}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(&m); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("something follows the settings")
	}
	return m, nil
}

// diffSettingsFiles compares two settings files as they are written, fields
// af does not know included. A missing one has no settings.
func diffSettingsFiles(known, now string) ([]SettingDiff, error) {
	read := func(p string) (map[string]any, error) {
		b, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			return map[string]any{}, nil
		}
		if err != nil {
			return nil, err
		}
		m, err := decodeSettings(b)
		if err != nil {
			return nil, fmt.Errorf("settings file %s: %w", p, err)
		}
		return m, nil
	}
	a, err := read(known)
	if err != nil {
		return []SettingDiff{}, err
	}
	b, err := read(now)
	if err != nil {
		return []SettingDiff{}, err
	}
	return diffSettings(a, b), nil
}

// diffSettings compares decoded settings field by field.
func diffSettings(a, b map[string]any) []SettingDiff {
	x, y := map[string]string{}, map[string]string{}
	flatten("", a, x)
	flatten("", b, y)
	names := map[string]bool{}
	for k := range x {
		names[k] = true
	}
	for k := range y {
		names[k] = true
	}
	out := []SettingDiff{}
	for k := range names {
		was, had := x[k]
		is, has := y[k]
		if had == has && was == is {
			continue
		}
		d := SettingDiff{Field: k, What: "changed"}
		secret := secretField(k) || strings.HasSuffix(k, "key_ref") && (!plainKeyRef(was) || !plainKeyRef(is))
		switch {
		case !had && secret:
			d.What = "set"
		case !had:
			d.What = "added"
		case !has:
			d.What = "removed"
		}
		if !secret {
			d.Old, d.New = shownValue(k, was), shownValue(k, is)
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Field < out[j].Field })
	return out
}

// flatten writes every value under its path. What is empty is left out: an
// empty list and a missing one mean the same here.
func flatten(at string, v any, out map[string]string) {
	join := func(k string) string {
		if at == "" {
			return k
		}
		return at + "." + k
	}
	switch v := v.(type) {
	case nil:
	case map[string]any:
		for k, e := range v {
			flatten(join(k), e, out)
		}
	case []any:
		named := len(v) > 0
		seen := map[string]bool{}
		for _, e := range v {
			m, _ := e.(map[string]any)
			n, _ := m["name"].(string)
			named = named && n != "" && !seen[n]
			seen[n] = true
		}
		if named {
			for _, e := range v {
				m := e.(map[string]any)
				m = maps.Clone(m)
				at := join(m["name"].(string))
				delete(m, "name")
				if flatten(at, m, out); len(m) == 0 {
					out[at] = "(only a name)"
				}
			}
			return
		}
		if len(v) > 0 {
			b, _ := json.Marshal(v)
			out[at] = string(b)
		}
	case string:
		if v != "" {
			out[at] = v
		}
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			out[at] = v.String()
			return
		}
		out[at] = strconv.FormatFloat(f, 'f', -1, 64)
	default:
		out[at] = fmt.Sprint(v)
	}
}

var (
	secretNameRe = regexp.MustCompile(`(?i)(^|[._-])(api[_-]?key|key|token|secret|password|passwd|credentials?|authorization)$`)
	bearerRe     = regexp.MustCompile(`(?i)\bbearer\s+\S+`)
	skRe         = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{8,}`)
	urlRe        = regexp.MustCompile(`https?://[^\s"\\]+`)
	mixedRe      = regexp.MustCompile(`[A-Za-z0-9_+/=-]{16,}`)
)

func secretField(k string) bool { return secretNameRe.MatchString(k) }

func plainKeyRef(v string) bool {
	_, err := parseKeyRef(v)
	return err == nil
}

// settingNames are the top-level fields af reads.
var settingNames = []string{"base_url", "model", "models", "model_facts", "budget_usd", "roots", "endpoints", "model_endpoints"}

// shownValue is a setting's value as a report may show it. A field af does
// not read may hold anything, so what looks like a key there is hidden.
func shownValue(field, v string) string {
	if v == "" {
		return ""
	}
	v = urlRe.ReplaceAllStringFunc(v, displayURL)
	v = skRe.ReplaceAllString(bearerRe.ReplaceAllString(v, "[hidden]"), "[hidden]")
	if top, _, _ := strings.Cut(field, "."); !slices.Contains(settingNames, top) {
		v = mixedRe.ReplaceAllStringFunc(v, func(w string) string {
			if strings.ContainsAny(w, "0123456789") && strings.ContainsAny(strings.ToLower(w), "abcdefghijklmnopqrstuvwxyz") {
				return "[hidden]"
			}
			return w
		})
	}
	return v
}

// finishDiffs hides what hide knows, then cuts what is left to length.
func finishDiffs(ds []SettingDiff, hide func(string) string) {
	cut := func(v string) string {
		if v = hide(v); len(v) > maxStateValue {
			v = strings.ToValidUTF8(v[:maxStateValue], "") + "..."
		}
		return v
	}
	for i := range ds {
		d := &ds[i]
		d.Field, d.Old, d.New = cut(d.Field), cut(d.Old), cut(d.New)
	}
}

// hider hides this server's own keys and token in a text.
func (s *Server) hider() func(string) string {
	hide := hiderOf(s.getenv, filepath.Dir(s.path), s.settings.path)
	return func(t string) string { return strings.ReplaceAll(hide(t), s.token, "[hidden]") }
}

// hiderOf replaces, in a text, the value of every key and token that can be
// found: in the environment, the settings files, and the data folder.
func hiderOf(getenv func(string) string, dataDir string, settings ...string) func(string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	names := []string{envKey, "AF_VIEWER_TOKEN", web.EnvToken, box.EnvToken}
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, keyEnvPrefix) {
			names = append(names, k)
		}
	}
	var values []string
	for _, p := range settings {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var f struct {
			APIKey         string `json:"api_key"`
			ModelEndpoints []struct {
				KeyRef string `json:"key_ref"`
			} `json:"model_endpoints"`
		}
		json.Unmarshal(b, &f)
		values = append(values, f.APIKey)
		for _, e := range f.ModelEndpoints {
			if n, err := parseKeyRef(e.KeyRef); err == nil && n != "" {
				names = append(names, n)
			}
		}
	}
	for _, n := range names {
		values = append(values, getenv(n))
	}
	if b, err := readSmall(filepath.Join(dataDir, "viewer-token")); err == nil {
		values = append(values, strings.TrimSpace(string(b)))
	}
	var pairs []string
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	for _, v := range values {
		if len(v) < 8 {
			continue // too short to be a key, and it would hide ordinary words
		}
		pairs = append(pairs, v, "[hidden]")
		if q, _ := json.Marshal(v); string(q[1:len(q)-1]) != v {
			pairs = append(pairs, string(q[1:len(q)-1]), "[hidden]")
		}
	}
	whole := strings.NewReplacer(pairs...)
	return func(t string) string {
		t = whole.Replace(t)
		// A text cut to length may end in the start of one.
		head, dots := strings.CutSuffix(t, "...")
		for i := 0; i < len(pairs); i += 2 {
			for n := len(pairs[i]) - 1; n >= 8; n-- {
				if h, ok := strings.CutSuffix(head, pairs[i][:n]); ok {
					if t = h + "[hidden]"; dots {
						t += "..."
					}
					return t
				}
			}
		}
		return t
	}
}

// readSmall reads a small regular file.
func readSmall(p string) ([]byte, error) {
	st, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > 4096 {
		return nil, errors.New("not a small file")
	}
	return os.ReadFile(p)
}

// unexpectedFiles lists what is in the database's folder that af did not put
// there. Links are not followed: a link by an expected name is listed.
func unexpectedFiles(db, settings string) ([]StateFile, error) {
	out := []StateFile{}
	if db == "" || strings.HasPrefix(db, "file:") {
		return out, nil
	}
	dir := filepath.Dir(db)
	es, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	base := filepath.Base(db)
	files := []string{base, base + "-wal", base + "-shm", "viewer-token", knownSettings}
	if filepath.Clean(filepath.Dir(settings)) == filepath.Clean(dir) {
		files = append(files, filepath.Base(settings))
	}
	for _, e := range es {
		n := e.Name()
		copyOf := false
		if v, ok := strings.CutPrefix(n, base+".before-v"); ok {
			_, err := strconv.ParseUint(v, 10, 16)
			copyOf = err == nil
		}
		if e.Type().IsRegular() && (copyOf || slices.Contains(files, n)) || e.IsDir() && n == "logs" {
			continue
		}
		f := StateFile{Name: n, Kind: "other"}
		switch {
		case e.Type().IsRegular():
			f.Kind = "file"
		case e.IsDir():
			f.Kind = "folder"
		case e.Type()&fs.ModeSymlink != 0:
			f.Kind = "link"
		}
		st, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue // gone meanwhile
		}
		if err != nil {
			return out, err
		}
		f.Size, f.Modified = st.Size(), timeJSON(st.ModTime())
		if f.Kind == "folder" {
			f.Size = folderSize(filepath.Join(dir, n))
		}
		out = append(out, f)
	}
	return out, nil
}

// folderSize adds up the files in a folder, of the first 10,000 entries.
func folderSize(dir string) (total int64) {
	n := 0
	filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if n++; n > 10_000 {
			return filepath.SkipAll
		}
		if err == nil && e.Type().IsRegular() {
			if st, err := e.Info(); err == nil {
				total += st.Size()
			}
		}
		return nil
	})
	return total
}
