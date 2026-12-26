package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/andycop/agent-framework/web"
)

// The forwarder must relay bytes both ways to its one target and pass a
// half-close through, so a request/response exchange completes.
func TestServeRelaysToTarget(t *testing.T) {
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				b, _ := io.ReadAll(c)
				c.Write(append([]byte("echo:"), b...))
			}()
		}
	}()

	front, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, front, "tcp", backend.Addr().String()) }()

	c, err := net.DialTimeout("tcp", front.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	c.(*net.TCPConn).CloseWrite()
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "echo:hello" {
		t.Fatalf("got %q, want %q", got, "echo:hello")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned %v after cancel", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serve did not stop after cancel")
	}
}

// The program itself, as ./run starts it: affwdArgs holds its arguments.
const affwdArgs = "AFFWD_TEST_ARGS"

func TestMain(m *testing.M) {
	if a, ok := os.LookupEnv(affwdArgs); ok {
		os.Args = append(os.Args[:1], strings.Fields(a)...)
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func affwd(args string, env ...string) *exec.Cmd {
	c := exec.Command(os.Args[0])
	c.Env = append(append(os.Environ(), affwdArgs+"="+args), env...)
	return c
}

// As a fetcher it answers who has the token, refuses what package web
// refuses, and passes its own check; the check fails where nothing listens.
func TestFetchMode(t *testing.T) {
	const token = "0123456789abcdef-test"
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	c := affwd("-listen "+addr+" -fetch", web.EnvToken+"="+token)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { c.Process.Kill(); c.Wait() }()
	for i := 0; ; i++ {
		if n, err := net.Dial("tcp", addr); err == nil {
			n.Close()
			break
		} else if i > 200 {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	r, err := web.NewRemote(addr, token)
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.Fetch(context.Background(), web.Request{URL: "https://unlisted.example/", Sites: []string{"example.org"}})
	if err != nil || !strings.Contains(p.Refused, "unlisted.example is not one of") {
		t.Errorf("%+v %v", p, err)
	}
	if res, err := http.Get("http://" + addr + "/"); err != nil || res.StatusCode != http.StatusForbidden {
		t.Errorf("without the token: %v %v", res, err)
	}
	var out bytes.Buffer
	if !checkFetch(context.Background(), &out, addr, "localhost.localdomain") && !strings.Contains(out.String(), "localhost.localdomain could not") {
		t.Errorf("check:\n%s", out.String())
	}
	if n := strings.Count(out.String(), "PASS"); n < 7 {
		t.Errorf("check:\n%s", out.String())
	}
	out.Reset()
	ln, _ = net.Listen("tcp", "127.0.0.1:0")
	ln.Close()
	if checkFetch(context.Background(), &out, ln.Addr().String(), "localhost.localdomain") || !strings.Contains(out.String(), "FAIL  the fetcher answers nobody") {
		t.Errorf("a check of nothing passed:\n%s", out.String())
	}
}

func TestModesAndToken(t *testing.T) {
	for _, args := range []string{"", "-listen :0", "-listen 127.0.0.1:0 -target a:1 -fetch"} {
		if out, err := affwd(args).CombinedOutput(); err == nil || !strings.Contains(string(out), "usage:") {
			t.Errorf("%q: %v %s", args, err, out)
		}
	}
	if out, err := affwd("-listen 127.0.0.1:0 -fetch").CombinedOutput(); err == nil || !strings.Contains(string(out), "needs a token") {
		t.Errorf("no token: %v %s", err, out)
	}
}

// Without a name server that answers the check of lookups fails, and says so.
func TestCheckLookup(t *testing.T) {
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := c.LocalAddr().String()
	c.Close()
	var out bytes.Buffer
	if checkLookup(context.Background(), &out, &web.Fetcher{Servers: []string{addr}, Resolve: func(context.Context, string) ([]netip.Addr, error) { return nil, errors.New("nothing found") }}, "www.site.test") || strings.Count(out.String(), "FAIL") != 3 || !strings.Contains(out.String(), "no answer") {
		t.Errorf("%s", out.String())
	}
}
