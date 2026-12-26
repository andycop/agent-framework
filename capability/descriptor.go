// Package capability holds the seams that held features will plug into:
// what a tool or context policy is (its descriptor), where it came from
// (provenance), what it may touch (its class and a run's scope), and the one
// approval gate every tool call passes through before it executes.
//
// Nothing here adds a capability. Today every registered tool is built in;
// the only classes the default gate allows are reading the corpus and
// coordinating on the run's own board; the network and acting classes, and
// the script and module provenances, exist so that the record and the gate
// already have a place for them. See docs/foundations.md.
package capability

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"runtime/debug"
	"sync"
)

// Kind says what a descriptor describes.
type Kind string

const (
	KindTool   Kind = "tool"
	KindPolicy Kind = "policy"
)

// Class is what a tool can reach. The default gate decides on it.
type Class string

const (
	// ClassReadCorpus tools read files inside the run's corpus folder and
	// nothing else. The operating system confines them (see package tools).
	ClassReadCorpus Class = "read_corpus"
	// ClassBoard tools read and write blackboard sessions in the bench's
	// database (tasks, findings, goals) and start nothing. One of them,
	// wait_session, can block for a while (up to its stated cap) waiting
	// for a session to end.
	ClassBoard Class = "board"
	// ClassLaunch tools start new work: post_goal creates a board session
	// and starts a runner process for it, which then makes model calls of
	// its own within that session's limits. It is a class of its own so an
	// approver sees it as what it is; today's default gate allows it when
	// built in.
	ClassLaunch Class = "launch"
	// ClassNetwork tools would reach a host over the network. None exists;
	// the default gate refuses the class.
	ClassNetwork Class = "network"
	// ClassAct tools would change something on a system outside the bench.
	// None exists; the default gate refuses the class.
	ClassAct Class = "act"
)

// Provenance is where a tool or policy came from.
type Provenance string

const (
	// Builtin: compiled into this binary.
	Builtin Provenance = "builtin"
	// Script: source text given at run time, run in a separate worker
	// process (today only the script context policy).
	Script Provenance = "script"
	// Module: loaded from outside the binary through the module boundary
	// (package module). Nothing loads one; the value is reserved.
	Module Provenance = "module"
	// Recorded: a tool definition copied from a recorded run's
	// config_json (tool_schemas), sent as a schema only by a step fork.
	// Its hash is of that stored definition. No registry binds it, so the
	// gate refuses it if it is ever called; nothing runs it.
	Recorded Provenance = "recorded"
)

// Descriptor describes one tool or context policy a run had. Tools and
// policies are described the same way, so the run record answers "what did
// this run have, and where did each part come from" in one shape.
type Descriptor struct {
	Kind       Kind       `json:"kind"`
	Name       string     `json:"name"`
	Class      Class      `json:"class,omitempty"` // tools only
	Provenance Provenance `json:"provenance"`
	// Version is the build of the binary for built-in parts (its VCS
	// revision when the build recorded one), empty when unknown.
	Version string `json:"version,omitempty"`
	// SHA256 is the content hash in hex: for a tool, of the definition the
	// model is sent (name, description, prompt, input schema); for a script
	// policy, of its source. Empty for a built-in policy, whose content is
	// the binary (see Version).
	SHA256 string `json:"sha256,omitempty"`
}

// Describer is implemented by a context policy that describes itself (the
// script policy does). Any other policy is described as built in.
type Describer interface {
	Descriptor() Descriptor
}

// DescribePolicy returns the descriptor of a context policy: its own if it
// implements Describer, otherwise a built-in one named by name.
func DescribePolicy(p any, name string) Descriptor {
	if d, ok := p.(Describer); ok {
		out := d.Descriptor()
		out.Kind = KindPolicy
		return out
	}
	return Descriptor{Kind: KindPolicy, Name: name, Provenance: Builtin, Version: BuildVersion()}
}

var buildVersion = sync.OnceValue(func() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	rev, dirty := "", false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev != "" && dirty {
		rev += "+modified"
	}
	return rev
})

// BuildVersion is the VCS revision this binary was built from, with
// "+modified" when the tree had uncommitted changes, or "" when the build
// did not record one.
func BuildVersion() string { return buildVersion() }

// definitionHash hashes a tool definition as the model is sent it.
// encoding/json writes map keys in sorted order, so equal definitions hash
// alike.
func definitionHash(name, description, prompt string, schema map[string]any) string {
	raw, err := json.Marshal(struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Prompt      string         `json:"prompt"`
		InputSchema map[string]any `json:"input_schema"`
	}{name, description, prompt, schema})
	if err != nil {
		return ""
	}
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}
