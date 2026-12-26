package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Autumn-27/norma/llm"

	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/jobstore"
	"github.com/andycop/agent-framework/policy"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/web"
)

func init() {
	register("chat", cmdChat, "talk to the chat agent, which posts goals to the board and reports back (needs AF_BASE_URL, AF_MODEL)")
}

// chatStdin is where the REPL reads lines; tests replace it.
var chatStdin io.Reader = os.Stdin

// runnerLauncher builds the launcher af board run --detach uses to start
// "af board run --session ID" as a detached child of this binary; tests
// replace it.
var runnerLauncher = func(dbPath string) (board.Launcher, error) {
	// As a job of af serve, this process was given the runner's channel to
	// the server beside its own, and passes it on.
	ch, err := jobstore.RunnerChannel()
	if err != nil {
		return nil, err
	}
	if c, _ := jobstore.Inherited(); c != nil && ch == nil {
		return nil, errors.New("af serve gave this job no channel for a runner")
	}
	return board.ExecLauncher{DBPath: dbPath, Channel: ch}, nil
}

func cmdChat(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	message := fs.String("message", "", "send one message and exit (without it: an interactive session reading lines from stdin)")
	cont := fs.String("continue", "", "continue the conversation that ended with this chat run")
	chatModel := fs.String("chat-model", "", "chat agent model (default: AF_MODEL)")
	chatTurns := fs.Int("chat-max-turns", 20, "maximum tool turns per chat message")
	chatTimeout := fs.Duration("chat-timeout", 15*time.Minute, "wall-clock limit per chat message, waits included")
	maxWait := fs.Duration("max-wait", 2*time.Minute, "longest single wait_session call")
	maxGoals := fs.Int("max-goals-per-turn", 1, "goals one chat message may post")
	maxRunning := fs.Int("max-running-sessions", 1, "sessions from one conversation that may run at once")
	maxSessions := fs.Int("max-sessions-per-conversation", 5, "sessions one conversation may post in all")
	review := fs.String("review", "auto", "whether a reviewer checks the final answer against the success criteria: auto (yes when a goal has criteria), on or off; its calls count against each session's call limit")
	decision := fs.String("decision", "", "answer a decision the team put to you before this turn: SESSION/DECISION, e.g. S20261223-101500.123456/D1")
	decAnswer := fs.String("decision-answer", "", "the option chosen for --decision, exactly as listed")
	decNote := fs.String("decision-note", "", "optional words to go with the --decision answer, shown to the agent that resumes")
	dbPath := fs.String("db", defaultDB, "SQLite database path")
	endpointName := fs.String("endpoint-name", "", "the name of the endpoint this chat runs on (af serve's settings), recorded in the drafts it creates so they run on the same one")
	startedBy := addStartedByFlag(fs)
	bf := addBoardFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("chat: unexpected argument %q (put the message in --message)", fs.Arg(0))
	}
	if !endpointNameRe.MatchString(*endpointName) {
		return errors.New("chat: --endpoint-name must be a short name of letters, digits, dots, dashes or underscores")
	}
	if *chatTurns < 1 || *chatTimeout <= 0 || *maxWait <= 0 {
		return errors.New("chat: --chat-max-turns must be at least 1, --chat-timeout and --max-wait above zero")
	}
	if *maxGoals < 1 || *maxRunning < 1 || *maxSessions < 1 {
		return errors.New("chat: --max-goals-per-turn, --max-running-sessions and --max-sessions-per-conversation must be at least 1")
	}
	if err := checkStartedBy(*startedBy); err != nil {
		return fmt.Errorf("chat: %w", err)
	}
	baseURL, key := os.Getenv("AF_BASE_URL"), os.Getenv("AF_API_KEY")
	if baseURL == "" || os.Getenv("AF_MODEL") == "" {
		return errors.New("chat: set AF_BASE_URL and AF_MODEL (and AF_API_KEY if the endpoint needs one)")
	}
	if key == "" {
		key = "none" // see cmdRun
	}
	model := *chatModel
	if model == "" {
		model = os.Getenv("AF_MODEL")
	}
	db, ctx, err := openStore(ctx, *dbPath)
	if err != nil {
		return err
	}
	defer db.Close()

	// The sessions it posts run with the board flags given here, over the
	// settings an earlier turn of the conversation recorded.
	base := board.Defaults()
	if *cont != "" {
		parent, err := db.FindRun(ctx, *cont)
		if err != nil {
			return fmt.Errorf("chat: --continue %s: %w", *cont, err)
		}
		if c, ok := board.ChatBoardConfig(parent); ok {
			base = c
		}
	}
	// Role models the person did not choose stay empty in the drafts: the
	// endpoint's default model when the draft is run, not this chat's own.
	bf.keepEmptyModels = true
	cfg, err := bf.apply(base)
	if err != nil {
		return fmt.Errorf("chat: board settings: %w", err)
	}
	reviewFixed := bf.isSet("decider") || bf.briefReview != nil
	switch *review {
	case "auto":
	case "on", "off":
		if bf.isSet("decider") {
			return errors.New("chat: give --review or --decider, not both")
		}
		cfg.GoalDecider, reviewFixed = map[string]string{"on": board.DeciderReviewer, "off": board.DeciderPlanner}[*review], true
	default:
		return fmt.Errorf("chat: --review must be auto, on or off, not %q", *review)
	}
	if bf.briefGoal != "" {
		return errors.New("chat: the --brief file names a goal, which af chat does not use (the chat agent posts goals); leave it out")
	}
	// Sessions from the chat hold an unanswered question for the person
	// (who is often away) unless they chose otherwise.
	if !bf.isSet("unanswered") && bf.briefUnanswered == "" {
		cfg.Escalation.Unanswered = board.UnansweredHold
	}
	// Who answers a --decision: the person, or an in-page agent on the
	// person's behalf when the viewer started this turn for one
	// (--started-by viewer:agent:NAME), recorded as such.
	by := store.ChatStarterBy(*startedBy)
	if *decision != "" || *decAnswer != "" {
		note, err := answerDecision(ctx, db, *decision, *decAnswer, *decNote, by, out)
		if err != nil {
			return fmt.Errorf("chat: %w", err)
		}
		if strings.TrimSpace(*message) == "" {
			*message = note
		} else {
			*message = "(" + note + ")\n\n" + *message
		}
	}
	pc := providerConfig(baseURL, key, model)
	served := watchServed(&pc)
	prov, err := llm.NewProvider(pc)
	if err != nil {
		return err
	}
	turn := &board.ChatTurn{
		DB: db,
		Chat: &board.Chat{DB: db, Config: cfg, Endpoint: *endpointName, MaxWait: *maxWait,
			Limits:    board.ChatLimits{MaxGoalsPerTurn: *maxGoals, MaxRunningSessions: *maxRunning, MaxSessions: *maxSessions},
			StartedBy: *startedBy, ReviewFixed: reviewFixed, NoWeb: os.Getenv(web.EnvOff) != "", NoBox: noBox(db), Facts: board.FactsFromEnv(), Ceiling: board.CeilingFromEnv()},
		Spec: board.AgentSpec{Provider: prov, Model: model, Endpoint: baseURL, Policy: policy.None{}, Served: served.Served,
			Extra: map[string]any{"base_url": redactURL(baseURL)}},
		MaxTurns: *chatTurns, MaxDuration: *chatTimeout, NonStreaming: cfg.NonStreaming,
		OnFresh: func(parent string) {
			fmt.Fprintf(out, "(turn %s left no reply to continue from, so this message starts afresh, without the earlier conversation)\n", parent)
		},
	}
	if *message != "" {
		_, err := chatOnce(ctx, turn, *cont, *message, out)
		return err
	}
	return chatREPL(ctx, turn, *cont, out)
}

// chatOnce runs one turn and prints the reply and the run id to continue
// from.
func chatOnce(ctx context.Context, turn *board.ChatTurn, parent, message string, out io.Writer) (string, error) {
	res, err := turn.RunTurn(ctx, parent, message)
	if err != nil {
		return res.RunID, err // a run that started is still the one to continue from
	}
	if text := strings.TrimSpace(res.Text); text != "" {
		fmt.Fprintf(out, "%s\n", text)
	}
	if res.Err != nil {
		fmt.Fprintf(out, "(the chat agent stopped: %s: %v)\n", res.Reason, res.Err)
	}
	fmt.Fprintf(out, "run: %s\n", res.RunID)
	return res.RunID, nil
}

// chatREPL reads one message per line until EOF or "/quit".
func chatREPL(ctx context.Context, turn *board.ChatTurn, parent string, out io.Writer) error {
	fmt.Fprintln(out, "Chat with the board's chat agent. One message per line; /quit or end of input to leave.")
	sc := bufio.NewScanner(chatStdin)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for {
		fmt.Fprint(out, "> ")
		if !sc.Scan() {
			fmt.Fprintln(out)
			return sc.Err()
		}
		line := strings.TrimSpace(sc.Text())
		switch line {
		case "":
			continue
		case "/quit", "/exit":
			return nil
		}
		if rest, ok := strings.CutPrefix(line, "/answer "); ok {
			// /answer SESSION DECISION OPTION: recorded as the person's
			// answer, then told to the chat agent as this turn's message.
			f := strings.Fields(rest)
			if len(f) < 3 {
				fmt.Fprintln(out, "usage: /answer SESSION DECISION OPTION (the option exactly as listed)")
				continue
			}
			note, err := answerDecision(ctx, turn.DB, f[0]+"/"+f[1], strings.Join(f[2:], " "), "", "person (af chat)", out)
			if err != nil {
				fmt.Fprintf(out, "error: %v\n", err)
				continue
			}
			line = note
		}
		id, err := chatOnce(ctx, turn, parent, line, out)
		if id != "" {
			parent = id
		}
		if err != nil {
			fmt.Fprintf(out, "error: %v\n", err)
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
	}
}

// answerDecision records the person's answer to a decision named
// SESSION/DECISION and returns a sentence saying so, for the chat turn.
func answerDecision(ctx context.Context, db store.JobStore, ref, answer, note, by string, out io.Writer) (string, error) {
	sessionID, did, ok := strings.Cut(strings.TrimSpace(ref), "/")
	if !ok || sessionID == "" || did == "" {
		return "", errors.New("--decision is SESSION/DECISION, e.g. S20261223-101500.123456/D1")
	}
	if strings.TrimSpace(answer) == "" {
		d, err := db.GetDecision(ctx, sessionID, did)
		if err != nil {
			return "", err
		}
		return "", fmt.Errorf("give --decision-answer, one of: %s", strings.Join(d.Options, " | "))
	}
	d, err := db.AnswerDecision(ctx, sessionID, did, answer, note, by, store.Actor{Agent: "af chat"})
	if err != nil {
		return "", fmt.Errorf("decision %s: %w", ref, err)
	}
	fmt.Fprintf(out, "(answered decision %s of session %s: %s)\n", d.ID, sessionID, d.Answer)
	return fmt.Sprintf("I answered decision %s of session %s: %s", d.ID, sessionID, d.Answer), nil
}
