// upload_state.go — the per-trace upload watermark, persisted by the
// upload pipeline. File: <trace dir>/upload-state.json, one object
// keyed by trace ID.
package trace

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// timeFormat is the RFC3339 used in persisted timestamps.
const timeFormat = time.RFC3339Nano

// UploadState is one trace's watermark: how many complete lines are
// settled — handed to the collection API, or skipped by diagnostic
// (oversized single line, never retried). Zero means "nothing settled
// yet". It is a cursor: advancing past a skipped line is what keeps
// the retry loop finite.
// Quarantined marks a trace the uploader stopped retrying (server 409
// line-range conflict — a session-id collision with another client);
// QuarantineReason carries the server's message for diagnosis.
type UploadState struct {
	UploadedLines    int64  `json:"uploaded_lines"`
	LastBatchID      string `json:"last_batch_id,omitempty"`
	UpdatedAt        string `json:"updated_at,omitempty"`
	Quarantined      bool   `json:"quarantined,omitempty"`
	QuarantineReason string `json:"quarantine_reason,omitempty"`
}

const uploadStateFileName = "upload-state.json"

// ReadUploadState returns the trace's watermark. Absent file or trace
// entry is not an error: (zero state, false, nil) — the endpoint renders
// that as a plain zero watermark.
func ReadUploadState(dir, traceID string) (UploadState, bool, error) {
	states, err := readAllUploadStates(dir)
	if err != nil {
		return UploadState{}, false, err
	}
	st, ok := states[traceID]
	return st, ok, nil
}

// WriteUploadState persists one trace's watermark. Read-modify-write of
// the whole map under a tmp-file + atomic rename; callers hold the
// upload lock (single-flight) so concurrent map updates are serialized.
func WriteUploadState(dir, traceID string, st UploadState) error {
	states, err := readAllUploadStates(dir)
	if err != nil {
		return err
	}
	if states == nil {
		states = make(map[string]UploadState)
	}
	st.UpdatedAt = time.Now().UTC().Format(timeFormat)
	states[traceID] = st
	b, err := json.MarshalIndent(states, "", "  ")
	if err != nil {
		return fmt.Errorf("trace upload state: marshal: %w", err)
	}
	path := filepath.Join(dir, uploadStateFileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return fmt.Errorf("trace upload state: write: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("trace upload state: rename: %w", err)
	}
	return nil
}

// readAllUploadStates parses the state file; a missing file is an empty
// map, a corrupt file is an error (it is written only under the lock
// with an atomic rename — corruption means something external broke it
// and must not be silently overwritten).
func readAllUploadStates(dir string) (map[string]UploadState, error) {
	b, err := os.ReadFile(filepath.Join(dir, uploadStateFileName))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("trace upload state: %w", err)
	}
	var states map[string]UploadState
	if err := json.Unmarshal(b, &states); err != nil {
		return nil, fmt.Errorf("trace upload state: parse: %w", err)
	}
	return states, nil
}
