package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// SchemaVersion is the schema this package reads and writes. It is stored in
// the database's PRAGMA user_version. Version 1 is the original, unversioned
// schema (user_version 0): runs, rows, calls and decisions.
const SchemaVersion = 15

// ErrSchemaTooOld is returned by OpenReadOnly for a database that has not
// been upgraded to SchemaVersion. Open (read-write) upgrades it in place.
var ErrSchemaTooOld = errors.New("store: database schema is older than this program")

// schemaV1 is the original schema. A fresh database gets it first and then
// every migration step, so new and upgraded databases are identical.
const schemaV1 = `
CREATE TABLE IF NOT EXISTS runs (
	id              TEXT PRIMARY KEY,
	started_at      TEXT NOT NULL,
	ended_at        TEXT,
	task            TEXT NOT NULL,
	model           TEXT NOT NULL,
	policy          TEXT NOT NULL,
	token_counter   TEXT NOT NULL,
	terminal_reason TEXT,
	error           TEXT,
	final_text      TEXT,
	config_json     TEXT NOT NULL DEFAULT '{}'
);

CREATE TABLE IF NOT EXISTS rows (
	run_id     TEXT NOT NULL REFERENCES runs(id),
	id         TEXT NOT NULL,
	seq        INTEGER NOT NULL,
	msg        INTEGER NOT NULL,
	step       INTEGER NOT NULL,
	role       TEXT NOT NULL,
	kind       TEXT NOT NULL,
	tool_name  TEXT NOT NULL DEFAULT '',
	call_id    TEXT NOT NULL DEFAULT '',
	tokens     INTEGER NOT NULL,
	text       TEXT NOT NULL,
	block_json TEXT NOT NULL,
	created_at TEXT NOT NULL,
	PRIMARY KEY (run_id, id),
	UNIQUE (run_id, seq)
);

CREATE TABLE IF NOT EXISTS calls (
	run_id          TEXT NOT NULL REFERENCES runs(id),
	step            INTEGER NOT NULL,
	started_at      TEXT NOT NULL,
	latency_ms      INTEGER NOT NULL,
	input_tokens    INTEGER,
	output_tokens   INTEGER,
	cached_tokens   INTEGER,
	est_view_tokens INTEGER NOT NULL,
	est_full_tokens INTEGER NOT NULL,
	view_json       TEXT NOT NULL,
	stop_reason     TEXT NOT NULL DEFAULT '',
	error           TEXT NOT NULL DEFAULT '',
	policy_error    TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (run_id, step)
);

CREATE TABLE IF NOT EXISTS decisions (
	run_id TEXT NOT NULL REFERENCES runs(id),
	step   INTEGER NOT NULL,
	row_id TEXT NOT NULL,
	state  TEXT NOT NULL,
	reason TEXT NOT NULL DEFAULT '',
	text   TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (run_id, step, row_id)
);
`

// migrateV1toV2 adds forks, groups, aux calls, token accounting columns and
// the (empty) blackboard tables. Every added column is nullable or has a
// default, so existing rows stay valid.
const migrateV1toV2 = `
ALTER TABLE runs ADD COLUMN parent_run_id TEXT;
ALTER TABLE runs ADD COLUMN fork_step INTEGER;
ALTER TABLE runs ADD COLUMN group_id TEXT;
ALTER TABLE runs ADD COLUMN axes_json TEXT NOT NULL DEFAULT '{}';
ALTER TABLE runs ADD COLUMN mode TEXT NOT NULL DEFAULT 'forward';
ALTER TABLE runs ADD COLUMN session_id TEXT;
ALTER TABLE runs ADD COLUMN agent_role TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN agent_name TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN endpoint TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS runs_parent ON runs(parent_run_id);
CREATE INDEX IF NOT EXISTS runs_group ON runs(group_id);
CREATE INDEX IF NOT EXISTS runs_session ON runs(session_id);

ALTER TABLE rows ADD COLUMN origin TEXT NOT NULL DEFAULT '';

ALTER TABLE calls ADD COLUMN est_overhead_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE calls ADD COLUMN calibration REAL;

CREATE TABLE IF NOT EXISTS aux_calls (
	run_id        TEXT NOT NULL REFERENCES runs(id),
	seq           INTEGER NOT NULL,
	step          INTEGER NOT NULL,
	purpose       TEXT NOT NULL DEFAULT '',
	model         TEXT NOT NULL DEFAULT '',
	started_at    TEXT NOT NULL,
	latency_ms    INTEGER NOT NULL,
	input_tokens  INTEGER,
	output_tokens INTEGER,
	error         TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (run_id, seq)
);

CREATE TABLE IF NOT EXISTS groups (
	id            TEXT PRIMARY KEY,
	created_at    TEXT NOT NULL,
	label         TEXT NOT NULL DEFAULT '',
	parent_run_id TEXT,
	fork_step     INTEGER,
	spec_json     TEXT NOT NULL DEFAULT '{}'
);

CREATE TABLE IF NOT EXISTS sessions (
	id                TEXT PRIMARY KEY,
	goal              TEXT NOT NULL,
	config_json       TEXT NOT NULL DEFAULT '{}',
	started_at        TEXT NOT NULL,
	ended_at          TEXT,
	outcome           TEXT NOT NULL DEFAULT '',
	parent_session_id TEXT,
	group_id          TEXT,
	axes_json         TEXT NOT NULL DEFAULT '{}'
);

CREATE TABLE IF NOT EXISTS tasks (
	session_id     TEXT NOT NULL REFERENCES sessions(id),
	id             TEXT NOT NULL,
	parent_task_id TEXT,
	title          TEXT NOT NULL,
	detail         TEXT NOT NULL DEFAULT '',
	status         TEXT NOT NULL DEFAULT 'open',
	created_by     TEXT NOT NULL DEFAULT '',
	claimed_by     TEXT NOT NULL DEFAULT '',
	created_at     TEXT NOT NULL,
	claimed_at     TEXT,
	done_at        TEXT,
	result         TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (session_id, id)
);

CREATE TABLE IF NOT EXISTS findings (
	session_id TEXT NOT NULL REFERENCES sessions(id),
	id         TEXT NOT NULL,
	task_id    TEXT,
	author     TEXT NOT NULL DEFAULT '',
	text       TEXT NOT NULL,
	created_at TEXT NOT NULL,
	refs_json  TEXT NOT NULL DEFAULT '[]',
	PRIMARY KEY (session_id, id)
);

CREATE TABLE IF NOT EXISTS events (
	seq        INTEGER PRIMARY KEY AUTOINCREMENT,
	at         TEXT NOT NULL,
	session_id TEXT,
	run_id     TEXT,
	agent      TEXT NOT NULL DEFAULT '',
	type       TEXT NOT NULL,
	data_json  TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS events_session ON events(session_id, seq);
`

// migrations[v] upgrades a database from user_version v to v+1. User version
// 0 covers both an empty file and a version 1 database (the original schema
// never set user_version); step 0 is idempotent for both.
var migrations = []string{
	0:  schemaV1,
	1:  migrateV1toV2,
	2:  migrateV2toV3,
	3:  migrateV3toV4,
	4:  migrateV4toV5,
	5:  migrateV5toV6,
	6:  migrateV6toV7,
	7:  migrateV7toV8,
	8:  migrateV8toV9,
	9:  migrateV9toV10,
	10: migrateV10toV11,
	11: migrateV11toV12,
	12: migrateV12toV13,
	13: migrateV13toV14,
	14: migrateV14toV15,
}

// migrateV14toV15 keeps the headline of a finding, and which findings a task,
// its result and a version of a report rest on (uses.go). What was made before
// has none: "" is "not said", apart from an empty list.
const migrateV14toV15 = `
ALTER TABLE findings ADD COLUMN headline TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN uses_json TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN used_json TEXT NOT NULL DEFAULT '';
ALTER TABLE session_reports ADD COLUMN uses_json TEXT NOT NULL DEFAULT '';
`

// migrateV13toV14 keeps the parts of a request for a website (siteask.go)
// apart: why it is wanted and what points to it. A request made before has
// neither; its reason stays in its context.
const migrateV13toV14 = `
ALTER TABLE board_decisions ADD COLUMN why TEXT NOT NULL DEFAULT '';
ALTER TABLE board_decisions ADD COLUMN evidence TEXT NOT NULL DEFAULT '';
`

// migrateV12toV13 keeps what af serve refused and what was changed in its
// settings through it (refusals.go). Only the server writes either table.
const migrateV12toV13 = `
CREATE TABLE IF NOT EXISTS refusals (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	at         TEXT NOT NULL,
	kind       TEXT NOT NULL,
	job        TEXT NOT NULL DEFAULT '',
	job_kind   TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL DEFAULT '',
	goal       INTEGER NOT NULL DEFAULT 0,
	run_id     TEXT NOT NULL DEFAULT '',
	agent      TEXT NOT NULL DEFAULT '',
	method     TEXT NOT NULL DEFAULT '',
	reason     TEXT NOT NULL DEFAULT '',
	count      INTEGER NOT NULL DEFAULT 1
);
CREATE INDEX IF NOT EXISTS refusals_session ON refusals(session_id, id);

CREATE TABLE IF NOT EXISTS settings_changes (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	at           TEXT NOT NULL,
	made_by      TEXT NOT NULL,
	changes_json TEXT NOT NULL
);
`

// migrateV11toV12 records what a task may spend and spends: the share of
// the work budget one attempt gets (calls), what has been set aside for the
// task over its attempts (calls_allocated), the model calls its worker runs
// made (calls_used), and the part of the session's folder it is confined to
// (scope). An existing task has no share recorded (0).
const migrateV11toV12 = `
ALTER TABLE tasks ADD COLUMN calls INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN calls_allocated INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN calls_used INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN scope TEXT NOT NULL DEFAULT '';
`

// migrateV10toV11 adds the planner's living report: every version of the
// report of each goal of a session, append only (reports.go).
const migrateV10toV11 = `
CREATE TABLE IF NOT EXISTS session_reports (
	session_id TEXT NOT NULL,
	goal       INTEGER NOT NULL,
	version    INTEGER NOT NULL,
	text       TEXT NOT NULL,
	run_id     TEXT NOT NULL DEFAULT '',
	wake       INTEGER NOT NULL DEFAULT 0,
	closing    INTEGER NOT NULL DEFAULT 0,
	at         TEXT NOT NULL,
	PRIMARY KEY (session_id, goal, version)
);
`

// migrateV9toV10 adds seeded copies: a draft that starts with a snapshot
// of another session's board (seeds.go). Findings and tasks gain the
// session they were made in (origin, empty for the session's own), and
// session_seeds records where a seeded copy came from and the fork point.
const migrateV9toV10 = `
ALTER TABLE findings ADD COLUMN origin TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN origin TEXT NOT NULL DEFAULT '';
CREATE TABLE IF NOT EXISTS session_seeds (
	session_id    TEXT PRIMARY KEY,
	source        TEXT NOT NULL,
	source_seq    INTEGER NOT NULL,
	at            TEXT NOT NULL,
	findings      INTEGER NOT NULL DEFAULT 0,
	tasks         INTEGER NOT NULL DEFAULT 0,
	goals_json    TEXT NOT NULL DEFAULT '[]',
	set_by        TEXT NOT NULL DEFAULT '',
	person_said   TEXT NOT NULL DEFAULT '',
	task_floor    INTEGER NOT NULL DEFAULT 0,
	finding_floor INTEGER NOT NULL DEFAULT 0
);
`

// migrateV8toV9 adds a session's ordered goals (goal 1 is the goal it was
// created with; follow-on goals are added later and run one at a time on
// the same board) and the goal each task was added under. Every existing
// session gets its goal as goal 1, ended as the session ended.
const migrateV8toV9 = `
CREATE TABLE IF NOT EXISTS session_goals (
	session_id  TEXT NOT NULL,
	n           INTEGER NOT NULL,
	goal        TEXT NOT NULL,
	added_by    TEXT NOT NULL DEFAULT '',
	person_said TEXT NOT NULL DEFAULT '',
	added_at    TEXT NOT NULL,
	started_at  TEXT,
	ended_at    TEXT,
	outcome     TEXT NOT NULL DEFAULT '',
	detail      TEXT NOT NULL DEFAULT '',
	start_seq   INTEGER NOT NULL DEFAULT 0,
	deleted_at  TEXT,
	PRIMARY KEY (session_id, n)
);
INSERT OR IGNORE INTO session_goals (session_id, n, goal, added_at, started_at, ended_at, outcome, detail)
	SELECT id, 1, goal, started_at, CASE WHEN draft = 0 THEN started_at END, ended_at, outcome,
		COALESCE((SELECT json_extract(e.data_json, '$.detail') FROM events e
			WHERE e.session_id = sessions.id AND e.type = 'session_ended' ORDER BY e.seq DESC LIMIT 1), '')
	FROM sessions;
ALTER TABLE tasks ADD COLUMN goal INTEGER NOT NULL DEFAULT 1;
`

// migrateV7toV8 records the model the provider says it served (a gateway
// alias such as opus-latest serves a dated model) next to the model asked
// for (runs.model). Empty when unknown.
const migrateV7toV8 = `
ALTER TABLE runs ADD COLUMN served_model TEXT NOT NULL DEFAULT '';
`

// migrateV6toV7 adds draft sessions (a session the chat agent prepared
// for the person to review, change and run; nothing runs until then) and
// the link from a copied session to its source, and each agent's model
// call state (agent_calls: in a call, or waiting for a call slot), kept as
// one row per agent so the viewer can show it without an event per call.
// Only added columns with defaults and a new table, so existing sessions
// read as never drafts, never copied, and with no call state.
const migrateV6toV7 = `
ALTER TABLE sessions ADD COLUMN draft INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN copied_from TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS agent_calls (
	session_id TEXT NOT NULL,
	agent      TEXT NOT NULL,
	run_id     TEXT NOT NULL DEFAULT '',
	state      TEXT NOT NULL DEFAULT '',
	since      TEXT NOT NULL,
	PRIMARY KEY (session_id, agent)
);
`

// migrateV2toV3 adds context edits for forks: a marker on rows an edit
// changed or inserted, and the edits a fork group used.
const migrateV2toV3 = `
ALTER TABLE rows ADD COLUMN edit TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS group_edits (
	group_id  TEXT NOT NULL,
	sha256    TEXT NOT NULL,
	name      TEXT NOT NULL,
	note      TEXT NOT NULL DEFAULT '',
	edit_json TEXT NOT NULL,
	PRIMARY KEY (group_id, sha256)
);
`

// migrateV3toV4 adds the foundations for held features (docs/foundations.md):
// what each run had and where it came from (run_components, the same shape
// for tools and policies), the run's scope (run_scope), the approval gate's
// decisions that were not a plain allow (gate_decisions), and notes or
// verdicts attached to a run, call, task or session (assessments). Only new
// tables: no existing table or row changes. Runs recorded before it simply
// have no rows in them.
const migrateV3toV4 = `
CREATE TABLE IF NOT EXISTS run_components (
	run_id     TEXT NOT NULL REFERENCES runs(id),
	seq        INTEGER NOT NULL,
	kind       TEXT NOT NULL,
	name       TEXT NOT NULL,
	class      TEXT NOT NULL DEFAULT '',
	provenance TEXT NOT NULL,
	version    TEXT NOT NULL DEFAULT '',
	sha256     TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (run_id, seq)
);

CREATE TABLE IF NOT EXISTS run_scope (
	run_id   TEXT NOT NULL REFERENCES runs(id),
	seq      INTEGER NOT NULL,
	kind     TEXT NOT NULL,
	name     TEXT NOT NULL DEFAULT '',
	location TEXT NOT NULL,
	PRIMARY KEY (run_id, seq)
);

CREATE TABLE IF NOT EXISTS gate_decisions (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id     TEXT NOT NULL REFERENCES runs(id),
	at         TEXT NOT NULL,
	call_id    TEXT NOT NULL DEFAULT '',
	tool       TEXT NOT NULL,
	class      TEXT NOT NULL DEFAULT '',
	provenance TEXT NOT NULL DEFAULT '',
	verdict    TEXT NOT NULL,
	asked      INTEGER NOT NULL DEFAULT 0,
	reason     TEXT NOT NULL DEFAULT '',
	target     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS gate_decisions_run ON gate_decisions(run_id, id);

CREATE TABLE IF NOT EXISTS assessments (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	created_at   TEXT NOT NULL,
	subject_kind TEXT NOT NULL,
	run_id       TEXT REFERENCES runs(id),
	step         INTEGER,
	session_id   TEXT REFERENCES sessions(id),
	task_id      TEXT,
	author_kind  TEXT NOT NULL,
	author       TEXT NOT NULL DEFAULT '',
	label        TEXT NOT NULL DEFAULT '',
	body         TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS assessments_run ON assessments(run_id, id);
CREATE INDEX IF NOT EXISTS assessments_session ON assessments(session_id, id);
`

// migrateV4toV5 adds the brief and escalation (build plan track D): the
// brief recorded with each session (session_briefs: goal, success criteria,
// models, tools, scope, guardrails and escalation rules, as JSON, with who
// set it) and the "decision needed" items agents post for the person
// (board_decisions). Only new tables. Sessions recorded before it have no
// brief row and read as a brief with only their goal.
const migrateV4toV5 = `
CREATE TABLE IF NOT EXISTS session_briefs (
	session_id TEXT PRIMARY KEY REFERENCES sessions(id),
	created_at TEXT NOT NULL,
	set_by     TEXT NOT NULL DEFAULT '',
	brief_json TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS board_decisions (
	session_id     TEXT NOT NULL REFERENCES sessions(id),
	id             TEXT NOT NULL,
	task_id        TEXT,
	kind           TEXT NOT NULL,
	asked_by       TEXT NOT NULL DEFAULT '',
	run_id         TEXT NOT NULL DEFAULT '',
	question       TEXT NOT NULL,
	options_json   TEXT NOT NULL,
	default_option TEXT NOT NULL,
	fail_option    TEXT NOT NULL DEFAULT '',
	context        TEXT NOT NULL DEFAULT '',
	created_at     TEXT NOT NULL,
	wait_until     TEXT NOT NULL,
	status         TEXT NOT NULL DEFAULT 'pending',
	answer         TEXT NOT NULL DEFAULT '',
	note           TEXT NOT NULL DEFAULT '',
	answered_by    TEXT NOT NULL DEFAULT '',
	answered_at    TEXT,
	PRIMARY KEY (session_id, id)
);
CREATE INDEX IF NOT EXISTS board_decisions_pending ON board_decisions(session_id, status);
`

// migrateV5toV6 adds task invalidation and finding retraction (the board
// as shared facts): a task the planner invalidated keeps why and which wake
// did it, and links to the task that replaces it (both ways); a retracted
// finding keeps its text, marked with when, why and by whom. Only added
// columns with defaults, so existing rows read as never invalidated and
// never retracted.
const migrateV5toV6 = `
ALTER TABLE tasks ADD COLUMN replaces TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN replaced_by TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN invalid_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN invalid_by TEXT NOT NULL DEFAULT '';

ALTER TABLE findings ADD COLUMN retracted_at TEXT;
ALTER TABLE findings ADD COLUMN retract_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE findings ADD COLUMN retracted_by TEXT NOT NULL DEFAULT '';
`

// migrate brings db to SchemaVersion. All steps run in one IMMEDIATE
// transaction, so a failure leaves the database as it was and two processes
// opening the same old file cannot both upgrade it: the second waits for the
// write lock, then sees the new version and does nothing.
func migrate(ctx context.Context, db *sql.DB) (err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	v, err := userVersion(ctx, conn)
	if err != nil {
		return err
	}
	if v == SchemaVersion {
		return nil
	}
	if v > SchemaVersion {
		return newerErr(v)
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	if v, err = userVersion(ctx, conn); err != nil { // re-read under the lock
		return err
	}
	if v > SchemaVersion {
		return newerErr(v)
	}
	for ; v < SchemaVersion; v++ {
		if _, err := conn.ExecContext(ctx, migrations[v]); err != nil {
			return fmt.Errorf("upgrade from version %d: %w", max(v, 1), err)
		}
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion)); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}

func userVersion(ctx context.Context, q querier) (int, error) {
	var v int
	err := scan(ctx, q.QueryRowContext(ctx, "PRAGMA user_version"), &v)
	return v, err
}

func newerErr(v int) error {
	return fmt.Errorf("database schema version %d is newer than this program understands (%d)", v, SchemaVersion)
}

// checkReadable reports whether a database opened read-only can be read with
// this package's queries. It never writes, so an old database is refused with
// ErrSchemaTooOld rather than upgraded.
func checkReadable(ctx context.Context, q querier) error {
	v, err := userVersion(ctx, q)
	if err != nil {
		return err
	}
	switch {
	case v == SchemaVersion:
		return nil
	case v > SchemaVersion:
		return fmt.Errorf("store: %w", newerErr(v))
	}
	var tables int
	if err := scan(ctx, q.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'runs'`), &tables); err != nil {
		return err
	}
	if tables == 0 {
		return errors.New("store: the file holds no runs table (not an af database, or not written yet)")
	}
	return fmt.Errorf("%w: it is version %d, this program reads version %d; open it once with a writing command "+
		"such as \"af runs --db <path>\" to upgrade it in place (runs are kept)", ErrSchemaTooOld, max(v, 1), SchemaVersion)
}
