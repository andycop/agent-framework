package serve

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/store"
)

// maxCommandsListed is how many of a session's commands its page lists, the
// newest; the counts are of all of them, and an export lists all.
const maxCommandsListed = 200

// errNoBox is why box.enabled cannot be turned on here.
var errNoBox = errors.New("there is no box here to run commands in: only the app container has one (./run app up)")

// errNoProxy is why box.network cannot be turned on here.
var errNoProxy = errors.New("commands cannot reach websites here: only the app container, started with an up-to-date ./run app up, has a proxy for them")

// sessionCommandsJSON is what a session's team may run in the box and has run
// (the key "commands" of a session's payload): null for a session that may
// run none and never asked to.
type sessionCommandsJSON struct {
	store.CommandUse
	// Commands are the newest maxCommandsListed, oldest first.
	Commands []store.CommandRun `json:"commands"`
	// Truncated: there are older ones.
	Truncated bool `json:"truncated"`
}

func sessionCommands(ctx context.Context, db *store.DB, id string, limit int) (*sessionCommandsJSON, error) {
	u, err := db.SessionCommands(ctx, id)
	if err != nil || !u.Any() {
		return nil, err
	}
	cs, err := db.Commands(ctx, id, limit)
	return &sessionCommandsJSON{CommandUse: u, Commands: cs, Truncated: len(cs) < u.All()}, err
}

// boxEnv tells the jobs that plan (chat and board) that this server has no
// box (box.EnvOff), so that no agent is offered run_command.
func (s *Server) boxEnv(spec LaunchSpec) LaunchSpec {
	if s.noBox && (spec.Subcommand == "chat" || spec.Subcommand == "board") {
		spec.Env = append(slices.Clone(spec.Env), box.EnvOff+"=1")
	}
	return spec
}

// withoutOutput is an event's data for the event list. A command's output is
// left out: it is in the list of commands already.
func withoutOutput(typ, data string) string {
	var m map[string]json.RawMessage
	if typ != store.EventCommand || json.Unmarshal([]byte(data), &m) != nil || m["output"] == nil {
		return data
	}
	delete(m, "output")
	b, err := json.Marshal(m)
	if err != nil {
		return data
	}
	return string(b)
}
