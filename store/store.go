// Package store is the SQLite persistence for runs, ledger rows, model calls
// and policy decisions. It uses the pure-Go modernc.org/sqlite driver (no CGO).
// The schema is created on Open and is meant to be read directly with the
// sqlite3 CLI.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Autumn-27/norma/llm"
	_ "modernc.org/sqlite"

	"github.com/andycop/agent-framework/ledger"
	"github.com/andycop/agent-framework/policy"
)

// DB is an open store.
type DB struct {
	db  *sql.DB
	web *webDesk // the fetches of websites in hand (web.go)
	box *boxDesk // the commands in hand (box.go)
}

var _ ledger.Store = (*DB)(nil)

// pragmas are applied by the driver to every new connection, so they hold
// even if database/sql replaces the connection.
const pragmas = "_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"

// Open opens (creating if needed) the SQLite database at path and brings its
// schema to SchemaVersion, upgrading an older database in place (see
// migrate). Use ":memory:" for a throwaway database. The database holds full
// prompts and file contents, so on Unix the file is created, or narrowed, to
// mode 0600; SQLite gives its -wal and -shm files the same mode as the
// database. On Windows file modes only control the read-only attribute, so
// the file is protected by the ACL it inherits from its directory instead.
//
// A plain path is passed to SQLite as an ordinary file name, not a URI, so
// Windows forms (C:\dir\af.db), spaces and "#" are safe. The one special
// character is "?": the driver cuts a plain path at the first "?" and reads the
// rest as parameters. To name a file whose path contains "?" (or a Windows
// \\?\ long path), pass a "file:" URI with the "?" written as %3F; Open
// leaves the mode of a file named by URI alone.
func Open(path string) (*DB, error) {
	file, _, _ := strings.Cut(path, "?")
	if file != "" && file != ":memory:" && !strings.HasPrefix(path, "file:") {
		if err := restrictFile(file); err != nil {
			return nil, fmt.Errorf("store: %w", err)
		}
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	db, err := sql.Open("sqlite", path+sep+pragmas)
	if err != nil {
		return nil, err
	}
	// One connection: keeps ":memory:" databases coherent and avoids writer
	// contention; this is a bench tool, not a server.
	db.SetMaxOpenConns(1)
	if err := migrate(context.Background(), db); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: schema: %w", err)
	}
	return &DB{db: db, web: newWebDesk(), box: newBoxDesk()}, nil
}

// restrictFile creates path with mode 0600 if it does not exist, and sets an
// existing file to 0600.
func restrictFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	// fchmod, not chmod by path: the job sandbox refuses the latter.
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Close stops the fetches of websites and the commands in hand and closes the
// database.
func (s *DB) Close() error {
	if s.web.owner == s {
		s.web.close()
	}
	if s.box.owner == s {
		s.box.close()
	}
	return s.db.Close()
}

const timeFmt = time.RFC3339Nano

func ts(t time.Time) string { return t.UTC().Format(timeFmt) }

func parseTS(s string) time.Time {
	t, _ := time.Parse(timeFmt, s)
	return t
}

// Run is one recorded agent run.
type Run struct {
	ID             string
	StartedAt      time.Time
	EndedAt        time.Time // zero while running
	Task           string
	Model          string
	Policy         string
	TokenCounter   string
	TerminalReason string
	Error          string
	FinalText      string
	ConfigJSON     string
	RunLinks
}

// RunLinks are the schema version 2 run columns: where a run came from (a
// fork's parent and the call it replaces), what it varied, and which
// blackboard session and role it belongs to. The zero value is a plain run.
type RunLinks struct {
	// ParentRunID is the run this one was forked from; empty for a root run.
	ParentRunID string
	// ForkStep is the call number in the parent that this run replaces: the
	// run's first model call is numbered ForkStep and it was seeded with the
	// parent's rows of earlier steps. 1 means forked at the root. 0 when not
	// a fork.
	ForkStep int
	GroupID  string
	// AxesJSON is a JSON object of the settings this run varied; "{}" when
	// none.
	AxesJSON string
	// Mode is ModeForward or ModeStep.
	Mode      string
	SessionID string
	AgentRole string
	AgentName string
	// Endpoint is the model server's host and port, never credentials.
	Endpoint string
}

// Run modes.
const (
	ModeForward = "forward" // run until the model stops or a limit is hit
	ModeStep    = "step"    // exactly one model call, tools not executed
)

// CreateRun inserts a new run. Empty AxesJSON and ConfigJSON are stored as
// "{}" and an empty Mode as ModeForward; empty ParentRunID, GroupID and
// SessionID and a zero ForkStep are stored as NULL.
func (s *DB) CreateRun(ctx context.Context, r Run) error {
	return insertRun(ctx, s.db, r)
}

// insertRun writes a run row with CreateRun's defaults.
func insertRun(ctx context.Context, x execer, r Run) error {
	if r.ConfigJSON == "" {
		r.ConfigJSON = "{}"
	}
	if r.AxesJSON == "" {
		r.AxesJSON = "{}"
	}
	if r.Mode == "" {
		r.Mode = ModeForward
	}
	_, err := x.ExecContext(ctx,
		`INSERT INTO runs (id, started_at, task, model, policy, token_counter, config_json,
			parent_run_id, fork_step, group_id, axes_json, mode, session_id, agent_role, agent_name, endpoint)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, ts(r.StartedAt), r.Task, r.Model, r.Policy, r.TokenCounter, r.ConfigJSON,
		nullStr(r.ParentRunID), nullZero(r.ForkStep), nullStr(r.GroupID), r.AxesJSON, r.Mode,
		nullStr(r.SessionID), r.AgentRole, r.AgentName, r.Endpoint)
	return err
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullZero(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

// FinishRun stores the run's outcome.
func (s *DB) FinishRun(ctx context.Context, id string, ended time.Time, reason, errText, finalText string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET ended_at=?, terminal_reason=?, error=?, final_text=? WHERE id=?`,
		ts(ended), reason, errText, finalText, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("store: no run %q", id)
	}
	return nil
}

// GetRun loads one run.
func (s *DB) GetRun(ctx context.Context, id string) (Run, error) {
	runs, err := s.queryRuns(ctx, `WHERE id = ?`, id)
	if err != nil {
		return Run{}, err
	}
	if len(runs) == 0 {
		return Run{}, fmt.Errorf("store: no run %q", id)
	}
	return runs[0], nil
}

// Runs lists runs, newest first.
func (s *DB) Runs(ctx context.Context) ([]Run, error) {
	return s.queryRuns(ctx, `ORDER BY started_at DESC`)
}

func (s *DB) queryRuns(ctx context.Context, tail string, args ...any) ([]Run, error) {
	return queryRuns(ctx, s.db, tail, args...)
}

// runLinkCols selects RunLinks in the order scanLinks reads them.
const runLinkCols = `COALESCE(parent_run_id,''), COALESCE(fork_step,0), COALESCE(group_id,''), axes_json, mode,
	COALESCE(session_id,''), agent_role, agent_name, endpoint`

func (l *RunLinks) dest() []any {
	return []any{&l.ParentRunID, &l.ForkStep, &l.GroupID, &l.AxesJSON, &l.Mode, &l.SessionID, &l.AgentRole, &l.AgentName, &l.Endpoint}
}

func queryRuns(ctx context.Context, q querier, tail string, args ...any) ([]Run, error) {
	return selectRuns(ctx, q, "task", "COALESCE(error,'')", "COALESCE(final_text,'')", "config_json", tail, args...)
}

// selectRuns is queryRuns with its long columns given as SQL.
func selectRuns(ctx context.Context, q querier, task, errText, final, config, tail string, args ...any) ([]Run, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, started_at, COALESCE(ended_at,''), `+task+`, model, policy, token_counter,
		COALESCE(terminal_reason,''), `+errText+`, `+final+`, `+config+`, `+runLinkCols+` FROM runs `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		var r Run
		var started, ended string
		dest := append([]any{&r.ID, &started, &ended, &r.Task, &r.Model, &r.Policy, &r.TokenCounter,
			&r.TerminalReason, &r.Error, &r.FinalText, &r.ConfigJSON}, r.RunLinks.dest()...)
		if err := scan(ctx, rows, dest...); err != nil {
			return nil, err
		}
		r.StartedAt = parseTS(started)
		if ended != "" {
			r.EndedAt = parseTS(ended)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// AppendRows inserts ledger rows. Rows are never updated.
func (s *DB) AppendRows(ctx context.Context, rows ...ledger.Row) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO rows
		(run_id, id, seq, msg, step, role, kind, tool_name, call_id, tokens, text, block_json, created_at, origin, edit)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, r := range rows {
		blk, err := ledger.MarshalBlock(r.Block)
		if err != nil {
			return fmt.Errorf("store: row %s: %w", r.ID, err)
		}
		if _, err := stmt.ExecContext(ctx, r.RunID, r.ID, r.Seq, r.Msg, r.Step, string(r.Role), string(r.Kind),
			r.ToolName, r.CallID, r.Tokens, r.Text(), blk, ts(r.CreatedAt), r.Origin, r.Edit); err != nil {
			return fmt.Errorf("store: row %s: %w", r.ID, err)
		}
	}
	return tx.Commit()
}

// Rows loads a run's ledger in Seq order.
func (s *DB) Rows(ctx context.Context, runID string) ([]ledger.Row, error) {
	return queryLedgerRows(ctx, s.db, runID, "")
}

// queryLedgerRows loads a run's rows in Seq order; and is an extra condition
// starting with AND, or empty.
func queryLedgerRows(ctx context.Context, q querier, runID, and string, args ...any) ([]ledger.Row, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, seq, msg, step, role, kind, tool_name, call_id, tokens, block_json, created_at, origin, edit
		FROM rows WHERE run_id = ? `+and+` ORDER BY seq`, append([]any{runID}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ledger.Row
	for rows.Next() {
		r := ledger.Row{RunID: runID}
		var role, kind, blk, created string
		if err := scan(ctx, rows, &r.ID, &r.Seq, &r.Msg, &r.Step, &role, &kind, &r.ToolName, &r.CallID, &r.Tokens, &blk, &created, &r.Origin, &r.Edit); err != nil {
			return nil, err
		}
		r.Role, r.Kind, r.CreatedAt = llm.Role(role), ledger.Kind(kind), parseTS(created)
		if r.Block, err = ledger.UnmarshalBlock(blk); err != nil {
			return nil, fmt.Errorf("store: row %s: %w", r.ID, err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Call is one model request.
type Call struct {
	RunID     string
	Step      int
	StartedAt time.Time
	Latency   time.Duration
	// Reported token counts; nil when the provider did not report usage.
	InputTokens   *int
	OutputTokens  *int
	CachedTokens  *int
	EstViewTokens int
	EstFullTokens int
	View          []policy.ViewItem
	StopReason    string
	Error         string
	PolicyError   string
	// EstOverheadTokens estimates what the request carried outside the
	// ledger rows (system prompt plus tool definitions).
	EstOverheadTokens int
	// Calibration is reported input tokens divided by (EstViewTokens +
	// EstOverheadTokens); nil when usage was not reported.
	Calibration *float64
}

// RecordCall inserts one call.
func (s *DB) RecordCall(ctx context.Context, c Call) error {
	view, err := json.Marshal(c.View)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO calls
		(run_id, step, started_at, latency_ms, input_tokens, output_tokens, cached_tokens,
		 est_view_tokens, est_full_tokens, view_json, stop_reason, error, policy_error, est_overhead_tokens, calibration)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		c.RunID, c.Step, ts(c.StartedAt), c.Latency.Milliseconds(), nullInt(c.InputTokens), nullInt(c.OutputTokens),
		nullInt(c.CachedTokens), c.EstViewTokens, c.EstFullTokens, string(view), c.StopReason, c.Error, c.PolicyError,
		c.EstOverheadTokens, nullFloat(c.Calibration))
	return err
}

func nullFloat(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// Calls loads a run's calls in step order.
func (s *DB) Calls(ctx context.Context, runID string) ([]Call, error) {
	calls, _, err := runCalls(ctx, s.db, runID, -1)
	return calls, err
}

func intPtr(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int64)
	return &v
}

// RecordDecisions stores the decisions a policy made for one step.
func (s *DB) RecordDecisions(ctx context.Context, runID string, step int, ds []policy.Decision) error {
	if len(ds) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, d := range ds {
		if _, err := tx.ExecContext(ctx, `INSERT INTO decisions (run_id, step, row_id, state, reason, text) VALUES (?,?,?,?,?,?)`,
			runID, step, d.RowID, string(d.State), d.Reason, d.Text); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Decisions loads the decisions recorded for one step.
func (s *DB) Decisions(ctx context.Context, runID string, step int) ([]policy.Decision, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT row_id, state, reason, text FROM decisions WHERE run_id = ? AND step = ? ORDER BY row_id`, runID, step)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []policy.Decision
	for rows.Next() {
		var d policy.Decision
		var state string
		if err := scan(ctx, rows, &d.RowID, &state, &d.Reason, &d.Text); err != nil {
			return nil, err
		}
		d.State = ledger.State(state)
		out = append(out, d)
	}
	return out, rows.Err()
}

// MergeRunConfig sets keys in a run's config_json, keeping the others. It is
// for facts known only after a run has started (a fork's view check, say).
func (s *DB) MergeRunConfig(ctx context.Context, runID string, kv map[string]any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var raw string
	if err := scan(ctx, tx.QueryRowContext(ctx, `SELECT config_json FROM runs WHERE id = ?`, runID), &raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: no run %q: %w", runID, ErrNotFound)
		}
		return err
	}
	conf := map[string]json.RawMessage{}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &conf); err != nil {
			return fmt.Errorf("store: run %s config_json: %w", runID, err)
		}
	}
	for k, v := range kv {
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("store: config key %s: %w", k, err)
		}
		conf[k] = b
	}
	out, err := json.Marshal(conf)
	if err != nil {
		return err
	}
	if len(out) > MaxRunConfig {
		return fmt.Errorf("store: run %s config would be %d bytes, at most %d", runID, len(out), MaxRunConfig)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET config_json = ? WHERE id = ?`, string(out), runID); err != nil {
		return err
	}
	return tx.Commit()
}
