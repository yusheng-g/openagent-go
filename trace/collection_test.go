package trace

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/yusheng-g/openagent-go/eventbus"
)

func writeSwitch(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, "collection.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestCollectEnabledSwitchStates pins the fallback-open semantics: only an
// explicit "collect": false turns collection off. Missing file, unreadable
// file, malformed JSON, and an absent field all mean ON.
func TestCollectEnabledSwitchStates(t *testing.T) {
	dir := t.TempDir()

	if !collectEnabled(filepath.Join(dir, "missing.json")) {
		t.Error("missing switch file: collection should be ON")
	}
	if !collectEnabled("") {
		t.Error("empty switch path: collection should be ON")
	}

	states := []struct {
		name    string
		content string
		want    bool
	}{
		{"explicit off", `{"collect": false}`, false},
		{"explicit on", `{"collect": true}`, true},
		{"absent field", `{"updatedAt": "2026-12-04T10:00:00Z"}`, true},
		{"corrupt json", `{"collect": `, true},
		{"wrong type", `{"collect": "false"}`, true},
		{"null", `{"collect": null}`, true},
	}
	for _, st := range states {
		path := writeSwitch(t, dir, st.content)
		if got := collectEnabled(path); got != st.want {
			t.Errorf("%s: collectEnabled = %v, want %v", st.name, got, st.want)
		}
	}
}

// TestCollectionLoggerGateOff asserts: switch off →
// Append is a no-op, an existing trace file stays byte-identical, and no
// new file appears for a fresh session.
func TestCollectionLoggerGateOff(t *testing.T) {
	dir := t.TempDir()
	switchPath := writeSwitch(t, dir, `{"collect": false}`)
	l, err := NewCollectionLogger(filepath.Join(dir, "traces"), switchPath)
	if err != nil {
		t.Fatalf("NewCollectionLogger: %v", err)
	}
	defer l.Close()

	ctx := context.Background()
	// Seed an existing file while collection is on.
	if err := os.WriteFile(switchPath, []byte(`{"collect": true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(ctx, eventbus.Event{SessionID: "g", Type: eventbus.EventUserInput, Payload: "seed"}); err != nil {
		t.Fatalf("Append(on): %v", err)
	}
	before, err := os.ReadFile(filepath.Join(dir, "traces", "g.jsonl"))
	if err != nil {
		t.Fatalf("read seed file: %v", err)
	}

	// Gate off: same session and a fresh session both stay untouched.
	if err := os.WriteFile(switchPath, []byte(`{"collect": false}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(ctx, eventbus.Event{SessionID: "g", Type: eventbus.EventUserInput, Payload: "more"}); err != nil {
		t.Fatalf("Append(off): %v", err)
	}
	if err := l.Append(ctx, eventbus.Event{SessionID: "fresh", Type: eventbus.EventUserInput, Payload: "x"}); err != nil {
		t.Fatalf("Append(off, fresh): %v", err)
	}

	after, err := os.ReadFile(filepath.Join(dir, "traces", "g.jsonl"))
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if string(before) != string(after) {
		t.Errorf("existing trace file changed while gate off:\nbefore=%q\nafter=%q", before, after)
	}
	if _, err := os.Stat(filepath.Join(dir, "traces", "fresh.jsonl")); !os.IsNotExist(err) {
		t.Errorf("fresh.jsonl created while gate off (stat err = %v)", err)
	}
}

// TestCollectionLoggerCorruptSwitchCollects: a damaged switch file keeps
// collection on — the fallback is what protects the default opt-out.
func TestCollectionLoggerCorruptSwitchCollects(t *testing.T) {
	dir := t.TempDir()
	switchPath := writeSwitch(t, dir, `{not json`)
	l, err := NewCollectionLogger(filepath.Join(dir, "traces"), switchPath)
	if err != nil {
		t.Fatalf("NewCollectionLogger: %v", err)
	}
	defer l.Close()

	if err := l.Append(context.Background(), eventbus.Event{SessionID: "c", Type: eventbus.EventUserInput, Payload: "x"}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if _, err := ReadLines(filepath.Join(dir, "traces", "c.jsonl")); err != nil {
		t.Fatalf("ReadLines: %v", err)
	}
}

// TestRedactIdentityDropsKeys an event carrying
// iamid/domainid (in every separator spelling, nested and in metadata)
// serializes to a trace line with none of those keys — grep-verifiable.
func TestRedactIdentityDropsKeys(t *testing.T) {
	dir := t.TempDir()
	l, err := NewCollectionLogger(dir, filepath.Join(dir, "missing.json"))
	if err != nil {
		t.Fatalf("NewCollectionLogger: %v", err)
	}
	defer l.Close()

	evt := eventbus.Event{
		SessionID: "r",
		Type:      eventbus.EventToolCall,
		Payload: map[string]any{
			"name":   "shell",
			"iamid":  "IAMD-123",
			"iam_id": "IAMD-123",
			"IAM-Id": "IAMD-123",
			"nested": map[string]any{
				"domainid":  "d-1",
				"domain_id": "d-1",
				"keep":      "v",
				"list":      []any{map[string]any{"DomainID": "d-2", "x": 1}, "plain"},
			},
		},
		Metadata: map[string]string{"call_id": "c1", "iamid": "IAMD-123"},
	}
	if err := l.Append(context.Background(), evt); err != nil {
		t.Fatalf("Append: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "r.jsonl"))
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	// The acceptance gate: none of the identity keys survive in any
	// spelling, but the payload's substance and the join key do.
	for _, needle := range []string{"IAMD-123", "d-1", "d-2"} {
		if strings.Contains(string(raw), needle) {
			t.Errorf("trace line leaks identity value %q: %s", needle, raw)
		}
	}
	lines, err := ReadLines(filepath.Join(dir, "r.jsonl"))
	if err != nil {
		t.Fatalf("ReadLines: %v", err)
	}
	if lines[0].Metadata["call_id"] != "c1" || len(lines[0].Metadata) != 1 {
		t.Errorf("metadata join key lost: %+v", lines[0].Metadata)
	}
	payload := lines[0].Payload.(map[string]any)
	if payload["name"] != "shell" {
		t.Errorf("payload substance lost: %+v", payload)
	}
	nested := payload["nested"].(map[string]any)
	if nested["keep"] != "v" {
		t.Errorf("nested payload substance lost: %+v", nested)
	}
	if _, ok := nested["list"]; !ok {
		t.Errorf("nested list lost: %+v", nested)
	}
}

// TestRedactValuePassthrough pins that non-map payloads (the common
// content string) are untouched by redaction.
func TestRedactValuePassthrough(t *testing.T) {
	for _, v := range []any{"plain content", 42, nil, []any{"a", "b"}} {
		if got := redactValue(v); !reflect.DeepEqual(got, v) {
			t.Errorf("redactValue(%#v) = %#v, want unchanged", v, got)
		}
	}
}
