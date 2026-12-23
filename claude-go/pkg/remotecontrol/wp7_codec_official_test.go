package remotecontrol

import (
	"encoding/json"
	"os"
	"reflect"
	"strconv"
	"testing"
)

type wp7GoldenFrame struct {
	Seq uint64         `json:"seq"`
	Msg map[string]any `json:"msg"`
	At  string         `json:"at"`
}

type wp7GoldenFile struct {
	Frames    []wp7GoldenFrame `json:"frames"`
	Synthetic []map[string]any `json:"synthetic"`
}

func wp7ReadGoldenFrames(t *testing.T) wp7GoldenFile {
	t.Helper()
	b, err := os.ReadFile("testdata/canonical_golden.json")
	if err != nil {
		t.Fatalf("read canonical_golden.json: %v", err)
	}
	var gf wp7GoldenFile
	if err := json.Unmarshal(b, &gf); err != nil {
		// 自适应裸数组结构兜底。
		var arr []wp7GoldenFrame
		if err2 := json.Unmarshal(b, &arr); err2 != nil {
			t.Fatalf("parse canonical_golden.json: %v (%v)", err, err2)
		}
		gf.Frames = arr
	}
	if len(gf.Frames) == 0 {
		t.Fatal("canonical_golden.json contains no frames")
	}
	return gf
}

func wp7JSONRoundtripMap(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal map: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal map: %v", err)
	}
	return out
}

func TestWP7OfficialCanonicalGoldenRoundTrip(t *testing.T) {
	gf := wp7ReadGoldenFrames(t)
	for _, f := range gf.Frames {
		f := f
		t.Run(wp7TestName(f.Msg, int(f.Seq)), func(t *testing.T) {
			origSnap := wp7JSONRoundtripMap(t, f.Msg)
			typ, _ := f.Msg["type"].(string)

			env := EncodeOfficialEnvelope(f.Seq, f.Msg)
			// 绝不修改入参 map。
			if !reflect.DeepEqual(origSnap, f.Msg) {
				t.Fatalf("EncodeOfficialEnvelope mutated input msg: got %v want %v", f.Msg, origSnap)
			}

			switch typ {
			case MsgPermissionResolved, MsgTurnInterruptAck:
				if env["event_type"] != "control_response" {
					t.Errorf("event_type = %v, want control_response", env["event_type"])
				}
				p := env["payload"].(map[string]any)
				if p["type"] != "control_response" {
					t.Errorf("payload.type = %v, want control_response", p["type"])
				}
			default:
				if env["event_type"] != "client_event" {
					t.Errorf("event_type = %v, want client_event", env["event_type"])
				}
				p := env["payload"].(map[string]any)
				if p["type"] != "client_event" || p["subtype"] != typ {
					t.Errorf("payload type/subtype = %v/%v, want client_event/%s", p["type"], p["subtype"], typ)
				}
			}

			// 经过真实 JSON 序列化往返。
			wire := wp7JSONRoundtripMap(t, env)
			seq, got, known, err := DecodeOfficialEnvelope(wire)
			if err != nil {
				t.Fatalf("DecodeOfficialEnvelope err: %v", err)
			}
			if !known {
				t.Fatalf("DecodeOfficialEnvelope known=false for canonical %s", typ)
			}
			if seq != f.Seq {
				t.Errorf("seq = %d, want %d", seq, f.Seq)
			}
			if !reflect.DeepEqual(origSnap, got) {
				t.Errorf("roundtrip msg mismatch:\ngot  %v\nwant %v", got, origSnap)
			}
		})
	}
}

func TestWP7OfficialDecodeUnknownAndInvalid(t *testing.T) {
	raw := map[string]any{
		"event_type":   "future",
		"sequence_num": float64(99),
		"payload": map[string]any{
			"type":   "brand_new_x",
			"foo":    float64(123),
			"nested": map[string]any{"a": true},
		},
	}
	seq, msg, known, err := DecodeOfficialEnvelope(raw)
	if err != nil || known {
		t.Fatalf("unknown payload should give known=false err=nil, got known=%v err=%v", known, err)
	}
	if seq != 99 {
		t.Fatalf("seq=%d want 99", seq)
	}
	want := map[string]any{"type": "brand_new_x", "foo": float64(123), "nested": map[string]any{"a": true}}
	if !reflect.DeepEqual(msg, want) {
		t.Fatalf("unknown msg=%v want %v", msg, want)
	}
	// 修改返回 map 不得污染原始 payload。
	msg["nested"].(map[string]any)["a"] = false
	if raw["payload"].(map[string]any)["nested"].(map[string]any)["a"] != true {
		t.Fatal("DecodeOfficialEnvelope returned aliased nested map")
	}

	// 数字字符串与 json.Number 序列号兼容。
	for _, seqIn := range []any{"77", json.Number("88"), uint64(89), int(90)} {
		s, _, _, err := DecodeOfficialEnvelope(map[string]any{
			"sequence_num": seqIn,
			"payload":      map[string]any{"type": "client_event", "subtype": "text_delta", "text": "hi"},
		})
		if err != nil || s == 0 {
			t.Fatalf("sequence_num %v (%T) rejected: seq=%d err=%v", seqIn, seqIn, s, err)
		}
	}
	// 无 event 包装时按 subtype 还原 canonical type。
	_, noEv, known, err := DecodeOfficialEnvelope(map[string]any{
		"sequence_num": float64(12),
		"payload": map[string]any{
			"type": "client_event", "subtype": "text_delta", "canonicalType": "text_delta", "text": "abc",
		},
	})
	if err != nil || !known || noEv["type"] != "text_delta" || noEv["text"] != "abc" {
		t.Fatalf("subtype fallback failed: %v %v %v", noEv, known, err)
	}
	if _, exists := noEv["subtype"]; exists {
		t.Fatalf("subtype key should be stripped in fallback decode: %v", noEv)
	}

	badInputs := []map[string]any{
		nil,
		{},
		{"sequence_num": -1, "payload": map[string]any{"type": "client_event"}},
		{"sequence_num": 1.5, "payload": map[string]any{"type": "client_event"}},
		{"sequence_num": "-3", "payload": map[string]any{"type": "client_event"}},
		{"sequence_num": 1, "payload": "not-a-map"},
	}
	for i, in := range badInputs {
		if _, _, _, err := DecodeOfficialEnvelope(in); err == nil {
			t.Errorf("case %d: expected error for %v", i, in)
		}
	}
}

func TestWP7OfficialCustomFixture(t *testing.T) {
	b, err := os.ReadFile("testdata/wp7_official_golden.json")
	if err != nil {
		t.Fatalf("read wp7 fixture: %v", err)
	}
	var fx struct {
		Cases []struct {
			Name                  string         `json:"name"`
			Envelope              map[string]any `json:"envelope"`
			WantKnown             bool           `json:"wantKnown"`
			WantMsg               map[string]any `json:"wantMsg"`
			EncodeRoundtrip       bool           `json:"encodeRoundtrip"`
			EncodeMsg             map[string]any `json:"encodeMsg"`
			Seq                   uint64         `json:"seq"`
			WantEnvelopeEventType string         `json:"wantEnvelopeEventType"`
			WantPayloadType       string         `json:"wantPayloadType"`
			WantRequestID         string         `json:"wantRequestID"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	if len(fx.Cases) == 0 {
		t.Fatal("fixture has zero cases")
	}
	for _, c := range fx.Cases {
		if c.Envelope != nil {
			seq, got, known, err := DecodeOfficialEnvelope(c.Envelope)
			if err != nil {
				t.Fatalf("%s: decode err: %v", c.Name, err)
			}
			if known != c.WantKnown {
				t.Fatalf("%s: known=%v want %v", c.Name, known, c.WantKnown)
			}
			if !reflect.DeepEqual(got, c.WantMsg) {
				t.Fatalf("%s: msg=%v want %v", c.Name, got, c.WantMsg)
			}
			if seq == 0 {
				t.Fatalf("%s: expected nonzero seq", c.Name)
			}
			if c.EncodeRoundtrip {
				env := EncodeOfficialEnvelope(seq, got)
				_, back, _, err := DecodeOfficialEnvelope(wp7JSONRoundtripMap(t, env))
				if err != nil || !reflect.DeepEqual(back, c.WantMsg) {
					t.Fatalf("%s: encode->decode mismatch: %v err=%v", c.Name, back, err)
				}
			}
		}
		if c.EncodeMsg != nil {
			env := EncodeOfficialEnvelope(c.Seq, c.EncodeMsg)
			if env["event_type"] != c.WantEnvelopeEventType {
				t.Errorf("%s: event_type=%v want %s", c.Name, env["event_type"], c.WantEnvelopeEventType)
			}
			p := env["payload"].(map[string]any)
			if p["type"] != c.WantPayloadType || p["request_id"] != c.WantRequestID {
				t.Errorf("%s: payload type/request_id=%v/%v want %s/%s", c.Name, p["type"], p["request_id"], c.WantPayloadType, c.WantRequestID)
			}
			seq, back, known, err := DecodeOfficialEnvelope(wp7JSONRoundtripMap(t, env))
			if err != nil || !known || seq != c.Seq || !reflect.DeepEqual(back, wp7JSONRoundtripMap(t, c.EncodeMsg)) {
				t.Errorf("%s: control_response canonical roundtrip failed: back=%v known=%v err=%v", c.Name, back, known, err)
			}
		}
	}
}

func wp7TestName(msg map[string]any, seq int) string {
	typ, _ := msg["type"].(string)
	if typ == "" {
		typ = "unknown"
	}
	return typ + "_" + strconv.Itoa(seq)
}
