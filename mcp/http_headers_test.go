package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// headerRecorder wraps an http.Handler and captures a copy of every
// request's headers.
type headerRecorder struct {
	mu   sync.Mutex
	next http.Handler
	seen []http.Header
}

func (r *headerRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	h := req.Header.Clone()
	r.mu.Lock()
	r.seen = append(r.seen, h)
	r.mu.Unlock()
	r.next.ServeHTTP(w, req)
}

func (r *headerRecorder) all() []http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]http.Header(nil), r.seen...)
}

// newHeaderTestServer starts a streamable-HTTP MCP server with one echo
// tool, recording every request's headers.
func newHeaderTestServer(t *testing.T) (*httptest.Server, *headerRecorder) {
	t.Helper()
	server := NewServer("hdr-test", "1.0.0", nil)
	if err := server.AddTool(&echoTool{}); err != nil {
		t.Fatalf("AddTool: %v", err)
	}
	rec := &headerRecorder{next: server.HTTPHandler()}
	ts := httptest.NewServer(rec)
	t.Cleanup(ts.Close)
	return ts, rec
}

func TestConnectHTTPWithHeadersSendsHeaders(t *testing.T) {
	ts, rec := newHeaderTestServer(t)

	ctx := context.Background()
	client := NewClient("hdr-client", "1.0.0")
	sess, err := client.ConnectHTTPWithHeaders(ctx, ts.URL+"/", map[string]string{
		"X-Vod-Agent-Id": "aishell",
		"X-Vod-Product":  "6",
	})
	if err != nil {
		t.Fatalf("ConnectHTTPWithHeaders: %v", err)
	}
	defer sess.Close()

	if _, err := sess.Tools(ctx); err != nil {
		t.Fatalf("Tools: %v", err)
	}

	seen := rec.all()
	if len(seen) == 0 {
		t.Fatal("no requests recorded")
	}
	for i, h := range seen {
		if got := h.Get("X-Vod-Agent-Id"); got != "aishell" {
			t.Errorf("request %d: X-Vod-Agent-Id = %q, want %q", i, got, "aishell")
		}
		if got := h.Get("X-Vod-Product"); got != "6" {
			t.Errorf("request %d: X-Vod-Product = %q, want %q", i, got, "6")
		}
	}
}

// TestConnectHTTPWithHeaders_MultipleRequests covers that headers ride on
// the session lifecycle beyond the first request: a second tool import
// after the first must still carry them (the transport, not the connect
// call, owns the injection).
func TestConnectHTTPWithHeaders_MultipleRequests(t *testing.T) {
	ts, rec := newHeaderTestServer(t)

	ctx := context.Background()
	client := NewClient("hdr-client", "1.0.0")
	sess, err := client.ConnectHTTPWithHeaders(ctx, ts.URL+"/", map[string]string{
		"Authorization": "Bearer tok-123",
	})
	if err != nil {
		t.Fatalf("ConnectHTTPWithHeaders: %v", err)
	}
	defer sess.Close()

	for i := 0; i < 3; i++ {
		if _, err := sess.Tools(ctx); err != nil {
			t.Fatalf("Tools round %d: %v", i, err)
		}
	}

	seen := rec.all()
	if len(seen) < 3 {
		t.Fatalf("recorded %d requests, want >= 3", len(seen))
	}
	for i, h := range seen {
		if got := h.Get("Authorization"); got != "Bearer tok-123" {
			t.Errorf("request %d: Authorization = %q, want %q", i, got, "Bearer tok-123")
		}
	}
}

// TestConnectHTTP_NoHeadersKeepsPlainPath asserts ConnectHTTP (nil headers)
// sends no custom headers — the header transport must not interfere.
func TestConnectHTTP_NoHeadersKeepsPlainPath(t *testing.T) {
	ts, rec := newHeaderTestServer(t)

	ctx := context.Background()
	client := NewClient("hdr-client", "1.0.0")
	sess, err := client.ConnectHTTP(ctx, ts.URL+"/")
	if err != nil {
		t.Fatalf("ConnectHTTP: %v", err)
	}
	defer sess.Close()

	if _, err := sess.Tools(ctx); err != nil {
		t.Fatalf("Tools: %v", err)
	}

	for i, h := range rec.all() {
		for _, custom := range []string{"X-Vod-Agent-Id", "X-Vod-Product", "Authorization"} {
			if got := h.Get(custom); got != "" {
				t.Errorf("request %d: unexpected %s = %q", i, custom, got)
			}
		}
	}
}
