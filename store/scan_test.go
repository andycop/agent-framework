package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every read goes through scan, which counts what it loads: a column read
// past it would not be bounded.
func TestEveryReadIsCounted(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) < 10 {
		t.Fatal(files, err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if f == "limits.go" {
			want = 1 // scan itself
		}
		if n := strings.Count(string(b), ".Scan(") + strings.Count(string(b), "\tScan("); n != want && !strings.HasSuffix(f, "_test.go") {
			t.Errorf("%s has %d reads that are not counted", f, n-want)
		}
	}
}
