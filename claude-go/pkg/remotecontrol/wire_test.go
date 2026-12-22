package remotecontrol

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestFrameWireFormat(t *testing.T) {
	f := NewMsgFrame(42, "text_delta", map[string]any{"turnId": "t1", "text": "hi"}, time.Date(2026, 12, 22, 8, 0, 0, 123000000, time.UTC))
	sse, err := f.SSEBytes()
	if err != nil {
		t.Fatal(err)
	}
	want := "id: 42\nevent: text_delta\ndata: {\"seq\":42,\"msg\":{\"text\":\"hi\",\"turnId\":\"t1\",\"type\":\"text_delta\"},\"at\":\"2026-12-22T08:00:00.123Z\"}\n\n"
	if string(sse) != want {
		t.Fatalf("SSE mismatch:\n got %s\nwant %s", sse, want)
	}
	nd, err := f.NDJSONLine()
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseNDJSONLine(nd)
	if err != nil || back.Seq != 42 || back.Type != "text_delta" {
		t.Fatalf("roundtrip failed: %+v %v", back, err)
	}

	gap := NewSyntheticFrame("rc_gap", map[string]any{"from": 5, "to": 9, "missing": 5})
	gsse, err := gap.SSEBytes()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(gsse), "id:") {
		t.Fatalf("synthetic frame must not carry id: line: %s", gsse)
	}
	if !strings.HasPrefix(string(gsse), "event: rc_gap\ndata: ") || strings.Contains(string(gsse), `"seq"`) {
		t.Fatalf("synthetic SSE shape wrong: %s", gsse)
	}
	if line, err := gap.NDJSONLine(); err != nil || line != nil {
		t.Fatalf("synthetic frame must not produce NDJSON line: %q %v", line, err)
	}
}

func TestGoldenFixturesRoundTrip(t *testing.T) {
	raw, err := os.ReadFile("testdata/canonical_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Frames    []json.RawMessage `json:"frames"`
		Synthetic []json.RawMessage `json:"synthetic"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Frames) < 10 || len(doc.Synthetic) != 3 {
		t.Fatalf("golden fixtures incomplete")
	}
	var lastSeq uint64
	for i, r := range doc.Frames {
		var env Envelope
		if err := json.Unmarshal(r, &env); err != nil {
			t.Fatalf("frame %d unmarshal: %v", i, err)
		}
		if env.Seq <= lastSeq || len(env.Msg) == 0 || env.At.IsZero() {
			t.Fatalf("frame %d invalid seq/msg/at: %+v", i, env)
		}
		lastSeq = env.Seq
		f, err := ParseNDJSONLine(append(bytes.TrimSpace(mustMarshal(t, env)), '\n'))
		if err != nil {
			t.Fatalf("frame %d parse ndjson: %v", i, err)
		}
		b, err := f.SSEBytes()
		if err != nil || !strings.Contains(string(b), "id: ") {
			t.Fatalf("frame %d SSE invalid: %v %s", i, err, b)
		}
	}
	for i, r := range doc.Synthetic {
		var m map[string]any
		if err := json.Unmarshal(r, &m); err != nil {
			t.Fatal(err)
		}
		typ, _ := m["type"].(string)
		f := NewSyntheticFrame(typ, m)
		b, err := f.SSEBytes()
		if err != nil || strings.Contains(string(b), "id:") {
			t.Fatalf("synthetic %d leaked id: %s (%v)", i, b, err)
		}
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCursorFromRequestPriority(t *testing.T) {
	r := httptest.NewRequest("GET", "/rc/events?from_sequence_num=20&after=10", nil)
	r.Header.Set("Last-Event-ID", "30")
	c := CursorFromRequest(r)
	if c == nil || *c != 30 {
		t.Fatalf("want 30 got %v", c)
	}
	r.Header.Del("Last-Event-ID")
	if c = CursorFromRequest(r); c == nil || *c != 20 {
		t.Fatalf("want 20 got %v", c)
	}
	r.URL.RawQuery = "after=10"
	if c = CursorFromRequest(r); c == nil || *c != 10 {
		t.Fatalf("want 10 got %v", c)
	}
	r.URL.RawQuery = "after=-5"
	if c = CursorFromRequest(r); c != nil {
		t.Fatalf("negative cursor must be ignored, got %v", *c)
	}
	r.URL.RawQuery = "?token=secret"
	if c = CursorFromRequest(r); c != nil {
		t.Fatalf("query token must never be treated as cursor")
	}
}
