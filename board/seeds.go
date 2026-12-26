package board

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/store"
)

// ErrSeededRoot refuses a change of folder on a seeded copy: its carried
// findings name paths under the source's folder.
var ErrSeededRoot = errors.New("this draft was copied with the board of another session, and the findings it carries name paths under its folder, so the folder cannot change; make a plain copy to use another folder")

// SeedOptions are a seeded copy's choices: Goal, when not empty, replaces
// the source's current goal; PersonSaid is the person's words when an
// agent asked for the copy on their behalf.
type SeedOptions struct {
	Goal       string
	PersonSaid string
	// Extra events are written with the copy, in its transaction (the
	// chat's goal_posted, which its caps count).
	Extra []store.Event
}

// CopySeeded makes a new draft from a session that has run (ended, ready,
// running or parked), seeded with a snapshot of its board: its findings
// and finished tasks as they stand, and its goals with their answers as
// context (store.CreateSeededSession). The draft's goal is the source's
// current goal unless o.Goal changes it; its settings are the source's,
// without the success criteria when the current goal is a follow-on goal
// (they were written for goal 1). The source is only read.
func CopySeeded(ctx context.Context, db store.JobStore, id, by string, o SeedOptions, a store.Actor) (store.Session, store.Seed, error) {
	src, err := db.GetSession(ctx, id)
	if err != nil {
		return store.Session{}, store.Seed{}, fmt.Errorf("board: session %s: %w", id, err)
	}
	cfg, err := ParseConfig(src.ConfigJSON)
	if err != nil {
		return store.Session{}, store.Seed{}, fmt.Errorf("board: session %s: %w", id, err)
	}
	seedGoals, err := SeedGoals(ctx, db, id)
	if err != nil {
		return store.Session{}, store.Seed{}, err
	}
	cur := seedGoals[len(seedGoals)-1]
	goal := cur.Text
	if cur.N > 1 {
		cfg.SuccessCriteria = nil
	}
	if strings.TrimSpace(o.Goal) != "" {
		if goal, cfg, _, err = ApplySettings(goal, cfg, map[string]any{"goal": o.Goal}); err != nil {
			return store.Session{}, store.Seed{}, err
		}
	}
	goal = strings.TrimSpace(goal)
	norm, err := cfg.Normalize()
	if err != nil {
		return store.Session{}, store.Seed{}, fmt.Errorf("board: config: %w", err)
	}
	sess := store.Session{ID: NewSessionID(), Goal: goal, ConfigJSON: norm.JSON(), BriefJSON: BriefOf(goal, norm).JSON(),
		Draft: true, CopiedFrom: src.ID, BriefSetBy: by, StartedBy: src.StartedBy}
	seed, err := db.CreateSeededSession(ctx, sess, src.ID, seedGoals, by, o.PersonSaid, a, o.Extra...)
	if err != nil {
		return store.Session{}, store.Seed{}, err
	}
	sess, err = db.GetSession(ctx, sess.ID)
	return sess, seed, err
}

// SeedGoals are the goals a seeded copy of a session carries: those that
// have started, oldest first, each with how it ended and its answer. There
// is always at least one.
func SeedGoals(ctx context.Context, db store.JobStore, id string) ([]store.SeedGoal, error) {
	gs, err := db.SessionGoals(ctx, id)
	if err != nil {
		return nil, err
	}
	evs, err := db.SessionEventsOfTypes(ctx, id, 0, 0, goalAnswerEvents...)
	if err != nil {
		return nil, err
	}
	var out []store.SeedGoal
	for i, g := range WithGoalAnswers(gs, evs) {
		if i > 0 && !g.Started() {
			continue // a goal waiting to be run has no work to carry
		}
		out = append(out, store.SeedGoal{N: g.N, Text: g.Text, Outcome: g.Outcome, Answer: g.Answer, Report: seedReport(g)})
	}
	return out, nil
}

// seedOf is where a seeded copy came from, nil for a session that is not
// one (or when it cannot be read: the planner then only misses the note).
func seedOf(ctx context.Context, db store.JobStore, id string) *store.Seed {
	sd, ok, err := db.SessionSeed(ctx, id)
	if err != nil || !ok {
		return nil
	}
	return &sd
}

// postCount is the goals one chat turn has posted (post_goal and
// copy_session), against the per-message cap.
type postCount struct {
	mu sync.Mutex
	n  int
}

// copySessionTool makes a seeded draft of a session that has run, for the
// person to try something differently: it counts against the chat's caps
// as post_goal does.
func (c *Chat) copySessionTool(a *Agent, pc *postCount) tool.CoreTool {
	return boardTool("copy_session", "Make a new DRAFT session that starts with a copy of another session's board (its findings and finished tasks, "+
		"and its goals with their answers), for the person to try something differently, such as another model, more workers or a changed goal, "+
		"and compare the two. The original is not changed and keeps going. The draft keeps the original's folder and settings; "+
		"the person changes the settings in the viewer and runs it. Use it only when the person asked for this in their own message; "+
		"put their words in person_said. Leave goal out to keep the original's current goal.",
		object(map[string]any{
			"session_id":  str("The session to copy, with its board"),
			"goal":        str(fmt.Sprintf("Optional: a changed goal for the copy, written for the planner (at most %d characters)", store.MaxGoalText)),
			"person_said": str(fmt.Sprintf("The person's own words asking for this, quoted from their message (at most %d characters)", maxPersonSaid)),
		}, "session_id", "person_said"), false, func(ctx context.Context, raw json.RawMessage) tool.Result {
			var in struct {
				SessionID  string `json:"session_id"`
				Goal       string `json:"goal"`
				PersonSaid string `json:"person_said"`
			}
			if err := decode(raw, &in); err != nil {
				return tool.Errorf(err.Error())
			}
			id, err := field("session_id", in.SessionID, true, 100)
			if err != nil {
				return tool.Errorf(err.Error())
			}
			goal, err := field("goal", in.Goal, false, store.MaxGoalText)
			if err != nil {
				return tool.Errorf(err.Error())
			}
			said, err := field("person_said", in.PersonSaid, true, maxPersonSaid)
			if err != nil {
				return tool.Errorf(err.Error() + ". Quote what the person asked; if they did not ask for this, do not do it.")
			}
			pc.mu.Lock()
			defer pc.mu.Unlock()
			if why, err := c.checkPost(ctx, a, pc.n); err != nil {
				return modelError(err)
			} else if why != "" {
				return tool.Errorf(why)
			}
			evData, _ := json.Marshal(map[string]any{"chat_run_id": a.RunID, "copied_from": id})
			// Written with the copy, which gives it its session id: the
			// caps count it as a posted goal (conversationSessions).
			postedEv := store.Event{RunID: a.RunID, Agent: a.Name, Type: EventGoalPosted, DataJSON: string(evData)}
			sess, sd, err := CopySeeded(ctx, c.DB, id, ChatBy(a.RunID), SeedOptions{Goal: goal, PersonSaid: said, Extra: []store.Event{postedEv}}, a.actor())
			switch {
			case errors.Is(err, store.ErrDraft):
				return tool.Errorf(fmt.Sprintf("session %s is a draft: nothing has run yet, so it has no board to copy.", id))
			case errors.Is(err, store.ErrNotFound):
				return tool.Errorf(fmt.Sprintf("no session %q", id))
			case err != nil:
				var se *SettingsError
				if errors.As(err, &se) {
					return tool.Errorf("the copy was refused: " + se.Error())
				}
				return modelError(err)
			}
			pc.n++
			return tool.Text(fmt.Sprintf("Created DRAFT session %s, a copy of session %s with its board: %d findings and %d finished tasks carried over. "+
				"Nothing is running, and session %s is not changed. The person changes its settings (model, workers, and so on) in the viewer and runs it. "+
				"Tell them it is ready to review and run; do not say the team has started.", sess.ID, id, sd.Findings, sd.Tasks, id))
		})
}

// Clips for the seeded block of the planner's first wake.
const (
	seedGoalChars   = 300
	seedAnswerChars = 600
	seedTasks       = 40
)

// seedReport is the report a seeded copy keeps of one of the source's
// goals: only when the goal has no answer.
func seedReport(g store.Goal) string {
	if g.Answer != "" {
		return ""
	}
	return clipText(g.Report, earlierReportChars)
}

// seedText is what the planner of a seeded copy is told on its first wake
// of goal 1: the board was carried over from another session, with that
// session's goals and short answers, and to search the board before adding
// a task to find something out. Later wakes get one line. Empty for a
// session that is not a seeded copy, and for its follow-on goals (the
// follow-on block covers those).
func seedText(seed *store.Seed, g goalRun, st store.BoardState, first bool) string {
	if seed == nil || g.followOn() {
		return ""
	}
	var b strings.Builder
	if !first {
		fmt.Fprintf(&b, "\nCARRIED OVER: the board started with work carried over from session %s; search it (search_board) before adding a task to find something out.\n", seed.Source)
		return b.String()
	}
	var carried []store.Task
	for _, t := range st.Tasks {
		if t.Carried() {
			carried = append(carried, t)
		}
	}
	findings := 0
	for _, f := range st.Findings {
		if f.Carried() && !f.Retracted() {
			findings++
		}
	}
	fmt.Fprintf(&b, "\nCARRIED OVER: this session was copied from session %s with its board. "+
		"It starts with %d findings and %d finished tasks carried over from that session, marked [carried] on the board; their ids are kept, so a finding citing F3 or T2 still means the same one. "+
		"Carried tasks are history: nobody works on them, and they do not count against this session's limits. "+
		"The goal now is the GOAL in the brief above; answer that one.\n", seed.Source, findings, len(carried))
	if len(seed.Goals) > 0 {
		fmt.Fprintf(&b, "\nGOALS OF SESSION %s (the carried work was done for these):\n", seed.Source)
		for _, p := range seed.Goals {
			fmt.Fprintf(&b, "- Goal %d (%s): %s\n", p.N, cmpOr(p.Outcome, "not ended when copied"), clipText(oneLine(p.Text), seedGoalChars))
			if p.Answer != "" {
				fmt.Fprintf(&b, "  Its answer: %s\n", clipText(oneLine(p.Answer), seedAnswerChars))
			} else {
				b.WriteString("  It had no answer when copied.\n")
				b.WriteString(earlierReport(p.Report))
			}
		}
	}
	if len(carried) > 0 {
		b.WriteString("\nCARRIED TASKS:\n")
		for i, t := range carried {
			if i == seedTasks {
				fmt.Fprintf(&b, "- and %d more\n", len(carried)-seedTasks)
				break
			}
			fmt.Fprintf(&b, "- %s (%s): %s\n", t.ID, t.Status, clipText(oneLine(t.Title), 160))
		}
	}
	b.WriteString("\nSearch the board (search_board) before adding a task to find something out: the carried findings may already answer part of this goal. " +
		"Add only the tasks this goal still needs; do not redo work the board already holds.\n")
	return b.String()
}

// FormatSeed says in a line where a seeded copy came from; "" for nil.
func FormatSeed(sd *store.Seed) string {
	if sd == nil {
		return ""
	}
	return fmt.Sprintf("Seeded from session %s at its event %d: %d findings and %d finished tasks carried over.\n",
		sd.Source, sd.SourceSeq, sd.Findings, sd.Tasks)
}

// joinNote joins two notes of a search match.
func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// carriedNote is the board view's line about carried work, "" when there
// is none.
func carriedNote(st store.BoardState) string {
	for _, t := range st.Tasks {
		if t.Carried() {
			return "(Tasks marked [carried] were carried over from another session when this one was copied: they are history that nobody works on, and their results still hold.)\n"
		}
	}
	return ""
}
