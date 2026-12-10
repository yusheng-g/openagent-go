package trace

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	openagent "github.com/yusheng-g/openagent-go"
	"github.com/yusheng-g/openagent-go/eventbus"
)

// readLines parses every complete JSON line of a trace file, failing the
// test on any unreadable line — every write path must produce lines
// that parse.
func readLines(t *testing.T, path string) []Line {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open trace file: %v", err)
	}
	defer f.Close()

	var lines []Line
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		raw := sc.Bytes()
		if len(strings.TrimSpace(string(raw))) == 0 {
			continue
		}
		var line Line
		if err := json.Unmarshal(raw, &line); err != nil {
			t.Fatalf("unmarshal line %q: %v", raw, err)
		}
		lines = append(lines, line)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	return lines
}

func TestFileLoggerAppendSchema(t *testing.T) {
	dir := t.TempDir()
	l, err := NewFileLogger(dir)
	if err != nil {
		t.Fatalf("NewFileLogger: %v", err)
	}
	defer l.Close()

	evts := []eventbus.Event{
		{SessionID: "s1", Type: eventbus.EventUserInput, Payload: "hello"},
		{
			SessionID: "s1", Type: eventbus.EventAssistantMessage, Payload: "hi",
			Model: "prov/m-1", Usage: &openagent.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
			DurationMS: 1234, RunID: "r1", TurnID: 0,
		},
		{
			SessionID: "s1", Type: eventbus.EventToolResult,
			Metadata: map[string]string{"call_id": "c1"}, DurationMS: 42,
		},
	}
	for _, e := range evts {
		if err := l.Append(context.Background(), e); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}

	lines := readLines(t, filepath.Join(dir, "s1.jsonl"))
	if len(lines) != len(evts) {
		t.Fatalf("got %d lines, want %d", len(lines), len(evts))
	}

	// v / trace_id / line_id / ts present and monotone-non-decreasing.
	var last time.Time
	for i, ln := range lines {
		if ln.V != schemaVersion {
			t.Errorf("line %d: v = %d, want %d", i, ln.V, schemaVersion)
		}
		if ln.TraceID != "s1" {
			t.Errorf("line %d: trace_id = %q, want %q", i, ln.TraceID, "s1")
		}
		if ln.LineID != int64(i+1) {
			t.Errorf("line %d: line_id = %d, want %d", i, ln.LineID, i+1)
		}
		if ln.Ts.Before(last) {
			t.Errorf("line %d: ts %v goes backwards from %v", i, ln.Ts, last)
		}
		last = ln.Ts
	}

	// Enriched fields survive the round-trip.
	am := lines[1]
	if am.Model != "prov/m-1" || am.Usage == nil || am.Usage.TotalTokens != 15 || am.DurationMS != 1234 {
		t.Errorf("assistant line lost detail: %+v", am)
	}
	if am.RunID != "r1" || am.TurnID != 0 {
		t.Errorf("assistant line join keys lost: %+v", am)
	}
	if lines[2].Metadata["call_id"] != "c1" || lines[2].DurationMS != 42 {
		t.Errorf("tool.result line lost detail: %+v", lines[2])
	}
}

func TestFileLoggerZeroTimestampStamped(t *testing.T) {
	l, err := NewFileLogger(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileLogger: %v", err)
	}
	defer l.Close()

	before := time.Now()
	if err := l.Append(context.Background(), eventbus.Event{SessionID: "s", Type: eventbus.EventRunError, Payload: "boom"}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	lines := readLines(t, filepath.Join(l.Dir(), "s.jsonl"))
	if len(lines) != 1 {
		t.Fatalf("got %d lines, want 1", len(lines))
	}
	if lines[0].Ts.Before(before) {
		t.Errorf("zero timestamp not stamped: %v < %v", lines[0].Ts, before)
	}
}

func TestFileLoggerSessionsIsolated(t *testing.T) {
	l, err := NewFileLogger(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileLogger: %v", err)
	}
	defer l.Close()

	ctx := context.Background()
	for _, id := range []string{"a", "b", "a"} {
		if err := l.Append(ctx, eventbus.Event{SessionID: id, Type: eventbus.EventUserInput}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	if _, err := os.Stat(filepath.Join(l.Dir(), "a.jsonl")); err != nil {
		t.Fatalf("a.jsonl: %v", err)
	}
	if _, err := os.Stat(filepath.Join(l.Dir(), "b.jsonl")); err != nil {
		t.Fatalf("b.jsonl: %v", err)
	}
	a, b := readLines(t, filepath.Join(l.Dir(), "a.jsonl")), readLines(t, filepath.Join(l.Dir(), "b.jsonl"))
	if len(a) != 2 || a[1].LineID != 2 {
		t.Errorf("session a: want 2 lines, second line_id 2; got %d lines", len(a))
	}
	if len(b) != 1 || b[0].LineID != 1 {
		t.Errorf("session b: want 1 line with line_id 1; got %d lines", len(b))
	}
}

func TestFileLoggerConcurrentAppend(t *testing.T) {
	l, err := NewFileLogger(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileLogger: %v", err)
	}
	defer l.Close()

	const (
		workers   = 8
		perWorker = 50
	)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				_ = l.Append(context.Background(), eventbus.Event{
					SessionID: "shared", Type: eventbus.EventUserInput, Payload: "x",
				})
			}
		}()
	}
	wg.Wait()

	lines := readLines(t, filepath.Join(l.Dir(), "shared.jsonl"))
	if len(lines) != workers*perWorker {
		t.Fatalf("got %d lines, want %d", len(lines), workers*perWorker)
	}
	seen := make(map[int64]bool, len(lines))
	for _, ln := range lines {
		if seen[ln.LineID] {
			t.Fatalf("duplicate line_id %d", ln.LineID)
		}
		seen[ln.LineID] = true
	}
	for i := int64(1); i <= int64(len(lines)); i++ {
		if !seen[i] {
			t.Fatalf("missing line_id %d", i)
		}
	}
}

func TestFileNameSanitized(t *testing.T) {
	cases := map[string]string{
		"acp_1786611923566741274_1": "acp_1786611923566741274_1.jsonl",
		"sess-cron_05661c7155f9":    "sess-cron_05661c7155f9.jsonl",
		"../../etc/passwd":          ".._.._etc_passwd.jsonl",
	}
	for in, want := range cases {
		if got := fileName(in); got != want {
			t.Errorf("fileName(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestReadLinesTornTail simulates a crash mid-write: the last line has no
// trailing newline (and is cut mid-JSON). ReadLines must return the
// complete records and drop the torn tail; a well-formed file with the
// same prefix must read back identically.
func TestReadLinesTornTail(t *testing.T) {
	dir := t.TempDir()
	complete := []byte(`{"v":1,"trace_id":"s","line_id":1,"type":"user.input"}` + "\n" +
		`{"v":1,"trace_id":"s","line_id":2,"type":"run.error"}` + "\n")
	torn := append(append([]byte{}, complete...), `{"v":1,"trace_id":"s","line_id":3,"type":"user.in`...)

	completePath := filepath.Join(dir, "complete.jsonl")
	if err := os.WriteFile(completePath, complete, 0o644); err != nil {
		t.Fatal(err)
	}
	tornPath := filepath.Join(dir, "torn.jsonl")
	if err := os.WriteFile(tornPath, torn, 0o644); err != nil {
		t.Fatal(err)
	}

	want, err := ReadLines(completePath)
	if err != nil {
		t.Fatalf("ReadLines(complete): %v", err)
	}
	if len(want) != 2 {
		t.Fatalf("complete file: %d lines, want 2", len(want))
	}

	got, err := ReadLines(tornPath)
	if err != nil {
		t.Fatalf("ReadLines(torn): %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("torn file: %d lines, want 2 (torn tail dropped)", len(got))
	}
	for i := range want {
		if got[i].LineID != want[i].LineID || got[i].Type != want[i].Type {
			t.Errorf("line %d: torn %+v != complete %+v", i, got[i], want[i])
		}
	}
}

// TestFileLoggerMultiInstanceContinuity: a second FileLogger over the
// same directory (another process in the acpws topology) must continue
// the file's line_id sequence — never restart at 1.
func TestFileLoggerMultiInstanceContinuity(t *testing.T) {
	dir := t.TempDir()
	l1, err := NewFileLogger(dir)
	if err != nil {
		t.Fatalf("NewFileLogger: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := l1.Append(context.Background(), eventbus.Event{SessionID: "mp", Type: eventbus.EventUserInput}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	l1.Close()

	l2, err := NewFileLogger(dir)
	if err != nil {
		t.Fatalf("NewFileLogger(2): %v", err)
	}
	defer l2.Close()
	if err := l2.Append(context.Background(), eventbus.Event{SessionID: "mp", Type: eventbus.EventUserInput}); err != nil {
		t.Fatalf("Append(2): %v", err)
	}

	lines, err := ReadLines(filepath.Join(dir, "mp.jsonl"))
	if err != nil {
		t.Fatalf("ReadLines: %v", err)
	}
	if len(lines) != 4 || lines[3].LineID != 4 {
		t.Fatalf("continuity broken: %d lines, last line_id = %d", len(lines), lines[3].LineID)
	}
}

// TestFileLoggerMixedVersionLines pins the deployed-upgrade reality: a
// pre-upgrade v1 line and a post-upgrade v2 line coexist in one file,
// and both read back — the v1 line with zero-valued new fields, the v2
// line with them set. jsonl's per-line self-description is the whole
// compatibility story.
func TestFileLoggerMixedVersionLines(t *testing.T) {
	dir := t.TempDir()
	// A v1 line written by the previous binary (no reasoning/error fields).
	v1 := `{"v":1,"trace_id":"mv","line_id":1,"ts":"2026-12-04T10:00:00Z","type":"user.input","payload":"old"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "mv.jsonl"), []byte(v1), 0o644); err != nil {
		t.Fatal(err)
	}

	// The upgraded binary appends a v2 line through the normal path.
	l, err := NewFileLogger(dir)
	if err != nil {
		t.Fatalf("NewFileLogger: %v", err)
	}
	defer l.Close()
	if err := l.Append(context.Background(), eventbus.Event{
		SessionID: "mv", Type: eventbus.EventToolResult,
		Error: &openagent.ToolError{Message: "boom"}, Truncated: true, FileRef: "/tmp/f",
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}

	lines, err := ReadLines(filepath.Join(dir, "mv.jsonl"))
	if err != nil {
		t.Fatalf("ReadLines: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2", len(lines))
	}
	if lines[0].V != 1 || lines[0].Payload != "old" {
		t.Errorf("v1 line: %+v", lines[0])
	}
	// The v1 line's new fields read as zero values — not an error.
	if lines[0].Error != nil || lines[0].Truncated || lines[0].Reasoning != "" {
		t.Errorf("v1 line unexpectedly populated: %+v", lines[0])
	}
	if lines[1].V != 2 || lines[1].LineID != 2 || lines[1].Error == nil || !lines[1].Truncated || lines[1].FileRef != "/tmp/f" {
		t.Errorf("v2 line: %+v", lines[1])
	}
}

// TestFileLoggerTornTailRepaired: a torn trailing line is truncated on
// the next open; the appended line takes the freed line_id and the
// file stays dense (line_id == line number).
func TestFileLoggerTornTailRepaired(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "g.jsonl"),
		[]byte(`{"v":1,"line_id":1,"type":"user.input"}`+"\n"+`{"v":1,"line_id":2`), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := NewFileLogger(dir)
	if err != nil {
		t.Fatalf("NewFileLogger: %v", err)
	}
	defer l.Close()
	if err := l.Append(context.Background(), eventbus.Event{SessionID: "g", Type: eventbus.EventUserInput}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	lines, err := ReadLines(filepath.Join(dir, "g.jsonl"))
	if err != nil {
		t.Fatalf("ReadLines: %v", err)
	}
	if len(lines) != 2 || lines[1].LineID != 2 {
		t.Fatalf("after repair: %d complete lines, last = %+v", len(lines), lines[len(lines)-1])
	}
}

// TestReadLinesCorruptMiddleLine errors instead of skipping: a complete
// (newline-terminated) but unparseable record is real corruption.
func TestReadLinesCorruptMiddleLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.jsonl")
	bad := `{"v":1,"trace_id":"s","line_id":1,"type":"user.input"}` + "\n" +
		`not-json-at-all` + "\n"
	if err := os.WriteFile(path, []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadLines(path); err == nil {
		t.Fatal("ReadLines: expected error on corrupt complete line")
	}
}

// TestFileLoggerAppendThenRead closes the loop: what Append wrote is
// exactly what ReadLines returns (round-trip through the wire schema).
func TestFileLoggerAppendThenRead(t *testing.T) {
	l, err := NewFileLogger(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileLogger: %v", err)
	}
	defer l.Close()

	evts := []eventbus.Event{
		{SessionID: "rt", Type: eventbus.EventUserInput, Payload: "q"},
		{SessionID: "rt", Type: eventbus.EventAssistantMessage, Model: "prov/m", Usage: &openagent.Usage{TotalTokens: 7}, DurationMS: 5},
	}
	for _, e := range evts {
		if err := l.Append(context.Background(), e); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}

	got, err := ReadLines(filepath.Join(l.Dir(), "rt.jsonl"))
	if err != nil {
		t.Fatalf("ReadLines: %v", err)
	}
	if len(got) != len(evts) {
		t.Fatalf("got %d lines, want %d", len(got), len(evts))
	}
	if got[1].Model != "prov/m" || got[1].Usage.TotalTokens != 7 || got[1].DurationMS != 5 {
		t.Errorf("round-trip lost detail: %+v", got[1])
	}
}
