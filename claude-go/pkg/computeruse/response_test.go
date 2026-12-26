package computeruse

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func writeRawJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func TestUnifiedImageShapesAndContentScrubbing(t *testing.T) {
	home := t.TempDir()
	token := "tok-scrub-xyz"

	t.Run("two images via data URI and whitespace-wrapped base64", func(t *testing.T) {
		raw1 := fakeJPEG(0x21)
		raw2 := fakeJPEG(0x77)
		b64_1 := base64.StdEncoding.EncodeToString(raw1)
		b64_2 := base64.StdEncoding.EncodeToString(raw2)
		dataURI1 := "data:image/png;base64," + b64_1
		wrapped2 := b64_2[:20] + "\n" + b64_2[20:] + "  \n"
		longBase64 := strings.Repeat("QUJD", 200)
		text := "screenshot " + dataURI1 + " and " + wrapped2 + " plus " + longBase64 + " token " + token

		fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeRawJSON(w, http.StatusOK, map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": text},
					{"type": "text", "text": "second line"},
				},
				"images": []map[string]any{
					{"media_type": "", "data": dataURI1, "width": 10, "height": 10},
					{"media_type": "image/jpg", "data": wrapped2, "width": 10, "height": 11},
				},
				"structured": map[string]any{"observation_id": "obs-x"},
				"is_error":   false,
			})
		})
		reg := newTestRegistry(Options{
			RuntimeURL:  fake.server.URL,
			Token:       token,
			SessionID:   "sid-1",
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return home, nil },
		})
		res := callRegistered(t, reg, ToolObserve, `{}`)
		if res.IsError {
			t.Fatalf("unexpected error: %s", res.Content)
		}
		if len(res.Images) != 2 {
			t.Fatalf("Images=%d, want 2", len(res.Images))
		}
		if res.Images[0].Type != "base64" || res.Images[0].MediaType != "image/png" {
			t.Errorf("image[0] metadata=%+v, want base64 image/png from data URI", res.Images[0])
		}
		if res.Images[0].Data != b64_1 {
			t.Errorf("image[0] data mismatch")
		}
		if res.Images[1].Type != "base64" || res.Images[1].MediaType != "image/jpeg" {
			t.Errorf("image[1] metadata=%+v, want base64 image/jpeg (image/jpg normalized)", res.Images[1])
		}
		if res.Images[1].Data != b64_2 {
			t.Errorf("image[1] data mismatch: normalized base64 must be re-encoded without whitespace")
		}
		if decoded, err := base64.StdEncoding.DecodeString(res.Images[1].Data); err != nil || string(decoded) != string(raw2) {
			t.Errorf("image[1] bytes mismatch: err=%v", err)
		}

		for _, forbidden := range []string{b64_1, b64_2, "QUJDQUJD", token, "data:image"} {
			if strings.Contains(res.Content, forbidden) {
				t.Errorf("Content leaked %q: %s", forbidden, res.Content)
			}
		}
		if strings.Contains(res.Content, "\n") {
			t.Errorf("Content must be compact JSON: %q", res.Content)
		}
		parsed := requireContentJSON(t, res)
		if parsed["observation_id"] != "obs-x" {
			t.Errorf("structured observation_id lost: %v", parsed)
		}
		msg, _ := parsed["message"].(string)
		for _, marker := range []string{"[image]", "[base64-omitted]", "[REDACTED]", "second line"} {
			if !strings.Contains(msg, marker) {
				t.Errorf("message missing scrub marker %q: %q", marker, msg)
			}
		}
	})

	t.Run("images object and empty content", func(t *testing.T) {
		b64 := base64.StdEncoding.EncodeToString(fakeJPEG(0x31))
		fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeRawJSON(w, http.StatusOK, map[string]any{
				"content":    "",
				"images":     map[string]any{"media_type": "image/jpeg", "data": b64},
				"structured": map[string]any{},
				"is_error":   false,
			})
		})
		reg := newTestRegistry(Options{
			RuntimeURL:  fake.server.URL,
			Token:       "tok",
			SessionID:   "sid-1",
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return home, nil },
		})
		res := callRegistered(t, reg, ToolObserve, `{}`)
		if len(res.Images) != 1 || res.Images[0].MediaType != "image/jpeg" || res.Images[0].Data != b64 {
			t.Fatalf("Images=%+v, want one image/jpeg", res.Images)
		}
		if res.Content != "{}" {
			t.Errorf("Content=%q, want {}", res.Content)
		}
	})

	t.Run("duplicate images are deduplicated", func(t *testing.T) {
		b64 := base64.StdEncoding.EncodeToString(fakeJPEG(0x41))
		wrapped := b64[:16] + "\n" + b64[16:]
		fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeRawJSON(w, http.StatusOK, map[string]any{
				"content": "hello",
				"images": []map[string]any{
					{"media_type": "image/jpeg", "data": b64},
					{"media_type": "image/jpg", "data": wrapped},
					{"media_type": "image/jpeg", "data": "data:image/jpeg;base64," + b64},
				},
				"structured": map[string]any{},
				"is_error":   false,
			})
		})
		reg := newTestRegistry(Options{
			RuntimeURL:  fake.server.URL,
			Token:       "tok",
			SessionID:   "sid-1",
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return home, nil },
		})
		res := callRegistered(t, reg, ToolObserve, `{}`)
		if len(res.Images) != 1 {
			t.Fatalf("Images=%d, want deduplicated 1", len(res.Images))
		}
		if res.Images[0].MediaType != "image/jpeg" || res.Images[0].Data != b64 {
			t.Errorf("deduped image wrong: %+v", res.Images[0])
		}
		if res.Content != `{"message":"hello"}` {
			t.Errorf("Content=%q, want {\"message\":\"hello\"}", res.Content)
		}
	})

	t.Run("default media type is image/jpeg", func(t *testing.T) {
		b64 := base64.StdEncoding.EncodeToString(fakeJPEG(0x51))
		fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeRawJSON(w, http.StatusOK, map[string]any{
				"content":    []map[string]any{},
				"images":     []map[string]any{{"data": b64}},
				"structured": map[string]any{},
				"is_error":   false,
			})
		})
		reg := newTestRegistry(Options{
			RuntimeURL:  fake.server.URL,
			Token:       "tok",
			SessionID:   "sid-1",
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return home, nil },
		})
		res := callRegistered(t, reg, ToolObserve, `{}`)
		if len(res.Images) != 1 || res.Images[0].MediaType != "image/jpeg" {
			t.Fatalf("Images=%+v, want default image/jpeg", res.Images)
		}
		if res.Content != "{}" {
			t.Errorf("Content=%q, want {}", res.Content)
		}
	})
}

func TestStructuredImageFallbackAndLegacyRawResponse(t *testing.T) {
	home := t.TempDir()
	token := "tok-legacy"

	t.Run("unified response with jpeg_b64 only in structured observation", func(t *testing.T) {
		raw := fakeJPEG(0x61)
		b64 := base64.StdEncoding.EncodeToString(raw)
		fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeRawJSON(w, http.StatusOK, map[string]any{
				"content": []map[string]any{{"type": "text", "text": "obs ok"}},
				"images":  []map[string]any{},
				"structured": map[string]any{
					"frame_seq":   3,
					"observation": map[string]any{"jpeg_b64": b64, "width": 800, "height": 600},
				},
				"is_error": false,
			})
		})
		reg := newTestRegistry(Options{
			RuntimeURL:  fake.server.URL,
			Token:       token,
			SessionID:   "sid-1",
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return home, nil },
		})
		res := callRegistered(t, reg, ToolObserve, `{}`)
		if res.IsError {
			t.Fatalf("unexpected error: %s", res.Content)
		}
		if len(res.Images) != 1 || res.Images[0].Data != b64 || res.Images[0].MediaType != "image/jpeg" {
			t.Fatalf("Images=%+v, want image extracted from structured observation", res.Images)
		}
		if strings.Contains(res.Content, b64) {
			t.Fatalf("Content leaked base64: %s", res.Content)
		}
		parsed := requireContentJSON(t, res)
		if parsed["frame_seq"] != float64(3) {
			t.Errorf("frame_seq lost: %v", parsed)
		}
		obs, _ := parsed["observation"].(map[string]any)
		if obs["jpeg_b64"] != "[image]" {
			t.Errorf("structured observation jpeg_b64 not scrubbed: %v", parsed["observation"])
		}
	})

	t.Run("legacy raw node response with observation jpeg_b64", func(t *testing.T) {
		raw := fakeJPEG(0x71)
		b64 := base64.StdEncoding.EncodeToString(raw)
		fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			w.Header().Set("Content-Type", "application/json")
			// Pretty-printed body must be compacted in Content.
			_, _ = w.Write([]byte("{\n  \"observation\": {\n    \"jpeg_b64\": \"" + b64 + "\",\n    \"frame_seq\": 5\n  },\n  \"risk\": \"R0\"\n}\n"))
		})
		reg := newTestRegistry(Options{
			RuntimeURL:  fake.server.URL,
			Token:       token,
			SessionID:   "sid-1",
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return home, nil },
		})
		res := callRegistered(t, reg, ToolObserve, `{}`)
		if res.IsError {
			t.Fatalf("legacy raw response must not be marked error: %s", res.Content)
		}
		if len(res.Images) != 1 || res.Images[0].Data != b64 {
			t.Fatalf("Images=%+v, want extracted legacy jpeg_b64", res.Images)
		}
		if strings.Contains(res.Content, b64) || strings.Contains(res.Content, "\n") {
			t.Errorf("Content not compact/scrubbed: %q", res.Content)
		}
		parsed := requireContentJSON(t, res)
		if parsed["risk"] != "R0" {
			t.Errorf("risk lost: %v", parsed)
		}
		obs, _ := parsed["observation"].(map[string]any)
		if obs["frame_seq"] != float64(5) || obs["jpeg_b64"] != "[image]" {
			t.Errorf("legacy observation not preserved/scrubbed: %v", parsed)
		}
	})

	t.Run("raw response carrying only is_error becomes error result", func(t *testing.T) {
		fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"is_error":true,"message":"broken node"}`))
		})
		reg := newTestRegistry(Options{
			RuntimeURL:  fake.server.URL,
			Token:       "tok",
			SessionID:   "sid-1",
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return home, nil },
		})
		res := callRegistered(t, reg, ToolObserve, `{}`)
		if !res.IsError {
			t.Fatalf("expected IsError=true, content=%s", res.Content)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(res.Content), &m); err != nil || m["message"] != "broken node" {
			t.Errorf("raw error body not preserved: %s", res.Content)
		}
	})
}

func TestContentCapKeepsValidJSONAndUTF8(t *testing.T) {
	home := t.TempDir()
	raw := fakeJPEG(0x81)
	b64 := base64.StdEncoding.EncodeToString(raw)

	t.Run("oversized unified JSON becomes preview envelope and keeps image", func(t *testing.T) {
		hugeText := `{"observation_id":"obs-big","description":"` + strings.Repeat("汉", 5000) + `"}`
		fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeUnified(w, hugeText, []map[string]any{imageBlockJSON(b64, 1280, 720)},
				map[string]any{"frame_seq": 9, "status": "executed", "risk": "R0"}, false)
		})
		reg := newTestRegistry(Options{
			RuntimeURL:  fake.server.URL,
			Token:       "tok",
			SessionID:   "sid-1",
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return home, nil },
		})
		res := callRegistered(t, reg, ToolObserve, `{}`)
		if res.IsError {
			t.Fatalf("content cap must not flip IsError: %s", res.Content)
		}
		if len(res.Content) > maxContentBytes {
			t.Fatalf("Content length %d exceeds %d", len(res.Content), maxContentBytes)
		}
		if !utf8.ValidString(res.Content) {
			t.Fatalf("Content is not valid UTF-8")
		}
		if strings.Contains(res.Content, b64) || strings.Contains(res.Content, "data:image") {
			t.Fatalf("Content leaked image data")
		}
		if strings.Contains(res.Content, "\n") {
			t.Errorf("Content not compact")
		}
		var env struct {
			Truncated bool   `json:"truncated"`
			Reason    string `json:"reason"`
			Preview   string `json:"preview"`
		}
		if err := json.Unmarshal([]byte(res.Content), &env); err != nil {
			t.Fatalf("capped content is not valid JSON: %v (%s)", err, res.Content)
		}
		if !env.Truncated || env.Reason != "content_cap" || env.Preview == "" {
			t.Errorf("unexpected cap envelope: %+v", env)
		}
		if !utf8.ValidString(env.Preview) || strings.ContainsRune(env.Preview, utf8.RuneError) {
			t.Errorf("preview is not clean UTF-8")
		}
		if !strings.Contains(env.Preview, "汉") {
			t.Errorf("preview lost UTF-8 content")
		}
		if len(res.Images) != 1 || res.Images[0].Data != b64 {
			t.Errorf("image lost when content was capped: %+v", res.Images)
		}
	})

	t.Run("capContent unit cases", func(t *testing.T) {
		small := `{"a":1}`
		if got := capContent(small); got != small {
			t.Errorf("small content changed: %q", got)
		}
		exact := strings.Repeat("a", maxContentBytes)
		if got := capContent(exact); got != exact {
			t.Errorf("content at exact cap should be untouched (len=%d)", len(got))
		}
		huge := strings.Repeat("汉字😀", 3000) // 10 bytes per group
		got := capContent(huge)
		if len(got) > maxContentBytes {
			t.Fatalf("capped length=%d > %d", len(got), maxContentBytes)
		}
		var env struct {
			Truncated bool   `json:"truncated"`
			Preview   string `json:"preview"`
		}
		if err := json.Unmarshal([]byte(got), &env); err != nil {
			t.Fatalf("capContent produced invalid JSON: %v", err)
		}
		if !env.Truncated || env.Preview == "" {
			t.Errorf("cap envelope wrong: %+v", env)
		}
		if !utf8.ValidString(env.Preview) || strings.ContainsRune(env.Preview, utf8.RuneError) {
			t.Errorf("preview cut through a multi-byte rune")
		}
	})

	t.Run("oversized error details drop details but keep error code", func(t *testing.T) {
		details := strings.Repeat("detail ", 2000)
		fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeRawJSON(w, http.StatusBadRequest, map[string]any{
				"error": map[string]any{
					"code":    "bad_request",
					"message": "bad input",
					"details": map[string]any{"trace": details},
				},
			})
		})
		reg := newTestRegistry(Options{
			RuntimeURL:  fake.server.URL,
			Token:       "tok",
			SessionID:   "sid-1",
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return home, nil },
		})
		res := callRegistered(t, reg, ToolObserve, `{}`)
		e := requireError(t, res)
		if len(res.Content) > maxContentBytes {
			t.Fatalf("error Content length %d exceeds cap", len(res.Content))
		}
		if e["code"] != "bad_request" || e["message"] != "bad input" {
			t.Errorf("error code/message lost: %v", e)
		}
		if e["http_status"] != float64(400) {
			t.Errorf("http_status=%v, want 400", e["http_status"])
		}
		if _, ok := e["details"]; ok {
			t.Errorf("oversized details should be dropped: %v", e)
		}
		if e["details_truncated"] != true {
			t.Errorf("details_truncated flag missing: %v", e)
		}
	})

	t.Run("oversized error message shrinks but keeps envelope", func(t *testing.T) {
		hugeMsg := strings.Repeat("boom ", 5000)
		fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeRawJSON(w, http.StatusInternalServerError, map[string]any{
				"error": map[string]any{"code": "runtime_internal", "message": hugeMsg},
			})
		})
		reg := newTestRegistry(Options{
			RuntimeURL:  fake.server.URL,
			Token:       "tok",
			SessionID:   "sid-1",
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return home, nil },
		})
		res := callRegistered(t, reg, ToolObserve, `{}`)
		e := requireError(t, res)
		if len(res.Content) > maxContentBytes {
			t.Fatalf("error Content length %d exceeds cap", len(res.Content))
		}
		if e["code"] != "runtime_internal" || e["http_status"] != float64(500) {
			t.Errorf("error envelope lost: %v", e)
		}
		msg, _ := e["message"].(string)
		if msg == "" || !strings.Contains(msg, "boom") || !strings.Contains(msg, "[truncated]") {
			t.Errorf("shrunk message not marked/truncated: %q", msg)
		}
	})

	t.Run("oversized error details containing base64 are scrubbed in place", func(t *testing.T) {
		hugeB64 := strings.Repeat("A", 20000)
		fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeRawJSON(w, http.StatusBadRequest, map[string]any{
				"error": map[string]any{
					"code":    "bad_request",
					"message": "bad blob",
					"details": map[string]any{"blob": hugeB64},
				},
			})
		})
		reg := newTestRegistry(Options{
			RuntimeURL:  fake.server.URL,
			Token:       "tok",
			SessionID:   "sid-1",
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return home, nil },
		})
		res := callRegistered(t, reg, ToolObserve, `{}`)
		e := requireError(t, res)
		if len(res.Content) > maxContentBytes {
			t.Fatalf("error Content length %d exceeds cap", len(res.Content))
		}
		if strings.Contains(res.Content, "AAAAAAAAAAAAAAAA") {
			t.Fatalf("base64 leaked in error content")
		}
		details, _ := e["details"].(map[string]any)
		if details["blob"] != "[base64-omitted]" {
			t.Errorf("details blob not scrubbed: %v", e)
		}
	})
}

func TestComposeContent(t *testing.T) {
	cases := []struct {
		name       string
		text       string
		structured string
		token      string
		imageData  []string
		want       string
		check      func(t *testing.T, got string)
	}{
		{name: "empty", want: "{}"},
		{name: "structured only", structured: `{"a": 1}`, want: `{"a":1}`},
		{name: "human only", text: "hello", want: `{"message":"hello"}`},
		{
			name:       "human plus structured",
			text:       "hello",
			structured: `{"status":"ok","n":2}`,
			want:       `{"message":"hello","n":2,"status":"ok"}`,
		},
		{
			name:       "json text keeps existing keys and adds missing structured keys",
			text:       `{"a": 1, "status":"running"}`,
			structured: `{"a": 2, "status":"wrong", "ok": true}`,
			want:       `{"a":1,"ok":true,"status":"running"}`,
		},
		{
			name:       "structured message wins over human text",
			text:       "hi",
			structured: `{"message":"server msg"}`,
			want:       `{"message":"server msg"}`,
		},
		{name: "json text compaction", text: "{ \"a\" : [1, 2] }", want: `{"a":[1,2]}`},
		{
			name:       "invalid structured ignored",
			text:       "hi",
			structured: `not json`,
			want:       `{"message":"hi"}`,
		},
		{
			name:       "scrubs token and images from text and structured",
			text:       "token secret-1 pic AAAA",
			structured: `{"k":"secret-1","img":"AAAA"}`,
			token:      "secret-1",
			imageData:  []string{"AAAA"},
			want:       `{"img":"[image]","k":"[REDACTED]","message":"token [REDACTED] pic [image]"}`,
		},
		{
			name:       "json array text with structured object is wrapped",
			text:       `[1, 2]`,
			structured: `{"a": 1}`,
			check: func(t *testing.T, got string) {
				var m map[string]any
				if err := json.Unmarshal([]byte(got), &m); err != nil {
					t.Fatalf("invalid JSON: %v (%s)", err, got)
				}
				arr, ok := m["content"].([]any)
				if !ok || len(arr) != 2 {
					t.Errorf("content not wrapped as array: %v", m)
				}
				if _, ok := m["structured"].(map[string]any); !ok {
					t.Errorf("structured not wrapped: %v", m)
				}
			},
		},
		{
			name:       "json text with non-object structured is wrapped",
			text:       `{"a":1}`,
			structured: `[1,2]`,
			check: func(t *testing.T, got string) {
				var m map[string]any
				if err := json.Unmarshal([]byte(got), &m); err != nil {
					t.Fatalf("invalid JSON: %v (%s)", err, got)
				}
				if _, ok := m["content"].(map[string]any); !ok {
					t.Errorf("content not wrapped: %v", m)
				}
				if _, ok := m["structured"].([]any); !ok {
					t.Errorf("structured not wrapped: %v", m)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := composeContent(tc.text, json.RawMessage(tc.structured), tc.token, tc.imageData)
			if !json.Valid([]byte(got)) {
				t.Fatalf("composeContent returned invalid JSON: %s", got)
			}
			if strings.Contains(got, "\n") {
				t.Errorf("composeContent output not compact: %q", got)
			}
			if tc.check != nil {
				tc.check(t, got)
				return
			}
			if got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestScrubSensitiveText(t *testing.T) {
	img := fakeJPEG(0x91)
	b64 := base64.StdEncoding.EncodeToString(img)
	longB64 := strings.Repeat("QUJDRA", 100) // 600 chars

	cases := []struct {
		name      string
		in        string
		token     string
		imageData []string
		want      string
	}{
		{
			name:  "token in JSON",
			in:    `{"a":"tok-123"}`,
			token: "tok-123",
			want:  `{"a":"[REDACTED]"}`,
		},
		{
			name: "bearer header",
			in:   "Authorization: Bearer abc.def-ghi-123456",
			want: "Authorization: Bearer [REDACTED]",
		},
		{
			name: "bearer prose untouched",
			in:   "cu-runtime rejected the bearer token (HTTP 401)",
			want: "cu-runtime rejected the bearer token (HTTP 401)",
		},
		{
			name:  "bearer token exact match",
			in:    "Authorization: Bearer tok-xyz",
			token: "tok-xyz",
			want:  "Authorization: Bearer [REDACTED]",
		},
		{
			name: "data URI",
			in:   "pic data:image/png;base64,QUJDRA== end",
			want: "pic [image] end",
		},
		{
			name: "long base64 in JSON stays valid",
			in:   `{"blob":"` + longB64 + `","ok":true}`,
			want: `{"blob":"[base64-omitted]","ok":true}`,
		},
		{
			name:      "exact image data",
			in:        `{"jpeg_b64":"` + b64 + `"}`,
			imageData: []string{b64},
			want:      `{"jpeg_b64":"[image]"}`,
		},
		{
			name: "short base64-like text untouched",
			in:   "short abcdefghijklmnop",
			want: "short abcdefghijklmnop",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := scrubSensitiveText(tc.in, tc.token, tc.imageData)
			if got != tc.want {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
			if json.Valid([]byte(tc.in)) && !json.Valid([]byte(got)) {
				t.Errorf("scrubbing broke JSON valid input: %q", got)
			}
		})
	}
}

func TestLoopbackProxyBypassAndRedirectPolicy(t *testing.T) {
	hc := newDefaultHTTPClient()
	tr, ok := hc.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type %T, want *http.Transport", hc.Transport)
	}
	if tr.Proxy == nil {
		t.Fatal("internal transport lost proxy function")
	}
	for _, raw := range []string{
		"http://127.0.0.1:18490/v1/sessions/s/tool",
		"http://localhost:18490/",
		"http://[::1]:18490/",
		"http://agent.localhost:18490/",
	} {
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatalf("new request %q: %v", raw, err)
		}
		proxy, err := tr.Proxy(req)
		if err != nil || proxy != nil {
			t.Errorf("loopback %q got proxy=%v err=%v, want direct connection", raw, proxy, err)
		}
	}
	if hc.CheckRedirect == nil {
		t.Fatal("redirect policy missing")
	}
	req, _ := http.NewRequest(http.MethodGet, "http://example.com/elsewhere", nil)
	if err := hc.CheckRedirect(req, nil); err == nil {
		t.Error("redirects must be refused to protect the bearer token")
	}
}

func TestSourceOverrideAndExplicitTokenFile(t *testing.T) {
	home := t.TempDir()
	tokPath := filepath.Join(home, "custom.token")
	// Include an accidental "Bearer " prefix and trailing newline: normalizeToken
	// strips both and never sends a duplicated scheme.
	if err := os.WriteFile(tokPath, []byte("Bearer custom-file-token\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		cb := parseCapturedBody(t, body)
		if cb.Source != "my-agent" {
			t.Errorf("source=%q, want my-agent", cb.Source)
		}
		if cb.Tool != "observe" {
			t.Errorf("tool=%q, want observe", cb.Tool)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer custom-file-token" {
			t.Errorf("Authorization=%q, want stripped custom file token", got)
		}
		writeUnified(w, `{"observation_id":"obs-1"}`, nil, map[string]any{"observation_id": "obs-1"}, false)
	})
	reg := newTestRegistry(Options{
		RuntimeURL:  fake.server.URL,
		TokenFile:   tokPath,
		SessionID:   "sid-1",
		Source:      "my-agent",
		Getenv:      envMap(nil),
		UserHomeDir: func() (string, error) { return home, nil },
	})
	res := callRegistered(t, reg, ToolObserve, `{}`)
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content)
	}
	if len(fake.requests()) != 1 {
		t.Errorf("requests=%d, want 1", len(fake.requests()))
	}
}
