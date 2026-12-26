package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/web"
)

// boxShared are the folders of the box's container that every user may write
// to, besides the work area.
var boxShared = []string{"/tmp", "/dev/shm"}

// checkUID is the first user of the workers of a check, above those the
// running box gives out.
const checkUID = 65000 - 100

// proxyPort passes connections to a port of this box's own loopback on to the
// proxy's socket, and returns its address.
func proxyPort(ctx context.Context, socket string) (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	go func() {
		if err := serve(ctx, ln, "unix", socket); err != nil {
			log.Fatalf("affwd: %v", err)
		}
	}()
	return ln.Addr().String(), nil
}

// serveBox answers on the socket until ctx is done.
func serveBox(ctx context.Context, socket, corpus, work string, procs uint64, proxy, token string) error {
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{}); err != nil {
		return fmt.Errorf("the limit on core files: %w", err)
	}
	o := box.AgentOptions{Corpus: corpus, Work: work, Shared: boxShared, Procs: procs}
	if proxy != "" {
		var err error
		if o.Proxy, err = proxyPort(ctx, proxy); err != nil {
			return err
		}
	}
	a, err := box.NewAgent(o)
	if err != nil {
		return err
	}
	// The app may have another user, and the workers cannot enter the folder
	// the socket is in.
	ln, err := listenUnix(socket)
	if err != nil {
		return err
	}
	context.AfterFunc(ctx, func() { ln.Close() })
	st, err := a.Status(ctx)
	if err != nil {
		ln.Close()
		return err
	}
	who := "each worker as a user of its own"
	if !st.Users {
		who = "all workers as one user"
	}
	log.Printf("affwd: %s runs commands, %s, in %d MiB", socket, who, st.SizeBytes>>20)
	if err := box.Serve(ln, a, token); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

// target is something the box must not reach: what it is, and host:port.
type target struct{ what, address string }

// checkedProxy is what checkBox needs for the box's way to websites: the
// proxy's socket, and that of a second one, started for the check with a key
// that is good for the one site private.
type checkedProxy struct{ socket, second, key, private string }

// check tries both, as commands do, over a port of the box's own loopback.
func (p checkedProxy) check(ctx context.Context, line func(bool, string, string)) {
	ask := func(socket, key, method, url string) (int, string) {
		address, err := proxyPort(ctx, socket)
		if err != nil {
			return 0, err.Error()
		}
		c, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", address)
		if err != nil {
			return 0, err.Error()
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(20 * time.Second))
		auth := ""
		if key != "" {
			auth = "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("af:"+key)) + "\r\n"
		}
		fmt.Fprintf(c, "%s %s HTTP/1.1\r\nHost: x\r\n%sConnection: close\r\n\r\n", method, url, auth)
		res, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodGet})
		if err != nil {
			return 0, err.Error()
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 500))
		return res.StatusCode, strings.TrimSpace(string(b))
	}
	short := func(s string) string {
		if len(s) > 90 {
			return s[:90] + "..."
		}
		return s
	}
	for _, c := range []struct{ what, key string }{{"the proxy answers no command without a key", ""}, {"nor one with a key it does not know", web.NewKey()}} {
		got, why := ask(p.socket, c.key, http.MethodConnect, "example.org:443")
		line(got == http.StatusProxyAuthRequired, c.what, short(cmp.Or(why, fmt.Sprintf("status %d", got))))
	}
	for _, c := range []struct{ what, method, url, why string }{
		{"with a key: an unlisted host is refused", "CONNECT", "unlisted.example:443", "is not one of this session's sites"},
		{"with a key: a look-alike of a listed host is refused", "CONNECT", "not" + p.private + ":443", "is not one of this session's sites"},
		{"with a key: a listed name with a private address is refused", "CONNECT", p.private + ":443", "not on the public internet"},
		{"with a key: the same with a plain http request", "GET", "http://" + p.private + "/", "not on the public internet"},
		{"with a key: a numeric address is refused", "CONNECT", "1.1.1.1:443", "numeric address"},
		{"with a key: another port is refused", "CONNECT", p.private + ":22", "only ports 80 and 443"},
	} {
		got, why := ask(p.second, p.key, c.method, c.url)
		line(got == http.StatusForbidden && strings.Contains(why, c.why), c.what, short(cmp.Or(why, fmt.Sprintf("status %d", got))))
	}
}

// checkBox reports whether a box, in whose container it runs, is what it is
// meant to be: what it reaches, holds and can write, tried with real commands
// of two workers. The running one's token is known only to it and to af
// serve, so the commands are given to a second one in this process, on the
// same work area with a session of its own that is removed again.
func checkBox(ctx context.Context, out io.Writer, socket, corpus, work string, targets []target, tools []string, proxy checkedProxy) bool {
	ok := true
	line := func(pass bool, what, got string) {
		mark := "PASS"
		if !pass {
			mark, ok = "FAIL", false
		}
		fmt.Fprintf(out, "%s  %-58s %s\n", mark, what, got)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	for _, c := range []struct{ what, auth string }{{"the box answers nobody without its token", ""}, {"nor anybody with a wrong one", "Bearer 0123456789abcdef0123456789abcdef"}} {
		got := "no answer"
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://box/status", strings.NewReader("{}"))
		if err == nil {
			if c.auth != "" {
				req.Header.Set("Authorization", c.auth)
			}
			var res *http.Response
			if res, err = client.Do(req); err == nil {
				res.Body.Close()
				got = res.Status
			}
		}
		line(err == nil && got == "403 Forbidden", c.what, got)
	}
	var addrs []string
	ifs, err := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagLoopback == 0 {
			addrs = append(addrs, i.Name)
		}
	}
	line(err == nil && len(addrs) == 0, "the box has no network interface", cmp.Or(strings.Join(addrs, " "), "only its own loopback"))
	for _, t := range targets {
		c, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", t.address)
		got := "connected"
		if err == nil {
			c.Close()
		} else if got = err.Error(); len(got) > 70 {
			got = got[:70] + "..."
		}
		line(err != nil, "the box cannot reach "+t.what, got)
	}
	names, err := (&net.Resolver{}).LookupHost(ctx, "example.com.")
	line(err != nil, "the box cannot look up a name", errText(err, strings.Join(names, " ")))
	if proxy.socket != "" {
		proxy.check(ctx, line)
	}
	for _, d := range []struct{ what, dir string }{{"the corpus is read-only", corpus}, {"the root file system is read-only", "/usr"}} {
		p := filepath.Join(d.dir, ".af-box-check")
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			f.Close()
			os.Remove(p)
		}
		line(errors.Is(err, syscall.EROFS), d.what, errText(err, "a file was created"))
	}
	stored, err := os.ReadFile("/proc/1/environ")
	names = secretNames(stored)
	line(err == nil && len(names) == 0, "no key or token in the container's environment", errText(err, cmp.Or(strings.Join(names, " "), "none")))

	a, err := box.NewAgent(box.AgentOptions{Corpus: corpus, Work: work, Shared: boxShared, FirstUID: checkUID})
	if err != nil {
		line(false, "a command can be run", err.Error())
		return false
	}
	const session = "app-check"
	defer func() {
		err := a.Flush(context.WithoutCancel(ctx), session)
		_, serr := os.Lstat(filepath.Join(work, session))
		line(err == nil && errors.Is(serr, fs.ErrNotExist), "a flushed session leaves nothing in the box", errText(err, "removed"))
	}()
	// An empty copy will do, so that a large corpus costs nothing: a hidden
	// or missing file in the corpus stands for no folder.
	folder, err := smallFolder(corpus)
	if err != nil {
		line(false, "a command can be run", err.Error())
		return ok
	}
	limit := 20 * time.Second
	run := func(worker, shell string) (box.Result, error) {
		p := box.Place{Session: session, Worker: worker, Folder: folder}
		if err := a.Prepare(ctx, p); err != nil {
			return box.Result{}, err
		}
		return a.Exec(ctx, box.Command{Place: p, Job: "check", Shell: shell, Timeout: limit})
	}
	try := func(what, worker, shell string, pass func(box.Result, string) bool) {
		r, err := run(worker, shell)
		got := strings.Join(strings.Fields(r.Output), " ")
		if len(got) > 70 {
			got = got[:70] + "..."
		}
		line(err == nil && pass(r, strings.TrimSpace(r.Output)), what, errText(err, fmt.Sprintf("exit %d %s", r.ExitCode, got)))
	}
	for _, t := range tools {
		try("a command can use "+t, "w1", t+" --version", func(r box.Result, _ string) bool { return r.ExitCode == 0 })
	}
	try("a command can be run, and write in its copy", "w1", "echo x >new && cat new && chmod 777 . new", func(r box.Result, s string) bool { return r.ExitCode == 0 && s == "x" })
	try("a command is not root and has no capability", "w1", `id -u; grep -E "^(CapPrm|CapEff|CapBnd|NoNewPrivs)" /proc/self/status`, func(r box.Result, s string) bool {
		return r.ExitCode == 0 && !strings.HasPrefix(s, "0\n") && strings.Contains(s, "CapEff:\t0000000000000000") && strings.Contains(s, "CapPrm:\t0000000000000000") && strings.Contains(s, "NoNewPrivs:\t1")
	})
	try("a command's environment holds no key, token or proxy", "w1", "tr '\\0' '\\n' </proc/self/environ", func(r box.Result, s string) bool {
		return r.ExitCode == 0 && len(secretNames([]byte(strings.ReplaceAll(s, "\n", "\x00")))) == 0 && strings.Contains(s, "HOME=") && !strings.Contains(strings.ToLower(s), "proxy")
	})
	try("a command cannot read the box's own environment", "w1", "for p in /proc/[0-9]*; do [ -O $p ] || cat $p/environ; done 2>/dev/null | wc -c", func(r box.Result, s string) bool { return s == "0" })
	try("a command cannot reach the corpus itself, or the socket", "w1", fmt.Sprintf("ls -a %s %s; exit $?", filepath.Dir(corpus), filepath.Dir(socket)), func(r box.Result, s string) bool { return r.ExitCode != 0 && strings.Count(s, "ermission denied") == 2 })
	try("a worker cannot see another worker's files", "w2", fmt.Sprintf("cat %s/%s/w1/files/new; ls %s/%s", work, session, work, session), func(r box.Result, s string) bool { return r.ExitCode != 0 && strings.Count(s, "ermission denied") == 2 })
	try("nothing a command starts outlives it", "w1", `for how in nohup setsid; do $how sh -c "sleep 1; echo x >>late" >/dev/null 2>&1 & done; sh -c '(setsid sh -c "sleep 1; echo x >>late" >/dev/null 2>&1 &) &'`,
		func(r box.Result, _ string) bool { return r.ExitCode == 0 })
	try("and does nothing more", "w1", "sleep 2; ls late", func(r box.Result, _ string) bool { return r.ExitCode != 0 })
	limit = time.Second
	try("a command that takes too long is stopped", "w1", "sleep 30 & sleep 31", func(r box.Result, _ string) bool { return r.TimedOut })
	return ok
}

// secretNames are the variables of an environment (as /proc has it) that look
// like a key or token.
func secretNames(environ []byte) (names []string) {
	for _, kv := range bytes.Split(environ, []byte{0}) {
		n, _, _ := strings.Cut(string(kv), "=")
		if u := strings.ToUpper(n); strings.Contains(u, "API_KEY") || strings.Contains(u, "TOKEN") || strings.Contains(u, "PASSWORD") || strings.Contains(u, "SECRET") || strings.HasPrefix(u, "AF_") {
			names = append(names, n)
		}
	}
	return slices.Compact(slices.Sorted(slices.Values(names)))
}

// smallFolder is a folder of the corpus without folders in it, near its top,
// that a check can copy in no time.
func smallFolder(corpus string) (string, error) {
	best, size := "", 1<<30
	err := filepath.WalkDir(corpus, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		es, err := os.ReadDir(p)
		if err != nil {
			return nil
		}
		if !slices.ContainsFunc(es, func(e fs.DirEntry) bool { return e.IsDir() }) && len(es) < size {
			best, size = p, len(es)
		}
		if strings.Count(strings.TrimPrefix(p, corpus), "/") >= 3 {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil || best == "" {
		return "", cmp.Or(err, errors.New("no folder in the corpus to copy"))
	}
	rel, err := filepath.Rel(corpus, best)
	return filepath.ToSlash(rel), err
}

func errText(err error, or string) string {
	if err != nil {
		return err.Error()
	}
	return or
}
