package main

import (
	"io"
	"net/http"
	"regexp"
	"slices"
	"sync"

	"github.com/Autumn-27/norma/llm"
)

// The model the provider says it served. A gateway alias (opus-latest)
// serves a dated model, and the response names it in its "model" field;
// Norma does not pass that on, so the HTTP transport reads it from the
// start of each response as it streams by, unchanged.

// servedModelRe finds a response's model field.
var servedModelRe = regexp.MustCompile(`"model"\s*:\s*"([^"\\]{1,200})"`)

// servedScan is how much of a response is searched for its model field.
const servedScan = 64 << 10

// servedModels collects the served models of one provider's calls.
type servedModels struct {
	base   http.RoundTripper
	mu     sync.Mutex
	models []string
}

// watchServed wraps a provider config's transport and returns the
// collector; cfg must have an HTTP client (providerConfig gives one).
func watchServed(cfg *llm.Config) *servedModels {
	if cfg.HTTPClient == nil {
		return &servedModels{}
	}
	c := *cfg.HTTPClient
	base := c.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	s := &servedModels{base: base}
	c.Transport = s
	cfg.HTTPClient = &c
	return s
}

// RoundTrip implements http.RoundTripper.
func (s *servedModels) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := s.base.RoundTrip(req)
	if err != nil || resp.Body == nil {
		return resp, err
	}
	resp.Body = &modelSniffer{rc: resp.Body, s: s}
	return resp, nil
}

func (s *servedModels) add(m string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Contains(s.models, m) && len(s.models) < 8 {
		s.models = append(s.models, m)
	}
}

// Served returns the models seen so far, in the order first seen.
func (s *servedModels) Served() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.models)
}

// modelSniffer passes a response body through, searching its start for
// the model field.
type modelSniffer struct {
	rc   io.ReadCloser
	s    *servedModels
	buf  []byte
	done bool
}

func (m *modelSniffer) Read(p []byte) (int, error) {
	n, err := m.rc.Read(p)
	if !m.done && n > 0 {
		m.buf = append(m.buf, p[:n]...)
		if sub := servedModelRe.FindSubmatch(m.buf); sub != nil {
			m.s.add(string(sub[1]))
			m.done, m.buf = true, nil
		} else if len(m.buf) > servedScan {
			m.done, m.buf = true, nil
		}
	}
	return n, err
}

func (m *modelSniffer) Close() error { return m.rc.Close() }
