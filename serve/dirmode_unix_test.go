//go:build unix

package serve

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestDefaultRootTrust: the corpus folder is the default root only when it
// belongs to this user and others cannot write to it.
func TestDefaultRootTrust(t *testing.T) {
	corpus := filepath.Join(t.TempDir(), "corpus")
	if err := os.MkdirAll(filepath.Join(corpus, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	s, h, _ := newWriteServer(t, func(o *Options) { o.CorpusDir = corpus })
	configure(t, h)
	opts := func() launchOptionsJSON {
		var o launchOptionsJSON
		getJSON(t, h, "/api/launch/options", &o)
		return o
	}
	for _, mode := range []fs.FileMode{0o700, 0o755} {
		os.Chmod(corpus, mode)
		if o := opts(); len(o.Roots) != 1 || o.Roots[0] != corpus {
			t.Errorf("mode %04o: roots = %v, hint %q", mode, o.Roots, o.RootsHint)
		}
		if _, err := s.allowedRoot(filepath.Join(corpus, "logs")); err != nil {
			t.Errorf("mode %04o: %v", mode, err)
		}
	}
	for _, mode := range []fs.FileMode{0o775, 0o757, 0o777} {
		os.Chmod(corpus, mode)
		o := opts()
		if len(o.Roots) != 0 || !strings.Contains(o.RootsHint, "No root folders are allowed yet") || !strings.Contains(o.RootsHint, "others can write to it") {
			t.Errorf("mode %04o: roots = %v, hint %q", mode, o.Roots, o.RootsHint)
		}
		if _, err := s.allowedRoot(filepath.Join(corpus, "logs")); err == nil {
			t.Errorf("mode %04o: a run may read the shared corpus", mode)
		}
		var set settingsJSON
		getJSON(t, h, "/api/settings", &set)
		if len(set.Roots) != 0 {
			t.Errorf("mode %04o: settings roots = %v", mode, set.Roots)
		}
	}
	os.Chmod(corpus, 0o700)
	// Setup mode still allows any folder.
	ss, _, _ := newWriteServer(t, func(o *Options) { o.CorpusDir = corpus; o.Setup = true })
	os.Chmod(corpus, 0o777)
	if _, err := ss.allowedRoot(corpus); err != nil {
		t.Errorf("setup mode: %v", err)
	}
	os.Chmod(corpus, 0o700)
}

type fakeInfo struct {
	mode fs.FileMode
	uid  uint32
}

func (f fakeInfo) Name() string       { return "corpus" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() fs.FileMode  { return fs.ModeDir | f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return true }
func (f fakeInfo) Sys() any           { return &syscall.Stat_t{Uid: f.uid} }

func TestTrustedDirOwner(t *testing.T) {
	me := uint32(os.Getuid())
	if err := trustedDir(fakeInfo{0o755, me}); err != nil {
		t.Errorf("own 0755: %v", err)
	}
	if err := trustedDir(fakeInfo{0o755, me + 1}); err == nil || !strings.Contains(err.Error(), "another user") {
		t.Errorf("other owner: %v", err)
	}
	if err := trustedDir(fakeInfo{0o770, me}); err == nil {
		t.Error("group-writable accepted")
	}
}

// TestDefaultRootAncestors: a folder above the corpus that others can write
// to (and so rename the corpus in) stops it being the default root, unless
// its sticky bit is set.
func TestDefaultRootAncestors(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "shared")
	corpus := filepath.Join(shared, "corpus")
	if err := os.MkdirAll(corpus, 0o700); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(shared, 0o700)
	s, _, _ := newWriteServer(t, func(o *Options) { o.CorpusDir = corpus })
	if _, problem := s.defaultRoot(); problem != "" {
		t.Fatalf("private parent: %s", problem)
	}
	os.Chmod(shared, 0o777)
	if _, problem := s.defaultRoot(); !strings.Contains(problem, shared) || !strings.Contains(problem, "without the sticky bit") {
		t.Errorf("world-writable parent: problem %q", problem)
	}
	os.Chmod(shared, 0o777|fs.ModeSticky)
	if _, problem := s.defaultRoot(); problem != "" {
		t.Errorf("sticky parent: %s", problem)
	}
	// A symlinked corpus is judged by the folders above its target.
	os.Chmod(shared, 0o777)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(corpus, link); err != nil {
		t.Fatal(err)
	}
	sl, _, _ := newWriteServer(t, func(o *Options) { o.CorpusDir = link })
	if _, problem := sl.defaultRoot(); !strings.Contains(problem, shared) {
		t.Errorf("symlinked corpus: problem %q", problem)
	}
}

func TestTrustedAncestor(t *testing.T) {
	me := uint32(os.Getuid())
	for _, c := range []struct {
		info fakeInfo
		ok   bool
	}{
		{fakeInfo{0o755, 0}, true},
		{fakeInfo{0o700, me}, true},
		{fakeInfo{0o755, me + 1}, false},
		{fakeInfo{0o775, 0}, false},
		{fakeInfo{0o757, me}, false},
		{fakeInfo{0o777 | fs.ModeSticky, 0}, true},
		{fakeInfo{0o777 | fs.ModeSticky, me + 1}, false},
	} {
		if err := trustedAncestor(c.info); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c.info, err)
		}
	}
}
