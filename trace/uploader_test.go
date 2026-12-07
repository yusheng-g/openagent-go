package trace

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yusheng-g/openagent-go/eventbus"
)

// seedTraceFile writes n lines through a FileLogger in dir.
func seedTraceFile(t *testing.T, dir, sessionID string, n int) {
	t.Helper()
	l, err := NewFileLogger(dir)
	if err != nil {
		t.Fatalf("NewFileLogger: %v", err)
	}
	defer l.Close()
	for i := 0; i < n; i++ {
		if err := l.Append(t.Context(), eventbus.Event{SessionID: sessionID, Type: eventbus.EventUserInput, Payload: fmt.Sprintf("m%d", i)}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
}

// countingRoundTripper counts requests through the client.
type countingRoundTripper struct {
	inner http.RoundTripper
	count atomic.Int64
}

func (c *countingRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	c.count.Add(1)
	return c.inner.RoundTrip(r)
}

// ingestStub is a minimal in-test ingest endpoint for the uploader's
// assertions: batch-id idempotency (duplicate), 409 on overlapping
// line ranges, and the date-partitioned object layout on disk.
type ingestStub struct {
	root   string
	server *httptest.Server
	mu     sync.Mutex
	seen   map[string]bool
	ranges map[string][][2]int64
}

func newIngestStub(t *testing.T) *ingestStub {
	t.Helper()
	st := &ingestStub{root: t.TempDir(), seen: map[string]bool{}, ranges: map[string][][2]int64{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/traces", st.handle)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	st.server = srv
	return st
}

func (st *ingestStub) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<22))
	h := r.Header
	batchID, traceID := h.Get("X-Batch-ID"), h.Get("X-Trace-ID")
	partDate := h.Get("X-Partition-Date")
	var first, last int64
	fmt.Sscanf(h.Get("X-First-Line"), "%d", &first)
	fmt.Sscanf(h.Get("X-Last-Line"), "%d", &last)

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.seen[batchID] {
		w.Write([]byte(`{"status":"duplicate"}`))
		return
	}
	for _, rg := range st.ranges[traceID] {
		if first <= rg[1] && last >= rg[0] {
			http.Error(w, `{"error":"line range conflict"}`, http.StatusConflict)
			return
		}
	}
	name := fmt.Sprintf("%d-%d_%s.jsonl", first, last, batchID)
	path := filepath.Join(st.root, "date="+partDate, traceID, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		http.Error(w, `{"error":"write failed"}`, http.StatusInternalServerError)
		return
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		http.Error(w, `{"error":"write failed"}`, http.StatusInternalServerError)
		return
	}
	st.seen[batchID] = true
	st.ranges[traceID] = append(st.ranges[traceID], [2]int64{first, last})
	w.Write([]byte(`{"status":"accepted"}`))
}

// newUploaderFixture wires an uploader against the self-contained
// ingest stub and returns the request counter.
func newUploaderFixture(t *testing.T, cfg UploaderConfig) (*Uploader, *ingestStub, *countingRoundTripper) {
	t.Helper()
	traceDir := t.TempDir()
	stub := newIngestStub(t)
	rt := &countingRoundTripper{inner: http.DefaultTransport}
	cfg.Client = &http.Client{Transport: rt}
	cfg.Endpoint = stub.server.URL + "/api/v1/traces"
	return NewUploader(traceDir, cfg), stub, rt
}

// TestUploaderSixHundredLines asserts: 600 seeded lines
// flush as two batches (500 + 100), the watermark reaches 600, the
// bucket layout is per-partition/per-trace, and the local file is
// retained byte-for-byte.
func TestUploaderSixHundredLines(t *testing.T) {
	up, stub, rt := newUploaderFixture(t, UploaderConfig{})
	seedTraceFile(t, up.dir, "big", 600)
	localPath := filepath.Join(up.dir, "big.jsonl")
	before, err := os.ReadFile(localPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := up.FlushOnce(t.Context()); err != nil {
		t.Fatalf("FlushOnce: %v", err)
	}
	if got := rt.count.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2 (500+100 batches)", got)
	}
	st, ok, err := ReadUploadState(up.dir, "big")
	if err != nil || !ok || st.UploadedLines != 600 || st.Quarantined {
		t.Fatalf("watermark: st=%+v ok=%v err=%v", st, ok, err)
	}

	// Bucket: two objects under date=<d>/big/, covering 1-500 and 501-600.
	entries, _ := os.ReadDir(filepath.Join(stub.root))
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "date=") {
		t.Fatalf("bucket partitions: %v", entries)
	}
	objs, _ := os.ReadDir(filepath.Join(stub.root, entries[0].Name(), "big"))
	if len(objs) != 2 {
		t.Fatalf("objects = %d, want 2", len(objs))
	}
	names := []string{objs[0].Name(), objs[1].Name()}
	if !strings.HasPrefix(names[0], "1-500_") || !strings.HasPrefix(names[1], "501-600_") {
		t.Errorf("object names: %v", names)
	}

	// Local file retained unchanged.
	after, _ := os.ReadFile(localPath)
	if string(before) != string(after) {
		t.Error("local trace file modified by upload")
	}
}

// TestUploaderRestartNoResend: a fresh Uploader over the same trace dir
// and watermark file sends nothing — the durable cursor is the truth.
func TestUploaderRestartNoResend(t *testing.T) {
	up, _, rt := newUploaderFixture(t, UploaderConfig{})
	seedTraceFile(t, up.dir, "s", 10)
	if err := up.FlushOnce(t.Context()); err != nil {
		t.Fatalf("FlushOnce: %v", err)
	}
	sent := rt.count.Load()

	up2 := NewUploader(up.dir, up.cfg)
	if err := up2.FlushOnce(t.Context()); err != nil {
		t.Fatalf("FlushOnce (restart): %v", err)
	}
	if rt.count.Load() != sent {
		t.Errorf("restart resent: %d → %d requests", sent, rt.count.Load())
	}
}

// TestUploaderQuarantineOnConflict: a 409 (another client owns earlier
// lines) marks the trace quarantined and stops all further attempts —
// loudly, observably, and without polluting the sequence.
func TestUploaderQuarantineOnConflict(t *testing.T) {
	up, _, rt := newUploaderFixture(t, UploaderConfig{})
	seedTraceFile(t, up.dir, "clash", 10)

	// A foreign client already uploaded lines 1-5 for this trace id.
	pre := up.cfg.Client
	req, _ := http.NewRequest(http.MethodPost, up.cfg.Endpoint, strings.NewReader("foreign\nforeign\nforeign\nforeign\nforeign\n"))
	req.Header.Set("Authorization", "Bearer "+up.cfg.Token)
	req.Header.Set("X-Batch-ID", "foreign-1")
	req.Header.Set("X-Trace-ID", "clash")
	req.Header.Set("X-First-Line", "1")
	req.Header.Set("X-Last-Line", "5")
	req.Header.Set("X-Line-Count", "5")
	req.Header.Set("X-Partition-Date", "2026-12-04")
	resp, err := pre.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	sent := rt.count.Load()

	if err := up.FlushOnce(t.Context()); err != nil {
		t.Fatalf("FlushOnce: %v", err)
	}
	if rt.count.Load() != sent+1 {
		t.Fatalf("requests = %d, want %d+1 (one 409 attempt)", rt.count.Load(), sent)
	}
	st, _, _ := ReadUploadState(up.dir, "clash")
	if !st.Quarantined || st.UploadedLines != 0 {
		t.Fatalf("state after conflict: %+v", st)
	}

	// Next cycles never touch the quarantined trace.
	before := rt.count.Load()
	for i := 0; i < 2; i++ {
		if err := up.FlushOnce(t.Context()); err != nil {
			t.Fatalf("FlushOnce: %v", err)
		}
	}
	if rt.count.Load() != before {
		t.Errorf("quarantined trace kept uploading: %d → %d", before, rt.count.Load())
	}
}

// TestUploaderTornTailNotUploaded: an interrupted trailing line stays
// local until it completes; only complete lines cross the wire.
func TestUploaderTornTailNotUploaded(t *testing.T) {
	up, _, _ := newUploaderFixture(t, UploaderConfig{})
	seedTraceFile(t, up.dir, "torn", 3)
	// Simulate a crash mid-write: append a partial line.
	f, _ := os.OpenFile(filepath.Join(up.dir, "torn.jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(`{"v":1,"line_id":4,"ts":"2026-12-04T10:00:00Z"`) // no newline
	f.Close()

	if err := up.FlushOnce(t.Context()); err != nil {
		t.Fatalf("FlushOnce: %v", err)
	}
	st, _, _ := ReadUploadState(up.dir, "torn")
	if st.UploadedLines != 3 {
		t.Fatalf("watermark = %d, want 3 (torn tail excluded)", st.UploadedLines)
	}

	// Completing the line makes it uploadable on the next cycle.
	f2, _ := os.OpenFile(filepath.Join(up.dir, "torn.jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
	f2.WriteString(`,"type":"user.input"}` + "\n")
	f2.Close()
	if err := up.FlushOnce(t.Context()); err != nil {
		t.Fatalf("FlushOnce: %v", err)
	}
	st, _, _ = ReadUploadState(up.dir, "torn")
	if st.UploadedLines != 4 {
		t.Fatalf("watermark after completion = %d, want 4", st.UploadedLines)
	}
}

// TestUploaderOversizedLineSkipped: a single line above the byte cap is
// skipped with a diagnostic (never truncated, never blocks the rest).
func TestUploaderOversizedLineSkipped(t *testing.T) {
	up, _, _ := newUploaderFixture(t, UploaderConfig{MaxBatchBytes: 256})
	l, err := NewFileLogger(up.dir)
	if err != nil {
		t.Fatalf("NewFileLogger: %v", err)
	}
	defer l.Close()
	l.Append(t.Context(), eventbus.Event{SessionID: "oversize", Type: eventbus.EventUserInput, Payload: "small"})
	l.Append(t.Context(), eventbus.Event{SessionID: "oversize", Type: eventbus.EventToolResult, Payload: strings.Repeat("x", 1024)})
	l.Append(t.Context(), eventbus.Event{SessionID: "oversize", Type: eventbus.EventUserInput, Payload: "after"})

	if err := up.FlushOnce(t.Context()); err != nil {
		t.Fatalf("FlushOnce: %v", err)
	}
	st, _, _ := ReadUploadState(up.dir, "oversize")
	// Watermark is the settled cursor: 1 uploaded, 1 skipped (oversized,
	// never retried), 1 uploaded → 3. The mock bucket holds lines 1 and 3.
	if st.UploadedLines != 3 {
		t.Fatalf("watermark = %d, want 3 (1 uploaded + 1 skipped + 1 uploaded)", st.UploadedLines)
	}
	if st.Quarantined {
		t.Error("oversized line must not quarantine")
	}
}

// TestUploaderCrossProcessSingleFlight: a second Uploader process
// holding the lock makes this one's FlushOnce a no-op.
func TestUploaderCrossProcessSingleFlight(t *testing.T) {
	up, _, rt := newUploaderFixture(t, UploaderConfig{})
	seedTraceFile(t, up.dir, "lock", 5)

	// Hold the cross-process lock "from another process".
	held := tryLock(filepath.Join(up.dir, uploadLockFileName))
	if held == nil {
		t.Fatal("lock acquisition failed in test")
	}
	if err := up.FlushOnce(t.Context()); err != nil {
		t.Fatalf("FlushOnce: %v", err)
	}
	if rt.count.Load() != 0 {
		t.Errorf("requests = %d, want 0 (lock held elsewhere)", rt.count.Load())
	}
	held.Release()

	if err := up.FlushOnce(t.Context()); err != nil {
		t.Fatalf("FlushOnce: %v", err)
	}
	if rt.count.Load() != 1 {
		t.Errorf("requests after release = %d, want 1", rt.count.Load())
	}
}
