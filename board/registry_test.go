package board

import (
	"testing"

	"github.com/andycop/agent-framework/capability"
)

// post_goal starts work, so it is registered as a launch tool; the other
// board and chat tools only touch board sessions.
func TestBoardToolClasses(t *testing.T) {
	for _, n := range boardToolNames {
		if e, ok := capability.Tools.Lookup(n); !ok || e.Class != capability.ClassBoard || e.Provenance != capability.Builtin {
			t.Fatalf("%s: %+v %v", n, e, ok)
		}
	}
	if e, ok := capability.Tools.Lookup("post_goal"); !ok || e.Class != capability.ClassLaunch {
		t.Fatalf("post_goal: %+v %v", e, ok)
	}
	c := &Chat{}
	for _, ct := range c.ChatTools(&Agent{Role: RoleChat, Name: "chat"}) {
		b, ok := capability.Describe(ct)
		want := capability.ClassBoard
		if ct.Name() == "post_goal" {
			want = capability.ClassLaunch
		}
		if !ok || b.Descriptor.Class != want {
			t.Fatalf("%s: %+v %v", ct.Name(), b, ok)
		}
	}
}
