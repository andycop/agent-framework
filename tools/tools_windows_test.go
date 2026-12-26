package tools

import (
	"errors"
	"testing"
)

// Windows path forms that must not reach outside the root. Only built and run
// on Windows.
func TestWindowsPathFormsAreRefused(t *testing.T) {
	r, _ := setup(t)
	for _, p := range []string{
		`C:\Windows\win.ini`,
		`C:/Windows/win.ini`,
		`C:app.log`,
		`\app.log`,
		`\\server\share\file.txt`,
		`//server/share/file.txt`,
		`\\?\C:\Windows\win.ini`,
		`\\.\pipe\x`,
		`NUL`,
		`sub\COM1`,
		`con`,
		`CONIN$`,
		`sub\..\..\outside\secret.txt`,
	} {
		if _, err := r.Resolve(p); !errors.Is(err, ErrEscape) {
			t.Errorf("Resolve(%q) = %v, want ErrEscape", p, err)
		}
	}
	// A backslash is a separator here; results still use forward slashes.
	if got, err := r.Resolve(`sub\notes.txt`); err != nil || got != "sub/notes.txt" {
		t.Errorf(`Resolve("sub\notes.txt") = %q, %v`, got, err)
	}
}

// Glob patterns in Windows forms are refused, and a backslash separates
// segments as it does in paths.
func TestWindowsGlobPatterns(t *testing.T) {
	r, _ := setup(t)
	for _, p := range []string{`C:\*`, `C:/Windows/*`, `C:*`, `\*`, `\\server\share\*`, `//server/share/*`, `sub\..\..\*`} {
		if res := call(t, r.Glob(), map[string]any{"pattern": p}); !res.IsError {
			t.Errorf("glob %q accepted: %q", p, res.Flatten())
		}
	}
	if res := call(t, r.Glob(), map[string]any{"pattern": `sub\*.txt`}); res.IsError || res.Flatten() != "sub/notes.txt" {
		t.Errorf(`glob "sub\*.txt" = %q`, res.Flatten())
	}
}
