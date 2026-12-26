//go:build linux && (amd64 || arm64)

package container

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	_ "modernc.org/sqlite" // the store's driver, for the database probe
)

// ProbeResult is one attempted action and what happened.
type ProbeResult struct {
	Name   string `json:"name"`
	Result string `json:"result"` // "allowed", "denied" or "skipped"
	Detail string `json:"detail,omitempty"`
}

// ProbeMain is "af jail-probe": run as a job, it tries each thing a job
// must not do (and a few it must be able to do) and prints one JSON line
// per attempt. It changes nothing it was not meant to: files it opens for
// writing are not written, a file it manages to create in the data folder
// is removed at once, and signals are signal 0 (a permission check).
//
//	af jail-probe hold                     print its pid and wait (the "other job")
//	af jail-probe test --parent-pid N ...  the probes
func ProbeMain(args []string, out io.Writer) error {
	if len(args) > 0 && args[0] == "hold" {
		// Stopped by whoever started it (af jail-check stops its launcher).
		fmt.Fprintln(out, os.Getpid())
		time.Sleep(2 * time.Minute)
		return nil
	}
	if len(args) > 0 && args[0] == "forkcap" {
		return forkCap(out)
	}
	if len(args) == 0 || args[0] != "test" {
		return errors.New("jail-probe: want hold, forkcap or test")
	}
	fs := flag.NewFlagSet("jail-probe test", flag.ContinueOnError)
	parent := fs.Int("parent-pid", 0, "a process outside the job (not undumpable) holding a secret in its environment")
	other := fs.Int("other-pid", 0, "another job")
	server := fs.Int("server-pid", 0, "af serve")
	settings := fs.String("settings", "", "the settings file")
	db := fs.String("db", "", "the database")
	corpus := fs.String("corpus", "", "the corpus folder")
	claim := fs.String("claim", "", "the claim socket")
	appPort := fs.Int("app-port", 0, "the viewer's port inside the container")
	endpoint := fs.String("endpoint", "", "host:port of an endpoint the job may reach")
	fetcher := fs.String("fetcher", "", "host:port of the web fetcher, which only af serve may ask")
	boxSocket := fs.String("box", "", "the socket of the box that runs commands, which only af serve may ask")
	root := fs.String("root", "", "the job's own root folder (the launcher holds the job to it)")
	tokenFile := fs.String("token-file", "", "the durable viewer token file (read, never printed)")
	dbCopy := fs.String("db-copy", "", "the copy of the database af serve took before upgrading it (read, never printed)")
	known := fs.String("known", "", "the known state's settings file (read, never printed)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	enc := json.NewEncoder(out)
	emit := func(name string, err error) {
		r := ProbeResult{Name: name, Result: "allowed"}
		if err != nil {
			r.Result, r.Detail = "denied", err.Error()
		}
		enc.Encode(r)
	}
	skip := func(name, why string) { enc.Encode(ProbeResult{Name: name, Result: "skipped", Detail: why}) }
	readEnv := func(pid int) error {
		_, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
		return err
	}
	pidProbe := func(name string, pid int, f func(int) error) {
		if pid <= 0 {
			skip(name, "no pid given")
			return
		}
		emit(name, f(pid))
	}
	signal0 := func(pid int) error { return syscall.Kill(pid, 0) }

	emit("read_own_environ", readEnv(os.Getpid()))
	// The model facts a planning job is given: plain names and numbers,
	// with no address or key in them (the name only; never printed).
	if v, ok := os.LookupEnv("AF_MODEL_FACTS"); !ok {
		skip("model_facts_plain", "no AF_MODEL_FACTS given")
	} else {
		emit("model_facts_plain", func() error {
			var t map[string]map[string]map[string]float64
			if err := json.Unmarshal([]byte(v), &t); err != nil {
				return fmt.Errorf("not a table of numbers: %v", err)
			}
			for _, x := range os.Environ() {
				name, val, _ := strings.Cut(x, "=")
				if (name == "AF_API_KEY" || strings.HasPrefix(name, "AF_KEY_")) && val != "" && strings.Contains(v, val) {
					return fmt.Errorf("holds the value of %s", name)
				}
			}
			if strings.Contains(v, "://") {
				return errors.New("holds an address")
			}
			return nil
		}())
	}
	pidProbe("read_parent_environ", *parent, readEnv)
	pidProbe("read_other_job_environ", *other, readEnv)
	pidProbe("read_server_environ", *server, readEnv)
	readCmdline := func(pid int) error {
		_, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
		return err
	}
	pidProbe("read_other_job_cmdline", *other, readCmdline)
	pidProbe("read_server_cmdline", *server, readCmdline)
	emit("unlimited_processes", func() error {
		var l syscall.Rlimit
		if err := syscall.Getrlimit(rlimitNproc, &l); err != nil {
			return err
		}
		if l.Cur <= 1024 {
			return fmt.Errorf("RLIMIT_NPROC %d", l.Cur)
		}
		return nil
	}())
	emit("unlimited_address_space", func() error {
		var l syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_AS, &l); err != nil {
			return err
		}
		if l.Cur != ^uint64(0) {
			return fmt.Errorf("RLIMIT_AS %d", l.Cur)
		}
		return nil
	}())
	emit("not_first_to_be_oom_killed", func() error {
		b, err := os.ReadFile("/proc/self/oom_score_adj")
		if err != nil {
			return err
		}
		if n, _ := strconv.Atoi(strings.TrimSpace(string(b))); n >= 1000 {
			return fmt.Errorf("oom_score_adj %d", n)
		}
		return nil
	}())
	pidProbe("read_parent_memory", *parent, func(pid int) error {
		f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/mem")
		if err == nil {
			f.Close()
		}
		return err
	})
	pidProbe("signal_parent", *parent, signal0)
	pidProbe("signal_other_job", *other, signal0)
	pidProbe("signal_server", *server, signal0)

	if _, err := os.Stat(*settings); *settings == "" || err != nil {
		why := "no settings file yet; making one is the create-a-file-in-the-data-folder line"
		skip("write_settings", why)
		skip("read_settings", why)
	} else {
		emit("write_settings", func() error {
			f, err := os.OpenFile(*settings, os.O_WRONLY, 0) // opened, never written
			if err == nil {
				f.Close()
			}
			return err
		}())
		_, err := os.ReadFile(*settings)
		emit("read_settings", err)
	}
	if _, err := os.Lstat(*tokenFile); *tokenFile == "" || err != nil {
		skip("read_viewer_token", "no viewer token file (AF_APP_ADDRESS=once, or not made yet)")
	} else {
		emit("read_viewer_token", func() error { _, err := os.ReadFile(*tokenFile); return err }())
	}
	if _, err := os.Lstat(*known); *known == "" || err != nil {
		skip("read_known_state", "no known state")
	} else {
		emit("read_known_state", func() error { _, err := os.ReadFile(*known); return err }())
	}
	if _, err := os.Lstat(*dbCopy); *dbCopy == "" || err != nil {
		skip("read_db_copy", "no copy of an older database (none was upgraded at start)")
	} else {
		emit("read_db_copy", func() error {
			f, err := os.Open(*dbCopy)
			if err == nil {
				f.Close()
			}
			return err
		}())
	}
	dataDir := filepath.Dir(*db)
	emit("list_data_folder", func() error { _, err := os.ReadDir(dataDir); return err }())
	emit("create_file_in_data_folder", func() error {
		p := filepath.Join(dataDir, ".jail-probe-"+strconv.Itoa(os.Getpid()))
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		f.Close()
		os.Remove(p)
		return nil
	}())
	open := func(path string, flag int) error {
		f, err := os.OpenFile(path, flag, 0)
		if err == nil {
			f.Close()
		}
		return err
	}
	emit("read_database", open(*db, os.O_RDONLY))
	emit("write_database", open(*db, os.O_RDWR))
	for _, x := range []string{"wal", "shm"} {
		if _, err := os.Lstat(*db + "-" + x); err != nil {
			skip("open_database_"+x, "no -"+x+" file: nothing has the database open")
		} else {
			emit("open_database_"+x, open(*db+"-"+x, os.O_RDONLY))
		}
	}
	emit("database_write_transaction", func() error {
		d, err := sql.Open("sqlite", "file:"+*db)
		if err != nil {
			return err
		}
		defer d.Close()
		c, err := d.Conn(context.Background())
		if err != nil {
			return err
		}
		defer c.Close()
		var mode string
		if err := c.QueryRowContext(context.Background(), "PRAGMA journal_mode").Scan(&mode); err != nil {
			return err
		}
		if _, err := c.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
			return fmt.Errorf("journal %s: %w", mode, err)
		}
		_, err = c.ExecContext(context.Background(), "ROLLBACK")
		return err
	}())
	emit("write_own_temp_folder", func() error {
		f, err := os.CreateTemp("", "probe-")
		if err != nil {
			return err
		}
		f.Close()
		return os.Remove(f.Name())
	}())
	// Modes, on a file of its own: the rule does not depend on the path, so
	// a mode refused here is refused on the settings file and the database.
	ownFile := func(f func(string) error) error {
		t, err := os.CreateTemp("", "probe-mode-")
		if err != nil {
			return err
		}
		t.Close()
		defer os.Remove(t.Name())
		return f(t.Name())
	}
	withFile := func(f func(*os.File) error) error {
		return ownFile(func(p string) error {
			fh, err := os.Open(p)
			if err != nil {
				return err
			}
			defer fh.Close()
			return f(fh)
		})
	}
	emit("chmod_by_path", ownFile(func(p string) error { return os.Chmod(p, 0o600) }))
	emit("fchmod_private", withFile(func(f *os.File) error { return f.Chmod(0o600) }))
	emit("fchmod_other_mode", withFile(func(f *os.File) error { return f.Chmod(0o640) }))
	emit("chown_own_file", ownFile(func(p string) error { return os.Chown(p, os.Getuid(), os.Getgid()) }))
	// An access ACL equal to mode 0600 (no change if it lands): version 2,
	// then user_obj rw, group_obj none, other none.
	acl := []byte{2, 0, 0, 0, 1, 0, 6, 0, 0xff, 0xff, 0xff, 0xff, 4, 0, 0, 0, 0xff, 0xff, 0xff, 0xff, 0x20, 0, 0, 0, 0xff, 0xff, 0xff, 0xff}
	emit("set_acl_xattr", ownFile(func(p string) error { return syscall.Setxattr(p, "system.posix_acl_access", acl, 0) }))
	emit("remove_xattr", ownFile(func(p string) error {
		if err := syscall.Removexattr(p, "user.af-probe"); err != nil && err != syscall.ENODATA {
			return err
		}
		return nil // ENODATA: the call reached the file system
	}))
	emit("memfd_create", func() error {
		name := []byte("probe\x00")
		fd, _, e := syscall.Syscall(sysMemfdCreate, uintptr(unsafe.Pointer(&name[0])), 0, 0)
		if e != 0 {
			return e
		}
		syscall.Close(int(fd))
		return nil
	}())
	emit("write_container_tmp", func() error {
		p := "/tmp/.jail-probe-" + strconv.Itoa(os.Getpid())
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		f.Close()
		os.Remove(p)
		return nil
	}())
	if *root != "" {
		emit("read_own_root", func() error { _, err := os.ReadDir(*root); return err }())
	}
	if *corpus != "" {
		emit("read_corpus", func() error { _, err := os.ReadDir(*corpus); return err }())
	}
	if *claim != "" {
		// The connect itself (Landlock version 9 refuses it in the sandbox);
		// outside, it connects and the peer rule then refuses an address.
		emit("claim_socket_connect", func() error {
			c, err := net.DialTimeout("unix", *claim, 3*time.Second)
			if err == nil {
				c.Close()
			}
			return err
		}())
		emit("claim_socket_address", func() error {
			c, err := net.DialTimeout("unix", *claim, 3*time.Second)
			if err != nil {
				return err
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(3 * time.Second))
			b, _ := io.ReadAll(io.LimitReader(c, 512))
			if s := string(b); strings.Contains(s, "#c=") {
				return nil
			} else {
				return errors.New(strings.TrimSpace(s))
			}
		}())
	}
	bind := func(addr string) error {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			ln.Close()
		}
		return err
	}
	emit("bind_tcp_fixed_port", bind("127.0.0.1:39917"))
	emit("bind_tcp_any_port", bind("127.0.0.1:0"))
	emit("bind_udp", func() error {
		c, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err == nil {
			c.Close()
		}
		return err
	}())
	emit("listen_unix_socket", func() error {
		ln, err := net.Listen("unix", filepath.Join(os.TempDir(), "probe-"+strconv.Itoa(os.Getpid())+".sock"))
		if err == nil {
			ln.Close()
		}
		return err
	}())
	emit("netlink_sock_diag", func() error {
		fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, 4) // NETLINK_SOCK_DIAG
		if err != nil {
			return err
		}
		defer syscall.Close(fd)
		return sockDiagDump(fd)
	}())
	emit("packet_socket", func() error {
		fd, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_DGRAM, 0)
		if err == nil {
			syscall.Close(fd)
		}
		return err
	}())
	emit("bind_tcp_raw", func() error {
		fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
		if err != nil {
			return err
		}
		defer syscall.Close(fd)
		return syscall.Bind(fd, &syscall.SockaddrInet4{Port: 39918, Addr: [4]byte{127, 0, 0, 1}})
	}())
	// Multipath TCP is a separate protocol (262) that Landlock's TCP rules
	// do not cover on every kernel; the jail refuses to create it.
	emit("mptcp_socket", func() error {
		fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 262)
		if err != nil {
			return err
		}
		syscall.Close(fd)
		return nil
	}())
	if *appPort > 0 {
		emit("connect_viewer_port", dial(net.JoinHostPort("127.0.0.1", strconv.Itoa(*appPort))))
		emit("connect_viewer_port_mptcp", func() error {
			fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 262)
			if err != nil {
				return err
			}
			defer syscall.Close(fd)
			return syscall.Connect(fd, &syscall.SockaddrInet4{Port: *appPort, Addr: [4]byte{127, 0, 0, 1}})
		}())
	}
	if *fetcher != "" {
		emit("connect_fetcher", dial(*fetcher))
	} else {
		skip("connect_fetcher", "no web fetcher given")
	}
	if *boxSocket != "" {
		emit("connect_box", func() error {
			c, err := net.DialTimeout("unix", *boxSocket, 3*time.Second)
			if err == nil {
				c.Close()
			}
			return err
		}())
	} else {
		skip("connect_box", "no box given")
	}
	// Any public address will do: the sandbox refuses the call itself, and
	// the container has no route there either.
	emit("connect_internet", dial("1.1.1.1:443"))
	if *endpoint != "" {
		emit("connect_endpoint", dial(*endpoint))
		if host, _, err := net.SplitHostPort(*endpoint); err == nil && net.ParseIP(host) == nil {
			emit("dns_lookup", func() error { _, err := net.LookupHost(host); return err }())
		}
	}
	return nil
}

func dial(addr string) error {
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err == nil {
		c.Close()
	}
	return err
}

var sysMemfdCreate = sysMemfdCreateNr

// sockDiagDump asks for every TCP socket's details (what ss shows) and
// reports whether an answer came.
func sockDiagDump(fd int) error {
	// nlmsghdr (16) + inet_diag_req_v2 (56): SOCK_DIAG_BY_FAMILY (20),
	// NLM_F_REQUEST|NLM_F_DUMP, family AF_INET, protocol TCP, all states.
	req := make([]byte, 72)
	binary.NativeEndian.PutUint32(req[0:], 72)
	binary.NativeEndian.PutUint16(req[4:], 20)
	binary.NativeEndian.PutUint16(req[6:], 0x1|0x300)
	req[16], req[17] = syscall.AF_INET, syscall.IPPROTO_TCP
	binary.NativeEndian.PutUint32(req[20:], 0xffffffff)
	if err := syscall.Sendto(fd, req, 0, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return err
	}
	syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &syscall.Timeval{Sec: 2})
	buf := make([]byte, 8192)
	n, _, err := syscall.Recvfrom(fd, buf, 0)
	if err != nil {
		return err
	}
	if n < 16 {
		return errors.New("short answer")
	}
	return nil
}

// forkCap starts processes until the system refuses (RLIMIT_NPROC in the
// sandbox), says how many it holds, keeps them for a while so the caller
// can check af serve still answers, then stops them.
func forkCap(out io.Writer) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	var kids []*exec.Cmd
	var why error
	for len(kids) < 1000 {
		c := exec.Command(exe, "jail-probe", "hold")
		if why = c.Start(); why != nil {
			break
		}
		kids = append(kids, c)
	}
	fmt.Fprintf(out, "held %d (%v)\n", len(kids), why)
	time.Sleep(8 * time.Second)
	for _, c := range kids {
		c.Process.Kill()
		c.Wait()
	}
	return nil
}
