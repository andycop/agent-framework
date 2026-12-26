package board

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/andycop/agent-framework/store"
)

// Stopping a session. A stop is a request written to the session's event
// log (stop_requested); the runner checks for one every StopPoll and ends
// the session as cancelled, cancelling its agent runs and releasing their
// tasks. A session no runner ever took on is ended at once. A session whose
// runner has gone (the process died) can be ended by force.

// A runner records a runner_heartbeat event every DefaultHeartbeat; a
// started session with no heartbeat for DefaultStalledAfter is reported as
// stalled (its runner process is probably gone) and af board stop ends it
// with outcome error.
const (
	DefaultHeartbeat    = 15 * time.Second
	DefaultStalledAfter = 90 * time.Second
)

// Stalled reports whether a running session's runner has stopped
// responding: it started, has not ended, and its last heartbeat is older
// than after (DefaultStalledAfter if zero).
func Stalled(st store.StopState, now time.Time, after time.Duration) bool {
	if !st.Started || st.Ended || st.LastBeat.IsZero() {
		return false
	}
	if after <= 0 {
		after = DefaultStalledAfter
	}
	return now.Sub(st.LastBeat) > after
}

// errEndedElsewhere stops a runner whose session was ended by someone else
// (for example af board stop --force), so it does not keep working on a
// session that is over.
var errEndedElsewhere = errors.New("board: the session was ended elsewhere")

// stopRequest is the cancel cause when a stop was requested.
type stopRequest struct{ by, reason string }

func (e *stopRequest) Error() string { return "board: stop requested by " + e.by }

func (e *stopRequest) detail() string {
	d := "stopped on request"
	if e.by != "" {
		d += " by " + e.by
	}
	if e.reason != "" {
		d += ": " + e.reason
	}
	return d
}

// StopOptions controls StopSession.
type StopOptions struct {
	Reason string
	Actor  store.Actor
	// Wait is how long to wait for the runner to end the session (default
	// 15 seconds; negative means do not wait). Poll is how often to check
	// (default 250ms).
	Wait time.Duration
	Poll time.Duration
	// Force ends the session here if the runner has not ended it after
	// Wait, releasing its claimed tasks: for a runner that is gone.
	Force bool
	// StalledAfter is the heartbeat age past which the runner counts as
	// gone (default DefaultStalledAfter): such a session is ended at once,
	// with outcome error, without waiting.
	StalledAfter time.Duration
}

// StopResult says what StopSession did.
type StopResult struct {
	// Already is true when the session had ended before the request.
	Already bool
	// Requested is true when a stop request was recorded for a runner.
	Requested bool
	// Ended is true when the session has ended by the time StopSession
	// returns; Forced when this call ended it by force.
	Ended  bool
	Forced bool
	// Outcome is the session's outcome once ended.
	Outcome string
	// Released is the number of claimed tasks returned to the queue by a
	// direct or forced end.
	Released int
	// Stalled is true when the session was ended because its runner had
	// stopped responding.
	Stalled bool
}

// StopSession stops a session: a session not yet taken on by a runner is
// ended at once as cancelled; otherwise a stop request is recorded and the
// call waits for the runner to honour it, ending the session itself after
// Wait if Force is set.
func StopSession(ctx context.Context, db *store.DB, id string, o StopOptions) (StopResult, error) {
	var res StopResult
	if o.Wait == 0 {
		o.Wait = 15 * time.Second
	}
	if o.Poll <= 0 {
		o.Poll = 250 * time.Millisecond
	}
	if o.Actor.Agent == "" {
		o.Actor.Agent = "stop"
	}
	st, err := db.StopState(ctx, id)
	if err != nil {
		return res, err
	}
	if st.Ended {
		res.Already, res.Ended, res.Outcome = true, true, st.Outcome
		return res, nil
	}
	detail := "stopped on request"
	if o.Reason != "" {
		detail += ": " + o.Reason
	}
	if Stalled(st, time.Now(), o.StalledAfter) {
		why := fmt.Sprintf("the runner stopped responding (pid %d, no heartbeat since %s); ended by a stop request",
			st.RunnerPID, st.LastBeat.Local().Format(time.DateTime))
		if park, err := db.SessionPark(ctx, id); err == nil && park.Parked {
			why = fmt.Sprintf("it was parked waiting for the person, and its runner was gone (pid %d, no heartbeat since %s; "+
				"af serve or its container restarted); ended by a stop request", st.RunnerPID, st.LastBeat.Local().Format(time.DateTime))
		}
		if o.Reason != "" {
			why += ": " + o.Reason
		}
		outcome := OutcomeError
		if limit, detail, ok, err := closingLeft(ctx, db, id); err == nil && ok {
			// It was in its closing turn: the goal had already ended on a
			// limit, and that is how it is recorded.
			outcome, why = limit, detail+"; "+why
		}
		n, err := db.EndSession(ctx, id, outcome, why, o.Actor)
		if err == nil {
			res.Ended, res.Stalled, res.Outcome, res.Released = true, true, outcome, n
			return res, nil
		}
		if !errors.Is(err, store.ErrSessionEnded) {
			return res, err
		}
	} else if !st.Started {
		n, err := db.EndSession(ctx, id, OutcomeCancelled, detail+" (before a runner took it on)", o.Actor)
		if err == nil {
			res.Ended, res.Outcome, res.Released = true, OutcomeCancelled, n
			return res, nil
		}
		if !errors.Is(err, store.ErrSessionEnded) {
			return res, err
		}
		// It ended meanwhile; fall through to report how.
	} else if err := db.RequestStop(ctx, id, o.Reason, o.Actor); err != nil && !errors.Is(err, store.ErrSessionEnded) {
		return res, err
	} else if err == nil {
		res.Requested = true
	}
	deadline := time.Now().Add(max(o.Wait, 0))
	for {
		st, err := db.StopState(ctx, id)
		if err != nil {
			return res, err
		}
		if st.Ended {
			res.Ended, res.Outcome = true, st.Outcome
			return res, nil
		}
		if !time.Now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-time.After(min(o.Poll, time.Until(deadline)+time.Millisecond)):
		}
	}
	if !o.Force {
		return res, nil
	}
	n, err := db.EndSession(ctx, id, OutcomeCancelled, detail+fmt.Sprintf(" (ended by force: the runner did not stop within %s)", max(o.Wait, 0)), o.Actor)
	if errors.Is(err, store.ErrSessionEnded) {
		st, err := db.StopState(ctx, id)
		if err != nil {
			return res, err
		}
		res.Ended, res.Outcome = true, st.Outcome
		return res, nil
	}
	if err != nil {
		return res, err
	}
	res.Ended, res.Forced, res.Outcome, res.Released = true, true, OutcomeCancelled, n
	return res, nil
}

// watch stops the session when a stop is requested or the session is
// ended by someone else, and records a heartbeat every beat. It returns
// when ctx ends.
func (s *session) watch(ctx context.Context, every, beat time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	hb := time.NewTicker(beat)
	defer hb.Stop()
	cancelled := map[string]bool{} // cancel directions already acted on
	for {
		select {
		case <-ctx.Done():
			return
		case <-hb.C:
			// Not s.event: a failed heartbeat write is not worth ending the
			// session over; the next one retries.
			s.db.AppendEvent(ctx, store.Event{SessionID: s.sess.ID, Agent: RunnerAgent, Type: store.EventRunnerHeartbeat})
			continue
		case <-t.C:
		}
		st, err := s.db.StopState(ctx, s.sess.ID)
		if err != nil {
			continue // a transient read failure; the next tick retries
		}
		switch {
		case st.Ended:
			s.cancel(errEndedElsewhere)
			return
		case st.Requested:
			s.cancel(&stopRequest{by: st.By, reason: st.Reason})
			return
		}
		s.stopCancelledTasks(ctx, cancelled)
	}
}
