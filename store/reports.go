package store

// Living reports: the planner's standing answer to a goal, rewritten as
// the work goes on, so that a goal which ends on a limit still leaves
// something to read. Every version is kept (append only); the current
// report of a goal is its latest version. Each goal of a session has its
// own report, as it has its own answer.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// EventReportUpdated: a new version of the current goal's report was
// stored; data: goal, version, chars, wake (the planner wake that wrote
// it), and closing (true) when the closing turn wrote it. The text is in
// the session_reports table, not in the event.
const EventReportUpdated = "report_updated"

// MaxReportChars caps a report's text, in characters.
const MaxReportChars = 20000

// ErrReportSize is wrapped when a report is empty or over MaxReportChars.
var ErrReportSize = errors.New("store: the report has no text or is too long")

// Report is one version of a goal's report.
type Report struct {
	SessionID string
	Goal      int
	Version   int // from 1, per goal
	Text      string
	RunID     string // the planner run that wrote it
	Wake      int    // the planner wake that wrote it; one more than the last wake, for the closing turn
	Closing   bool   // written by the closing turn
	At        time.Time
	// Uses are the findings it rests on (uses.go); nil when not said.
	Uses []string
}

// AddReport stores a new version of the report of the session's current
// goal and records EventReportUpdated. The caller sets SessionID, Text,
// Wake, Closing and Uses; the goal, version, run id (from a) and time are set
// here. It fails with ErrSessionEnded once the session has ended and
// ErrReportSize for a text that is empty or over MaxReportChars.
func (s *DB) AddReport(ctx context.Context, r Report, a Actor) (Report, error) {
	r.Text = strings.TrimSpace(r.Text)
	chars := utf8.RuneCountInString(r.Text)
	if chars == 0 || chars > MaxReportChars {
		return Report{}, fmt.Errorf("%w: %d characters, at most %d", ErrReportSize, chars, MaxReportChars)
	}
	err := s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, r.SessionID); err != nil {
			return err
		}
		n, err := currentGoalN(ctx, q, r.SessionID)
		if err != nil {
			return err
		}
		if err := checkUses(ctx, q, r.SessionID, r.Uses); err != nil {
			return err
		}
		r.Goal, r.RunID, r.At = n, a.RunID, time.Now()
		if err := scan(ctx, q.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) + 1 FROM session_reports WHERE session_id = ? AND goal = ?`,
			r.SessionID, n), &r.Version); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, `INSERT INTO session_reports (session_id, goal, version, text, run_id, wake, closing, at, uses_json) VALUES (?,?,?,?,?,?,?,?,?)`,
			r.SessionID, r.Goal, r.Version, r.Text, r.RunID, r.Wake, r.Closing, ts(r.At), usesJSON(r.Uses)); err != nil {
			return err
		}
		data := map[string]any{"goal": r.Goal, "version": r.Version, "chars": chars, "wake": r.Wake}
		if r.Closing {
			data["closing"] = true
		}
		if r.Uses != nil {
			data["uses"] = r.Uses
		}
		return appendActorEvent(ctx, q, r.SessionID, a, EventReportUpdated, data)
	})
	if err != nil {
		return Report{}, err
	}
	return r, nil
}

// Reports returns every version of the report of goal n of a session,
// oldest first; empty when there is none.
func (s *DB) Reports(ctx context.Context, id string, n int) ([]Report, error) {
	return queryReports(ctx, s.db, `WHERE session_id = ? AND goal = ? ORDER BY version`, id, n)
}

// ReportVersion is a version of a report without its text, whose length is
// Chars.
type ReportVersion struct {
	Report
	Chars int
}

// ReportVersions returns every version of the reports of a session, by goal,
// oldest first.
func (s *DB) ReportVersions(ctx context.Context, id string) ([]ReportVersion, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT goal, version, length(text), run_id, wake, closing, at, uses_json FROM session_reports
		WHERE session_id = ? ORDER BY goal, version`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReportVersion
	for rows.Next() {
		r := ReportVersion{Report: Report{SessionID: id}}
		var at, uses string
		if err := scan(ctx, rows, &r.Goal, &r.Version, &r.Chars, &r.RunID, &r.Wake, &r.Closing, &at, &uses); err != nil {
			return nil, err
		}
		r.At, r.Uses = parseTS(at), usesOf(uses)
		out = append(out, r)
	}
	return out, rows.Err()
}

// LatestReport returns the current report of goal n of a session, and
// whether there is one.
func (s *DB) LatestReport(ctx context.Context, id string, n int) (Report, bool, error) {
	rs, err := queryReports(ctx, s.db, `WHERE session_id = ? AND goal = ? ORDER BY version DESC LIMIT 1`, id, n)
	if err != nil || len(rs) == 0 {
		return Report{}, false, err
	}
	return rs[0], true, nil
}

func queryReports(ctx context.Context, q querier, tail string, args ...any) ([]Report, error) {
	rows, err := q.QueryContext(ctx, `SELECT session_id, goal, version, text, run_id, wake, closing, at, uses_json FROM session_reports `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Report
	for rows.Next() {
		var r Report
		var at, uses string
		if err := scan(ctx, rows, &r.SessionID, &r.Goal, &r.Version, &r.Text, &r.RunID, &r.Wake, &r.Closing, &at, &uses); err != nil {
			return nil, err
		}
		r.At, r.Uses = parseTS(at), usesOf(uses)
		out = append(out, r)
	}
	return out, rows.Err()
}

// goalReports fills each goal's current report.
func goalReports(ctx context.Context, q querier, id string, gs []Goal) error {
	rs, err := queryReports(ctx, q, `WHERE session_id = ?1 AND version =
		(SELECT MAX(l.version) FROM session_reports l WHERE l.session_id = ?1 AND l.goal = session_reports.goal)`, id)
	if err != nil {
		return err
	}
	for _, r := range rs {
		for i := range gs {
			if gs[i].N == r.Goal {
				gs[i].Report, gs[i].ReportVersion, gs[i].ReportUpdated, gs[i].ReportUses = r.Text, r.Version, r.At, r.Uses
			}
		}
	}
	return nil
}
