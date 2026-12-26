package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"
)

// The fetcher as a process of its own: POST /fetch with a Request as JSON and
// the token af serve was started with, answered with a Page. The proxy, when
// the process has one, is controlled the same way (/proxy/...); the commands
// that use it come in elsewhere (ServeProxy). Without the token nothing is
// said.

// EnvAddress and EnvToken name, for af serve, the fetcher to use (host:port)
// and the token it takes; EnvToken gives the fetcher the same token. Neither
// is passed on to a job.
const (
	EnvAddress = "AF_FETCHER"
	EnvToken   = "AF_FETCH_TOKEN"
	// EnvProxy, when set, tells af serve that the fetcher has a proxy that
	// the box is connected to.
	EnvProxy = "AF_FETCHER_PROXY"
)

// EnvOff, when set, tells af chat that the drafts it makes run where there
// is no fetcher, so that its agent does not promise the web.
const EnvOff = "AF_NO_WEB"

const (
	maxAsk = 64 << 10
	// maxAnswer is above the largest Page: its text and its links, escaped.
	maxAnswer = 16 << 20
	// maxHand is how many fetches the process has in hand at a time, those
	// waiting for their turn included.
	maxHand = 100
	// MinToken is the least length of a token.
	MinToken = 16
)

// Handler serves f to who has the token, and the control of the proxy beside
// it, if there is one (gate not nil).
func Handler(f Reader, gate Gate, token string) http.Handler {
	want := sha256.Sum256([]byte("Bearer " + token))
	hand := make(chan struct{}, maxHand)
	mux := http.NewServeMux()
	if f != nil {
		answer(mux, "/fetch", inHand(hand, f.Fetch))
	}
	if p, ok := f.(Prober); ok {
		answer(mux, "/lookup", inHand(hand, p.Lookup))
		answer(mux, "/check", inHand(hand, p.Check))
	}
	if gate != nil {
		answer(mux, "/proxy/allow", func(ctx context.Context, g Grant) (struct{}, error) { return struct{}{}, gate.Allow(ctx, g) })
		answer(mux, "/proxy/drop", func(ctx context.Context, keys []string) (struct{}, error) { return struct{}{}, gate.Drop(ctx, keys) })
		answer(mux, "/proxy/connections", func(ctx context.Context, q takeAsk) ([]Connection, error) {
			return gate.Connections(ctx, q.After, q.Wait)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if len(token) < MinToken || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// inHand refuses what comes when hand is full.
func inHand[Q, A any](hand chan struct{}, do func(context.Context, Q) (A, error)) func(context.Context, Q) (A, error) {
	return func(ctx context.Context, q Q) (a A, err error) {
		select {
		case hand <- struct{}{}:
			defer func() { <-hand }()
			return do(ctx, q)
		default:
			return a, errBusy
		}
	}
}

var errBusy = errors.New("too many fetches are waiting")

type takeAsk struct {
	After uint64 `json:"after"`
	Wait  bool   `json:"wait"`
}

func answer[Q, A any](mux *http.ServeMux, path string, do func(context.Context, Q) (A, error)) {
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		var q Q
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAsk)).Decode(&q); err != nil {
			http.Error(w, "not a request", http.StatusBadRequest)
			return
		}
		a, err := do(r.Context(), q)
		switch {
		case errors.Is(err, errBusy):
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		case err != nil:
			http.Error(w, clip(err.Error(), 200), http.StatusInternalServerError)
		default:
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(a)
		}
	})
}

// Serve answers on l until it is closed.
func Serve(l net.Listener, f Reader, gate Gate, token string) error {
	if len(token) < MinToken {
		return fmt.Errorf("the fetcher needs a token of at least %d characters", MinToken)
	}
	s := &http.Server{Handler: Handler(f, gate, token), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	return s.Serve(l)
}

// ServeProxy answers on l, as the proxy, until it is closed.
func ServeProxy(l net.Listener, p *Proxy) error {
	s := &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: maxHeader, ErrorLog: quiet}
	return s.Serve(l)
}

// quiet drops what net/http has to say about single connections: it names
// addresses, and neither process logs what it was asked for.
var quiet = log.New(io.Discard, "", 0)

// Remote is a fetcher in another process, and the proxy beside it.
type Remote struct {
	url, token string
	client     *http.Client
}

var (
	_ Reader = (*Remote)(nil)
	_ Prober = (*Remote)(nil)
	_ Gate   = (*Remote)(nil)
)

// NewRemote returns the fetcher at address, host:port.
func NewRemote(address, token string) (*Remote, error) {
	if _, _, err := net.SplitHostPort(address); err != nil {
		return nil, fmt.Errorf("web fetcher address %q: %w", address, err)
	}
	if len(token) < MinToken {
		return nil, fmt.Errorf("the web fetcher needs a token of at least %d characters", MinToken)
	}
	return &Remote{url: "http://" + address, token: token, client: &http.Client{
		Transport:     &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext, MaxIdleConns: 4, IdleConnTimeout: 20 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (r *Remote) ask(ctx context.Context, path string, q, a any) error {
	b, err := json.Marshal(q)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url+path, bytes.NewReader(b))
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
		return errors.New("the web fetcher could not be reached")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 200))
		return fmt.Errorf("the web fetcher answered %d: %s", res.StatusCode, strings.TrimSpace(string(msg)))
	}
	b, err = io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err != nil || len(b) > maxAnswer {
		return errors.New("the web fetcher's answer was not complete")
	}
	if err := json.Unmarshal(b, a); err != nil {
		return errors.New("the web fetcher's answer could not be read")
	}
	return nil
}

// Fetch asks the fetcher for a page.
func (r *Remote) Fetch(ctx context.Context, q Request) (p Page, err error) {
	err = r.ask(ctx, "/fetch", q, &p)
	return p, err
}

// Lookup implements Prober.
func (r *Remote) Lookup(ctx context.Context, q LookupRequest) (as []NameAnswer, err error) {
	err = r.ask(ctx, "/lookup", q, &as)
	return as, err
}

// Check implements Prober.
func (r *Remote) Check(ctx context.Context, q CheckRequest) (hs []HostReport, err error) {
	err = r.ask(ctx, "/check", q, &hs)
	return hs, err
}

// Allow implements Gate.
func (r *Remote) Allow(ctx context.Context, g Grant) error {
	return r.ask(ctx, "/proxy/allow", g, &struct{}{})
}

// Drop implements Gate.
func (r *Remote) Drop(ctx context.Context, keys []string) error {
	return r.ask(ctx, "/proxy/drop", keys, &struct{}{})
}

// Connections implements Gate.
func (r *Remote) Connections(ctx context.Context, after uint64, wait bool) (cs []Connection, err error) {
	err = r.ask(ctx, "/proxy/connections", takeAsk{after, wait}, &cs)
	return cs, err
}
