package serve

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/store"
)

// The goal list: GET /api/goals.
//
// A goal is what the person asked for, the top of the viewer's hierarchy:
//
//   - a board session (kind "session"), with the chat conversation that
//     posted it when there was one;
//   - a chat conversation that posted no session (kind "chat");
//   - one or more single-agent runs of the same task (kind "runs"), each a
//     "start" of that goal. Runs count as the same task only when their
//     whole task text is the same.
//
// Fork runs, board agents' runs and chat turns are not goals: they belong
// to the goal of the run they came from. Each goal lists the experiments
// (fork groups) started from any of its runs. Nothing here scores or ranks.

func init() {
	addRoutes(route{"GET /api/goals", (*Server).handleGoals})
}

const (
	goalTitleChars = 300
	// goalRunsMax bounds the runs read to build the list.
	goalRunsMax = 5000
	// goalTaskKey is how much task text is read to tell tasks apart; with
	// the full length it decides whether two runs share a task.
	goalTaskKey = 2000
)

type goalStartJSON struct {
	Run            string `json:"run"`
	Policy         string `json:"policy"`
	Model          string `json:"model"`
	Calls          int    `json:"calls"`
	Started        string `json:"started"`
	Ended          string `json:"ended"`
	TerminalReason string `json:"terminal_reason"`
	Error          string `json:"error,omitempty"`
	Experiments    int    `json:"experiments"`
}

type goalExperimentJSON struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	ParentRunID string `json:"parent_run_id"`
	ForkStep    int    `json:"fork_step"`
	Created     string `json:"created"`
	Runs        int    `json:"runs"`
	// Mode is the mode of the group's runs ("step" or "forward"), "" when
	// they differ or none has started.
	Mode string `json:"mode"`
}

type goalJSON struct {
	// Key names the goal in the page's address: "session:<id>",
	// "chat:<first turn>" or "run:<first start>". It does not change as
	// the goal goes on.
	Key     string `json:"key"`
	Kind    string `json:"kind"`
	Title   string `json:"title"`
	Started string `json:"started"`
	Updated string `json:"updated"`
	Running bool   `json:"running"`
	// State is how it ended: a session's outcome, a chat turn's or a
	// single start's terminal reason; "" while running. For several starts
	// it is left empty (each start carries its own).
	State string `json:"state"`
	// Session is the board session (kind "session").
	Session string `json:"session,omitempty"`
	// Conversation is the latest turn of the chat that set the goal (kinds
	// "session" and "chat"); PostedBy the turn that posted the session.
	Conversation string `json:"conversation,omitempty"`
	PostedBy     string `json:"posted_by,omitempty"`
	Turns        int    `json:"turns,omitempty"`
	// TurnRuns lists the conversation's turns, oldest first.
	TurnRuns []string `json:"turn_runs,omitempty"`
	// Agents and Runs count a session's agents and agent runs.
	Agents int `json:"agents,omitempty"`
	// Waiting counts the decisions a running session waits on the person
	// for (kind "session").
	Waiting int `json:"waiting,omitempty"`
	// Draft: a session the chat (or a copy) created that has not been run;
	// CopiedFrom: the session it was copied from.
	Draft      bool   `json:"draft,omitempty"`
	CopiedFrom string `json:"copied_from,omitempty"`
	// GoalCount, GoalN and GoalsReady describe a session given follow-on
	// goals, and are left out for a session of one goal: how many goals it
	// holds, the goal running now (or the last that ran), and how many are
	// ready to run (its latest goal ended; they never start by themselves).
	GoalCount  int `json:"goal_count,omitempty"`
	GoalN      int `json:"goal_n,omitempty"`
	GoalsReady int `json:"goals_ready,omitempty"`
	// SeededFrom is the session a copy with the board was made from (its
	// findings and finished tasks were carried over); empty otherwise.
	SeededFrom  string               `json:"seeded_from,omitempty"`
	Runs        int                  `json:"runs"`
	Starts      []goalStartJSON      `json:"starts,omitempty"`
	Experiments []goalExperimentJSON `json:"experiments"`
}

type goalsJSON struct {
	NoDatabase  string     `json:"no_database,omitempty"`
	OldDatabase string     `json:"old_database,omitempty"`
	Fix         string     `json:"fix,omitempty"`
	Goals       []goalJSON `json:"goals"`
	// Truncated reports that not every run was read.
	Truncated bool `json:"truncated,omitempty"`
}

func (s *Server) handleGoals(w http.ResponseWriter, r *http.Request) {
	_, err := s.store()
	if errors.Is(err, errNoDB) {
		writeJSON(w, http.StatusOK, goalsJSON{NoDatabase: s.path, Goals: []goalJSON{}})
		return
	}
	if errors.Is(err, store.ErrSchemaTooOld) {
		writeJSON(w, http.StatusOK, goalsJSON{OldDatabase: err.Error(), Fix: s.upgradeFixText(), Goals: []goalJSON{}})
		return
	}
	db := s.storeOr503(w)
	if db == nil {
		return
	}
	out, err := buildGoals(r.Context(), db)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// buildGoals reads runs, sessions, chats and groups and folds them into
// goals, most recently active first.
func buildGoals(ctx context.Context, db *store.DB) (goalsJSON, error) {
	out := goalsJSON{Goals: []goalJSON{}}
	runs, total, err := db.ListRuns(ctx, goalRunsMax, 0, goalTaskKey)
	if err != nil {
		return out, err
	}
	out.Truncated = total > len(runs)
	byID := make(map[string]store.RunSummary, len(runs))
	for _, x := range runs {
		byID[x.ID] = x
	}

	goals := map[string]*goalJSON{}
	var order []string
	add := func(g *goalJSON) *goalJSON {
		if have, ok := goals[g.Key]; ok {
			return have
		}
		goals[g.Key] = g
		order = append(order, g.Key)
		return g
	}

	// Chat conversations: each turn maps to its conversation's latest turn;
	// chain lists a conversation's turns oldest first.
	convOf := map[string]string{}
	chain := map[string][]string{}
	continued := map[string]bool{}
	for _, x := range runs {
		if x.AgentRole == board.RoleChat && x.ParentRunID != "" {
			continued[x.ParentRunID] = true
		}
	}
	for _, x := range runs { // newest first
		if x.AgentRole != board.RoleChat || continued[x.ID] {
			continue
		}
		var ids []string
		seen := map[string]bool{}
		for cur, ok := x, true; ok && !seen[cur.ID] && cur.AgentRole == board.RoleChat; cur, ok = byID[cur.ParentRunID] {
			seen[cur.ID] = true
			if _, done := convOf[cur.ID]; done {
				break // a branch of a conversation already listed
			}
			convOf[cur.ID] = x.ID
			ids = append(ids, cur.ID)
			if cur.ParentRunID == "" {
				break
			}
		}
		for i, j := 0, len(ids)-1; i < j; i, j = i+1, j-1 {
			ids[i], ids[j] = ids[j], ids[i]
		}
		chain[x.ID] = ids
	}
	firstOf := func(latest string) string {
		if ids := chain[latest]; len(ids) > 0 {
			return ids[0]
		}
		return latest
	}
	// Which turn posted which session.
	postedBy := map[string]string{}
	posted := map[string]bool{} // conversation -> posted any session
	for id := range convOf {
		ids, err := db.EventSessions(ctx, id, board.EventGoalPosted, maxTurnSessions)
		if err != nil {
			return out, err
		}
		for _, sid := range ids {
			if _, ok := postedBy[sid]; !ok {
				postedBy[sid] = id
			}
			posted[convOf[id]] = true
		}
	}

	// Board sessions.
	sessions, _, err := db.ListSessions(ctx, goalRunsMax, 0)
	if err != nil {
		return out, err
	}
	agents := map[string]map[string]bool{}
	for _, x := range runs {
		if x.SessionID != "" && x.AgentName != "" {
			if agents[x.SessionID] == nil {
				agents[x.SessionID] = map[string]bool{}
			}
			agents[x.SessionID][x.AgentName] = true
		}
	}
	for _, ss := range sessions {
		g := add(&goalJSON{Key: "session:" + ss.ID, Kind: "session", Title: clipRunes(ss.Goal, goalTitleChars),
			Started: timeJSON(ss.StartedAt), Updated: timeJSON(latest(ss.StartedAt, ss.EndedAt)),
			Running: ss.EndedAt.IsZero(), State: ss.Outcome, Session: ss.ID, Runs: ss.Runs, Agents: len(agents[ss.ID]),
			Draft: ss.Draft, CopiedFrom: ss.CopiedFrom, SeededFrom: ss.SeededFrom})
		if ss.EndedAt.IsZero() && !ss.Draft {
			ds, err := db.SessionDecisions(ctx, ss.ID)
			if err != nil {
				return out, err
			}
			for _, d := range ds {
				if d.Status == store.DecisionPending {
					g.Waiting++
				}
			}
		}
		if !ss.Draft {
			// A session's goals; one that cannot be read leaves the session
			// shown as of one goal rather than failing the list.
			if gs, err := db.SessionGoals(ctx, ss.ID); err == nil && len(gs) > 1 {
				g.GoalCount = len(gs)
				for _, x := range gs {
					if x.Started() {
						g.GoalN = x.N
					}
					if x.State == store.GoalReady {
						g.GoalsReady++
					}
				}
			}
		}
		if p := postedBy[ss.ID]; p != "" {
			g.PostedBy = p
			g.Conversation = convOf[p]
			g.TurnRuns = chain[g.Conversation]
			g.Turns = len(g.TurnRuns)
		}
	}

	// Conversations that posted no session, and single-agent starts.
	startGoal := map[startKey]*goalJSON{}
	for i := len(runs) - 1; i >= 0; i-- { // oldest first: the first start names the goal
		x := runs[i]
		switch {
		case x.AgentRole == board.RoleChat:
			c := convOf[x.ID]
			if c == "" || posted[c] {
				continue
			}
			g := add(&goalJSON{Key: "chat:" + firstOf(c), Kind: "chat", Conversation: c, TurnRuns: chain[c], Turns: len(chain[c]), Started: timeJSON(x.StartedAt)})
			if g.Title == "" {
				g.Title = clipRunes(x.Task, goalTitleChars)
			}
			g.Runs++
			if x.ID == c {
				g.Running = x.EndedAt.IsZero()
				g.State = x.TerminalReason
				g.Updated = timeJSON(latest(x.StartedAt, x.EndedAt))
			}
		case x.SessionID != "" || isFork(x):
			continue
		default:
			k := startKey{x.TaskChars, x.Task}
			g := startGoal[k]
			if g == nil {
				g = add(&goalJSON{Key: "run:" + x.ID, Kind: "runs", Title: clipRunes(x.Task, goalTitleChars), Started: timeJSON(x.StartedAt)})
				startGoal[k] = g
			}
			g.Runs++
			g.Starts = append(g.Starts, goalStartJSON{Run: x.ID, Policy: x.Policy, Model: x.Model, Calls: x.Calls,
				Started: timeJSON(x.StartedAt), Ended: timeJSON(x.EndedAt), TerminalReason: x.TerminalReason, Error: clipRunes(x.Error, 300)})
			if x.EndedAt.IsZero() {
				g.Running = true
			}
			if u := timeJSON(latest(x.StartedAt, x.EndedAt)); u > g.Updated {
				g.Updated = u
			}
			if len(g.Starts) == 1 {
				g.State = x.TerminalReason
			} else {
				g.State = ""
			}
		}
	}

	// Experiments, placed on the goal of the run they were forked from.
	groups, err := db.RecentGroups(ctx, groupsMax, maxAxesBytes)
	if err != nil {
		return out, err
	}
	groupRuns := map[string]int{}
	groupMode := map[string]string{}
	for _, x := range runs {
		if x.GroupID == "" {
			continue
		}
		groupRuns[x.GroupID]++
		if m, ok := groupMode[x.GroupID]; !ok {
			groupMode[x.GroupID] = x.Mode
		} else if m != x.Mode {
			groupMode[x.GroupID] = ""
		}
	}
	startOf := map[string]*goalStartJSON{}
	for _, g := range goals {
		for i := range g.Starts {
			startOf[g.Starts[i].Run] = &g.Starts[i]
		}
	}
	for _, gr := range groups {
		key, root := goalOfRun(gr.ParentRunID, byID, convOf, firstOf, startGoal)
		g := goals[key]
		if g == nil {
			continue
		}
		g.Experiments = append(g.Experiments, goalExperimentJSON{ID: gr.ID, Label: clipRunes(gr.Label, groupLabelChars),
			ParentRunID: gr.ParentRunID, ForkStep: gr.ForkStep, Created: timeJSON(gr.CreatedAt), Runs: groupRuns[gr.ID], Mode: groupMode[gr.ID]})
		if st := startOf[root]; st != nil {
			st.Experiments++
		}
	}

	for _, k := range order {
		g := goals[k]
		if g.Experiments == nil {
			g.Experiments = []goalExperimentJSON{}
		}
		out.Goals = append(out.Goals, *g)
	}
	sort.SliceStable(out.Goals, func(i, j int) bool { return out.Goals[i].Updated > out.Goals[j].Updated })
	return out, nil
}

// isFork reports whether a run was forked from another (and so belongs to
// that run's goal). Chat turns also name a parent, the turn they continue.
func isFork(x store.RunSummary) bool {
	return x.ParentRunID != "" && x.AgentRole != board.RoleChat && (x.GroupID != "" || x.Mode != "")
}

// goalOfRun follows a run back through the runs it was forked from to the
// goal it belongs to, and returns that goal's key and the root run.
func goalOfRun(id string, byID map[string]store.RunSummary, convOf map[string]string, firstOf func(string) string, starts map[startKey]*goalJSON) (string, string) {
	seen := map[string]bool{}
	for id != "" && !seen[id] && len(seen) < 100 {
		seen[id] = true
		x, ok := byID[id]
		if !ok {
			return "", ""
		}
		switch {
		case x.SessionID != "":
			return "session:" + x.SessionID, x.ID
		case x.AgentRole == board.RoleChat:
			if c := convOf[x.ID]; c != "" {
				return "chat:" + firstOf(c), x.ID
			}
			return "", ""
		case isFork(x):
			id = x.ParentRunID
		default:
			if g := starts[startKey{x.TaskChars, x.Task}]; g != nil {
				return g.Key, x.ID
			}
			return "", ""
		}
	}
	return "", ""
}

// startKey tells single-agent tasks apart: the same full length and the
// same text read (goalTaskKey characters).
type startKey struct {
	chars int
	text  string
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
