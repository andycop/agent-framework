package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// This file holds the schema version 4 records: what a run had and where
// it came from, its scope, the approval gate's decisions, and assessments.
// See docs/foundations.md. Nothing here scores, ranks or compares.

// execer is what insertRun needs: a *sql.DB or a *sql.Tx.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Component is one tool or context policy a run had, described the same
// way for both (capability.Descriptor, flattened).
type Component struct {
	Kind       string // "tool" or "policy"
	Name       string
	Class      string // tools only
	Provenance string // "builtin", "script" or "module"
	Version    string
	SHA256     string
}

// ScopeTarget is one target in a run's scope.
type ScopeTarget struct {
	Kind     string // "folder"; later "site" or "system"
	Name     string
	Location string
}

// Provenance is what a run had and what it was allowed to touch, recorded
// with the run.
type Provenance struct {
	Components []Component
	Scope      []ScopeTarget
}

// CreateRunWith inserts a new run (as CreateRun) together with its
// provenance, in one transaction: a run is never stored without the record
// of what it had.
func (s *DB) CreateRunWith(ctx context.Context, r Run, p Provenance) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertRun(ctx, tx, r); err != nil {
		return err
	}
	for i, c := range p.Components {
		if c.Kind == "" || c.Name == "" || c.Provenance == "" {
			return fmt.Errorf("store: component %d of run %s is incomplete", i+1, r.ID)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_components
			(run_id, seq, kind, name, class, provenance, version, sha256) VALUES (?,?,?,?,?,?,?,?)`,
			r.ID, i+1, c.Kind, c.Name, c.Class, c.Provenance, c.Version, c.SHA256); err != nil {
			return err
		}
	}
	for i, t := range p.Scope {
		if t.Kind == "" || t.Location == "" {
			return fmt.Errorf("store: scope target %d of run %s is incomplete", i+1, r.ID)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_scope (run_id, seq, kind, name, location) VALUES (?,?,?,?,?)`,
			r.ID, i+1, t.Kind, t.Name, t.Location); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RunProvenance returns what a run recorded with CreateRunWith, in order.
// A run recorded before schema version 4 has none.
func (s *DB) RunProvenance(ctx context.Context, runID string) (Provenance, error) {
	var p Provenance
	rows, err := s.db.QueryContext(ctx, `SELECT kind, name, class, provenance, version, sha256
		FROM run_components WHERE run_id = ? ORDER BY seq`, runID)
	if err != nil {
		return p, err
	}
	for rows.Next() {
		var c Component
		if err := scan(ctx, rows, &c.Kind, &c.Name, &c.Class, &c.Provenance, &c.Version, &c.SHA256); err != nil {
			rows.Close()
			return p, err
		}
		p.Components = append(p.Components, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return p, err
	}
	rows, err = s.db.QueryContext(ctx, `SELECT kind, name, location FROM run_scope WHERE run_id = ? ORDER BY seq`, runID)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var t ScopeTarget
		if err := scan(ctx, rows, &t.Kind, &t.Name, &t.Location); err != nil {
			return p, err
		}
		p.Scope = append(p.Scope, t)
	}
	return p, rows.Err()
}

// GateDecision is one approval-gate decision that was not a plain allow.
type GateDecision struct {
	ID         int64
	RunID      string
	At         time.Time
	CallID     string // the model's tool call id, as on the ledger rows
	Tool       string
	Class      string
	Provenance string
	Verdict    string // "allow" or "refuse"
	Asked      bool   // the call was put to the approver
	Reason     string
	Target     string
}

// maxGateReason caps a stored reason; the gate's own are far shorter.
const maxGateReason = 2000

// RecordGateDecision stores one gate decision.
func (s *DB) RecordGateDecision(ctx context.Context, d GateDecision) error {
	if d.RunID == "" || d.Tool == "" || d.Verdict == "" {
		return errors.New("store: a gate decision needs a run, a tool and a verdict")
	}
	if d.At.IsZero() {
		d.At = time.Now()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO gate_decisions
		(run_id, at, call_id, tool, class, provenance, verdict, asked, reason, target) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		d.RunID, ts(d.At), d.CallID, d.Tool, d.Class, d.Provenance, d.Verdict, d.Asked, clipStr(d.Reason, maxGateReason), d.Target)
	return err
}

// GateDecisions returns a run's recorded gate decisions in order.
func (s *DB) GateDecisions(ctx context.Context, runID string) ([]GateDecision, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, run_id, at, call_id, tool, class, provenance, verdict, asked, reason, target
		FROM gate_decisions WHERE run_id = ? ORDER BY id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GateDecision
	for rows.Next() {
		var d GateDecision
		var at string
		if err := scan(ctx, rows, &d.ID, &d.RunID, &at, &d.CallID, &d.Tool, &d.Class, &d.Provenance, &d.Verdict, &d.Asked, &d.Reason, &d.Target); err != nil {
			return nil, err
		}
		d.At = parseTS(at)
		out = append(out, d)
	}
	return out, rows.Err()
}

func clipStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// Subject kinds an assessment can be attached to.
const (
	SubjectRun     = "run"
	SubjectCall    = "call"
	SubjectTask    = "task"
	SubjectSession = "session"
)

// Author kinds. AuthorScorer is reserved for an automatic scorer, which is
// held: AddAssessment refuses it (ErrScorerHeld).
const (
	AuthorPerson   = "person"
	AuthorReviewer = "reviewer"
	AuthorScorer   = "scorer"
)

// ErrScorerHeld is returned for an assessment by a scorer: scoring is not
// built, and nothing may write as one until it is.
var ErrScorerHeld = errors.New("store: assessments by a scorer are held until scoring is agreed")

// Limits on an assessment's text.
const (
	MaxAssessmentLabel  = 60
	MaxAssessmentBody   = 20000
	MaxAssessmentAuthor = 200
)

// Subject is what an assessment is attached to: a run (RunID), one model
// call of a run (RunID and Step), a session (SessionID) or a task of a
// session (SessionID and TaskID).
type Subject struct {
	Kind      string
	RunID     string
	Step      int
	SessionID string
	TaskID    string
}

// Assessment is a note or verdict someone attached to a subject. It is
// free text with an optional short label ("wrong file", "agree"); nothing
// is computed from it.
type Assessment struct {
	ID         int64
	CreatedAt  time.Time
	Subject    Subject
	AuthorKind string // AuthorPerson or AuthorReviewer
	Author     string // who, in their own words ("Andy", a reviewer run id)
	Label      string
	Body       string
}

// AddAssessment stores a and returns its id. The subject must exist. The
// body is required; the label is optional, one line, at most
// MaxAssessmentLabel characters.
func (s *DB) AddAssessment(ctx context.Context, a Assessment) (int64, error) {
	if err := checkAssessment(&a); err != nil {
		return 0, err
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := subjectExists(ctx, tx, a.Subject); err != nil {
		return 0, err
	}
	sub := a.Subject
	var step any
	if sub.Kind == SubjectCall {
		step = sub.Step
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO assessments
		(created_at, subject_kind, run_id, step, session_id, task_id, author_kind, author, label, body) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		ts(a.CreatedAt), sub.Kind, nullStr(sub.RunID), step, nullStr(sub.SessionID), nullStr(sub.TaskID),
		a.AuthorKind, a.Author, a.Label, a.Body)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func checkAssessment(a *Assessment) error {
	sub := &a.Subject
	sub.RunID, sub.SessionID, sub.TaskID = strings.TrimSpace(sub.RunID), strings.TrimSpace(sub.SessionID), strings.TrimSpace(sub.TaskID)
	switch sub.Kind {
	case SubjectRun:
		if sub.RunID == "" || sub.SessionID != "" || sub.TaskID != "" || sub.Step != 0 {
			return errors.New("store: an assessment of a run names the run and nothing else")
		}
	case SubjectCall:
		if sub.RunID == "" || sub.Step < 1 || sub.SessionID != "" || sub.TaskID != "" {
			return errors.New("store: an assessment of a call names the run and the call's step (1 or more)")
		}
	case SubjectSession:
		if sub.SessionID == "" || sub.RunID != "" || sub.TaskID != "" || sub.Step != 0 {
			return errors.New("store: an assessment of a session names the session and nothing else")
		}
	case SubjectTask:
		if sub.SessionID == "" || sub.TaskID == "" || sub.RunID != "" || sub.Step != 0 {
			return errors.New("store: an assessment of a task names the session and the task")
		}
	default:
		return fmt.Errorf("store: unknown assessment subject %q (want run, call, task or session)", sub.Kind)
	}
	switch a.AuthorKind {
	case AuthorPerson, AuthorReviewer:
	case AuthorScorer:
		return ErrScorerHeld
	default:
		return fmt.Errorf("store: unknown assessment author kind %q (want person or reviewer)", a.AuthorKind)
	}
	a.Author, a.Label, a.Body = strings.TrimSpace(a.Author), strings.TrimSpace(a.Label), strings.TrimSpace(a.Body)
	switch {
	case a.Body == "":
		return errors.New("store: an assessment needs a body")
	case utf8.RuneCountInString(a.Body) > MaxAssessmentBody:
		return fmt.Errorf("store: an assessment body is at most %d characters", MaxAssessmentBody)
	case utf8.RuneCountInString(a.Label) > MaxAssessmentLabel:
		return fmt.Errorf("store: an assessment label is at most %d characters", MaxAssessmentLabel)
	case strings.ContainsAny(a.Label, "\r\n"):
		return errors.New("store: an assessment label is one line")
	case utf8.RuneCountInString(a.Author) > MaxAssessmentAuthor:
		return fmt.Errorf("store: an assessment author is at most %d characters", MaxAssessmentAuthor)
	case !utf8.ValidString(a.Body) || !utf8.ValidString(a.Label) || !utf8.ValidString(a.Author):
		return errors.New("store: an assessment must be valid UTF-8")
	}
	return nil
}

func subjectExists(ctx context.Context, q querier, sub Subject) error {
	var query string
	var args []any
	switch sub.Kind {
	case SubjectRun:
		query, args = `SELECT count(*) FROM runs WHERE id = ?`, []any{sub.RunID}
	case SubjectCall:
		query, args = `SELECT count(*) FROM calls WHERE run_id = ? AND step = ?`, []any{sub.RunID, sub.Step}
	case SubjectSession:
		query, args = `SELECT count(*) FROM sessions WHERE id = ?`, []any{sub.SessionID}
	case SubjectTask:
		query, args = `SELECT count(*) FROM tasks WHERE session_id = ? AND id = ?`, []any{sub.SessionID, sub.TaskID}
	}
	var n int
	if err := scan(ctx, q.QueryRowContext(ctx, query, args...), &n); err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("store: no such %s to assess: %w", sub.Kind, ErrNotFound)
	}
	return nil
}

// AssessmentQuery picks assessments: those of a run (the run and its
// calls) when RunID is set, of a session (the session and its tasks) when
// SessionID is set. Exactly one must be set.
type AssessmentQuery struct {
	RunID     string
	SessionID string
}

// Assessments lists the assessments q picks, oldest first.
func (s *DB) Assessments(ctx context.Context, q AssessmentQuery) ([]Assessment, error) {
	var where string
	var arg string
	switch {
	case q.RunID != "" && q.SessionID == "":
		where, arg = "run_id = ?", q.RunID
	case q.SessionID != "" && q.RunID == "":
		where, arg = "session_id = ?", q.SessionID
	default:
		return nil, errors.New("store: list assessments by a run or by a session")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, created_at, subject_kind, COALESCE(run_id, ''), COALESCE(step, 0),
		COALESCE(session_id, ''), COALESCE(task_id, ''), author_kind, author, label, body
		FROM assessments WHERE `+where+` ORDER BY id`, arg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Assessment
	for rows.Next() {
		var a Assessment
		var at string
		if err := scan(ctx, rows, &a.ID, &at, &a.Subject.Kind, &a.Subject.RunID, &a.Subject.Step, &a.Subject.SessionID,
			&a.Subject.TaskID, &a.AuthorKind, &a.Author, &a.Label, &a.Body); err != nil {
			return nil, err
		}
		a.CreatedAt = parseTS(at)
		out = append(out, a)
	}
	return out, rows.Err()
}
