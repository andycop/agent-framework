package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// The model a response names is collected as it streams by, the body
// passing through unchanged; the request's own model is not taken.
func TestServedModelIsReadFromTheResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(`data: {"id":"x","object":"chat.completion.chunk","model":"claude-opus-5-6","choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n\n"))
		w.Write([]byte(`data: {"id":"x","object":"chat.completion.chunk","model":"claude-opus-5-6","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1}}` + "\n\n"))
		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()
	pc := providerConfig(srv.URL+"/v1", "", "opus-latest")
	served := watchServed(&pc)
	prov, err := llm.NewProvider(pc)
	if err != nil {
		t.Fatal(err)
	}
	var got string
	for ev, err := range prov.Stream(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("hello")}, MaxTokens: 10}) {
		if err != nil {
			t.Fatal(err)
		}
		got += ev.Text
	}
	if got != "hi" {
		t.Fatalf("streamed %q", got)
	}
	if ms := served.Served(); !slices.Equal(ms, []string{"claude-opus-5-6"}) {
		t.Fatalf("served %v", ms)
	}
}

// A non-streamed response's model is read too.
func TestServedModelNonStreaming(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"x","object":"chat.completion","model":"qwen3.5-9b-32k-q4","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`))
	}))
	defer srv.Close()
	pc := providerConfig(srv.URL+"/v1", "", "qwen")
	served := watchServed(&pc)
	prov, err := llm.NewProvider(pc)
	if err != nil {
		t.Fatal(err)
	}
	m, _, _, err := prov.Complete(context.Background(), llm.CompletionRequest{Messages: []llm.Message{llm.UserText("hello")}, MaxTokens: 10})
	if err != nil || m.Text() != "hi" {
		t.Fatalf("complete %q %v", m.Text(), err)
	}
	if ms := served.Served(); !slices.Equal(ms, []string{"qwen3.5-9b-32k-q4"}) {
		t.Fatalf("served %v", ms)
	}
}

// A body that is not JSON passes through byte for byte, and nothing is
// recorded as served.
func TestServedModelLeavesOtherBodiesAlone(t *testing.T) {
	body := strings.Repeat("not json at all, \"model\" without a value; ", 3000) // past the scan window
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body))
	}))
	defer srv.Close()
	pc := providerConfig(srv.URL+"/v1", "", "m")
	served := watchServed(&pc)
	resp, err := pc.HTTPClient.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || string(got) != body {
		t.Fatalf("body changed (%d bytes, want %d): %v", len(got), len(body), err)
	}
	if ms := served.Served(); len(ms) != 0 {
		t.Fatalf("served %v", ms)
	}
}

// The wrapper never holds a streamed body: the first chunk reaches the
// reader while the server is still holding the rest back.
func TestServedModelDoesNotDelayAStream(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(`data: {"model":"claude-opus-5-6","choices":[]}` + "\n\n"))
		w.(http.Flusher).Flush()
		<-release
		w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()
	defer close(release)
	pc := providerConfig(srv.URL+"/v1", "", "m")
	served := watchServed(&pc)
	resp, err := pc.HTTPClient.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	first := make(chan string, 1)
	go func() {
		buf := make([]byte, 4096)
		n, _ := resp.Body.Read(buf)
		first <- string(buf[:n])
	}()
	select {
	case s := <-first:
		if !strings.Contains(s, "claude-opus-5-6") {
			t.Fatalf("first read %q", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first chunk was held back")
	}
	if ms := served.Served(); !slices.Equal(ms, []string{"claude-opus-5-6"}) {
		t.Fatalf("served %v", ms)
	}
}
