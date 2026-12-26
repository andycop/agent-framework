package serve

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andycop/agent-framework/store"
)

func TestConnectPorts(t *testing.T) {
	got := connectPorts([]string{
		"AF_BASE_URL=http://gateway:4000/v1",
		"AF_ENDPOINT_1_URL=https://api.example.test/v1", // 443 by scheme
		"AF_ENDPOINT_2_URL=http://gateway:4000/v1",      // listed once
		"AF_ENDPOINT_3_URL=http://other:8001",
		"AF_OTHER_URL=http://x:9999", // not an endpoint variable
		"AF_ENDPOINT_4_URL=::bad",
		"PATH=/bin",
	})
	if want := []int{53, 4000, 443, 8001}; !slices.Equal(got, want) {
		t.Fatalf("ports = %v, want %v", got, want)
	}
}

func TestJobJailWrap(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	os.Mkdir(data, 0o700)
	j, err := ContainerJobJail(filepath.Join(data, "af.db"), filepath.Join(dir, "corpus"))
	if err != nil {
		t.Fatal(err)
	}
	j.TmpRoot = filepath.Join(dir, "jobs")
	if _, err := ContainerJobJail("file:x.db?mode=ro", "corpus"); err == nil {
		t.Error("a file: URI database was accepted")
	}
	if _, _, _, err := j.wrap("af", []string{"run"}, nil); err == nil {
		t.Error("a relative program was accepted")
	}
	exe := filepath.Join(dir, "af")
	root := filepath.Join(dir, "corpus", "repo")
	argv, env, tmp, err := j.wrap(exe, []string{"run", "-task=x", "-root=" + root}, []string{"AF_BASE_URL=http://gw:4000/v1", "TMPDIR=/tmp", "HOME=/srv"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tmp, j.TmpRoot+string(filepath.Separator)+"job-") {
		t.Fatalf("tmp = %s", tmp)
	}
	if st, err := os.Stat(tmp); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("tmp folder: %v %v", st, err)
	}
	line := strings.Join(argv, " ")
	for _, want := range []string{
		"jail --own-proc ", "--read " + root + " ", "--exec " + exe, "--full " + tmp,
		"--nproc ", "--address-space ",
		"--connect 53", "--connect 4000", "-- " + exe + " run -task=x",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("argv lacks %q:\n%s", want, line)
		}
	}
	for _, bad := range []string{"--rw " + data, "--read " + data, "--create", "--full " + data, "settings.json", "--read /tmp ", "--full /tmp ",
		"--read /proc", "--read " + filepath.Join(dir, "corpus") + " ", "--files "} {
		if strings.Contains(line+" ", bad) {
			t.Errorf("argv has %q:\n%s", bad, line)
		}
	}
	// A chat (which may start board runners) gets the log folder; without
	// a -root it reads the corpus.
	cargv, cenv, ctmp, err := j.wrap(exe, []string{"chat", "-message=x"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(ctmp)
	cline := strings.Join(cargv, " ") + " "
	if !slices.Contains(cenv, "AF_BOARD_LOG_DIR="+filepath.Join(data, "logs", filepath.Base(ctmp))) {
		t.Errorf("chat env lacks its log folder: %v", cenv)
	}
	chatLogs := filepath.Join(data, "logs", filepath.Base(ctmp))
	if !strings.Contains(cline, "--files "+chatLogs+" ") || !strings.Contains(cline, "--read "+filepath.Join(dir, "corpus")+" ") {
		t.Errorf("chat argv:\n%s", cline)
	}
	if st, err := os.Stat(chatLogs); err != nil || !st.IsDir() {
		t.Errorf("chat log folder not made: %v", err)
	}
	if st, err := os.Stat(filepath.Join(data, "logs")); err != nil || !st.IsDir() {
		t.Errorf("logs folder not made: %v", err)
	}
	// An endpoint on the viewer's port is refused, with no folder made.
	vj := *j
	vj.ViewerPort = 4000
	if _, _, vtmp, err := vj.wrap(exe, []string{"run"}, []string{"AF_BASE_URL=http://gw:4000/v1"}); err == nil || vtmp != "" {
		t.Errorf("viewer port endpoint: %v %q", err, vtmp)
	}
	// So is one on the web fetcher's.
	fj := *j
	fj.FetcherPort = 4000
	if _, _, ftmp, err := fj.wrap(exe, []string{"run"}, []string{"AF_BASE_URL=http://gw:4000/v1"}); err == nil || ftmp != "" {
		t.Errorf("fetcher port endpoint: %v %q", err, ftmp)
	}
	// Last wins when the program starts: the job's own folders.
	last := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		last[k] = v
	}
	if last["TMPDIR"] != tmp || last["HOME"] != tmp || last["GODEBUG"] != "multipathtcp=0" {
		t.Errorf("env = %v", env)
	}
	// The launcher removes a finished job's folder (not a chat's).
	jb := &job{tmp: tmp}
	os.WriteFile(filepath.Join(tmp, "f"), nil, 0o600)
	jb.removeTmp()
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Errorf("tmp folder left: %v", err)
	}
	(&job{tmp: dir}).removeTmp() // not a job- folder: left alone
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("removeTmp removed a folder it did not make: %v", err)
	}
}

func TestJobProcLimit(t *testing.T) {
	dir := t.TempDir()
	for content, want := range map[string]uint64{"256\n": 160, "100": 32, "max": 4096} {
		p := filepath.Join(dir, "pids.max")
		os.WriteFile(p, []byte(content), 0o600)
		if got := jobProcLimit(p); got != want {
			t.Errorf("%q: %d, want %d", content, got, want)
		}
	}
	if got := jobProcLimit(filepath.Join(dir, "none")); got != 160 {
		t.Errorf("no file: %d", got)
	}
}

func TestInitDatabase(t *testing.T) {
	dir := t.TempDir()
	tables := func(p string) bool {
		db, err := store.OpenReadOnly(p)
		if err != nil {
			t.Logf("open %s: %v", p, err)
			return false
		}
		defer db.Close()
		_, err = db.Runs(context.Background())
		return err == nil
	}
	missing := filepath.Join(dir, "a", "af.db")
	os.Mkdir(filepath.Dir(missing), 0o700)
	if made, err := InitDatabase(missing); err != nil || !made || !tables(missing) {
		t.Fatalf("missing: made=%v err=%v", made, err)
	}
	if made, err := InitDatabase(missing); err != nil || made {
		t.Fatalf("second call: made=%v err=%v", made, err)
	}
	// The state a failed start left: three empty files.
	empty := filepath.Join(dir, "b", "af.db")
	os.Mkdir(filepath.Dir(empty), 0o700)
	for _, f := range []string{empty, empty + "-wal", empty + "-shm"} {
		os.WriteFile(f, nil, 0o600)
	}
	if made, err := InitDatabase(empty); err != nil || !made || !tables(empty) {
		t.Fatalf("empty: made=%v err=%v", made, err)
	}
	// Content is never touched (an older database is upgraded only by an
	// explicit writing command).
	junk := filepath.Join(dir, "c.db")
	os.WriteFile(junk, []byte("not a database"), 0o600)
	if made, err := InitDatabase(junk); err != nil || made {
		t.Fatalf("junk: made=%v err=%v", made, err)
	}
	if b, _ := os.ReadFile(junk); string(b) != "not a database" {
		t.Fatal("junk file changed")
	}
	if made, err := InitDatabase("file:x.db?mode=memory"); err != nil || made {
		t.Fatalf("URI: made=%v err=%v", made, err)
	}
}
