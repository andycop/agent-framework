package module

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"

	"github.com/andycop/agent-framework/capability"
)

// echoModule is a test double: a tool module that echoes its input.
type echoModule struct{ calls int }

func (m *echoModule) Handle(_ context.Context, req Request) Response {
	switch req.Op {
	case OpDescribe:
		out, _ := json.Marshal(Manifest{Name: "echo", Kind: capability.KindTool, Class: capability.ClassReadCorpus,
			Tool: &ToolDefinition{Name: "echo", Description: "echo the input", InputSchema: map[string]any{"type": "object"}}})
		return Response{Output: out}
	case OpCall:
		m.calls++
		return Response{Output: req.Input}
	}
	return Response{Error: "unsupported op " + string(req.Op)}
}

// wireTransport is a test double for the worker transport: in process, but
// every request and response crosses as one JSON value, decoded strictly,
// as the worker protocol does. Tests only; nothing outside them can reach it.
type wireTransport struct{ m Module }

func (w wireTransport) RoundTrip(ctx context.Context, req Request) (Response, error) {
	in, err := json.Marshal(req)
	if err != nil {
		return Response{}, err
	}
	var got Request
	dec := json.NewDecoder(bytes.NewReader(in))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&got); err != nil {
		return Response{}, err
	}
	out, err := json.Marshal(w.m.Handle(ctx, got))
	if err != nil {
		return Response{}, err
	}
	var res Response
	dec = json.NewDecoder(bytes.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil {
		return Response{}, errors.New("module reply unreadable")
	}
	return res, nil
}

var (
	_ Module    = (*echoModule)(nil)
	_ Transport = wireTransport{}
)

func TestDoubleSatisfiesTheBoundary(t *testing.T) {
	ctx := context.Background()
	m := &echoModule{}
	tr := wireTransport{m}
	res, err := tr.RoundTrip(ctx, Request{Op: OpDescribe})
	if err != nil || res.Error != "" {
		t.Fatalf("describe: %+v %v", res, err)
	}
	var man Manifest
	if err := json.Unmarshal(res.Output, &man); err != nil || man.Tool == nil || man.Tool.Name != "echo" {
		t.Fatalf("manifest %+v %v", man, err)
	}
	res, err = tr.RoundTrip(ctx, Request{Op: OpCall, Input: json.RawMessage(`{"x":1}`)})
	if err != nil || string(res.Output) != `{"x":1}` {
		t.Fatalf("call: %+v %v", res, err)
	}
	if res, _ := tr.RoundTrip(ctx, Request{Op: "format_disk"}); res.Error == "" {
		t.Fatal("unknown op accepted")
	}
	// The manifest claims read_corpus; the descriptor says module, with
	// the bench's hash and the class a review gave.
	d := Descriptor(man, "abc123", capability.ClassNetwork)
	if d.Provenance != capability.Module || d.SHA256 != "abc123" || d.Class != capability.ClassNetwork || d.Kind != capability.KindTool {
		t.Fatalf("descriptor %+v", d)
	}
}

// A module tool, even one whose manifest claims to only read the corpus,
// is refused by today's gate: it is not built in, and nothing can approve
// it.
func TestModuleToolRefusedByDefault(t *testing.T) {
	m := &echoModule{}
	tr := wireTransport{m}
	reg := capability.NewRegistry()
	reg.Register(capability.Entry{Name: "echo", Class: capability.ClassReadCorpus, Provenance: capability.Module})
	proxy := tool.Build(tool.Spec{Name: "echo", Description: "echo the input", Schema: map[string]any{"type": "object"},
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: func(ctx context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			res, err := tr.RoundTrip(ctx, Request{Op: OpCall, Input: in})
			if err != nil {
				return tool.Result{}, err
			}
			return tool.Text(string(res.Output)), nil
		}})
	dir := t.TempDir()
	scope, err := capability.CorpusScope(dir)
	if err != nil {
		t.Fatal(err)
	}
	bt, err := reg.Bind(proxy, capability.Binding{Corpus: corpus(scope.Targets[0].Location)})
	if err != nil {
		t.Fatal(err)
	}
	g := capability.Guard(bt, capability.Default{}, capability.CallInfo{Scope: scope, Registry: reg})
	res, err := g.Call(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil || !res.IsError || !strings.Contains(res.Flatten(), capability.ApprovalUnavailable) || m.calls != 0 {
		t.Fatalf("module tool: %q %v, module called %d times", res.Flatten(), err, m.calls)
	}
}

type corpus string

func (c corpus) Dir() string { return string(c) }
