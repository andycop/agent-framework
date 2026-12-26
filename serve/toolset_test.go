package serve

import (
	"slices"
	"testing"

	"github.com/andycop/agent-framework/capability"
	"github.com/andycop/agent-framework/tools"
)

// readOnlyTools is every tool name tools.Names() offers today: file tools
// that only read inside a run's corpus folder.
var readOnlyTools = []string{"count_matches", "file_info", "glob", "grep", "list_dir", "read_file", "read_lines", "tail"}

// TestToolNamesStayReadOnly pins the tools a run can be offered (and so the
// tools the viewer's launches can name) to the current read-only set. The
// container (README.md, "The whole app in a container: ./run app") and
// docs/foundations.md (S1, Tool registry) rest on runs only reading their
// corpus. A tool that executes anything or reaches the network makes this
// fail on purpose: before changing the list, update both documents and the
// container's isolation for what the new tool can do.
func TestToolNamesStayReadOnly(t *testing.T) {
	got := tools.Names()
	if !slices.Equal(got, readOnlyTools) {
		t.Fatalf("tools.Names() = %v, want %v.\nA tool was added or removed. If it can execute anything or reach the network, "+
			"the container's guarantees change: update docs/foundations.md (S1) and README.md (The whole app in a container) "+
			"before updating readOnlyTools in this test.", got, readOnlyTools)
	}
	for _, name := range got {
		e, ok := capability.Tools.Lookup(name)
		if !ok || e.Class != capability.ClassReadCorpus || e.Provenance != capability.Builtin {
			t.Errorf("tool %s: registered=%v class=%q provenance=%q, want a built-in %q tool (see docs/foundations.md S1)",
				name, ok, e.Class, e.Provenance, capability.ClassReadCorpus)
		}
	}
}
