package box

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"time"
)

// The box as another process. It is asked over a Unix socket, so that its
// container needs no network at all: POST requests with JSON and the token af
// serve was started with. Without the token nothing is said.

const (
	// MinToken is the least length of a token.
	MinToken = 16

	maxAsk = 128 << 10
	// maxAnswer is above the largest Result, its output escaped.
	maxAnswer = 4 << 20
)

type endAsk struct {
	Session string `json:"session"`
	Worker  string `json:"worker"`
	Job     string `json:"job"`
}

// Handler serves b to who has the token.
func Handler(b Box, token string) http.Handler {
	want := sha256.Sum256([]byte("Bearer " + token))
	mux := http.NewServeMux()
	handle(mux, "prepare", func(ctx context.Context, p Place) (struct{}, error) { return struct{}{}, b.Prepare(ctx, p) })
	handle(mux, "exec", b.Exec)
	handle(mux, "end", func(ctx context.Context, e endAsk) (struct{}, error) {
		return struct{}{}, b.End(ctx, e.Session, e.Worker, e.Job)
	})
	handle(mux, "flush", func(ctx context.Context, session string) (struct{}, error) { return struct{}{}, b.Flush(ctx, session) })
	handle(mux, "status", func(ctx context.Context, _ struct{}) (Status, error) { return b.Status(ctx) })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if len(token) < MinToken || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func handle[Q, A any](mux *http.ServeMux, name string, do func(context.Context, Q) (A, error)) {
	mux.HandleFunc("POST /"+name, func(w http.ResponseWriter, r *http.Request) {
		var q Q
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAsk)).Decode(&q); err != nil {
			http.Error(w, "not a request", http.StatusBadRequest)
			return
		}
		a, err := do(r.Context(), q)
		var mine Error
		switch {
		case errors.As(err, &mine):
			http.Error(w, string(mine), http.StatusUnprocessableEntity)
		case err != nil:
			http.Error(w, "the box failed", http.StatusInternalServerError)
		default:
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(a)
		}
	})
}

// Serve answers on l until it is closed.
func Serve(l net.Listener, b Box, token string) error {
	if len(token) < MinToken {
		return fmt.Errorf("the box needs a token of at least %d characters", MinToken)
	}
	s := &http.Server{Handler: Handler(b, token), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	return s.Serve(l)
}

// Remote is a box in another process.
type Remote struct {
	token  string
	client *http.Client
}

var _ Box = (*Remote)(nil)

// NewRemote returns the box that answers on a Unix socket.
func NewRemote(socket, token string) (*Remote, error) {
	if !filepath.IsAbs(socket) {
		return nil, fmt.Errorf("the address of the box, %q, is not the path of a socket", socket)
	}
	if len(token) < MinToken {
		return nil, fmt.Errorf("the box needs a token of at least %d characters", MinToken)
	}
	return &Remote{token: token, client: &http.Client{
		Transport: &http.Transport{Proxy: nil, MaxIdleConns: 4, IdleConnTimeout: 20 * time.Second,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", socket)
			}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (r *Remote) ask(ctx context.Context, name string, q, a any) error {
	b, err := json.Marshal(q)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://box/"+name, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := r.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrUnreachable
	}
	defer res.Body.Close()
	b, err = io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil || len(b) > maxAnswer:
		return fmt.Errorf("%w: its answer was not complete", ErrUnreachable)
	case res.StatusCode == http.StatusUnprocessableEntity:
		return Error(bytes.TrimSpace(b))
	case res.StatusCode != http.StatusOK:
		return fmt.Errorf("the box answered %d: %s", res.StatusCode, clip(string(bytes.TrimSpace(b)), 200))
	}
	if err := json.Unmarshal(b, a); err != nil {
		return fmt.Errorf("%w: its answer could not be read", ErrUnreachable)
	}
	return nil
}

func (r *Remote) Prepare(ctx context.Context, p Place) error {
	return r.ask(ctx, "prepare", p, &struct{}{})
}

func (r *Remote) Exec(ctx context.Context, c Command) (res Result, err error) {
	err = r.ask(ctx, "exec", c, &res)
	return res, err
}

func (r *Remote) End(ctx context.Context, session, worker, job string) error {
	return r.ask(ctx, "end", endAsk{session, worker, job}, &struct{}{})
}

func (r *Remote) Flush(ctx context.Context, session string) error {
	return r.ask(ctx, "flush", session, &struct{}{})
}

func (r *Remote) Status(ctx context.Context) (s Status, err error) {
	err = r.ask(ctx, "status", struct{}{}, &s)
	return s, err
}
