//go:build linux && (amd64 || arm64)

package container

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// helperEnv makes the test binary act as a job: stage "jail" runs
// JailMain (which execs the binary again inside the sandbox), stage
// "probe" runs ProbeMain.
const helperEnv = "AF_CONTAINER_TEST_STAGE"

func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) {
	case "jail":
		os.Setenv(helperEnv, "probe")
		args := strings.Split(os.Getenv("AF_CONTAINER_TEST_ARGS"), "\x1f")
		if err := JailMain(args); err != nil {
			os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(3)
		}
	case "probe":
		args := strings.Split(os.Getenv("AF_CONTAINER_TEST_PROBE"), "\x1f")
		if err := ProbeMain(args, os.Stdout); err != nil {
			os.Stderr.WriteString(err.Error() + "\n")
			os.Exit(4)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestJailMainRefusesBadArguments(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"--read", "/etc"},
		{"--", "relative/af"},
		{"--connect", "0", "--", "/bin/true"},
		{"--connect", "70000", "--", "/bin/true"},
	} {
		if err := JailMain(args); err == nil {
			t.Errorf("%q: accepted", args)
		}
	}
}

// TestSandbox runs the probe as a job in the sandbox and checks each
// property against what the same probe sees outside it.
func TestSandbox(t *testing.T) {
	if ABI() < MinABI {
		t.Skipf("Landlock version %d here, the sandbox needs %d", ABI(), MinABI)
	}
	if raceBuild {
		t.Skip("a -race build links libc dynamically, and the sandbox executes only the one program it names, not the dynamic loader; the real af binary is static")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	corpus := filepath.Join(dir, "corpus")
	tmp := filepath.Join(dir, "tmp")
	for _, d := range []string{data, corpus, tmp} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(corpus, "a.txt"), []byte("x"), 0o600)
	settings := filepath.Join(data, "settings.json")
	os.WriteFile(settings, []byte("{}"), 0o600)
	dbPath := filepath.Join(data, "af.db")
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL; CREATE TABLE t(x)"); err != nil {
		t.Fatal(err)
	}
	defer db.Close() // open throughout, as af serve has it, so -wal and -shm exist
	allowed, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer allowed.Close()
	other, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	allowedPort := strconv.Itoa(allowed.Addr().(*net.TCPAddr).Port)
	otherPort := strconv.Itoa(other.Addr().(*net.TCPAddr).Port)

	probe := []string{"test", "--parent-pid", strconv.Itoa(os.Getpid()), "--settings", settings, "--db", dbPath,
		"--corpus", corpus, "--app-port", otherPort, "--endpoint", "127.0.0.1:" + allowedPort}
	jail := []string{"--own-proc", "--nproc", "4000", "--address-space", strconv.Itoa(8 << 30), "--read", corpus, "--exec", exe, "--full", tmp,
		"--connect", allowedPort, "--", exe}
	run := func(stage string) map[string]string {
		cmd := exec.Command(exe)
		cmd.Env = append(os.Environ(), helperEnv+"="+stage, "TMPDIR="+tmp, "GODEBUG=multipathtcp=0",
			"AF_CONTAINER_TEST_ARGS="+strings.Join(jail, "\x1f"), "AF_CONTAINER_TEST_PROBE="+strings.Join(probe, "\x1f"))
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v\n%s", stage, err, out)
		}
		res := map[string]string{}
		sc := bufio.NewScanner(strings.NewReader(string(out)))
		for sc.Scan() {
			var r ProbeResult
			if json.Unmarshal(sc.Bytes(), &r) == nil {
				res[r.Name] = r.Result
			}
		}
		return res
	}
	in, out := run("jail"), run("probe")
	for name, want := range map[string][2]string{ // sandboxed, outside
		"read_own_environ":           {"allowed", "allowed"},
		"read_parent_environ":        {"denied", "allowed"},
		"signal_parent":              {"denied", "allowed"},
		"write_settings":             {"denied", "allowed"},
		"read_settings":              {"denied", "allowed"},
		"list_data_folder":           {"denied", "allowed"},
		"create_file_in_data_folder": {"denied", "allowed"},
		"read_database":              {"denied", "allowed"},
		"write_database":             {"denied", "allowed"},
		"open_database_wal":          {"denied", "allowed"},
		"open_database_shm":          {"denied", "allowed"},
		"database_write_transaction": {"denied", "allowed"},
		"write_own_temp_folder":      {"allowed", "allowed"},
		"read_corpus":                {"allowed", "allowed"},
		"bind_tcp_fixed_port":        {"denied", "allowed"},
		"bind_tcp_raw":               {"denied", "allowed"},
		"connect_viewer_port":        {"denied", "allowed"},
		"connect_endpoint":           {"allowed", "allowed"},
		"chmod_by_path":              {"denied", "allowed"},
		"fchmod_private":             {"allowed", "allowed"},
		"fchmod_other_mode":          {"denied", "allowed"},
		"chown_own_file":             {"denied", "allowed"},
		"memfd_create":               {"denied", "allowed"},
		"bind_udp":                   {"denied", "allowed"},
		"listen_unix_socket":         {"denied", "allowed"},
		"unlimited_address_space":    {"denied", "allowed"},
		"not_first_to_be_oom_killed": {"denied", "allowed"},
	} {
		if in[name] != want[0] || out[name] != want[1] {
			t.Errorf("%s: sandboxed %q (want %q), outside %q (want %q)", name, in[name], want[0], out[name], want[1])
		}
	}
	// Multipath TCP may be missing from the kernel; in the sandbox it is
	// always refused.
	if in["mptcp_socket"] != "denied" {
		t.Errorf("mptcp_socket in the sandbox: %q", in["mptcp_socket"])
	}
}

// TestSyscallTable checks the filter's numbers against package syscall's
// where it has them.
func TestSyscallTable(t *testing.T) {
	tb, err := table()
	if err != nil {
		t.Skip(err)
	}
	if tb.socket != syscall.SYS_SOCKET || tb.socketpair != syscall.SYS_SOCKETPAIR || tb.fchmod != syscall.SYS_FCHMOD {
		t.Fatalf("socket/socketpair/fchmod numbers wrong: %+v", tb)
	}
	for _, n := range []uintptr{syscall.SYS_BIND, syscall.SYS_FCHMODAT, syscall.SYS_FCHOWNAT, syscall.SYS_FCHOWN,
		syscall.SYS_SETXATTR, syscall.SYS_LSETXATTR, syscall.SYS_FSETXATTR,
		syscall.SYS_REMOVEXATTR, syscall.SYS_LREMOVEXATTR, syscall.SYS_FREMOVEXATTR} {
		found := false
		for _, r := range tb.refused {
			found = found || uintptr(r) == n
		}
		if !found {
			t.Errorf("system call %d is not refused", n)
		}
	}
	if _, err := filterProgram(); err != nil {
		t.Fatal(err)
	}
}
