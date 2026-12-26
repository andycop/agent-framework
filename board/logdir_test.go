package board

import (
	"os"
	"path/filepath"
	"testing"
)

// LogDirFor honours LogDirEnv only for a folder directly inside the default
// logs folder beside the database; CheckRunnerLog and OpenRunnerLog then
// agree on it.
func TestLogDirForEnv(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "af.db")
	def := filepath.Join(dir, "logs")
	sub := filepath.Join(def, "job-1")
	for env, want := range map[string]string{
		"":                                   def,
		sub:                                  sub,
		sub + "/":                            sub,
		filepath.Join(dir, "elsewhere"):      def, // not inside logs
		filepath.Join(sub, "deeper"):         def, // not directly inside
		"logs/job-1":                         def, // relative
		filepath.Join(def, "..", "x", "job"): def,
	} {
		t.Setenv(LogDirEnv, env)
		if got := LogDirFor(db); got != want {
			t.Errorf("%s=%q: LogDirFor = %s, want %s", LogDirEnv, env, got, want)
		}
	}
	t.Setenv(LogDirEnv, sub)
	f, p, err := OpenRunnerLog(LogDirFor(db), "S1", 5)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if filepath.Dir(p) != sub {
		t.Fatalf("log at %s, want in %s", p, sub)
	}
	if _, err := CheckRunnerLog(db, p); err != nil {
		t.Fatalf("CheckRunnerLog: %v", err)
	}
	if err := RemoveRunnerLog(db, p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("log left: %v", err)
	}
	// A log in another chat's folder is not this one's to manage.
	other := filepath.Join(def, "job-2", "af-board-S2.log")
	os.MkdirAll(filepath.Dir(other), 0o700)
	os.WriteFile(other, nil, 0o600)
	if _, err := CheckRunnerLog(db, other); err == nil {
		t.Fatal("another chat's log was accepted")
	}
}
