package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/adapter"
	"github.com/andycop/agent-framework/board"
	"github.com/andycop/agent-framework/capability"
	"github.com/andycop/agent-framework/fork"
	"github.com/andycop/agent-framework/store"
	"github.com/andycop/agent-framework/tools"
)

// forkTools builds the tools a fork offers: the parent's, by name, in the
// order it recorded them. A board or chat run's board tools post to a live
// session, so such a run can be forked only in step mode, which sends the
// same tool definitions and executes nothing: they are the definitions the
// parent recorded (tool_schemas), as schema-only tools, or for runs
// recorded before those were kept, rebuilt by board.ToolSchemas with its
// file tools bound to root.
func forkTools(ctx context.Context, db store.JobStore, plan fork.Plan, root *tools.Root) ([]tool.CoreTool, error) {
	names := plan.Config.Tools
	if len(names) == 0 {
		names = tools.DefaultNames()
	}
	role := plan.Parent.AgentRole
	if role == "" {
		ts, err := tools.Select(root, names)
		if err != nil {
			return nil, fmt.Errorf("fork: the parent's tools: %w", err)
		}
		return ts, nil
	}
	if err := boardForkable(plan); err != nil {
		return nil, err
	}
	if len(plan.Config.ToolSchemas) > 0 {
		return describeRecorded(recordedTools(plan.Config.ToolSchemas), root, true), nil
	}
	cfg, err := boardConfig(ctx, db, plan.Parent)
	if err != nil {
		return nil, err
	}
	var rec struct {
		Wait board.Duration `json:"chat_max_wait"`
	}
	_ = json.Unmarshal([]byte(plan.Parent.ConfigJSON), &rec) // absent means the default
	boardTools, err := board.ToolSchemas(role, cfg, time.Duration(rec.Wait))
	if err != nil {
		return nil, fmt.Errorf("fork: %w", err)
	}
	byName := map[string]tool.CoreTool{}
	for _, t := range describeRecorded(boardTools, root, false) {
		byName[t.Name()] = t
	}
	var fileNames []string
	for _, n := range names {
		if _, ok := byName[n]; !ok {
			fileNames = append(fileNames, n)
		}
	}
	fileTools, err := board.FileTools(root, fileNames)
	if err != nil {
		return nil, fmt.Errorf("fork: the parent's file tools: %w", err)
	}
	for _, t := range fileTools {
		byName[t.Name()] = t
	}
	out := make([]tool.CoreTool, 0, len(names))
	for _, n := range names {
		t, ok := byName[n]
		if !ok {
			return nil, fmt.Errorf("fork: the parent offered a tool %q that cannot be rebuilt", n)
		}
		out = append(out, t)
	}
	return out, nil
}

// boardForkable refuses a forward-mode fork of a board or chat run.
func boardForkable(plan fork.Plan) error {
	if plan.Parent.AgentRole != "" && plan.Spec.Mode != adapter.ModeStep {
		return fmt.Errorf("fork: run %s is a %s run of the board, whose tools act on a live session; "+
			"only --mode step can fork it (it sends the same tool definitions and executes nothing)", plan.Parent.ID, plan.Parent.AgentRole)
	}
	return nil
}

// boardConfig is the board configuration a board or chat run used: a chat
// run records it; a planner, worker or reviewer run has its session's.
func boardConfig(ctx context.Context, db store.JobStore, run store.Run) (board.Config, error) {
	if run.AgentRole == board.RoleChat {
		cfg, ok := board.ChatBoardConfig(run)
		if !ok {
			return board.Config{}, fmt.Errorf("fork: chat run %s recorded no board configuration", run.ID)
		}
		return cfg, nil
	}
	if run.SessionID == "" {
		return board.Config{}, fmt.Errorf("fork: %s run %s names no session", run.AgentRole, run.ID)
	}
	sess, err := db.GetSession(ctx, run.SessionID)
	if err != nil {
		return board.Config{}, fmt.Errorf("fork: session of run %s: %w", run.ID, err)
	}
	return board.ParseConfig(sess.ConfigJSON)
}

// recordedTools turns recorded definitions into tools that send exactly
// them and refuse to run (a step fork executes nothing).
func recordedTools(schemas []llm.ToolSchema) []tool.CoreTool {
	out := make([]tool.CoreTool, 0, len(schemas))
	for _, s := range schemas {
		out = append(out, tool.Build(tool.Spec{Name: s.Name, Description: s.Description, Schema: s.InputSchema,
			Run: func(context.Context, json.RawMessage, *tool.ToolContext) (tool.Result, error) {
				return tool.Result{}, errors.New("a recorded tool definition only; this fork executes nothing")
			}}))
	}
	return out
}

// describeRecorded describes schema-only tools for the fork's run record.
// Definitions taken from the parent's config_json (fromRecord) are marked
// provenance "recorded", with the hash of the stored definition: they are
// data from the database, not this binary's tools, and the gate refuses
// them. Definitions rebuilt from this binary's code (board.ToolSchemas) are
// bound to the registry entry of their name; a name the registry does not
// know stays unbound and is recorded as unregistered. None of them
// executes: a step fork makes no tool call.
func describeRecorded(ts []tool.CoreTool, root *tools.Root, fromRecord bool) []tool.CoreTool {
	out := make([]tool.CoreTool, len(ts))
	for i, t := range ts {
		out[i] = t
		if _, ok := capability.Describe(t); ok {
			continue
		}
		if fromRecord {
			out[i] = capability.Tools.BindRecorded(t)
			continue
		}
		var b capability.Binding
		if root != nil {
			b.Corpus = root
		}
		if bt, err := capability.Tools.Bind(t, b); err == nil {
			out[i] = bt
		}
	}
	return out
}

// toolDrift compares the definitions the fork's tools will send with the
// ones the parent recorded, and describes the first difference; "" when
// they match or the parent recorded none.
func toolDrift(ts []tool.CoreTool, recorded []llm.ToolSchema) string {
	if len(recorded) == 0 {
		return ""
	}
	norm := func(v any) []byte { // through JSON, so Go and decoded maps compare alike
		raw, _ := json.Marshal(v)
		var back []llm.ToolSchema
		_ = json.Unmarshal(raw, &back)
		raw, _ = json.Marshal(back)
		return raw
	}
	now := tool.NewRegistry(ts...).Schemas()
	if len(now) != len(recorded) {
		return fmt.Sprintf("the parent sent %d tool definitions, this fork sends %d", len(recorded), len(now))
	}
	for i := range now {
		if !bytes.Equal(norm(now[i:i+1]), norm(recorded[i:i+1])) {
			return fmt.Sprintf("tool %d (%s) is defined differently from the parent's %s", i+1, now[i].Name, recorded[i].Name)
		}
	}
	return ""
}
