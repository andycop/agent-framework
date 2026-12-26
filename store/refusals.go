package store

import (
	"context"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// What af serve refused, kept so that the person can see what was asked for
// outside its bounds, and what was changed in the settings through the
// server. The server is the only writer: neither is part of JobStore, so no
// job can add to them, read them or find that they exist.
//
// A refusal says that something asked for what it may not have, not why: a
// bug, a retry and a session that ended meanwhile look the same.

// Kinds of Refusal.
const (
	RefusalJob  = "job"  // a job's request on its store channel
	RefusalHTTP = "http" // a request to the viewer that said it came from an agent
)

// Refusal is one refused request, or, with Count above 1 or no Method, the
// ones of a source past MaxRefusals.
type Refusal struct {
	ID   int64
	At   time.Time
	Kind string
	// Job and JobKind are the job's number and what it is ("" for http).
	Job, JobKind string
	// SessionID, Goal, RunID and Agent say who asked, where the server knows
	// it: empty otherwise.
	SessionID string
	Goal      int
	RunID     string
	Agent     string
	Method    string
	Reason    string
	Count     int // requests this stands for
}

const (
	// MaxRefusals is how many refusals of one source (a job's channel, an
	// agent's name) are kept one by one. The rest are counted in one more
	// row, so that a flood cannot fill the disk.
	MaxRefusals = 100
	// maxRefusalText is the longest text kept in a field.
	maxRefusalText = 500
	// overEvery is how often the count of the rest is written while it grows.
	overEvery = time.Second
)

// RefusalLog keeps the refusals of one source.
type RefusalLog struct {
	mu          sync.Mutex
	n           int
	over, saved int // past MaxRefusals: counted, and written
	row         int64
	at          time.Time
	last        Refusal
}

// Full reports whether further refusals are only counted.
func (l *RefusalLog) Full() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.n >= MaxRefusals
}

// Add keeps r, or counts it.
func (l *RefusalLog) Add(ctx context.Context, db *DB, r Refusal) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.n < MaxRefusals {
		l.n++
		r.Count = 1
		_, err := db.addRefusal(ctx, r)
		return err
	}
	l.over++
	l.last = Refusal{At: r.At, Kind: r.Kind, Job: r.Job, JobKind: r.JobKind, SessionID: r.SessionID, Goal: r.Goal,
		Reason: "further refusals, counted and not kept one by one"}
	if r.Kind == RefusalHTTP {
		l.last.SessionID, l.last.Goal, l.last.Agent = "", 0, r.Agent
	}
	if time.Since(l.at) < overEvery {
		return nil
	}
	return l.write(ctx, db)
}

// Flush writes the count of the rest, at the end of the source.
func (l *RefusalLog) Flush(ctx context.Context, db *DB) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.over == l.saved {
		return nil
	}
	return l.write(ctx, db)
}

func (l *RefusalLog) write(ctx context.Context, db *DB) (err error) {
	l.last.Count = l.over
	if l.row == 0 {
		l.row, err = db.addRefusal(ctx, l.last)
	} else {
		_, err = db.db.ExecContext(ctx, `UPDATE refusals SET count = ?, at = ? WHERE id = ?`, l.over, ts(l.last.At), l.row)
	}
	if err == nil {
		l.saved, l.at = l.over, time.Now()
	}
	return err
}

func (s *DB) addRefusal(ctx context.Context, r Refusal) (int64, error) {
	c := func(s string) string {
		s = strings.ToValidUTF8(s, "\uFFFD")
		if len(s) <= maxRefusalText {
			return s
		}
		n := maxRefusalText - 3
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		return s[:n] + "..."
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO refusals (at, kind, job, job_kind, session_id, goal, run_id, agent, method, reason, count)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, ts(r.At), r.Kind, c(r.Job), c(r.JobKind), c(r.SessionID), r.Goal, c(r.RunID), c(r.Agent),
		c(r.Method), c(r.Reason), r.Count)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Refusals returns the newest refusals, newest first, at most limit; those
// of one session when session is not empty.
func (s *DB) Refusals(ctx context.Context, session string, limit int) ([]Refusal, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, at, kind, job, job_kind, session_id, goal, run_id, agent, method, reason, count
		FROM refusals WHERE ?1 = '' OR session_id = ?1 ORDER BY id DESC LIMIT ?2`, session, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Refusal
	for rows.Next() {
		var r Refusal
		var at string
		if err := scan(ctx, rows, &r.ID, &at, &r.Kind, &r.Job, &r.JobKind, &r.SessionID, &r.Goal, &r.RunID, &r.Agent, &r.Method, &r.Reason, &r.Count); err != nil {
			return nil, err
		}
		r.At = parseTS(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

// RefusalCount is how many requests were refused, by session and kind, or by
// kind and agent. An empty name: none was known.
type RefusalCount struct {
	Kind, Name string
	Count      int
}

// RefusalsBySession counts the refusals of every session that has any.
func (s *DB) RefusalsBySession(ctx context.Context) ([]RefusalCount, error) {
	return s.countRefusals(ctx, "session_id")
}

// RefusalsByAgent counts the refusals of every agent that has any.
func (s *DB) RefusalsByAgent(ctx context.Context) ([]RefusalCount, error) {
	return s.countRefusals(ctx, "agent")
}

func (s *DB) countRefusals(ctx context.Context, col string) ([]RefusalCount, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT kind, `+col+`, sum(count) FROM refusals GROUP BY kind, `+col+` ORDER BY 3 DESC, 1, 2`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RefusalCount
	for rows.Next() {
		var c RefusalCount
		if err := scan(ctx, rows, &c.Kind, &c.Name, &c.Count); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SessionRefusals is how many requests were refused in each session, by id.
func (s *DB) SessionRefusals(ctx context.Context) (map[string]int, error) {
	cs, err := s.RefusalsBySession(ctx)
	out := map[string]int{}
	for _, c := range cs {
		if c.Name != "" {
			out[c.Name] += c.Count
		}
	}
	return out, err
}

// SettingsChange is one change of the settings file made through the server.
type SettingsChange struct {
	At time.Time
	By string // "person" or "agent NAME"
	// ChangesJSON is the fields changed, as the server words them: a secret
	// is only named.
	ChangesJSON string
}

// AddSettingsChange records one.
func (s *DB) AddSettingsChange(ctx context.Context, c SettingsChange) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO settings_changes (at, made_by, changes_json) VALUES (?, ?, ?)`, ts(c.At), c.By, c.ChangesJSON)
	return err
}

// SettingsChanges returns the newest changes, newest first, at most limit.
func (s *DB) SettingsChanges(ctx context.Context, limit int) ([]SettingsChange, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT at, made_by, changes_json FROM settings_changes ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SettingsChange
	for rows.Next() {
		var c SettingsChange
		var at string
		if err := scan(ctx, rows, &at, &c.By, &c.ChangesJSON); err != nil {
			return nil, err
		}
		c.At = parseTS(at)
		out = append(out, c)
	}
	return out, rows.Err()
}
