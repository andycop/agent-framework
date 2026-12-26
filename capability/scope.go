package capability

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// TargetKind is what sort of thing a target is.
type TargetKind string

const (
	// TargetFolder is a directory on this machine (today: a corpus).
	TargetFolder TargetKind = "folder"
	// TargetSite is a web site, named by host. Not implemented: no tool
	// reaches one, and Scope.Covers never covers one.
	TargetSite TargetKind = "site"
	// TargetSystem is a system a tool would act on. Not implemented, as
	// for TargetSite.
	TargetSystem TargetKind = "system"
)

// Target is one named thing a run may touch, or that a tool is bound to.
type Target struct {
	Kind TargetKind `json:"kind"`
	// Name is a label for people ("corpus").
	Name string `json:"name,omitempty"`
	// Location identifies it: for a folder, the absolute path with
	// symbolic links resolved; for a site or system, its address.
	Location string `json:"location"`
}

func (t Target) String() string {
	if t.Name != "" {
		return fmt.Sprintf("%s %s (%s)", t.Kind, t.Name, t.Location)
	}
	return fmt.Sprintf("%s %s", t.Kind, t.Location)
}

// Scope is the set of targets a run may touch. Today it is the corpus
// folder. The brief will later name sites and systems here; until those
// kinds are implemented, Covers refuses them.
//
// The scope says which targets; it does not police paths inside a folder.
// That is done by the file tools themselves, through os.Root, which the
// operating system enforces (package tools). The gate checks only that the
// folder a tool is bound to lies inside the scope, so the two checks cannot
// drift apart: neither re-implements the other.
type Scope struct {
	Targets []Target `json:"targets"`
}

// IsZero reports whether the scope names no target.
func (s Scope) IsZero() bool { return len(s.Targets) == 0 }

// ErrNotFolder is returned by ResolveFolder for a path that is not a
// directory.
var ErrNotFolder = errors.New("not a directory")

// ResolveFolder is the one way a folder path becomes a location: absolute,
// cleaned (no trailing separator), with every symbolic link resolved, and
// checked to be a directory. Package tools resolves a root with it and
// FolderTarget resolves a scope folder with it, so a tool's bound folder
// and the scope given the same path are the same string.
func ResolveFolder(dir string) (string, error) {
	if dir == "" {
		return "", errors.New("capability: empty folder")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("capability: %s: %w", dir, ErrNotFolder)
	}
	return real, nil
}

// FolderTarget returns a folder target for dir, resolved by ResolveFolder.
func FolderTarget(name, dir string) (Target, error) {
	real, err := ResolveFolder(dir)
	if err != nil {
		return Target{}, err
	}
	return Target{Kind: TargetFolder, Name: name, Location: real}, nil
}

// CorpusScope is the scope of a run that reads one corpus folder: today's
// only kind of scope.
func CorpusScope(dir string) (Scope, error) {
	t, err := FolderTarget("corpus", dir)
	if err != nil {
		return Scope{}, err
	}
	return Scope{Targets: []Target{t}}, nil
}

// Covers reports whether t lies inside the scope, and when it does not,
// why. A folder is covered by a scope folder that is it or contains it.
// Sites and systems are never covered: those kinds are not implemented.
func (s Scope) Covers(t Target) (bool, string) {
	switch t.Kind {
	case TargetFolder:
	case TargetSite, TargetSystem:
		return false, fmt.Sprintf("targets of kind %q are not implemented, so no %s is in any run's scope", t.Kind, t.Kind)
	default:
		return false, fmt.Sprintf("unknown target kind %q", t.Kind)
	}
	if t.Location == "" || !filepath.IsAbs(t.Location) {
		return false, "the tool's folder is not an absolute path"
	}
	for _, f := range s.Targets {
		if f.Kind != TargetFolder || f.Location == "" {
			continue
		}
		rel, err := filepath.Rel(f.Location, t.Location)
		if err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return true, ""
		}
	}
	if s.IsZero() {
		return false, "the run's scope names no folder"
	}
	return false, "the tool's folder is outside the run's scope"
}
