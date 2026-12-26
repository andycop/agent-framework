package board

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Autumn-27/norma/tool"
)

// ToolSchemas returns the board tools a run of role was given, in the order
// it was given them, as schema-only tools: the same name, description,
// prompt, input schema and read-only and concurrency flags (byte-identical
// to what the run sent), but Call returns an error and nothing touches a
// database. It is for replaying a recorded board or chat run's requests
// (for example a step-mode fork) without executing anything.
//
// cfg is the run's board configuration: for a planner, worker or reviewer
// run, its session's config_json (ParseConfig); for a chat run, the run's
// "board_config" (ChatBoardConfig). chatMaxWait is a chat run's recorded
// "chat_max_wait" (zero means the default); it appears in wait_session's
// description.
//
// File tools are not included. A board run's full tool list is its file
// tools, FileTools(root, cfg.Role(role).Tools), followed by these; a chat
// run started by af chat has no file tools, only these.
func ToolSchemas(role string, cfg Config, chatMaxWait time.Duration) ([]tool.CoreTool, error) {
	b := &Board{Config: cfg}
	a := &Agent{Role: role, Name: role}
	var ts []tool.CoreTool
	switch role {
	case RolePlanner:
		ts = b.PlannerTools(a)
	case RoleWorker:
		ts = b.WorkerTools(a)
	case RoleReviewer:
		ts = b.ReviewerTools(a)
	case RoleChat:
		ts = (&Chat{Config: cfg, MaxWait: chatMaxWait}).ChatTools(a)
	default:
		return nil, fmt.Errorf("board: no tools for role %q", role)
	}
	out := make([]tool.CoreTool, len(ts))
	for i, t := range ts {
		out[i] = schemaOnly{t}
	}
	return out, nil
}

// errSchemaOnly is what a schema-only tool returns when called.
var errSchemaOnly = errors.New("board: this tool is a schema only and cannot be run")

// schemaOnly is a tool with its schema and flags but no behaviour.
type schemaOnly struct{ tool.CoreTool }

func (schemaOnly) Call(context.Context, json.RawMessage, *tool.ToolContext) (tool.Result, error) {
	return tool.Result{}, errSchemaOnly
}
