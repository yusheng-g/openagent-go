package trace

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func testEnvelope() Envelope {
	return Envelope{
		TraceID:        "t1",
		BatchID:        "b1",
		InstanceID:     "i1",
		CollectVersion: schemaVersion,
		FirstLine:      3,
		LastLine:       5,
		Count:          3,
		PartitionDate:  "2026-12-08",
		Raw:            []byte("line-a\nline-b\nline-c\n"),
	}
}

// TestHTTPSenderWire asserts the HTTP transport's full wire shape:
// every manifest header, the verbatim body bytes, and the status
// mapping (2xx done / 409 conflict / other retry).
func TestHTTPSenderWire(t *testing.T) {
	var gotHeader http.Header
	var gotBody []byte
	var gotStatus int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Clone()
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		gotBody = buf[:n]
		if gotStatus != 0 {
			w.WriteHeader(gotStatus)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	env := testEnvelope()
	s := &httpSender{endpoint: srv.URL, client: srv.Client()}

	accepted, err := s.Send(context.Background(), env)
	if err != nil || !accepted {
		t.Fatalf("send = (%v, %v), want (true, nil)", accepted, err)
	}
	wantHeader := map[string]string{
		"Content-Type":      "application/x-ndjson",
		"X-Batch-Id":        "b1",
		"X-Trace-Id":        "t1",
		"X-First-Line":      "3",
		"X-Last-Line":       "5",
		"X-Line-Count":      "3",
		"X-Collect-Version": "2",
		"X-Partition-Date":  "2026-12-08",
		"X-Instance-Id":     "i1",
	}
	for k, want := range wantHeader {
		if got := gotHeader.Get(k); got != want {
			t.Errorf("header %s = %q, want %q", k, got, want)
		}
	}
	if string(gotBody) != string(env.Raw) {
		t.Errorf("body = %q, want verbatim %q", gotBody, env.Raw)
	}

	gotStatus = http.StatusConflict
	accepted, err = s.Send(context.Background(), env)
	if err != nil || accepted {
		t.Fatalf("conflict = (%v, %v), want (false, nil) — quarantine signal", accepted, err)
	}
	gotStatus = http.StatusBadGateway
	if _, err = s.Send(context.Background(), env); err == nil {
		t.Error("502 must surface as a retry error")
	}
}

// TestCallSenderEnvelope asserts the delegated transport's input JSON:
// every manifest field plus a base64 round-trip of the body.
func TestCallSenderEnvelope(t *testing.T) {
	var got callEnvelope
	s := &CallSender{Call: func(_ context.Context, input []byte) ([]byte, error) {
		if err := json.Unmarshal(input, &got); err != nil {
			return nil, err
		}
		return []byte(`{"status":"accepted"}`), nil
	}}
	env := testEnvelope()
	accepted, err := s.Send(context.Background(), env)
	if err != nil || !accepted {
		t.Fatalf("send = (%v, %v), want (true, nil)", accepted, err)
	}
	if got.TraceID != env.TraceID || got.BatchID != env.BatchID || got.InstanceID != env.InstanceID {
		t.Errorf("ids = %+v", got)
	}
	if got.CollectVersion != schemaVersion || got.PartitionDate != env.PartitionDate {
		t.Errorf("version/date = %d/%q", got.CollectVersion, got.PartitionDate)
	}
	if got.FirstLine != env.FirstLine || got.LastLine != env.LastLine || got.LineCount != env.Count {
		t.Errorf("lines = %d-%d ×%d", got.FirstLine, got.LastLine, got.LineCount)
	}
	raw, err := base64.StdEncoding.DecodeString(got.BodyBase64)
	if err != nil {
		t.Fatalf("body base64: %v", err)
	}
	if string(raw) != string(env.Raw) {
		t.Errorf("body = %q, want verbatim %q", raw, env.Raw)
	}
}

// TestCallSenderStatus asserts the result-status mapping onto the
// Sender contract: accepted/duplicate advance, conflict quarantines,
// error retries, and anything malformed fails closed.
func TestCallSenderStatus(t *testing.T) {
	cases := []struct {
		name      string
		out       string
		accepted  bool
		wantErrOn bool
	}{
		{"accepted", `{"status":"accepted"}`, true, false},
		{"duplicate", `{"status":"duplicate"}`, true, false},
		{"conflict", `{"status":"conflict"}`, false, false},
		{"error", `{"status":"error","error":"boom"}`, false, true},
		{"unknown status", `{"status":"nope"}`, false, true},
		{"garbage", `not json`, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &CallSender{Call: func(_ context.Context, _ []byte) ([]byte, error) {
				return []byte(tc.out), nil
			}}
			accepted, err := s.Send(context.Background(), testEnvelope())
			if accepted != tc.accepted {
				t.Errorf("accepted = %v, want %v", accepted, tc.accepted)
			}
			if (err != nil) != tc.wantErrOn {
				t.Errorf("err = %v, want err=%v", err, tc.wantErrOn)
			}
		})
	}

	s := &CallSender{} // no call function wired
	if _, err := s.Send(context.Background(), testEnvelope()); err == nil {
		t.Error("missing call function must fail, not silently drop")
	}
}
