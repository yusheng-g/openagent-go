// uploader.go — the collection route's upload client: hands the local
// trace files to the ingestion API in idempotent batches, tracking a
// durable per-trace watermark.
//
// Design anchors:
//   - never on the event path: an independent goroutine scans the trace
//     directory; EventLogger stays write-only
//   - the file is the artifact: batches are the exact local bytes
//   - durable watermark + client-generated batch ids, because the
//     server side has no dedup semantics to lean on
//   - single-flight per flush cycle via flock — several processes can
//     share one config dir
//   - a torn trailing line is never uploaded; an oversized single line
//     is skipped with a diagnostic (never truncated, never fatal)
package trace

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// UploaderConfig sets the upload pipeline's behavior. Zero-value fields
// take the defaults.
type UploaderConfig struct {
	// Endpoint is the ingest URL (POST). Required.
	Endpoint string
	// Token is the bearer credential ("" = none).
	Token string
	// Interval between automatic flush cycles (default 5m).
	Interval time.Duration
	// MaxBatchLines caps a batch's line count (default 500).
	MaxBatchLines int
	// MaxBatchBytes caps a batch's raw byte size (default 2MB). A single
	// line exceeding it is skipped with a diagnostic, not truncated.
	MaxBatchBytes int
	// Client is the HTTP client (default: a 30s-timeout transport).
	Client *http.Client
	// Sender delivers batches (see sender.go). nil uses the built-in
	// httpSender over Endpoint/Token/Client; a CallSender routes
	// delivery through the cli-plugin bridge instead.
	Sender Sender
}

const (
	defaultInterval    = 5 * time.Minute
	defaultMaxLines    = 500
	defaultMaxBytes    = 2 << 20
	uploadLockFileName = ".upload.lock"
)

// Uploader periodically uploads unwatermarked trace lines.
type Uploader struct {
	cfg UploaderConfig
	dir string
	// instanceID identifies this process in the upload envelope
	// (X-Instance-ID header): centralized collection needs to know
	// which machine/process produced a batch for ops triage, without
	// putting identity into the de-identified line data.
	instanceID string

	mu       sync.Mutex // in-process single-flight (FlushOnce is exported)
	failures atomic.Int32
}

// NewUploader creates the uploader for the trace directory.
func NewUploader(dir string, cfg UploaderConfig) *Uploader {
	if cfg.Interval <= 0 {
		cfg.Interval = defaultInterval
	}
	if cfg.MaxBatchLines <= 0 {
		cfg.MaxBatchLines = defaultMaxLines
	}
	if cfg.MaxBatchBytes <= 0 {
		cfg.MaxBatchBytes = defaultMaxBytes
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 30 * time.Second}
	}
	if cfg.Sender == nil {
		cfg.Sender = &httpSender{endpoint: cfg.Endpoint, token: cfg.Token, client: cfg.Client}
	}
	return &Uploader{cfg: cfg, dir: dir, instanceID: uuid.NewString()}
}

// Run blocks until ctx is done, flushing on the interval; a final
// best-effort flush runs at shutdown with a bounded timeout. Call from
// one goroutine per process.
//
// Failed cycles back off exponentially (2×, 4×, … capped at 30× the
// interval) and reset on the first success: an endpoint that is down
// produces a bounded trickle of warnings, not interval-rate spam.
func (u *Uploader) Run(ctx context.Context) {
	delay := u.cfg.Interval
	for {
		select {
		case <-ctx.Done():
			flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			u.FlushOnce(flushCtx)
			cancel()
			return
		case <-time.After(delay):
			if err := u.FlushOnce(ctx); err != nil {
				slog.Warn("trace upload cycle failed", "error", err)
				mult := time.Duration(1) << min(u.failures.Add(1), 5)
				delay = min(u.cfg.Interval*mult, u.cfg.Interval*30)
			} else {
				u.failures.Store(0)
				delay = u.cfg.Interval
			}
		}
	}
}

// FlushOnce performs one scan-and-upload cycle. It acquires the
// cross-process upload lock; if another process is mid-flush, this call
// is a no-op (that process owns the cycle). A per-trace failure stops
// the cycle — retried next cycle — except quarantines, which skip the
// trace permanently.
func (u *Uploader) FlushOnce(ctx context.Context) error {
	u.mu.Lock()
	defer u.mu.Unlock()

	// Cross-process single-flight (shared config dir).
	lock := tryLock(filepath.Join(u.dir, uploadLockFileName))
	defer lock.Release()
	if lock == nil {
		return nil // another uploader process owns this cycle
	}

	entries, err := os.ReadDir(u.dir)
	if err != nil {
		return fmt.Errorf("trace upload: scan: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	var firstErr error
	for _, name := range names {
		if err := u.flushTrace(ctx, strings.TrimSuffix(name, ".jsonl"), filepath.Join(u.dir, name)); err != nil {
			slog.Warn("trace upload: trace failed", "trace", name, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			// Continue with other traces: one bad trace must not
			// starve the rest of the cycle.
		}
	}
	return firstErr
}

// flushTrace uploads every complete line past the trace's watermark.
func (u *Uploader) flushTrace(ctx context.Context, traceID, path string) error {
	st, _, err := ReadUploadState(u.dir, traceID)
	if err != nil {
		return fmt.Errorf("read state: %w", err)
	}
	if st.Quarantined {
		return nil
	}

	total, err := CountLines(path)
	if err != nil {
		return fmt.Errorf("count lines: %w", err)
	}
	for int64(total) > st.UploadedLines {
		batch, err := ReadRawRange(path, int(st.UploadedLines), u.cfg.MaxBatchLines, u.cfg.MaxBatchBytes)
		if err != nil {
			return fmt.Errorf("read batch: %w", err)
		}
		if batch.Count == 0 {
			return nil // nothing complete past the watermark (torn tail)
		}
		// An oversized single line is rejected, never truncated —
		// here: skip + diagnose, advance past it.
		if batch.Count == 1 && len(batch.Raw) > u.cfg.MaxBatchBytes {
			slog.Warn("trace upload: oversized line skipped (never truncated)",
				"trace", traceID, "line_id", batch.FirstLine, "bytes", len(batch.Raw))
			st.UploadedLines += 1
			if err := WriteUploadState(u.dir, traceID, st); err != nil {
				return fmt.Errorf("write state: %w", err)
			}
			continue
		}

		batchID := uuid.NewString()
		env := Envelope{
			TraceID:        traceID,
			BatchID:        batchID,
			InstanceID:     u.instanceID,
			CollectVersion: schemaVersion,
			FirstLine:      batch.FirstLine,
			LastLine:       batch.LastLine,
			Count:          batch.Count,
			PartitionDate:  batch.FirstTs.Format("2006-01-02"),
			Raw:            batch.Raw,
		}
		accepted, err := u.cfg.Sender.Send(ctx, env)
		if err != nil {
			return err // transient: retry next cycle
		}
		if !accepted {
			// 409 line-range conflict: another client owns this
			// trace_id (session-id collision). Quarantine —
			// loud, observable, and stops the retry loop.
			st.Quarantined = true
			st.QuarantineReason = "server rejected overlapping line range (session-id collision?)"
			if werr := WriteUploadState(u.dir, traceID, st); werr != nil {
				return fmt.Errorf("write state: %w", werr)
			}
			slog.Warn("trace upload: trace quarantined", "trace", traceID)
			return nil
		}
		st.UploadedLines += int64(batch.Count)
		st.LastBatchID = batchID
		if err := WriteUploadState(u.dir, traceID, st); err != nil {
			return fmt.Errorf("write state: %w", err)
		}
	}
	return nil
}
