package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"

	"github.com/Autumn-27/norma/llm"
)

const testSecretKey = "sk-test-SECRET-4f9a2c"

func userMsg() llm.CompletionRequest {
	return llm.CompletionRequest{Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "hi"}}}}}
}

// A redirect is refused, so the second server never sees a request, and so
// never the key. Without CheckRedirect Go's client follows both codes and
// re-sends the Authorization header, because the target is the same host on
// another port.
func TestProviderRefusesRedirects(t *testing.T) {
	for _, code := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		var mu sync.Mutex
		var seen []string
		second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seen = append(seen, r.Header.Get("Authorization"))
			mu.Unlock()
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
		}))
		first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, second.URL+r.URL.Path, code)
		}))
		p, err := llm.NewProvider(providerConfig(first.URL+"/v1", testSecretKey, "m"))
		if err != nil {
			t.Fatal(err)
		}
		_, _, _, cerr := p.Complete(context.Background(), userMsg())
		var serr error
		for _, err := range p.Stream(context.Background(), userMsg()) {
			if err != nil {
				serr = err
				break
			}
		}
		if !errors.Is(cerr, errRedirect) || !errors.Is(serr, errRedirect) {
			t.Errorf("%d: complete error %v, stream error %v", code, cerr, serr)
		}
		mu.Lock()
		if len(seen) != 0 {
			t.Errorf("%d: second server got %d requests (Authorization %q)", code, len(seen), seen)
		}
		mu.Unlock()

		// End to end through af run: the run is recorded with the refusal.
		dbPath := filepath.Join(t.TempDir(), "af.db")
		t.Setenv("AF_BASE_URL", first.URL+"/v1")
		t.Setenv("AF_API_KEY", testSecretKey)
		t.Setenv("AF_MODEL", "m")
		var out strings.Builder
		err = run(context.Background(), []string{"run", "--task", "t", "--root", t.TempDir(), "--db", dbPath}, &out)
		if err != nil || !strings.Contains(out.String(), "redirect") {
			t.Errorf("%d: af run: %v\n%s", code, err, out.String())
		}
		if len(seen) != 0 {
			t.Errorf("%d: second server reached through af run", code)
		}
		first.Close()
		second.Close()
	}
}

func TestRedactReader(t *testing.T) {
	secrets := [][]byte{[]byte("SECRETKEY1"), []byte("pass-word")}
	in := "aSECRETKEY1b SECRETKEY SECRETKEY1SECRETKEY1 pass-wordpass-wor SECRETKEY"
	want := "a[redacted]b SECRETKEY [redacted][redacted] [redacted]pass-wor SECRETKEY"
	for name, r := range map[string]io.Reader{"whole": strings.NewReader(in), "one byte": iotest.OneByteReader(strings.NewReader(in))} {
		got, err := io.ReadAll(&redactReader{r: io.NopCloser(r), secrets: secrets})
		if err != nil || string(got) != want {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	// Text that cannot start a secret is handed on at once, not held back
	// for the next read (a streamed reply would otherwise lag a chunk).
	pr, pw := io.Pipe()
	rr := &redactReader{r: pr, secrets: secrets}
	go pw.Write([]byte("data: {}\n\n"))
	buf := make([]byte, 64)
	n, _ := rr.Read(buf)
	if string(buf[:n]) != "data: {}\n\n" {
		t.Fatalf("first read = %q", buf[:n])
	}
	pw.Close()
}

// No error string the bench records or prints carries the key or the base
// URL's password, for a 401 whose body echoes the request's headers, and for
// a connection error.
func TestKeyNeverInErrors(t *testing.T) {
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"message":"bad key `+r.Header.Get("Authorization")+` for `+r.URL.String()+`"}}`)
	}))
	defer echo.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := ln.Addr().String()
	ln.Close()
	const password = "pw-SECRET-77e1"
	for name, base := range map[string]string{
		"401":              strings.Replace(echo.URL, "http://", "http://user:"+password+"@", 1) + "/v1",
		"connection error": "http://user:" + password + "@" + closed + "/v1",
	} {
		for _, streaming := range []bool{true, false} {
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "af.db")
			t.Setenv("AF_BASE_URL", base)
			t.Setenv("AF_API_KEY", testSecretKey)
			t.Setenv("AF_MODEL", "m")
			args := []string{"run", "--task", "t", "--root", t.TempDir(), "--db", dbPath}
			if !streaming {
				args = append(args, "--non-streaming")
			}
			var out strings.Builder
			err := run(context.Background(), args, &out)
			printed := out.String()
			if err != nil {
				printed += err.Error()
			}
			if !strings.Contains(printed, "error:") {
				t.Fatalf("%s: no error printed:\n%s", name, printed)
			}
			if name == "401" && !strings.Contains(printed, redactedMark) {
				t.Errorf("%s: the echoed key was not marked:\n%s", name, printed)
			}
			// Everything on disk: the database and its WAL and shm files.
			var disk []byte
			files, _ := filepath.Glob(filepath.Join(dir, "af.db*"))
			for _, f := range files {
				b, _ := os.ReadFile(f)
				disk = append(disk, b...)
			}
			for _, secret := range []string{testSecretKey, password} {
				if strings.Contains(printed, secret) {
					t.Errorf("%s (streaming %v): printed output has %q:\n%s", name, streaming, secret, printed)
				}
				if bytes.Contains(disk, []byte(secret)) {
					t.Errorf("%s (streaming %v): database files contain %q", name, streaming, secret)
				}
			}
		}
	}
}
