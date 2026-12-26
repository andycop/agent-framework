package store

// Read-only access for viewers (af serve). Everything here only reads: the
// database is opened with SQLite's mode=ro, so even a bug in a caller cannot
// change a run, and every query is a plain SELECT.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
)

// querier is satisfied by *sql.DB and *sql.Tx, so the readers below can run
// alone or inside one read transaction (a consistent snapshot).
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// ErrNotFound is returned by the read helpers when a run or row is missing.
var ErrNotFound = errors.New("store: not found")

// roPragmas apply to every read-only connection. journal_mode is deliberately
// absent: setting it would be a write. query_only is a second guard on top of
// mode=ro.
const roPragmas = "mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)"

// OpenReadOnly opens an existing database for reading only. The file must
// exist; it is never created, its mode is never changed and the schema is not
// applied. Every write on the returned DB fails with SQLITE_READONLY.
//
// It works while another process is writing the run (the writer uses WAL):
// each query sees the latest committed state and never blocks the writer.
// SQLite needs the -wal and -shm files beside the database to read a WAL
// database, so if they are missing (no writer has the file open) and the
// directory is writable, SQLite creates them, empty, with the database's
// mode. The database file itself is not touched.
//
// A database older than SchemaVersion is refused with an error wrapping
// ErrSchemaTooOld (it cannot be upgraded without writing); Open upgrades it.
func OpenReadOnly(path string) (*DB, error) {
	dsn, err := readOnlyDSN(path)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// Readers do not contend in WAL mode; a few connections let the viewer
	// serve a run and a row at the same time.
	db.SetMaxOpenConns(4)
	db.SetConnMaxIdleTime(time.Minute)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: open read-only: %w", err)
	}
	if err := checkReadable(context.Background(), db); err != nil {
		db.Close()
		return nil, err
	}
	return &DB{db: db, web: newWebDesk(), box: newBoxDesk()}, nil
}

// readOnlyDSN turns a path into a file: URI with mode=ro. A path that is
// already a file: URI keeps its own parameters and gains mode=ro.
func readOnlyDSN(path string) (string, error) {
	if path == "" || path == ":memory:" {
		return "", errors.New("store: read-only open needs a database file")
	}
	if strings.HasPrefix(path, "file:") {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		return path + sep + roPragmas, nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("store: %w", err)
	}
	st, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("store: %w", err)
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("store: %s is not a regular file", path)
	}
	p := filepath.ToSlash(abs)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // Windows: C:/x becomes /C:/x, giving file:///C:/x
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: roPragmas}
	s := u.String()
	// url.URL renders an empty host as "file:///..." only for some inputs;
	// make the authority explicit so SQLite never reads a host from it.
	if !strings.HasPrefix(s, "file:///") {
		s = "file://" + strings.TrimPrefix(s, "file:")
	}
	return s, nil
}

// RunSummary is one line of the runs list.
type RunSummary struct {
	ID             string
	StartedAt      time.Time
	EndedAt        time.Time // zero while running
	Task           string    // clipped to the requested length
	TaskChars      int       // full task length in characters
	Model          string
	Policy         string
	TerminalReason string
	Error          string
	// Turns counts assistant messages; Calls counts model requests.
	Turns int
	Calls int
	// Reported totals summed over calls that reported usage.
	InputTokens  int
	OutputTokens int
	// ReportedCalls is how many calls carried reported usage.
	ReportedCalls int
	// EstViewTokens sums the estimated view size of every call.
	EstViewTokens int
	// Calibration is the run's latest calibration factor (reported input
	// tokens over estimated view plus overhead, from the last call that
	// reported usage); nil when no call did. Multiply an estimate by it for
	// a calibrated figure; the raw estimates are never changed.
	Calibration *float64
	// FinalReply is config_json final_reply: "empty" when the run ended
	// normally with a final reply that had no text and no tool call.
	FinalReply string
	// StartedBy is config_json started_by: who started the run (for
	// example "viewer"), "" when not recorded.
	StartedBy string
	RunLinks
}

// ListRuns returns up to limit runs, newest first, starting at offset, and
// the total number of runs. Only aggregates are read, never row content; the
// task text is clipped to taskChars characters.
func (s *DB) ListRuns(ctx context.Context, limit, offset, taskChars int) ([]RunSummary, int, error) {
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	var total int
	if err := scan(ctx, s.db.QueryRowContext(ctx, `SELECT count(*) FROM runs`), &total); err != nil {
		return nil, 0, err
	}
	out, err := summaries(ctx, s.db, taskChars, `ORDER BY r.started_at DESC, r.id DESC LIMIT ? OFFSET ?`, limit, offset)
	return out, total, err
}

// summaries runs the RunSummary query with tail (WHERE, ORDER BY, LIMIT on
// alias r) appended.
func summaries(ctx context.Context, q querier, taskChars int, tail string, args ...any) ([]RunSummary, error) {
	if taskChars <= 0 {
		taskChars = 200
	}
	rows, err := q.QueryContext(ctx, `
		SELECT r.id, r.started_at, COALESCE(r.ended_at,''), substr(r.task, 1, ?), length(r.task), `+short("r.model")+`, `+short("r.policy")+`,
			`+short("COALESCE(r.terminal_reason,'')")+`, substr(COALESCE(r.error,''), 1, 2000),
			(SELECT count(DISTINCT w.msg) FROM rows w WHERE w.run_id = r.id AND w.role = 'assistant'),
			COALESCE(c.n, 0), COALESCE(c.inp, 0), COALESCE(c.outp, 0), COALESCE(c.reported, 0), COALESCE(c.est, 0),
			COALESCE(r.parent_run_id,''), COALESCE(r.fork_step,0), COALESCE(r.group_id,''),
			CASE WHEN length(r.axes_json) > 16384 THEN '{}' ELSE r.axes_json END, `+short("r.mode")+`,
			COALESCE(r.session_id,''), `+short("r.agent_role")+`, `+short("r.agent_name")+`, `+short("r.endpoint")+`,
			(SELECT k.calibration FROM calls k WHERE k.run_id = r.id AND k.calibration IS NOT NULL ORDER BY k.step DESC LIMIT 1),
			CASE WHEN json_valid(r.config_json) THEN substr(COALESCE(json_extract(r.config_json, '$.final_reply'), ''), 1, 500) ELSE '' END,
			CASE WHEN json_valid(r.config_json) THEN substr(COALESCE(json_extract(r.config_json, '$.started_by'), ''), 1, 500) ELSE '' END
		FROM runs r
		LEFT JOIN (SELECT run_id, count(*) AS n, `+sumOf("input_tokens")+` AS inp, `+sumOf("output_tokens")+` AS outp,
				count(input_tokens) AS reported, `+sumOf("est_view_tokens")+` AS est
			FROM calls GROUP BY run_id) c ON c.run_id = r.id
		`+tail, append([]any{taskChars}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunSummary
	for rows.Next() {
		var r RunSummary
		var started, ended string
		var calib sql.NullFloat64
		dest := append([]any{&r.ID, &started, &ended, &r.Task, &r.TaskChars, &r.Model, &r.Policy,
			&r.TerminalReason, &r.Error, &r.Turns, &r.Calls, &r.InputTokens, &r.OutputTokens,
			&r.ReportedCalls, &r.EstViewTokens}, r.RunLinks.dest()...)
		if err := scan(ctx, rows, append(dest, &calib, &r.FinalReply, &r.StartedBy)...); err != nil {
			return nil, err
		}
		if calib.Valid {
			r.Calibration = &calib.Float64
		}
		r.StartedAt = parseTS(started)
		if ended != "" {
			r.EndedAt = parseTS(ended)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RowInfo describes a ledger row without its full content.
type RowInfo struct {
	ID       string
	Seq      int
	Msg      int
	Step     int
	Role     string
	Kind     string
	ToolName string
	CallID   string
	Tokens   int
	Chars    int    // length of the full text in characters
	Preview  string // the first characters of the text
	IsError  bool   // a tool_result marked as an error
	// Args is the tool input of a tool_use row as compact JSON, clipped.
	Args      string
	CreatedAt time.Time
	// Origin is the source run's row id for a row copied into a fork.
	Origin string
	// Edit marks a row a fork's context edit changed or inserted (see
	// ledger.Row.Edit).
	Edit string
}

// RunRows returns up to limit rows of a run in Seq order, each with a preview
// of previewChars characters. truncated reports that the run has more rows.
func (s *DB) RunRows(ctx context.Context, runID string, previewChars, limit int) ([]RowInfo, bool, error) {
	return runRows(ctx, s.db, runID, previewChars, limit)
}

func runRows(ctx context.Context, q querier, runID string, previewChars, limit int) (out []RowInfo, truncated bool, err error) {
	if previewChars <= 0 {
		previewChars = 200
	}
	if limit <= 0 {
		limit = 10000
	}
	rows, err := q.QueryContext(ctx, `
		SELECT id, seq, msg, step, role, kind, tool_name, call_id, tokens, length(text), substr(text, 1, ?),
			CASE WHEN kind = 'tool_result' THEN COALESCE(json_extract(block_json, '$.is_error'), 0) ELSE 0 END,
			CASE WHEN kind = 'tool_use' THEN substr(COALESCE(json_extract(block_json, '$.input'), ''), 1, 600) ELSE '' END,
			created_at, origin, edit
		FROM rows WHERE run_id = ? ORDER BY seq LIMIT ?`, previewChars, runID, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var r RowInfo
		var isErr any
		var created string
		if err := scan(ctx, rows, &r.ID, &r.Seq, &r.Msg, &r.Step, &r.Role, &r.Kind, &r.ToolName, &r.CallID, &r.Tokens,
			&r.Chars, &r.Preview, &isErr, &r.Args, &created, &r.Origin, &r.Edit); err != nil {
			return nil, false, err
		}
		r.IsError = truthy(isErr)
		r.CreatedAt = parseTS(created)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		out, truncated = out[:limit], true
	}
	return out, truncated, nil
}

func truthy(v any) bool {
	switch x := v.(type) {
	case int64:
		return x != 0
	case bool:
		return x
	case string:
		return x == "1" || x == "true"
	}
	return false
}

// RunCalls returns up to limit calls of a run in step order, with their view
// items. truncated reports that the run has more calls.
func (s *DB) RunCalls(ctx context.Context, runID string, limit int) ([]Call, bool, error) {
	return runCalls(ctx, s.db, runID, limit)
}

// runCalls loads calls in step order; limit 0 means 2000 and a negative limit
// means all of them.
func runCalls(ctx context.Context, q querier, runID string, limit int) ([]Call, bool, error) {
	return queryCalls(ctx, q, runID, limit, "")
}

// queryCalls reads calls of a run; and, if not empty, is an extra condition
// with its arguments after the run id.
func queryCalls(ctx context.Context, q querier, runID string, limit int, and string, args ...any) ([]Call, bool, error) {
	if limit == 0 {
		limit = 2000
	}
	sqlLimit := limit + 1
	if limit < 0 {
		sqlLimit = -1 // SQLite: no limit
	}
	rows, err := q.QueryContext(ctx, `SELECT step, started_at, latency_ms, input_tokens, output_tokens, cached_tokens,
		est_view_tokens, est_full_tokens, view_json, stop_reason, error, policy_error, est_overhead_tokens, calibration
		FROM calls WHERE run_id = ? `+and+` ORDER BY step LIMIT ?`, append(append([]any{runID}, args...), sqlLimit)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []Call
	for rows.Next() {
		c := Call{RunID: runID}
		var started, view string
		var latency int64
		var in, outT, cached sql.NullInt64
		var calib sql.NullFloat64
		if err := scan(ctx, rows, &c.Step, &started, &latency, &in, &outT, &cached, &c.EstViewTokens, &c.EstFullTokens,
			&view, &c.StopReason, &c.Error, &c.PolicyError, &c.EstOverheadTokens, &calib); err != nil {
			return nil, false, err
		}
		if calib.Valid {
			c.Calibration = &calib.Float64
		}
		c.StartedAt, c.Latency = parseTS(started), time.Duration(latency)*time.Millisecond
		c.InputTokens, c.OutputTokens, c.CachedTokens = intPtr(in), intPtr(outT), intPtr(cached)
		if err := json.Unmarshal([]byte(view), &c.View); err != nil {
			return nil, false, fmt.Errorf("store: call %d view: %w", c.Step, err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if limit >= 0 && len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// StepDecision is a policy decision with the step it was made for.
type StepDecision struct {
	Step int
	policy.Decision
}

// RunDecisions returns up to limit decisions of a run ordered by step and
// row. Each replacement text is clipped to textChars characters (0 drops it).
func (s *DB) RunDecisions(ctx context.Context, runID string, textChars, limit int) ([]StepDecision, bool, error) {
	return runDecisions(ctx, s.db, runID, textChars, limit)
}

func runDecisions(ctx context.Context, q querier, runID string, textChars, limit int) ([]StepDecision, bool, error) {
	if limit <= 0 {
		limit = 50000
	}
	rows, err := q.QueryContext(ctx, `SELECT step, row_id, state, substr(reason, 1, 500), substr(text, 1, ?)
		FROM decisions WHERE run_id = ? ORDER BY step, row_id LIMIT ?`, textChars, runID, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []StepDecision
	for rows.Next() {
		var d StepDecision
		var state string
		if err := scan(ctx, rows, &d.Step, &d.RowID, &state, &d.Reason, &d.Text); err != nil {
			return nil, false, err
		}
		d.State = ledger.State(state)
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// RowContent is one row in full, with every decision made about it.
type RowContent struct {
	RowInfo
	// Text is the row's flattened content, clipped to the requested size.
	Text      string
	Truncated bool
	// Block is the stored content block as JSON (only when not truncated).
	Block     string
	Decisions []StepDecision
}

// GetRowContent loads one row with up to maxChars characters of its text and
// all decisions about it. It returns ErrNotFound for an unknown row.
func (s *DB) GetRowContent(ctx context.Context, runID, rowID string, maxChars int) (RowContent, error) {
	if maxChars <= 0 {
		maxChars = 1 << 20
	}
	var rc RowContent
	var isErr any
	var created string
	err := scan(ctx, s.db.QueryRowContext(ctx, `
		SELECT id, seq, msg, step, role, kind, tool_name, call_id, tokens, length(text), substr(text, 1, ?),
			CASE WHEN kind = 'tool_result' THEN COALESCE(json_extract(block_json, '$.is_error'), 0) ELSE 0 END,
			CASE WHEN length(block_json) <= ? THEN block_json ELSE '' END,
			created_at
		FROM rows WHERE run_id = ? AND id = ?`, maxChars, maxChars, runID, rowID),
		&rc.ID, &rc.Seq, &rc.Msg, &rc.Step, &rc.Role, &rc.Kind, &rc.ToolName, &rc.CallID, &rc.Tokens,
		&rc.Chars, &rc.Text, &isErr, &rc.Block, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return RowContent{}, ErrNotFound
	}
	if err != nil {
		return RowContent{}, err
	}
	rc.IsError = truthy(isErr)
	rc.CreatedAt = parseTS(created)
	rc.Truncated = rc.Chars > maxChars
	rows, err := s.db.QueryContext(ctx, `SELECT step, row_id, state, reason, substr(text, 1, ?)
		FROM decisions WHERE run_id = ? AND row_id = ? ORDER BY step`, maxChars, runID, rowID)
	if err != nil {
		return RowContent{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var d StepDecision
		var state string
		if err := scan(ctx, rows, &d.Step, &d.RowID, &state, &d.Reason, &d.Text); err != nil {
			return RowContent{}, err
		}
		d.State = ledger.State(state)
		rc.Decisions = append(rc.Decisions, d)
	}
	sort.SliceStable(rc.Decisions, func(i, j int) bool { return rc.Decisions[i].Step < rc.Decisions[j].Step })
	return rc, rows.Err()
}

// RunVersion is a cheap fingerprint of a run's progress: it changes whenever
// a row, call or decision is added or the run ends. ended reports whether the
// run has finished. It returns ErrNotFound for an unknown run.
func (s *DB) RunVersion(ctx context.Context, runID string) (version string, ended bool, err error) {
	return runVersion(ctx, s.db, runID)
}

func runVersion(ctx context.Context, q querier, runID string) (version string, ended bool, err error) {
	var endedAt string
	var nRows, nCalls, nDecisions int
	err = scan(ctx, q.QueryRowContext(ctx, `SELECT COALESCE(ended_at,''),
		(SELECT count(*) FROM rows WHERE run_id = ?1),
		(SELECT count(*) FROM calls WHERE run_id = ?1),
		(SELECT count(*) FROM decisions WHERE run_id = ?1)
		FROM runs WHERE id = ?1`, runID), &endedAt, &nRows, &nCalls, &nDecisions)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, ErrNotFound
	}
	if err != nil {
		return "", false, err
	}
	return fmt.Sprintf("%d.%d.%d.%s", nRows, nCalls, nDecisions, endedAt), endedAt != "", nil
}

// FindRun loads one run, returning ErrNotFound when it does not exist.
func (s *DB) FindRun(ctx context.Context, id string) (Run, error) {
	runs, err := s.queryRuns(ctx, `WHERE id = ?`, id)
	if err != nil {
		return Run{}, err
	}
	if len(runs) == 0 {
		return Run{}, ErrNotFound
	}
	return runs[0], nil
}

// DetailLimits bounds what GetRunDetail loads.
type DetailLimits struct {
	PreviewChars int // characters of each row's text
	MaxRows      int
	MaxCalls     int
	MaxDecisions int
}

// RunDetail is everything about one run except full row content.
type RunDetail struct {
	Run                Run
	Version            string
	Ended              bool
	Rows               []RowInfo
	RowsTruncated      bool
	Calls              []Call
	CallsTruncated     bool
	Decisions          []StepDecision // without replacement text
	DecisionsTruncated bool
	// Calibration is the run's latest calibration (see LatestCalibration);
	// nil when no call reported usage.
	Calibration *Calibration
}

// GetRunDetail loads a run, its rows (previews only), calls and decisions in
// one read transaction, so the parts agree even while a writer is appending:
// every call's view names rows that are in Rows (unless Rows was truncated).
// It returns ErrNotFound for an unknown run.
func (s *DB) GetRunDetail(ctx context.Context, runID string, lim DetailLimits) (RunDetail, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RunDetail{}, err
	}
	defer tx.Rollback() // read only: nothing to commit
	var d RunDetail
	if d.Version, d.Ended, err = runVersion(ctx, tx, runID); err != nil {
		return RunDetail{}, err
	}
	runs, err := queryRuns(ctx, tx, `WHERE id = ?`, runID)
	if err != nil {
		return RunDetail{}, err
	}
	if len(runs) == 0 {
		return RunDetail{}, ErrNotFound
	}
	d.Run = runs[0]
	if d.Rows, d.RowsTruncated, err = runRows(ctx, tx, runID, lim.PreviewChars, lim.MaxRows); err != nil {
		return RunDetail{}, err
	}
	if d.Calls, d.CallsTruncated, err = runCalls(ctx, tx, runID, lim.MaxCalls); err != nil {
		return RunDetail{}, err
	}
	if d.Decisions, d.DecisionsTruncated, err = runDecisions(ctx, tx, runID, 0, lim.MaxDecisions); err != nil {
		return RunDetail{}, err
	}
	if c, ok, err := latestCalibration(ctx, tx, runID); err != nil {
		return RunDetail{}, err
	} else if ok {
		d.Calibration = &c
	}
	return d, nil
}

// Calibration is a run's calibration factor and the call it came from.
type Calibration struct {
	Step   int
	Factor float64
}

// LatestCalibration returns the calibration of the run's last call that
// reported usage. ok is false when no call did (or the run is unknown).
// Calls without reported usage, common with local servers, can be shown
// calibrated with this factor.
func (s *DB) LatestCalibration(ctx context.Context, runID string) (c Calibration, ok bool, err error) {
	return latestCalibration(ctx, s.db, runID)
}

func latestCalibration(ctx context.Context, q querier, runID string) (Calibration, bool, error) {
	var c Calibration
	err := scan(ctx, q.QueryRowContext(ctx, `SELECT step, calibration FROM calls WHERE run_id = ? AND calibration IS NOT NULL
		ORDER BY step DESC LIMIT 1`, runID), &c.Step, &c.Factor)
	if errors.Is(err, sql.ErrNoRows) {
		return Calibration{}, false, nil
	}
	return c, err == nil, err
}

// RowsAtStep loads the rows a run recorded for one step (the reply to that
// model request and the tool results after it), in Seq order.
func (s *DB) RowsAtStep(ctx context.Context, runID string, step int) ([]ledger.Row, error) {
	return queryLedgerRows(ctx, s.db, runID, `AND step = ?`, step)
}

// CallAt returns one call of a run, or ErrNotFound.
func (s *DB) CallAt(ctx context.Context, runID string, step int) (Call, error) {
	calls, _, err := queryCalls(ctx, s.db, runID, 1, "AND step = ?", step)
	if err != nil {
		return Call{}, err
	}
	if len(calls) == 0 {
		return Call{}, fmt.Errorf("store: run %q has no call %d: %w", runID, step, ErrNotFound)
	}
	return calls[0], nil
}
