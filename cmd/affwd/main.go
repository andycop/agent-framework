// Command affwd is what ./run starts beside the app, in one of three modes: two
// stand between the sandbox network and the outside, one has no network.
//
// As a forwarder (-target) it is a single-destination TCP relay: every
// connection it accepts goes to one fixed target given at start, and nothing
// else is reachable through it. It does not parse or log the traffic.
//
// As a fetcher (-fetch) it gets pages of public websites for af serve, and
// only for who has the token given in AF_FETCH_TOKEN: package web says what
// it refuses. It logs no address it was asked for. With -proxy it is also the
// proxy through which commands in the box reach those websites, on a Unix
// socket, for who has a key af serve has told it of.
//
// As a box (-box) it runs the shell commands of board sessions, in a container
// that holds nothing of value, for who has the token given in AF_BOX_TOKEN:
// package box says how. It logs no command. With -proxy it passes what comes
// in on a port of its own loopback to that socket, unread: the box is on no
// network, and this is its one way out.
//
// With -check-fetch or -check-box, run beside a fetcher or inside a box's
// container, it tries what must be refused and prints a PASS or FAIL line for
// each ("./run app check"). For the second, -check-proxy run beside the
// fetcher is a proxy with a key that is known.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/andycop/agent-framework/box"
	"github.com/andycop/agent-framework/web"
)

func main() {
	listen := flag.String("listen", "", "address to listen on, e.g. :4000")
	to := flag.String("target", "", "the one host:port every connection is relayed to")
	fetch := flag.Bool("fetch", false, "fetch web pages for who has the token in "+web.EnvToken+", instead of relaying")
	check := flag.String("check-fetch", "", "host:port of a running fetcher: try what it must refuse, print the results, and stop")
	private := flag.String("private", "", "with -check-fetch, -check-proxy and -check-box: a name that resolves to a private address")
	proxy := flag.String("proxy", "", "with -fetch: also be the proxy for commands, on this Unix socket; with -box and -check-box: the socket of that proxy")
	proxyCheck := flag.String("check-proxy", "", "be a proxy on this Unix socket for a minute, for the key in -key, whose one site is the name in -private; with -check-box: the socket of such a one")
	key := flag.String("key", "", "with -check-proxy: the key")
	boxSocket := flag.String("box", "", "run commands for who has the token in "+box.EnvToken+", asked over this Unix socket")
	checkBoxAt := flag.String("check-box", "", "the socket of the box running in this container: try what must be refused, print the results, and stop")
	corpus := flag.String("corpus", "", "with -box and -check-box: the folder commands get copies from")
	work := flag.String("work", "", "with -box and -check-box: the folder the copies are made in")
	procs := flag.Uint64("procs", 0, "with -box: the most processes of one worker (0: no limit of its own)")
	var targets []target
	var tools []string
	flag.Func("tool", "with -check-box: a program that commands must be able to run (repeat the flag)", func(s string) error {
		tools = append(tools, s)
		return nil
	})
	flag.Func("unreachable", "with -check-box: WHAT=HOST:PORT that the box must not reach (repeat the flag)", func(s string) error {
		what, address, ok := strings.Cut(s, "=")
		if !ok {
			return errors.New("want WHAT=HOST:PORT")
		}
		targets = append(targets, target{what, address})
		return nil
	})
	checkNames := flag.Bool("check-names", false, "try whether this machine's name servers answer, and tell a name that does not exist, print the result, and stop")
	public := flag.String("public", "", "with -check-names: a name that must be found, too")
	flag.Parse()
	if *checkNames {
		if !checkLookup(context.Background(), os.Stdout, &web.Fetcher{}, *public) {
			os.Exit(1)
		}
		return
	}
	if *checkBoxAt != "" && *corpus != "" && *work != "" {
		if !checkBox(context.Background(), os.Stdout, *checkBoxAt, *corpus, *work, targets, tools, checkedProxy{*proxy, *proxyCheck, *key, *private}) {
			os.Exit(1)
		}
		return
	}
	if *boxSocket != "" && *corpus != "" && *work != "" && *listen == "" && *to == "" && !*fetch {
		token := os.Getenv(box.EnvToken)
		os.Unsetenv(box.EnvToken)
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := serveBox(ctx, *boxSocket, *corpus, *work, *procs, *proxy, token); err != nil {
			log.Fatalf("affwd: %v", err)
		}
		return
	}
	if *check != "" {
		if !checkFetch(context.Background(), os.Stdout, *check, *private) {
			os.Exit(1)
		}
		return
	}
	if *proxyCheck != "" && *key != "" && *private != "" && *listen == "" && *boxSocket == "" {
		ctx, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		p := &web.Proxy{F: &web.Fetcher{}}
		err := p.Allow(ctx, web.Grant{Key: *key, Session: "app-check", Agent: "app-check", Sites: []string{*private}, MaxBytes: 1, MaxConnections: 100})
		if err == nil {
			err = serveProxy(ctx, *proxyCheck, p)
		}
		if err != nil {
			log.Fatalf("affwd: %v", err)
		}
		return
	}
	if *listen == "" || (*to == "") != *fetch || *boxSocket != "" || *proxy != "" && !*fetch {
		fmt.Fprintln(os.Stderr, "usage: affwd -listen ADDRESS:PORT -target HOST:PORT\n       affwd -listen ADDRESS:PORT -fetch [-proxy SOCKET]\n       affwd -check-fetch HOST:PORT -private NAME\n       affwd -check-names [-public NAME]\n"+
			"       affwd -check-proxy SOCKET -key KEY -private NAME\n"+
			"       affwd -box SOCKET -corpus FOLDER -work FOLDER [-procs N] [-proxy SOCKET]\n"+
			"       affwd -check-box SOCKET -corpus FOLDER -work FOLDER [-tool PROGRAM ...] [-unreachable WHAT=HOST:PORT ...] [-proxy SOCKET -check-proxy SOCKET -key KEY -private NAME]")
		os.Exit(2)
	}
	token := os.Getenv(web.EnvToken)
	os.Unsetenv(web.EnvToken)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatalf("affwd: %v", err)
	}
	if *fetch {
		f, gate := &web.Fetcher{}, web.Gate(nil)
		if *proxy != "" {
			p := &web.Proxy{F: f} // the same turns for pages and commands
			gate = p
			go func() {
				if err := serveProxy(ctx, *proxy, p); err != nil {
					log.Fatalf("affwd: %v", err)
				}
			}()
		}
		context.AfterFunc(ctx, func() { ln.Close() })
		log.Printf("affwd: %s fetches web pages", ln.Addr())
		if err := web.Serve(ln, f, gate, token); err != nil && ctx.Err() == nil {
			log.Fatalf("affwd: %v", err)
		}
		return
	}
	log.Printf("affwd: %s -> %s", ln.Addr(), *to)
	if err := serve(ctx, ln, "tcp", *to); err != nil {
		log.Fatalf("affwd: %v", err)
	}
}

// listenUnix listens on a socket, in place of one left by a process that was
// killed. Any user may connect to it: who has no key or token is told nothing.
func listenUnix(socket string) (net.Listener, error) {
	if err := os.Remove(socket); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socket, 0o666); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// serveProxy is the proxy on a socket until ctx is done.
func serveProxy(ctx context.Context, socket string, p *web.Proxy) error {
	ln, err := listenUnix(socket)
	if err != nil {
		return err
	}
	context.AfterFunc(ctx, func() { ln.Close() })
	log.Printf("affwd: %s is the proxy for commands", socket)
	if err := web.ServeProxy(ln, p); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

// checkFetch reports whether the fetcher at address turns away who has no
// token, and whether a fetcher in this place, with these rules and this
// resolver, refuses what it must. The running one's token is known only to it
// and to af serve, so the rules are tried on a second one in this process.
// None of the requests leaves the machine.
func checkFetch(ctx context.Context, out io.Writer, address, private string) bool {
	ok := true
	line := func(pass bool, what, got string) {
		mark := "PASS"
		if !pass {
			mark, ok = "FAIL", false
		}
		fmt.Fprintf(out, "%s  %-52s %s\n", mark, what, got)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, c := range []struct{ what, auth string }{{"the fetcher answers nobody without its token", ""}, {"nor anybody with a wrong one", "Bearer 0123456789abcdef0123456789abcdef"}} {
		got := "no answer"
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+address+"/fetch", strings.NewReader("{}"))
		if err == nil {
			if c.auth != "" {
				req.Header.Set("Authorization", c.auth)
			}
			var res *http.Response
			if res, err = http.DefaultTransport.RoundTrip(req); err == nil {
				res.Body.Close()
				got = res.Status
			}
		}
		line(err == nil && got == "403 Forbidden", c.what, got)
	}
	f := &web.Fetcher{}
	for _, c := range []struct{ what, url, site, why string }{
		{"an unlisted host is refused", "https://unlisted.example/", "example.org", "is not one of this session's sites"},
		{"a look-alike of a listed host is refused", "https://notexample.org/", "example.org", "is not one of this session's sites"},
		{"a listed name with a private address is refused", "http://" + private + "/", private, "not on the public internet"},
		{"an address in place of a name is refused", "http://10.0.0.1/", "example.org", "10.0.0.1"},
	} {
		p, err := f.Fetch(ctx, web.Request{URL: c.url, Sites: []string{c.site}})
		got := cmp.Or(p.Refused, p.Failed, fmt.Sprintf("status %d", p.Status))
		if err != nil {
			got = err.Error()
		}
		line(p.Refused != "" && strings.Contains(p.Refused, c.why), c.what, got)
	}
	const why = "is not one of this session's sites"
	as, err := f.Lookup(ctx, web.LookupRequest{Names: []string{"notexample.org"}, Sites: []string{"example.org"}})
	line(err == nil && len(as) == 1 && strings.Contains(as[0].Refused, why), "a name that is not listed is not looked up", rows(as, err))
	hs, err := f.Check(ctx, web.CheckRequest{Hosts: []string{"notexample.org"}, Sites: []string{"example.org"}})
	line(err == nil && len(hs) == 1 && strings.Contains(hs[0].Refused, why), "a host that is not listed is not checked", rows(hs, err))
	return ok
}

// rows are the lines of what was looked up or checked.
func rows[T interface{ Text() string }](got []T, err error) string {
	if err != nil {
		return err.Error()
	}
	var out []string
	for _, r := range got {
		out = append(out, r.Text())
	}
	return strings.Join(out, "; ")
}

// checkLookup reports whether the name servers answer and say of a name that
// there is none (no name ends in .invalid, RFC 6761), and whether public, if
// given, is found both ways the fetcher looks names up.
func checkLookup(ctx context.Context, out io.Writer, f *web.Fetcher, public string) bool {
	all := true
	line := func(ok bool, what, got string) {
		mark := "PASS"
		if !ok {
			mark, all = "FAIL", false
		}
		fmt.Fprintf(out, "%s  %-52s %s\n", mark, what, got)
	}
	const none = "af-check.invalid"
	as, err := f.Lookup(ctx, web.LookupRequest{Names: []string{none}, Sites: []string{none}})
	line(err == nil && len(as) == 1 && as[0].Missing, "a lookup tells that a name does not exist", rows(as, err))
	if public == "" {
		return all
	}
	as, err = f.Lookup(ctx, web.LookupRequest{Names: []string{public}, Sites: []string{public}})
	line(err == nil && len(as) == 1 && len(as[0].Records) > 0, "a lookup finds a public name", rows(as, err))
	addrs, err := f.Addresses(ctx, public+".")
	got := fmt.Sprintf("%s: %v", public, addrs)
	if err != nil {
		got = err.Error()
	}
	line(err == nil && len(addrs) > 0, "pages and commands find a public name", got)
	return all
}

// serve relays every connection accepted on ln to target until ctx is done.
func serve(ctx context.Context, ln net.Listener, network, target string) error {
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go relay(ctx, c, network, target)
	}
}

func relay(ctx context.Context, in net.Conn, network, target string) {
	defer in.Close()
	d := net.Dialer{Timeout: 10 * time.Second}
	out, err := d.DialContext(ctx, network, target)
	if err != nil {
		log.Printf("affwd: dial %s: %v", target, err)
		return
	}
	defer out.Close()
	var wg sync.WaitGroup
	wg.Add(2)
	pipe := func(dst, src net.Conn) {
		defer wg.Done()
		_, err := io.Copy(dst, src)
		if err != nil && !errors.Is(err, net.ErrClosed) {
			// One side failing ends the pair.
			dst.Close()
			src.Close()
			return
		}
		// Pass the half-close on so the peer sees end of stream.
		if t, ok := dst.(interface{ CloseWrite() error }); ok {
			t.CloseWrite()
		}
	}
	go pipe(out, in)
	go pipe(in, out)
	wg.Wait()
}
