// Package module is the boundary a loadable tool or context policy would sit
// behind. It is a set of types and nothing else: there is no loader, no flag,
// no configuration key, and no way to reach a module from the command line,
// the viewer or window.af. Loadable modules are held (docs/foundations.md);
// this package exists so that, when they are agreed, they plug in here and
// nowhere else.
//
// # Shape
//
// A module runs on the far side of a process boundary. The bench never calls
// module code in its own process: it sends one Request and reads one
// Response through a Transport. The only transport this boundary is defined
// over is the separate-process worker protocol of the script policy
// (scriptpolicy/isolate.go and worker.go): the bench starts a child process,
// writes one JSON value to its standard input, reads one JSON value from its
// standard output, and the child exits.
//
// # Security assumptions
//
// Any transport, and any loader that is ever written, must keep all of these.
// A review must confirm each before modules are switched on.
//
//   - A module is hostile code. Nothing it says is trusted, including its
//     Manifest.
//   - It runs in a separate process with a clean environment (no API key, no
//     endpoint, nothing inherited), a temporary working directory, a memory
//     limit where the platform has one, and a wall-clock deadline after which
//     the process is killed. Input and output are capped; a reply that is too
//     large, malformed, or carries unknown fields is an error.
//   - One request, one response, then the process exits. No state survives
//     between requests unless the bench sends it in the next Request.
//   - The bench passes no open files, sockets or database handles. Whatever a
//     tool module needs to read, the bench reads (through its own confined
//     tools) and sends in Request.Input.
//   - Provenance and hash are the bench's, not the module's: the descriptor
//     says capability.Module and the SHA-256 the bench computed over the
//     bytes it loaded. The class is the one given when the module was
//     reviewed for loading, never the one the manifest claims.
//   - Every call to a module tool still passes the approval gate. The
//     default gate puts any tool that is not built in to the approver, and
//     today's approver refuses, so a module tool cannot run even if one were
//     somehow registered.
//   - The bench's proxy for a module tool is bound directly under the
//     module's own registry entry (provenance capability.Module) and never
//     implements capability.Unwrapper, so it cannot be identified as, or
//     borrow the binding of, a built-in tool. Unwrap is for in-repo Go
//     wrappers only (see capability.Unwrapper).
//   - A separate process is not a sandbox: on its own it does not stop a
//     module reaching the network or the file system. That needs the
//     container (build plan track A) with its network restricted. No loader
//     may be switched on outside it.
package module

import (
	"context"
	"encoding/json"

	"github.com/andycop/agent-framework/capability"
)

// Op names what a Request asks of a module.
type Op string

const (
	// OpDescribe asks for the module's Manifest (as Response.Output).
	OpDescribe Op = "describe"
	// OpCall asks a tool module to run one tool call; Input is the call's
	// arguments as the model sent them, Output the tool's text.
	OpCall Op = "call"
	// OpDecide asks a policy module for its decisions on one context
	// request; Input and Output use the script policy's request and
	// decision shapes (scriptpolicy.Request, scriptpolicy.Decision).
	OpDecide Op = "decide"
)

// Request is the one JSON value the bench writes to a module's worker.
type Request struct {
	Op    Op              `json:"op"`
	Input json.RawMessage `json:"input,omitempty"`
}

// Response is the one JSON value a module's worker writes back. A non-empty
// Error means the request failed; Output is then ignored.
type Response struct {
	Output json.RawMessage `json:"output,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// ToolDefinition is what a tool module would offer the model.
type ToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

// Manifest is what a module says about itself, in reply to OpDescribe. It
// is a claim for a person to review, not a fact (see the package comment).
type Manifest struct {
	Name string          `json:"name"`
	Kind capability.Kind `json:"kind"`
	// Tool is set for a tool module.
	Tool *ToolDefinition `json:"tool,omitempty"`
	// Class is the class a tool module claims (what it reaches).
	Class capability.Class `json:"class,omitempty"`
	// Targets are what it asks to reach; each would have to lie inside a
	// run's scope.
	Targets []capability.Target `json:"targets,omitempty"`
}

// Module is what a loadable tool or context policy implements. It runs in
// the worker process, on the far side of the boundary; the bench only ever
// reaches it through a Transport.
type Module interface {
	Handle(ctx context.Context, req Request) Response
}

// Transport carries one Request to a module in a separate process and
// returns its Response. It is the only way the bench may reach a module, and
// it must keep every assumption in the package comment. An error means the
// exchange itself failed (the process could not start, was killed, or
// replied with something unreadable); a module's own failure comes back as
// Response.Error.
type Transport interface {
	RoundTrip(ctx context.Context, req Request) (Response, error)
}

// Descriptor is how a module would be described in a run record: provenance
// capability.Module, the SHA-256 the bench computed over the module's bytes
// (sum), and the class a review assigned (reviewed), whatever the manifest
// claims.
func Descriptor(m Manifest, sum string, reviewed capability.Class) capability.Descriptor {
	d := capability.Descriptor{Kind: m.Kind, Name: m.Name, Provenance: capability.Module, SHA256: sum}
	if m.Kind == capability.KindTool {
		d.Class = reviewed
	}
	return d
}
