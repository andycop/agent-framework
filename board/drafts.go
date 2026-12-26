package board

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/andycop/agent-framework/store"
)

// Draft sessions: the chat agent (or af board draft, or a copy) prepares a
// session with its goal, brief and settings; nothing runs until the person
// runs it. While it is a draft its settings can be changed; a draft never
// run can be deleted.

// Session states, as shown to people and the viewer.
const (
	StateDraft    = "draft"    // prepared, not run
	StateStarting = "starting" // run, its runner not started yet
	StateRunning  = "running"
	StateParked   = "parked" // waiting for the person (hold), no model calls
	StateEnded    = "ended"
	StateDeleted  = "deleted" // a draft the person deleted (chat references only)
	// StateReady: its latest goal ended and a follow-on goal waits to be
	// run (goals.go). It reads as ended to anything that does not know
	// goals: nothing runs until the person runs it.
	StateReady = "ready"
)

// WithGoals turns an ended state into StateReady when one of the
// session's goals is ready to run.
func WithGoals(state string, goals []store.Goal) string {
	if state != StateEnded {
		return state
	}
	for _, g := range goals {
		if g.State == store.GoalReady {
			return StateReady
		}
	}
	return state
}

// MaxDraftsPerConversation caps the drafts one chat conversation may hold
// that are not yet run (or deleted).
const MaxDraftsPerConversation = 3

// SessionState is a session's state from the session, whether a runner
// started it and whether it is parked.
func SessionState(sess store.Session, started, parked bool) string {
	switch {
	case !sess.EndedAt.IsZero():
		return StateEnded
	case sess.Draft:
		return StateDraft
	case parked:
		return StateParked
	case !started:
		return StateStarting
	}
	return StateRunning
}

// StateOf reads a session's state from the store.
func StateOf(ctx context.Context, db store.JobStore, sess store.Session) (string, error) {
	if sess.Draft {
		return SessionState(sess, false, false), nil
	}
	if !sess.EndedAt.IsZero() {
		goals, err := db.SessionGoals(ctx, sess.ID)
		if err != nil {
			return "", err
		}
		return WithGoals(StateEnded, goals), nil
	}
	stop, err := db.StopState(ctx, sess.ID)
	if err != nil {
		return "", err
	}
	park, err := db.SessionPark(ctx, sess.ID)
	if err != nil {
		return "", err
	}
	return SessionState(sess, stop.Started, park.Parked), nil
}

// CreateDraft creates a draft session: as CreateSession, but nothing may
// run it until RunDraft.
func CreateDraft(ctx context.Context, db store.JobStore, goal string, cfg Config, links store.Session, a store.Actor, extra ...store.Event) (store.Session, error) {
	links.Draft = true
	return CreateSession(ctx, db, goal, cfg, links, a, extra...)
}

// CopySession makes a new draft from any session (draft, running or
// ended): the same goal, success criteria and settings, linked to its
// source by CopiedFrom. by is who asked, recorded as who set its brief.
func CopySession(ctx context.Context, db *store.DB, id, by string, a store.Actor) (store.Session, error) {
	src, err := db.GetSession(ctx, id)
	if err != nil {
		return store.Session{}, fmt.Errorf("board: session %s: %w", id, err)
	}
	cfg, err := ParseConfig(src.ConfigJSON)
	if err != nil {
		return store.Session{}, fmt.Errorf("board: session %s: %w", id, err)
	}
	return CreateDraft(ctx, db, src.Goal, cfg, store.Session{CopiedFrom: src.ID, BriefSetBy: by, StartedBy: src.StartedBy}, a)
}

// UpdateDraft applies changed settings (SettingsOf's keys) to a draft and
// records them, with its brief rebuilt from the new goal and settings. It
// returns the session as stored and the keys that changed. A refused
// setting is a *SettingsError.
func UpdateDraft(ctx context.Context, db *store.DB, id string, in map[string]any, by string, a store.Actor) (store.Session, []string, error) {
	sess, err := db.GetSession(ctx, id)
	if err != nil {
		return sess, nil, fmt.Errorf("board: session %s: %w", id, err)
	}
	if !sess.Draft {
		return sess, nil, fmt.Errorf("board: session %s: %w", id, store.ErrNotDraft)
	}
	cfg, err := ParseConfig(sess.ConfigJSON)
	if err != nil {
		return sess, nil, fmt.Errorf("board: session %s: %w", id, err)
	}
	goal, norm, changed, err := ApplySettings(sess.Goal, cfg, in)
	if err != nil {
		return sess, nil, err
	}
	if slices.Contains(changed, "root") {
		if _, seeded, err := db.SessionSeed(ctx, id); err != nil {
			return sess, nil, err
		} else if seeded {
			return sess, nil, &SettingsError{Field: "root", Err: ErrSeededRoot}
		}
	}
	if err := db.UpdateDraft(ctx, id, goal, norm.JSON(), BriefOf(goal, norm).JSON(), by, changed, a); err != nil {
		return sess, nil, err
	}
	sess, err = db.GetSession(ctx, id)
	return sess, changed, err
}

// RunDraft marks a draft run, by the person (by says who): from then on it
// is an ordinary session waiting for its runner. Its settings are checked
// once more first.
func RunDraft(ctx context.Context, db store.JobStore, id, by string, a store.Actor) error {
	sess, err := db.GetSession(ctx, id)
	if err != nil {
		return fmt.Errorf("board: session %s: %w", id, err)
	}
	if !sess.Draft {
		return fmt.Errorf("board: session %s: %w", id, store.ErrNotDraft)
	}
	if _, err := ParseConfig(sess.ConfigJSON); err != nil {
		return fmt.Errorf("board: session %s: its settings: %w", id, err)
	}
	return db.RunDraft(ctx, id, by, a)
}

// DeleteDraft deletes a draft never run (store.DB.DeleteDraft); the chat
// turn that created it keeps a record that it was deleted, and by whom.
func DeleteDraft(ctx context.Context, db *store.DB, id, by string) error {
	return db.DeleteDraft(ctx, id, by, EventGoalPosted)
}

// draftNews says what the person did to the conversation's sessions after
// a time: drafts run, changed or deleted, and sessions that ended. It is
// told to the chat agent at the start of its next turn, so it knows.
func (c *Chat) draftNews(ctx context.Context, runID string, since time.Time) (string, error) {
	turns, err := ChatConversation(ctx, c.DB, runID)
	if err != nil {
		return "", err
	}
	seen := map[string]bool{}
	var lines []string
	for _, t := range turns {
		evs, err := c.DB.RunEvents(ctx, t.ID, 0)
		if err != nil {
			return "", err
		}
		for _, e := range evs {
			if e.Type != EventGoalPosted || e.SessionID == "" || seen[e.SessionID] {
				continue
			}
			seen[e.SessionID] = true
			id := e.SessionID
			if gone, by, at, err := c.DB.DeletedDraft(ctx, id, EventGoalPosted); err != nil {
				return "", err
			} else if gone {
				if at.After(since) {
					lines = append(lines, fmt.Sprintf("draft %s was deleted by %s (it never ran)", id, cmpOr(by, "the person")))
				}
				continue
			}
			sevs, err := c.DB.SessionEventsOfTypes(ctx, id, 0, 0, store.EventDraftRun, store.EventDraftChanged, store.EventSessionEnded,
				store.EventGoalAdded, store.EventGoalDeleted, store.EventGoalStarted)
			if err != nil {
				return "", err
			}
			for _, se := range sevs {
				if !se.At.After(since) {
					continue
				}
				switch se.Type {
				case store.EventDraftRun:
					lines = append(lines, fmt.Sprintf("draft %s was run by %s; it is a session now (follow it with wait_session or session_status)",
						id, cmpOr(byOf(se.DataJSON), "the person")))
				case store.EventDraftChanged:
					lines = append(lines, fmt.Sprintf("draft %s's settings were changed by %s (%s)", id, cmpOr(byOf(se.DataJSON), "the person"), keysOf(se.DataJSON)))
				case store.EventSessionEnded:
					lines = append(lines, fmt.Sprintf("session %s ended (session_status says how)", id))
				case store.EventGoalAdded:
					if by := byOf(se.DataJSON); !strings.HasPrefix(by, "chat agent,") {
						lines = append(lines, fmt.Sprintf("goal %d was added to session %s by %s", goalOf(se.DataJSON), id, cmpOr(by, "the person")))
					}
				case store.EventGoalDeleted:
					lines = append(lines, fmt.Sprintf("goal %d of session %s was deleted by %s (it never ran)", goalOf(se.DataJSON), id, cmpOr(byOf(se.DataJSON), "the person")))
				case store.EventGoalStarted:
					lines = append(lines, fmt.Sprintf("goal %d of session %s was run by %s (follow it with wait_session or session_status)",
						goalOf(se.DataJSON), id, cmpOr(byOf(se.DataJSON), "the person")))
				}
			}
		}
	}
	if len(lines) == 0 {
		return "", nil
	}
	return "[A NOTE FROM THE VIEWER, not written by the person: since your last reply, " + strings.Join(lines, "; ") + ".]", nil
}

// goalOf is the "goal" number of an event's data.
func goalOf(data string) int {
	var d struct {
		Goal int `json:"goal"`
	}
	json.Unmarshal([]byte(data), &d)
	return d.Goal
}

// byOf is the "by" of an event's data.
func byOf(data string) string {
	var d struct {
		By string `json:"by"`
	}
	json.Unmarshal([]byte(data), &d)
	return d.By
}

func keysOf(data string) string {
	var d struct {
		Keys []string `json:"keys"`
	}
	if json.Unmarshal([]byte(data), &d) != nil || len(d.Keys) == 0 {
		return "no change"
	}
	return strings.Join(d.Keys, ", ")
}
