package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Limits on what reads and records may cost, for the callers that serve
// someone else's requests (package jobstore).

// MaxRunConfig caps a run's config_json, which MergeRunConfig may grow.
const MaxRunConfig = 2 << 20

// maxFigure caps one recorded figure in a sum. SQLite's sum() fails the
// whole query when integers overflow, so one absurd figure would stop the
// list it is in from being read at all; no real call comes near this.
const maxFigure = 1_000_000_000_000

// sumOf is a SUM over col that cannot overflow and counts no negative.
func sumOf(col string) string {
	return fmt.Sprintf("sum(min(max(%s, 0), %d))", col, maxFigure)
}

// short is a column that holds a name, clipped for a list: a list reads many
// records at once, and jobs wrote them.
func short(col string) string { return "substr(" + col + ", 1, 500)" }

type meterKey struct{}

// WithReadMeter makes every read under the context report the bytes of each
// record as it is loaded; an error from add ends the read with that error.
// It bounds what a read brings into memory whatever the database holds.
func WithReadMeter(ctx context.Context, add func(bytes int) error) context.Context {
	return context.WithValue(ctx, meterKey{}, add)
}

// Unmetered lifts the context's meter, for the server's own bounded reads
// made on the way of a request.
func Unmetered(ctx context.Context) context.Context {
	return context.WithValue(ctx, meterKey{}, (func(int) error)(nil))
}

// recordOverhead stands for a record's fixed fields.
const recordOverhead = 200

// scan loads one record into dest and reports its size, with every text in
// it, to the context's meter. All of this package's reads go through it, so
// that no column can be read without being counted.
func scan(ctx context.Context, r interface{ Scan(...any) error }, dest ...any) error {
	if err := r.Scan(dest...); err != nil {
		return err
	}
	add, _ := ctx.Value(meterKey{}).(func(int) error)
	if add == nil {
		return nil
	}
	n := recordOverhead
	for _, d := range dest {
		switch d := d.(type) {
		case *string:
			n += len(*d)
		case *sql.NullString:
			n += len(d.String)
		case *[]byte:
			n += len(*d)
		case *any:
			switch v := (*d).(type) {
			case string:
				n += len(v)
			case []byte:
				n += len(v)
			}
		}
	}
	return add(n)
}

// Life is where a session is in its life: which goal it is on, since when,
// and whether that goal (and so the session) has ended.
type Life struct {
	Goal    int
	Since   time.Time // when the goal started; the session, for one not started
	Ended   bool
	Outcome string
}

// SessionLife reads a session's Life; ErrNotFound when there is none.
func (s *DB) SessionLife(ctx context.Context, id string) (Life, error) {
	var l Life
	var since string
	err := scan(ctx, s.db.QueryRowContext(ctx, `SELECT ended_at IS NOT NULL, outcome, (SELECT `+currentGoalSQL+`),
		COALESCE((SELECT started_at FROM session_goals WHERE session_id = ?1 AND n = `+currentGoalSQL+`), started_at) FROM sessions WHERE id = ?1`, id),
		&l.Ended, &l.Outcome, &l.Goal, &since)
	if errors.Is(err, sql.ErrNoRows) {
		return l, ErrNotFound
	}
	if err != nil {
		return l, err
	}
	l.Since = parseTS(since)
	return l, nil
}

// Spend is what one run is recorded to have asked of its models. A call that
// reported no usage is counted apart: its tokens are not known to be few.
type Spend struct {
	RunID, Role string
	// Calls are the model calls of the agent loop. Input is what those that
	// reported it sent, and for the others the estimate; Estimated is the
	// estimate for all of them. Blank had neither.
	Calls, Input, Estimated, Blank int
	Output, NoOutput               int // reported, and calls that reported none
	// Aux are the calls of the context policies.
	Aux, AuxInput, AuxBlank, AuxOutput, AuxNoOutput int
	// TaskCalls is how many calls the runner said the session's workers made
	// on tasks of the current goal: the same in every row.
	TaskCalls int
}

// Spending is what the runs of a session started since from are recorded to
// have used; with no session, those of no session started from then until
// to. Sums are made by the database, so it takes any number of calls.
func (s *DB) Spending(ctx context.Context, session string, from, to time.Time) ([]Spend, error) {
	// The times are text, with as many decimals as they need: compared by
	// the second here, and exactly below.
	second := func(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05") }
	where := `COALESCE(r.session_id, '') = ?1 AND substr(r.started_at, 1, 19) >= ?2 AND substr(r.started_at, 1, 19) <= ?3`
	if session != "" {
		where, to = `r.session_id = ?1 AND substr(r.started_at, 1, 19) >= ?2 AND ?3 <> ''`, time.Now()
	}
	these := `WHERE run_id IN (SELECT r.id FROM runs r WHERE ` + where + `) GROUP BY run_id`
	rows, err := s.db.QueryContext(ctx, `SELECT r.id, r.started_at, substr(r.agent_role, 1, 50),
		COALESCE(c.n, 0), COALESCE(c.input, 0), COALESCE(c.est, 0), COALESCE(c.blank, 0), COALESCE(c.output, 0), COALESCE(c.noout, 0),
		COALESCE(a.n, 0), COALESCE(a.input, 0), COALESCE(a.blank, 0), COALESCE(a.output, 0), COALESCE(a.noout, 0),
		(SELECT COALESCE(SUM(calls_used), 0) FROM tasks WHERE session_id = r.session_id AND goal = `+strings.ReplaceAll(currentGoalSQL, "?1", "r.session_id")+`)
		FROM runs r
		LEFT JOIN (SELECT run_id, count(*) n, SUM(COALESCE(input_tokens, est_view_tokens + COALESCE(est_overhead_tokens, 0))) input, SUM(est_view_tokens) est,
			SUM(input_tokens IS NULL AND est_view_tokens <= 0) blank, SUM(COALESCE(output_tokens, 0)) output, SUM(output_tokens IS NULL) noout
			FROM calls `+these+`) c ON c.run_id = r.id
		LEFT JOIN (SELECT run_id, count(*) n, SUM(COALESCE(input_tokens, 0)) input, SUM(input_tokens IS NULL) blank,
			SUM(COALESCE(output_tokens, 0)) output, SUM(output_tokens IS NULL) noout
			FROM aux_calls `+these+`) a ON a.run_id = r.id
		WHERE `+where, session, second(from), second(to))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Spend
	for rows.Next() {
		var x Spend
		var started string
		if err := scan(ctx, rows, &x.RunID, &started, &x.Role, &x.Calls, &x.Input, &x.Estimated, &x.Blank, &x.Output, &x.NoOutput,
			&x.Aux, &x.AuxInput, &x.AuxBlank, &x.AuxOutput, &x.AuxNoOutput, &x.TaskCalls); err != nil {
			return nil, err
		}
		if at := parseTS(started); at.Before(from) || session == "" && at.After(to) {
			continue
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// CountEvents is how many events a session has.
func (s *DB) CountEvents(ctx context.Context, id string) (int, error) {
	var n int
	err := scan(ctx, s.db.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE session_id = ?`, id), &n)
	return n, err
}

// Path is the database's file.
func (s *DB) Path(ctx context.Context) (string, error) {
	var p string
	err := scan(ctx, s.db.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name = 'main'`), &p)
	return p, err
}

// SetReaders sets how many reads a read-only database serves at once.
func (s *DB) SetReaders(n int) { s.db.SetMaxOpenConns(n) }

// Labels of who did something, kept with it. They are built here so that
// the command that acts and the server that records for it say the same.

// ChatBy is who the chat agent's answers, directions and goals are recorded
// as.
func ChatBy(runID string) string {
	return fmt.Sprintf("chat agent, on the person's behalf (chat run %s)", runID)
}

// StarterBy is who a start label (--started-by) names: "viewer" is the
// person in the page, "viewer:agent:NAME" an agent in it, acting for them.
func StarterBy(startedBy string) string {
	if name, ok := strings.CutPrefix(startedBy, "viewer:agent:"); ok {
		return "agent " + name + ", on the person's behalf (viewer)"
	}
	return "person (" + startedBy + ")"
}

// PriceNoteKey is where a run's settings say that the server priced it at the
// fallback rate, and EventPriceNote the session event that says it of a
// session; data: note.
const (
	PriceNoteKey   = "price_note"
	EventPriceNote = "price_note"
)

// PriceNote says which models had no price when a start was reserved for, ""
// for none.
func PriceNote(models []string) string {
	if len(models) == 0 {
		return ""
	}
	names := make([]string, len(models))
	for i, m := range models {
		if names[i] = m; m == "" {
			names[i] = "the default model"
		}
	}
	return "priced at the fallback rate: no price set for " + strings.Join(names, ", ")
}

// ChatStarterBy is StarterBy for the answer to a question that a chat turn
// was started with (af chat --decision).
func ChatStarterBy(startedBy string) string {
	if name, ok := strings.CutPrefix(startedBy, "viewer:agent:"); ok {
		return "agent " + name + ", on the person's behalf (af chat)"
	}
	if startedBy != "" {
		return "person (af chat, " + startedBy + ")"
	}
	return "person (af chat)"
}

// EventQuery says which of a session's events NewestEvents reads.
type EventQuery struct {
	Events int      // at most this many
	Bytes  int      // stop once this much data is read
	Types  []string // only these types, when set
	Not    string   // and not this one
	// After and Before keep to the events past one and short of another, by
	// seq; 0: no bound.
	After, Before int64
	// First reads the oldest of them, not the newest.
	First bool
}

// NewestEvents returns the last events of a session, oldest first, as many
// as the query's bounds allow, or the first ones if it says so. cut reports
// that there are older ones (or, of the first, later ones).
func (s *DB) NewestEvents(ctx context.Context, sessionID string, q EventQuery) (evs []Event, cut bool, err error) {
	where, args := `WHERE session_id = ?`, []any{sessionID}
	if len(q.Types) > 0 {
		where += ` AND type IN (?` + strings.Repeat(",?", len(q.Types)-1) + `)`
		for _, t := range q.Types {
			args = append(args, t)
		}
	}
	if q.Not != "" {
		where, args = where+` AND type <> ?`, append(args, q.Not)
	}
	if q.After > 0 {
		where, args = where+` AND seq > ?`, append(args, q.After)
	}
	if q.Before > 0 {
		where, args = where+` AND seq < ?`, append(args, q.Before)
	}
	order := ` ORDER BY seq DESC LIMIT ?`
	if q.First {
		order = ` ORDER BY seq LIMIT ?`
	}
	full, loaded := errors.New("full"), 0
	err = eachEvent(ctx, s.db, where+order, func(e Event) error {
		if loaded += recordOverhead + len(e.DataJSON); len(evs) >= q.Events || loaded > q.Bytes && len(evs) > 0 {
			return full
		}
		evs = append(evs, e)
		return nil
	}, append(args, q.Events+1)...)
	if cut = errors.Is(err, full); cut {
		err = nil
	}
	if !q.First {
		slices.Reverse(evs)
	}
	return evs, cut, err
}

// EventSessions returns the sessions named by a run's events of one type,
// in order, at most limit.
func (s *DB) EventSessions(ctx context.Context, runID, typ string, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT session_id FROM events WHERE run_id = ? AND type = ? AND session_id <> ''
		GROUP BY session_id ORDER BY min(seq) LIMIT ?`, runID, typ, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := scan(ctx, rows, &id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// RecentGroups returns the newest groups, at most limit, for a list: a
// recorded plan over specBytes is left out ("{}").
func (s *DB) RecentGroups(ctx context.Context, limit, specBytes int) ([]Group, error) {
	return selectGroups(ctx, s.db, fmt.Sprintf(`CASE WHEN length(spec_json) > %d THEN '{}' ELSE spec_json END`, specBytes),
		`ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
}

// Lineage is RunLineage without the runs' settings, and with each text
// clipped to chars characters: for showing a conversation, not for
// continuing it.
func (s *DB) Lineage(ctx context.Context, runID string, chars int) ([]Run, error) {
	return lineage(runID, func(id string) ([]Run, error) {
		text := func(col string) string { return fmt.Sprintf("substr(COALESCE(%s,''), 1, %d)", col, chars) }
		return selectRuns(ctx, s.db, text("task"), text("error"), text("final_text"), `'{}'`, `WHERE id = ?`, id)
	})
}

// LiveSession is a session that has not ended, and when it last recorded
// anything.
type LiveSession struct {
	ID   string
	Last time.Time
}

// LiveSessions returns the sessions that have not ended, without drafts.
func (s *DB) LiveSessions(ctx context.Context) ([]LiveSession, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, COALESCE((SELECT at FROM events WHERE session_id = sessions.id ORDER BY seq DESC LIMIT 1), started_at)
		FROM sessions WHERE (ended_at IS NULL OR ended_at = '') AND draft = 0 ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LiveSession
	for rows.Next() {
		var l LiveSession
		var last string
		if err := scan(ctx, rows, &l.ID, &last); err != nil {
			return nil, err
		}
		l.Last = parseTS(last)
		out = append(out, l)
	}
	return out, rows.Err()
}
