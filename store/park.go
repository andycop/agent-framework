package store

// A parked session: every decision still open waits for the person with no
// time limit (the session's "hold" setting), and nothing else can proceed,
// so the runner makes no model call and wakes nobody until an answer or a
// direction arrives. The runner records session_parked when it parks and
// session_resumed when it carries on. Its wall time does not count while it
// is parked. A runner process that is gone (af serve's container
// restarted) leaves a parked session parked, with no heartbeat; a new
// runner can take it over with ResumeSession, which records
// runner_resumed.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Park events.
const (
	// EventSessionParked: the session is waiting for the person; data
	// carries the runner's state (see board.parkState), so another runner
	// can resume it.
	EventSessionParked = "session_parked"
	// EventSessionResumed: the session carries on after being parked;
	// data: because, parked_ms.
	EventSessionResumed = "session_resumed"
	// EventRunnerResumed: a new runner took over a parked session whose
	// runner was gone; data: pid, parked_seq.
	EventRunnerResumed = "runner_resumed"
)

// ErrNotResumable is wrapped when a session cannot be taken over by a new
// runner: it is not parked, or its runner is still alive.
var ErrNotResumable = errors.New("store: the session cannot be resumed")

// ParkState is whether a session is parked now, and since when.
type ParkState struct {
	Parked bool
	// Since is when it parked (zero when not parked).
	Since time.Time
	// Seq is the session_parked event's seq (0 when not parked); Data is
	// its data.
	Seq  int64
	Data string
}

// SessionPark reads whether a session is parked: its latest park event is
// session_parked, with no session_resumed or runner_resumed after it that
// ended the park (a runner_resumed keeps it parked: the new runner carries
// on parked until something arrives).
func (s *DB) SessionPark(ctx context.Context, id string) (ParkState, error) {
	return sessionPark(ctx, s.db, id)
}

func sessionPark(ctx context.Context, q querier, id string) (ParkState, error) {
	var st ParkState
	var typ, at, data string
	var seq int64
	// A goal starting after the latest park event (a follow-on goal of a
	// session that ended while parked) means it is not parked.
	err := scan(ctx, q.QueryRowContext(ctx, `SELECT seq, type, at, data_json FROM events WHERE session_id = ? AND type IN (?, ?, ?)
		ORDER BY seq DESC LIMIT 1`, id, EventSessionParked, EventSessionResumed, EventGoalStarted), &seq, &typ, &at, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if typ == EventSessionParked {
		st = ParkState{Parked: true, Since: parseTS(at), Seq: seq, Data: data}
	}
	return st, nil
}

// ParkedSessions returns the sessions that have not ended and are parked,
// keyed by id.
func (s *DB) ParkedSessions(ctx context.Context) (map[string]ParkState, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.id FROM sessions s WHERE s.ended_at IS NULL
		AND EXISTS (SELECT 1 FROM events e WHERE e.session_id = s.id AND e.type = ?)`, EventSessionParked)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := scan(ctx, rows, &id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]ParkState{}
	for _, id := range ids {
		st, err := sessionPark(ctx, s.db, id)
		if err != nil {
			return nil, err
		}
		if st.Parked {
			out[id] = st
		}
	}
	return out, nil
}

// ResumeSession lets a new runner take over a parked session whose runner
// is gone: the session has not ended, is parked, and its runner has shown
// no sign of life (heartbeat, start or an earlier takeover) for at least
// staleAfter. It records runner_resumed with data (the new runner's pid)
// and returns the park state the new runner starts from. Two runners
// racing for one session cannot both succeed: the takeover is itself a
// sign of life, checked and written in one transaction.
func (s *DB) ResumeSession(ctx context.Context, id string, staleAfter time.Duration, data map[string]any, a Actor) (ParkState, error) {
	var st ParkState
	err := s.writeTx(ctx, func(q execQuerier) error {
		if _, err := sessionOpen(ctx, q, id); err != nil {
			return err
		}
		stop, err := stopState(ctx, q, id)
		if err != nil {
			return err
		}
		if !stop.Started {
			return fmt.Errorf("%w: it was never started (run it with af board run --session %s)", ErrNotResumable, id)
		}
		if st, err = sessionPark(ctx, q, id); err != nil {
			return err
		}
		if !st.Parked {
			return fmt.Errorf("%w: it is not parked waiting for the person, so a new runner cannot safely take it over; stop it instead", ErrNotResumable)
		}
		if age := time.Since(stop.LastBeat); !stop.LastBeat.IsZero() && age < staleAfter {
			return fmt.Errorf("%w: its runner (pid %d) showed signs of life %s ago; it is still running", ErrNotResumable,
				stop.RunnerPID, age.Round(time.Second))
		}
		if data == nil {
			data = map[string]any{}
		}
		data["parked_seq"] = st.Seq
		return appendActorEvent(ctx, q, id, a, EventRunnerResumed, data)
	})
	return st, err
}

// ParkData decodes a session_parked event's data into v.
func ParkData(st ParkState, v any) error {
	if st.Data == "" {
		return errors.New("store: no park data")
	}
	return json.Unmarshal([]byte(st.Data), v)
}
