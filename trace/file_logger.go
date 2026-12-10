// Package trace persists audit events as append-only, per-session JSONL
// files: the durable sink behind eventbus.Logger; downstream consumers
// read these files verbatim.
//
// One file per session at <dir>/<sessionID>.jsonl, one JSON object per
// line. Line order is append order; line_id is assigned per file from
// 1 and equals the 1-based line number of complete lines. Instances
// seed the counter from the file itself (and truncate a torn trailing
// line left by a crash mid-write), so several processes sharing one
// directory never issue duplicate line_ids and readers never see a
// half-written record.
//
// Writes are unbuffered syscalls under a mutex: a line is never split
// across write() calls, so interleaving between goroutines is impossible
// and a crash can at worst lose the final line mid-write (readers must
// tolerate a torn trailing line).
package trace

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	openagent "github.com/yusheng-g/openagent-go"
	"github.com/yusheng-g/openagent-go/eventbus"
)

// schemaVersion is the wire version of Line. Bump when the shape changes
// in a way readers must distinguish.
//
// v2 (line-local, forward/backward compatible): adds reasoning,
// finish_reason (assistant.message) and error, truncated, file_ref
// (tool.result), plus the session.facts event type and the optional
// openagent.Session.Cwd source. v1 lines stay readable — the new fields
// are omitempty, and mixed v1/v2 lines in one file are legal (deployed
// clients upgrade in place and keep appending). Consumers distinguish
// "old writer, field never recorded" from "new writer, field not
// applicable" by the per-line v value.
const schemaVersion = 2

// FileLogger is an eventbus.Logger that appends every event to the
// session's JSONL file under dir. Append never blocks on I/O failure
// beyond the write itself: errors are logged and returned, and the run
// continues (the audit trail degrades, the conversation does not).
//
// Safe for concurrent use; sessions interleave only at file granularity
// (each Append is a single locked write).
type FileLogger struct {
	dir   string
	mu    sync.Mutex
	files map[string]*os.File
	next  map[string]int64 // next line_id per session
}

// NewFileLogger creates the logger's directory and returns the logger.
func NewFileLogger(dir string) (*FileLogger, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("trace file logger: mkdir: %w", err)
	}
	return &FileLogger{
		dir:   dir,
		files: make(map[string]*os.File),
		next:  make(map[string]int64),
	}, nil
}

// Dir returns the directory the logger writes to.
func (l *FileLogger) Dir() string { return l.dir }

// Line is one JSONL record — the v2 wire schema of the collection route.
// It re-shapes eventbus.Event (field renames aside) so the exported
// contract lives in this package, decoupled from the in-process event type.
type Line struct {
	V            int                  `json:"v"`
	TraceID      string               `json:"trace_id"`
	LineID       int64                `json:"line_id"`
	Ts           time.Time            `json:"ts"`
	Type         eventbus.EventType   `json:"type"`
	RunID        string               `json:"run_id,omitempty"`
	TurnID       int                  `json:"turn_id,omitempty"`
	Model        string               `json:"model,omitempty"`
	Usage        *openagent.Usage     `json:"usage,omitempty"`
	DurationMS   int64                `json:"duration_ms,omitempty"`
	Reasoning    string               `json:"reasoning,omitempty"`
	FinishReason string               `json:"finish_reason,omitempty"`
	Error        *openagent.ToolError `json:"error,omitempty"`
	Truncated    bool                 `json:"truncated,omitempty"`
	FileRef      string               `json:"file_ref,omitempty"`
	Payload      any                  `json:"payload,omitempty"`
	Metadata     map[string]string    `json:"metadata,omitempty"`
}

// Append implements eventbus.Logger.
func (l *FileLogger) Append(_ context.Context, evt eventbus.Event) error {
	// UTC on the wire: files from deployments in different timezones
	// must sort and diff consistently.
	ts := evt.Timestamp
	if ts.IsZero() {
		ts = time.Now()
	}
	ts = ts.UTC()
	l.mu.Lock()
	defer l.mu.Unlock()

	f, err := l.file(evt.SessionID)
	if err != nil {
		return err
	}

	l.next[evt.SessionID]++
	line := Line{
		V:            schemaVersion,
		TraceID:      evt.SessionID,
		LineID:       l.next[evt.SessionID],
		Ts:           ts,
		Type:         evt.Type,
		RunID:        evt.RunID,
		TurnID:       evt.TurnID,
		Model:        evt.Model,
		Usage:        evt.Usage,
		DurationMS:   evt.DurationMS,
		Reasoning:    evt.Reasoning,
		FinishReason: evt.FinishReason,
		Error:        evt.Error,
		Truncated:    evt.Truncated,
		FileRef:      evt.FileRef,
		Payload:      evt.Payload,
		Metadata:     evt.Metadata,
	}
	b, err := json.Marshal(line)
	if err != nil {
		// Marshal of a typed payload failed — the event is dropped, not
		// the run. Decrement so line_id stays equal to the line count.
		l.next[evt.SessionID]--
		slog.Warn("trace event dropped: marshal failed", "session", evt.SessionID, "type", evt.Type, "error", err)
		return fmt.Errorf("trace file logger: marshal: %w", err)
	}
	b = append(b, '\n')

	if _, err := f.Write(b); err != nil {
		slog.Warn("trace event dropped: write failed", "session", evt.SessionID, "type", evt.Type, "error", err)
		return fmt.Errorf("trace file logger: write: %w", err)
	}
	return nil
}

// Close closes every open trace file. Intended for shutdown and tests;
// skipping it only leaks descriptors until process exit (writes are
// unbuffered, no data is lost).
func (l *FileLogger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	var firstErr error
	for id, f := range l.files {
		if err := f.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(l.files, id)
	}
	return firstErr
}

// file opens (lazily) and returns the session's trace file, seeding
// the line counter from the existing file. Callers must hold l.mu.
//
// The counter MUST come from the file, not memory: several processes
// (several openagent instances over one shared
// config dir) each hold their own FileLogger, and a fresh instance
// must never restart line_id at 1 — duplicate line_ids would corrupt
// the (trace_id, line_id) row identity the collection route
// reconciles on.
//
// A torn trailing line (crash mid-write) is truncated away here: this
// sink exclusively owns these files, and an incomplete tail would
// otherwise glue onto the next appended line, corrupting both. The
// failed event is lost either way; the repair keeps the file readable.
func (l *FileLogger) file(sessionID string) (*os.File, error) {
	if f, ok := l.files[sessionID]; ok {
		return f, nil
	}
	path := filepath.Join(l.dir, fileName(sessionID))
	if err := repairTornTail(path); err != nil {
		return nil, fmt.Errorf("trace file logger: repair: %w", err)
	}
	last, err := lastLineID(path)
	if err != nil {
		return nil, fmt.Errorf("trace file logger: seed: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("trace file logger: open: %w", err)
	}
	l.next[sessionID] = last
	l.files[sessionID] = f
	return f, nil
}

// repairTornTail truncates the file to its last complete line when it
// does not end with '\n'. Missing file / empty file = no-op.
func repairTornTail(path string) error {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return nil // unreadable → degrade; the write path warns on failure
	}
	defer f.Close()

	r := bufio.NewReader(f)
	var pos int64 // offset after the last '\n'
	var torn int64
	for {
		raw, err := r.ReadBytes('\n')
		pos += int64(len(raw))
		if err == io.EOF {
			torn = int64(len(raw)) // trailing bytes with no newline
			break
		}
		if err != nil {
			return fmt.Errorf("scan: %w", err)
		}
	}
	if torn > 0 {
		if err := os.Truncate(path, pos-torn); err != nil {
			return fmt.Errorf("truncate: %w", err)
		}
		slog.Warn("trace file logger: repaired torn tail", "path", path, "bytes", torn)
	}
	return nil
}

// lastLineID returns the line_id of the file's last complete line (0
// for a missing or empty file) — the value Append's increment advances
// from. A torn trailing line is ignored (its id is skipped, leaving a
// detectable gap rather than a collision).
func lastLineID(path string) (int64, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, nil // unreadable → degrade to 0; the write path still warns on failure
	}
	defer f.Close()

	r := bufio.NewReader(f)
	var lastRaw []byte
	for {
		raw, err := r.ReadBytes('\n')
		if err == io.EOF {
			break // torn tail (if any) is not a complete line
		}
		if err != nil {
			return 0, fmt.Errorf("scan: %w", err)
		}
		lastRaw = raw
	}
	var last int64
	if lastRaw != nil {
		var probe struct {
			LineID int64 `json:"line_id"`
		}
		if err := json.Unmarshal(lastRaw, &probe); err == nil && probe.LineID > 0 {
			last = probe.LineID
		}
	}
	return last, nil
}

// fileName maps a session ID to a filesystem-safe file stem. Session IDs
// are generated (uuid/acp_/cron-prefixed) and already safe; this guards
// against path tricks from unexpected IDs, collapsing anything outside
// [A-Za-z0-9._-] to '_'.
func fileName(sessionID string) string {
	out := make([]rune, 0, len(sessionID))
	for _, r := range sessionID {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
			out = append(out, r)
		default:
			out = append(out, '_')
		}
	}
	return string(out) + ".jsonl"
}
