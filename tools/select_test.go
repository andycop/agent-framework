package tools

import (
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/tool"
)

// allTools builds every registered tool, default or not.
func allTools(t *testing.T, r *Root) []tool.CoreTool {
	t.Helper()
	cts, err := Select(r, Names())
	if err != nil {
		t.Fatal(err)
	}
	return cts
}

func toolNames(cts []tool.CoreTool) []string {
	var out []string
	for _, ct := range cts {
		out = append(out, ct.Name())
	}
	return out
}

func TestDefaultNames(t *testing.T) {
	want := []string{"read_file", "grep", "list_dir", "glob", "file_info", "tail"}
	if got := DefaultNames(); !slices.Equal(got, want) {
		t.Fatalf("DefaultNames = %v, want %v", got, want)
	}
	for _, opt := range []string{"count_matches", "read_lines"} {
		if slices.Contains(DefaultNames(), opt) {
			t.Fatalf("%s must not be in the default set", opt)
		}
		if !slices.Contains(Names(), opt) {
			t.Fatalf("%s must still be selectable", opt)
		}
	}
}

func TestNames(t *testing.T) {
	names := Names()
	if !sort.StringsAreSorted(names) {
		t.Fatalf("Names not sorted: %v", names)
	}
	if !slices.Contains(names, "count_matches") {
		t.Fatalf("count_matches not selectable: %v", names)
	}
	for _, d := range DefaultNames() {
		if !slices.Contains(names, d) {
			t.Errorf("default %q missing from Names", d)
		}
	}
	if c := slices.Compact(slices.Clone(names)); len(c) != len(names) {
		t.Fatalf("Names has duplicates: %v", names)
	}
	// Every registered tool builds, under its own name, and is read-only.
	r, _ := setup(t)
	cts := allTools(t, r)
	if got := toolNames(cts); !slices.Equal(got, names) {
		t.Fatalf("built %v, want %v", got, names)
	}
	for _, ct := range cts {
		if !ct.IsReadOnly(nil) {
			t.Errorf("%s is not read-only", ct.Name())
		}
	}
}

func TestSelect(t *testing.T) {
	r, _ := setup(t)
	for _, empty := range [][]string{nil, {}} {
		cts, err := Select(r, empty)
		if err != nil || !slices.Equal(toolNames(cts), DefaultNames()) {
			t.Fatalf("Select(%v) = %v, %v; want the default set", empty, toolNames(cts), err)
		}
	}
	cts, err := Select(r, []string{"count_matches", " tail "})
	if err != nil || !slices.Equal(toolNames(cts), []string{"count_matches", "tail"}) {
		t.Fatalf("Select keeps order and trims = %v, %v", toolNames(cts), err)
	}
	for _, bad := range []struct {
		names []string
		want  string
	}{
		{[]string{"grep", "nope"}, `unknown tool "nope"`},
		{[]string{""}, `unknown tool ""`},
		{[]string{"grep", " grep"}, `"grep" named twice`},
	} {
		if _, err := Select(r, bad.names); err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("Select(%q) = %v, want error containing %s", bad.names, err, bad.want)
		}
	}
}
