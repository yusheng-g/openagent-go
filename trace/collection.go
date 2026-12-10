// collection.go — the collection-point sink: the composition behind
// Deps.EventLogger.
//
// Chain per event: switch gate → identity-field redaction → JSONL file.
// The gate honors the collection switch file (fallback open); the
// redaction drops the structured identity keys (iamid/domainid) while
// leaving event content untouched: content masking is a later stage's
// job, not the collection point's.
package trace

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"

	"github.com/yusheng-g/openagent-go/eventbus"
)

// CollectionLogger gates and redacts before persisting to the underlying
// FileLogger. Safe for concurrent use (delegates to FileLogger's lock).
type CollectionLogger struct {
	file       *FileLogger
	switchPath string
}

// NewCollectionLogger creates the sink: events land as JSONL under dir,
// only while the switch at switchPath allows collection.
func NewCollectionLogger(dir, switchPath string) (*CollectionLogger, error) {
	f, err := NewFileLogger(dir)
	if err != nil {
		return nil, err
	}
	return &CollectionLogger{file: f, switchPath: switchPath}, nil
}

// Dir returns the trace directory (same as the underlying FileLogger).
func (l *CollectionLogger) Dir() string { return l.file.Dir() }

// Close closes the underlying FileLogger.
func (l *CollectionLogger) Close() error { return l.file.Close() }

// Append implements eventbus.Logger. The switch file is read before every
// event — one tiny read, no caching — so an opt-out lands within the
// current run. A missing, unreadable, or malformed switch file means ON.
func (l *CollectionLogger) Append(ctx context.Context, evt eventbus.Event) error {
	if !collectEnabled(l.switchPath) {
		return nil
	}
	return l.file.Append(ctx, redactIdentity(evt))
}

// collectionSwitch is the JSON shape of the switch file. Collect is a
// pointer so "field absent" is distinguishable from false — absent means
// ON, matching the fallback-open semantics.
type collectionSwitch struct {
	Collect *bool `json:"collect"`
}

// collectEnabled reports whether collection is on per the switch file.
// Everything except an explicit false is ON: the default is opt-out,
// so a missing, unreadable, or corrupt file must never silently stop
// collection.
func collectEnabled(switchPath string) bool {
	if switchPath == "" {
		return true
	}
	b, err := os.ReadFile(switchPath)
	if err != nil {
		return true
	}
	var sw collectionSwitch
	if err := json.Unmarshal(b, &sw); err != nil {
		slog.Warn("collection switch file unreadable, collection stays on", "path", switchPath, "error", err)
		return true
	}
	if sw.Collect == nil {
		return true
	}
	return *sw.Collect
}

// identityKeys are the structured identity fields dropped at write time,
// matched case-insensitively across separator spellings (iamid, IAMId,
// iam_id, iam-id, ...). Content inside payload strings is NOT touched —
// content masking belongs to the cloud redaction stage.
var identityKeys = map[string]bool{
	"iamid":    true,
	"domainid": true,
}

func isIdentityKey(key string) bool {
	norm := strings.ToLower(strings.NewReplacer("_", "", "-", "").Replace(key))
	return identityKeys[norm]
}

// redactIdentity returns evt with identity keys removed from Payload and
// Metadata, recursively through nested maps and slices. Non-map payloads
// (strings, structs like a governance decision) pass through unchanged.
func redactIdentity(evt eventbus.Event) eventbus.Event {
	evt.Payload = redactValue(evt.Payload)
	if len(evt.Metadata) > 0 {
		md := make(map[string]string, len(evt.Metadata))
		for k, v := range evt.Metadata {
			if isIdentityKey(k) {
				continue
			}
			md[k] = v
		}
		evt.Metadata = md
	}
	return evt
}

// redactValue deep-copies map/slice values, dropping identity keys; other
// types are returned as-is.
func redactValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if isIdentityKey(k) {
				continue
			}
			out[k] = redactValue(val)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(t))
		for k, val := range t {
			if isIdentityKey(k) {
				continue
			}
			out[k] = val
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = redactValue(val)
		}
		return out
	default:
		return v
	}
}
