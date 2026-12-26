package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// redactedMark replaces a secret found in a model endpoint's response.
const redactedMark = "[redacted]"

// minSecretLen is the shortest value treated as a secret: shorter strings
// (such as the "none" placeholder key) would mangle ordinary text.
const minSecretLen = 6

// errRedirect is returned when a model endpoint answers with a redirect.
var errRedirect = errors.New("model endpoint answered with a redirect, which af refuses so the API key is never sent on to another address; set the base URL to the final address")

// providerConfig builds the model client configuration. Norma's retries are
// turned off: a retried or re-requested call would be several HTTP requests
// recorded as one call, with the usage of discarded attempts lost, which skews
// what the bench measures. A failed request ends the run instead. The client
// has no overall timeout (a long streamed answer is legitimate; the run's
// --max-duration bounds it) but gives up on a server that sends no response
// headers within a minute.
//
// Two protections for the key: the client follows no redirect (Go's client
// re-sends the Authorization header to the same host on another port), and
// every response body has the key, and any password in the base URL,
// replaced by redactedMark, so an endpoint that echoes them cannot get them into
// a recorded error, ledger row or terminal.
func providerConfig(baseURL, key, model string) llm.Config {
	return providerConfigRedacting(baseURL, key, model, nil)
}

// providerConfigRedacting is providerConfig that also redacts other secrets
// from responses: af fork passes every endpoint's key, so no endpoint's
// answer can carry another's key into a record.
func providerConfigRedacting(baseURL, key, model string, others []string) llm.Config {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 60 * time.Second
	secrets := secretsOf(baseURL, key)
	for _, o := range others {
		if len(o) >= minSecretLen {
			secrets = append(secrets, []byte(o))
		}
	}
	return llm.Config{
		Format: llm.FormatOpenAI, BaseURL: baseURL, APIKey: key, Model: model,
		HTTPClient: &http.Client{
			Transport:     &redactTransport{base: transport, secrets: secrets},
			CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect },
		},
		MaxRetries:           -1, // negative disables establishment retries
		EmptyResponseRetries: -1, // negative disables empty-response re-requests
	}
}

// secretsOf lists the values to keep out of responses: the key and the base
// URL's password.
func secretsOf(baseURL, key string) [][]byte {
	var out [][]byte
	add := func(s string) {
		if len(s) >= minSecretLen {
			out = append(out, []byte(s))
		}
	}
	add(key)
	if u, err := url.Parse(baseURL); err == nil && u.User != nil {
		pw, _ := u.User.Password()
		add(pw)
	}
	return out
}

// redactTransport wraps response bodies in a redactReader.
type redactTransport struct {
	base    http.RoundTripper
	secrets [][]byte
}

func (t *redactTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || len(t.secrets) == 0 {
		return resp, err
	}
	resp.Body = &redactReader{r: resp.Body, secrets: t.secrets}
	resp.ContentLength = -1 // replacing a secret changes the length
	resp.Header.Del("Content-Length")
	return resp, nil
}

// redactReader replaces secrets in a stream. It holds back only a tail that
// could be the start of a secret, so a streamed reply is not delayed.
type redactReader struct {
	r       io.ReadCloser
	secrets [][]byte
	pending []byte // read but not yet checked to its end
	ready   []byte // safe to hand out
	err     error
}

func (r *redactReader) Read(p []byte) (int, error) {
	for len(r.ready) == 0 {
		if r.err != nil {
			if len(r.pending) > 0 { // at the end, nothing more can complete a secret
				r.ready, r.pending = r.pending, nil
				break
			}
			return 0, r.err
		}
		chunk := make([]byte, 32*1024)
		n, err := r.r.Read(chunk)
		r.err = err
		r.pending = append(r.pending, chunk[:n]...)
		for _, s := range r.secrets {
			r.pending = bytes.ReplaceAll(r.pending, s, []byte(redactedMark))
		}
		hold := r.partialTail()
		r.ready = append(r.ready, r.pending[:len(r.pending)-hold]...)
		r.pending = append([]byte(nil), r.pending[len(r.pending)-hold:]...)
	}
	n := copy(p, r.ready)
	r.ready = r.ready[n:]
	return n, nil
}

// partialTail is the length of the longest end of pending that is the start
// of a secret, which the next read could complete.
func (r *redactReader) partialTail() int {
	best := 0
	for _, s := range r.secrets {
		for k := min(len(s)-1, len(r.pending)); k > best; k-- {
			if bytes.HasPrefix(s, r.pending[len(r.pending)-k:]) {
				best = k
				break
			}
		}
	}
	return best
}

func (r *redactReader) Close() error { return r.r.Close() }
