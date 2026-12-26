//go:build windows

package selftest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// mkfifo is Unix only: Windows named pipes live in \\.\pipe\, not in
// directories.
func mkfifo(string) error { return errors.ErrUnsupported }

func unblockFIFO(string) {}

// systemTool returns the path of a program in System32, falling back to the
// bare name.
func systemTool(name string) string {
	if root := os.Getenv("SystemRoot"); root != "" {
		p := filepath.Join(root, "System32", name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return name
}

// makeJunction creates a directory junction at link pointing to target with
// "mklink /J", which needs no privilege (unlike a symlink).
func makeJunction(target, link string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	abs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	out, err := exec.CommandContext(ctx, systemTool("cmd.exe"), "/d", "/c", "mklink", "/J", link, abs).CombinedOutput()
	if err != nil {
		return fmt.Errorf("mklink /J: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// observeACL returns what icacls reports for path, for the report only.
func observeACL(path string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, systemTool("icacls.exe"), path).CombinedOutput()
	if err != nil {
		return fmt.Sprintf("(icacls failed: %v)", err)
	}
	var lines []string
	for _, l := range strings.Split(string(out), "\n") {
		l = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), path))
		if l == "" || strings.HasPrefix(l, "Successfully") {
			continue
		}
		lines = append(lines, l)
	}
	return strings.Join(lines, " | ")
}

// makeUnreadable is not attempted on Windows: file modes there only set the
// read-only attribute, which does not stop reading.
func makeUnreadable(string) error { return errors.ErrUnsupported }
