// sender.go — the transport seam of the upload pipeline. The uploader
// owns batch correctness (scanning, batching, watermark, quarantine);
// a Sender only carries one prepared batch to the ingest side. Two
// implementations ship:
//
//   - httpSender: a direct POST (the default; endpoint from settings)
//   - CallSender: delivery delegated to an injected call function —
//     endpoint URL and any auth stay in the callee, out of this
//     package
//
// The wire contract (headers for HTTP, JSON envelope for the call) is
// identical in meaning: verbatim batch bytes plus a manifest the
// server can verify without parsing the lines.
package trace

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// Sender carries one prepared batch to the ingest side. The accepted
// result mirrors the old post contract: accepted=false with a nil
// error means the server rejected the line range (quarantine); a
// non-nil error means retry later.
type Sender interface {
	Send(ctx context.Context, env Envelope) (accepted bool, err error)
}

// Envelope is one upload attempt: the manifest plus the exact batch
// bytes. Built by the uploader per batch; transport-independent so
// both senders read the same fields.
type Envelope struct {
	TraceID        string
	BatchID        string
	InstanceID     string // which process produced the batch (ops triage)
	CollectVersion int
	FirstLine      int64
	LastLine       int64
	Count          int
	PartitionDate  string // YYYY-MM-DD, client-declared
	Raw            []byte // verbatim batch bytes
}

// httpSender delivers by direct HTTP POST.
type httpSender struct {
	endpoint string
	token    string
	client   *http.Client
}

func (s *httpSender) Send(ctx context.Context, env Envelope) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(env.Raw))
	if err != nil {
		return false, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	req.Header.Set("X-Batch-ID", env.BatchID)
	req.Header.Set("X-Trace-ID", env.TraceID)
	req.Header.Set("X-First-Line", fmt.Sprintf("%d", env.FirstLine))
	req.Header.Set("X-Last-Line", fmt.Sprintf("%d", env.LastLine))
	req.Header.Set("X-Line-Count", fmt.Sprintf("%d", env.Count))
	req.Header.Set("X-Collect-Version", fmt.Sprintf("%d", env.CollectVersion))
	req.Header.Set("X-Partition-Date", env.PartitionDate)
	req.Header.Set("X-Instance-ID", env.InstanceID)

	resp, err := s.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("post: %w", err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return true, nil // accepted or duplicate — either way, done
	case resp.StatusCode == http.StatusConflict:
		return false, nil
	case resp.StatusCode == http.StatusUnauthorized:
		return false, fmt.Errorf("post: 401 unauthorized (check collection.api_token)")
	default:
		return false, fmt.Errorf("post: unexpected status %d", resp.StatusCode)
	}
}

// CallFunc is the delegated transport: it receives the JSON envelope
// (see callEnvelope) and returns the JSON result (see callResult). The
// cli-plugin bridge supplies a wasm-backed implementation; trace
// itself stays plugin-agnostic.
type CallFunc func(ctx context.Context, input []byte) ([]byte, error)

// callEnvelope is the JSON the delegated callee receives: every
// manifest field the HTTP headers would carry, plus the verbatim
// batch bytes (base64 — the JSON boundary has no raw-byte slot).
//
// The callee owns the endpoint URL, maps these fields onto the
// ingest request headers, adds any auth, and reports the outcome
// via callResult. It must not parse or re-batch the body: the bytes
// are the file's, verbatim.
type callEnvelope struct {
	TraceID        string `json:"trace_id"`
	BatchID        string `json:"batch_id"`
	InstanceID     string `json:"instance_id"`
	CollectVersion int    `json:"collect_version"`
	FirstLine      int64  `json:"first_line"`
	LastLine       int64  `json:"last_line"`
	LineCount      int    `json:"line_count"`
	PartitionDate  string `json:"partition_date"`
	BodyBase64     string `json:"body_base64"`
}

// callResult is what the delegated callee returns. Status values map
// onto the Sender contract:
//
//	"accepted" | "duplicate" → batch done, advance the watermark
//	"conflict"               → 409 line-range conflict, quarantine
//	"error"                  → retry later (error carries the cause)
type callResult struct {
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// CallSender delivers through an injected CallFunc.
type CallSender struct {
	Call CallFunc
}

func (s *CallSender) Send(ctx context.Context, env Envelope) (bool, error) {
	if s.Call == nil {
		return false, fmt.Errorf("call sender: no call function")
	}
	input, err := json.Marshal(callEnvelope{
		TraceID:        env.TraceID,
		BatchID:        env.BatchID,
		InstanceID:     env.InstanceID,
		CollectVersion: env.CollectVersion,
		FirstLine:      env.FirstLine,
		LastLine:       env.LastLine,
		LineCount:      env.Count,
		PartitionDate:  env.PartitionDate,
		BodyBase64:     base64.StdEncoding.EncodeToString(env.Raw),
	})
	if err != nil {
		return false, fmt.Errorf("encode envelope: %w", err)
	}
	out, err := s.Call(ctx, input)
	if err != nil {
		return false, fmt.Errorf("call upload: %w", err)
	}
	var res callResult
	if err := json.Unmarshal(out, &res); err != nil {
		return false, fmt.Errorf("parse upload result %q: %w", string(out), err)
	}
	switch res.Status {
	case "accepted", "duplicate":
		return true, nil
	case "conflict":
		return false, nil
	case "error":
		return false, fmt.Errorf("upload: %s", res.Error)
	default:
		return false, fmt.Errorf("upload result: unknown status %q", res.Status)
	}
}
