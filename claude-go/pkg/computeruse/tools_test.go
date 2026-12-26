package computeruse

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/tool"
)

// ───────────────────────────── helpers ─────────────────────────────

func mkdirAll(path string) error { return os.MkdirAll(path, 0o700) }

func writeFile0600(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}

type recordedRequest struct {
	Method        string
	Path          string
	RawQuery      string
	Authorization string
	ContentType   string
	Body          []byte
}

type fakeRuntime struct {
	server *httptest.Server

	mu   sync.Mutex
	reqs []recordedRequest
}

func newFakeRuntime(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte)) *fakeRuntime {
	t.Helper()
	f := &fakeRuntime{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read body: "+err.Error(), http.StatusInternalServerError)
			return
		}
		f.mu.Lock()
		f.reqs = append(f.reqs, recordedRequest{
			Method:        r.Method,
			Path:          r.URL.Path,
			RawQuery:      r.URL.RawQuery,
			Authorization: r.Header.Get("Authorization"),
			ContentType:   r.Header.Get("Content-Type"),
			Body:          append([]byte(nil), body...),
		})
		f.mu.Unlock()
		handler(w, r, body)
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeRuntime) requests() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedRequest, len(f.reqs))
	copy(out, f.reqs)
	return out
}

func (f *fakeRuntime) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

type capturedBody struct {
	Tool      string                     `json:"tool"`
	Arguments map[string]json.RawMessage `json:"arguments"`
	Source    string                     `json:"source"`
}

func parseCapturedBody(t *testing.T, body []byte) capturedBody {
	t.Helper()
	var cb capturedBody
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cb); err != nil {
		t.Fatalf("request body is not the contract shape: %v (body=%s)", err, body)
	}
	if cb.Arguments == nil {
		t.Fatalf("request arguments must be a JSON object, body=%s", body)
	}
	return cb
}

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func newTestRegistry(opts Options) *tool.Registry {
	reg := tool.NewRegistry()
	RegisterAll(reg, opts)
	return reg
}

func callRegistered(t *testing.T, reg *tool.Registry, name, input string) *tool.ToolResult {
	t.Helper()
	tl, ok := reg.Get(name)
	if !ok {
		t.Fatalf("tool %q not registered", name)
	}
	res, err := tl.Call(context.Background(), json.RawMessage(input), &tool.ToolContext{})
	if err != nil {
		t.Fatalf("%s returned Go error: %v", name, err)
	}
	if res == nil {
		t.Fatalf("%s returned nil result", name)
	}
	return res
}

func requireError(t *testing.T, res *tool.ToolResult) map[string]any {
	t.Helper()
	if res == nil {
		t.Fatal("nil tool result")
	}
	if !res.IsError {
		t.Fatalf("expected IsError=true, got content=%s", res.Content)
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(res.Content), &env); err != nil {
		t.Fatalf("error content must be compact JSON: %v (content=%q)", err, res.Content)
	}
	e, ok := env["error"].(map[string]any)
	if !ok {
		t.Fatalf("error content missing error object: %s", res.Content)
	}
	return e
}

func requireContentJSON(t *testing.T, res *tool.ToolResult) map[string]any {
	t.Helper()
	if res.IsError {
		t.Fatalf("unexpected IsError result: %s", res.Content)
	}
	if len(res.Content) > maxContentBytes {
		t.Fatalf("content length %d exceeds cap %d", len(res.Content), maxContentBytes)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(res.Content), &m); err != nil {
		t.Fatalf("content is not a JSON object: %v (content=%q)", err, res.Content)
	}
	return m
}

func fakeJPEG(seed byte) []byte {
	b := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00}
	for i := 0; i < 96; i++ {
		b = append(b, seed+byte(i*7))
	}
	return append(b, 0xFF, 0xD9)
}

func writeUnified(w http.ResponseWriter, text string, images []map[string]any, structured any, isErr bool) {
	w.Header().Set("Content-Type", "application/json")
	content := []map[string]string{}
	if text != "" {
		content = append(content, map[string]string{"type": "text", "text": text})
	}
	if images == nil {
		images = []map[string]any{}
	}
	if structured == nil {
		structured = map[string]any{}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"content":    content,
		"images":     images,
		"structured": structured,
		"is_error":   isErr,
	})
}

func imageBlockJSON(b64 string, width, height int) map[string]any {
	return map[string]any{
		"media_type": "image/jpeg",
		"data":       b64,
		"width":      width,
		"height":     height,
	}
}

// ───────────────────────────── registration ─────────────────────────────

func TestRegisterAllRegistersSixContractTools(t *testing.T) {
	reg := newTestRegistry(Options{})

	wantNames := []string{ToolObserve, ToolAction, ToolFind, ToolDelegate, ToolTaskStatus, ToolStop}
	if got := reg.Names(); len(got) != 6 {
		t.Fatalf("registered %d tools %v, want 6 %v", len(got), got, wantNames)
	}
	for _, name := range wantNames {
		if _, ok := reg.Get(name); !ok {
			t.Errorf("missing registered tool %q", name)
		}
	}
	for _, old := range []string{"ScreenCapture", "MouseAction", "KeyboardAction", "ComputerUseStatus", "computer_task"} {
		if _, ok := reg.Get(old); ok {
			t.Errorf("legacy tool %q must not be registered", old)
		}
	}
	if got := ToolNames(); strings.Join(got, ",") != strings.Join(wantNames, ",") {
		t.Errorf("ToolNames() = %v, want %v", got, wantNames)
	}

	// Registering twice must not create duplicate names.
	RegisterAll(reg)
	if reg.Count() != 6 || len(reg.Names()) != 6 {
		t.Fatalf("after second RegisterAll count=%d names=%v, want 6", reg.Count(), reg.Names())
	}
}

func TestSchemasMatchBridgeContract(t *testing.T) {
	reg := newTestRegistry(Options{})

	type prop struct {
		Type string   `json:"type"`
		Enum []string `json:"enum"`
	}
	type schema struct {
		Type       string          `json:"type"`
		Properties map[string]prop `json:"properties"`
		Required   []string        `json:"required"`
	}
	get := func(name string) schema {
		t.Helper()
		tl, ok := reg.Get(name)
		if !ok {
			t.Fatalf("tool %q missing", name)
		}
		raw := tl.InputSchema()
		var s schema
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatalf("%s InputSchema invalid JSON: %v", name, err)
		}
		if s.Type != "object" {
			t.Fatalf("%s schema type=%q, want object", name, s.Type)
		}
		if _, ok := s.Properties["session_id"]; !ok {
			t.Errorf("%s schema missing session_id override", name)
		}
		if s.Properties["session_id"].Type != "string" {
			t.Errorf("%s session_id type=%q, want string", name, s.Properties["session_id"].Type)
		}
		return s
	}

	obs := get(ToolObserve)
	if obs.Properties["include_elements"].Type != "boolean" {
		t.Errorf("observe include_elements type=%q", obs.Properties["include_elements"].Type)
	}
	if len(obs.Required) != 0 {
		t.Errorf("observe required=%v, want none", obs.Required)
	}

	act := get(ToolAction)
	if strings.Join(act.Required, ",") != "action" {
		t.Errorf("action required=%v, want [action]", act.Required)
	}
	// Contract-named action parameters (plus session_id and the wait/no_input extras).
	wantActionProps := map[string]string{
		"action": "string", "x": "integer", "y": "integer", "element_id": "string",
		"text": "string", "key": "string", "keys": "array", "button": "string",
		"count": "integer", "dx": "integer", "dy": "integer",
		"from_x": "integer", "from_y": "integer", "to_x": "integer", "to_y": "integer",
		"duration_ms": "integer", "intent": "string", "target_label": "string",
		"action_id": "string", "ms": "integer", "reason": "string", "session_id": "string",
	}
	for name, typ := range wantActionProps {
		p, ok := act.Properties[name]
		if !ok {
			t.Errorf("action schema missing property %q", name)
			continue
		}
		if p.Type != typ {
			t.Errorf("action property %q type=%q, want %q", name, p.Type, typ)
		}
	}
	if strings.Join(act.Properties["button"].Enum, ",") != "left,middle,right" {
		t.Errorf("action button enum=%v", act.Properties["button"].Enum)
	}

	find := get(ToolFind)
	if strings.Join(find.Required, ",") != "query" {
		t.Errorf("find required=%v, want [query]", find.Required)
	}
	if find.Properties["query"].Type != "string" || find.Properties["role"].Type != "string" {
		t.Errorf("find query/role types wrong: %+v", find.Properties)
	}

	del := get(ToolDelegate)
	if strings.Join(del.Required, ",") != "instruction" {
		t.Errorf("delegate required=%v, want [instruction]", del.Required)
	}
	if del.Properties["instruction"].Type != "string" || del.Properties["planner"].Type != "string" || del.Properties["script"].Type != "array" {
		t.Errorf("delegate properties wrong: %+v", del.Properties)
	}
	if strings.Join(del.Properties["planner"].Enum, ",") != "auto,script,model" {
		t.Errorf("delegate planner enum=%v", del.Properties["planner"].Enum)
	}

	ts := get(ToolTaskStatus)
	if strings.Join(ts.Required, ",") != "task_id" {
		t.Errorf("task_status required=%v, want [task_id]", ts.Required)
	}
	if ts.Properties["task_id"].Type != "string" || ts.Properties["wait_ms"].Type != "integer" {
		t.Errorf("task_status properties wrong: %+v", ts.Properties)
	}

	stop := get(ToolStop)
	if len(stop.Required) != 0 {
		t.Errorf("stop required=%v, want none", stop.Required)
	}
	if stop.Properties["reason"].Type != "string" {
		t.Errorf("stop reason type=%q", stop.Properties["reason"].Type)
	}
}

func TestToolFlagsAndPermissions(t *testing.T) {
	reg := newTestRegistry(Options{})
	cases := []struct {
		name        string
		readOnly    bool
		concurrSafe bool
	}{
		{ToolObserve, true, true},
		{ToolAction, false, false},
		{ToolFind, true, true},
		{ToolDelegate, false, false},
		{ToolTaskStatus, true, true},
		{ToolStop, false, false},
	}
	for _, tc := range cases {
		tl, _ := reg.Get(tc.name)
		if got := tl.IsReadOnly(nil); got != tc.readOnly {
			t.Errorf("%s IsReadOnly=%v, want %v", tc.name, got, tc.readOnly)
		}
		if got := tl.IsConcurrencySafe(nil); got != tc.concurrSafe {
			t.Errorf("%s IsConcurrencySafe=%v, want %v", tc.name, got, tc.concurrSafe)
		}
		if p := tl.CheckPermissions(nil, &tool.ToolContext{}); p != nil {
			t.Errorf("%s CheckPermissions=%+v, want nil (runtime R0-R3 gate owns approval)", tc.name, p)
		}
	}
}

// ───────────────────────────── observe ─────────────────────────────

func TestObserveReturnsImageInImagesAndCompactContent(t *testing.T) {
	raw := fakeJPEG(0x11)
	b64 := base64.StdEncoding.EncodeToString(raw)
	if strings.ContainsAny(b64, "+/=") != true {
		t.Fatalf("test fixture base64 should exercise +/= chars, got %q", b64)
	}
	meta := `{"observation_id":"obs-7","frame_seq":12,"width":1280,"height":720,"mean_luma":118.4,"blank_suspected":false,"elements":[{"id":"e1","role":"button","title":"Send","x":10,"y":20,"w":80,"h":30}]}`

	fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		cb := parseCapturedBody(t, body)
		if cb.Tool != "observe" {
			t.Errorf("runtime tool=%q, want observe", cb.Tool)
		}
		if cb.Source != "claude-go" {
			t.Errorf("source=%q, want claude-go", cb.Source)
		}
		if got := string(cb.Arguments["include_elements"]); got != "true" {
			t.Errorf("include_elements raw=%q, want true", got)
		}
		if _, ok := cb.Arguments["session_id"]; ok {
			t.Errorf("session_id must be transport-level, not forwarded in arguments: %v", cb.Arguments)
		}
		if len(cb.Arguments) != 1 {
			t.Errorf("unexpected extra arguments: %v", cb.Arguments)
		}
		writeUnified(w, meta, []map[string]any{imageBlockJSON(b64, 1280, 720)}, map[string]any{
			"observation_id": "obs-7",
			"frame_seq":      12,
			"width":          1280,
			"height":         720,
		}, false)
	})

	home := t.TempDir()
	reg := newTestRegistry(Options{
		RuntimeURL:  fake.server.URL,
		Token:       "agent-token-123",
		SessionID:   "ignored-options-sid",
		Getenv:      envMap(map[string]string{"CU_SESSION_ID": "ignored-env-sid"}),
		UserHomeDir: func() (string, error) { return home, nil },
	})

	res := callRegistered(t, reg, ToolObserve, `{"include_elements":true,"session_id":"sess-abc"}`)

	reqs := fake.requests()
	if len(reqs) != 1 {
		t.Fatalf("runtime received %d requests, want 1", len(reqs))
	}
	req := reqs[0]
	if req.Method != http.MethodPost {
		t.Errorf("method=%q, want POST", req.Method)
	}
	if req.Path != "/v1/sessions/sess-abc/tool" {
		t.Errorf("path=%q, want /v1/sessions/sess-abc/tool", req.Path)
	}
	if req.Authorization != "Bearer agent-token-123" {
		t.Errorf("Authorization=%q, want Bearer agent-token-123", req.Authorization)
	}
	if !strings.HasPrefix(req.ContentType, "application/json") {
		t.Errorf("Content-Type=%q, want application/json", req.ContentType)
	}

	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content)
	}
	if len(res.Images) != 1 {
		t.Fatalf("len(Images)=%d, want 1", len(res.Images))
	}
	img := res.Images[0]
	if img.Type != "base64" || img.MediaType != "image/jpeg" || img.Data != b64 {
		t.Fatalf("MediaSource=%+v, want base64 image/jpeg with exact runtime b64", img)
	}
	decoded, err := base64.StdEncoding.DecodeString(img.Data)
	if err != nil || string(decoded) != string(raw) {
		t.Fatalf("decoded image bytes mismatch: err=%v len=%d want=%d", err, len(decoded), len(raw))
	}

	if strings.Contains(res.Content, b64) || strings.Contains(res.Content, base64.StdEncoding.EncodeToString(raw)[:16]) {
		t.Fatalf("Content leaked image base64: %s", res.Content)
	}
	if strings.Contains(res.Content, "\n") {
		t.Errorf("Content should be compact (no newlines): %q", res.Content)
	}
	if len(res.Content) > 8000 {
		t.Errorf("Content length=%d exceeds 8KB budget", len(res.Content))
	}
	parsed := requireContentJSON(t, res)
	if parsed["observation_id"] != "obs-7" || parsed["frame_seq"] != float64(12) {
		t.Errorf("content metadata wrong: %v", parsed)
	}
	elems, ok := parsed["elements"].([]any)
	if !ok || len(elems) != 1 {
		t.Errorf("content elements missing: %v", parsed)
	}
}

// ───────────────────────────── config resolution ─────────────────────────────

func TestConfigResolutionEnvTokenFileAndOverride(t *testing.T) {
	raw := fakeJPEG(0x22)
	b64 := base64.StdEncoding.EncodeToString(raw)

	cases := []struct {
		name       string
		opts       func(srvURL, home string) Options
		input      string
		wantPath   string
		wantBearer string
	}{
		{
			name: "env session and agent token (agent env beats admin env)",
			opts: func(srvURL, home string) Options {
				return Options{
					RuntimeURL: srvURL,
					Getenv: envMap(map[string]string{
						"CU_SESSION_ID":          "env-sid",
						"CU_RUNTIME_AGENT_TOKEN": "env-agent-tok",
						"CU_RUNTIME_TOKEN":       "env-admin-tok",
						"CU_RUNTIME_URL":         "http://127.0.0.1:1", // explicit URL wins
					}),
					UserHomeDir: func() (string, error) { return home, nil },
				}
			},
			input:      `{}`,
			wantPath:   "/v1/sessions/env-sid/tool",
			wantBearer: "Bearer env-agent-tok",
		},
		{
			name: "admin token env fallback when agent token unset",
			opts: func(srvURL, home string) Options {
				return Options{
					RuntimeURL: srvURL,
					Getenv: envMap(map[string]string{
						"CU_SESSION_ID":    "env-sid",
						"CU_RUNTIME_TOKEN": "env-admin-tok",
					}),
					UserHomeDir: func() (string, error) { return home, nil },
				}
			},
			input:      `{}`,
			wantPath:   "/v1/sessions/env-sid/tool",
			wantBearer: "Bearer env-admin-tok",
		},
		{
			name: "token file fallback at ~/.config/cu-runtime/agent.token",
			opts: func(srvURL, home string) Options {
				return Options{
					RuntimeURL:  srvURL,
					SessionID:   "options-sid",
					Getenv:      envMap(map[string]string{"CU_SESSION_ID": "env-sid"}),
					UserHomeDir: func() (string, error) { return home, nil },
				}
			},
			input:      `{}`,
			wantPath:   "/v1/sessions/options-sid/tool",
			wantBearer: "Bearer file-agent-tok",
		},
		{
			name: "explicit options token and session beat env",
			opts: func(srvURL, home string) Options {
				return Options{
					RuntimeURL: srvURL,
					Token:      "explicit-tok",
					SessionID:  "explicit-sid",
					Getenv: envMap(map[string]string{
						"CU_SESSION_ID":          "env-sid",
						"CU_RUNTIME_AGENT_TOKEN": "env-agent-tok",
					}),
					UserHomeDir: func() (string, error) { return home, nil },
				}
			},
			input:      `{}`,
			wantPath:   "/v1/sessions/explicit-sid/tool",
			wantBearer: "Bearer explicit-tok",
		},
		{
			name: "per-call session_id overrides options and env",
			opts: func(srvURL, home string) Options {
				return Options{
					RuntimeURL:  srvURL,
					Token:       "tok",
					SessionID:   "explicit-sid",
					Getenv:      envMap(map[string]string{"CU_SESSION_ID": "env-sid"}),
					UserHomeDir: func() (string, error) { return home, nil },
				}
			},
			input:      `{"session_id":"call-sid"}`,
			wantPath:   "/v1/sessions/call-sid/tool",
			wantBearer: "Bearer tok",
		},
		{
			name: "trailing slash runtime URL is normalized",
			opts: func(srvURL, home string) Options {
				return Options{
					RuntimeURL:  srvURL + "/",
					Token:       "tok",
					SessionID:   "sid-1",
					Getenv:      envMap(nil),
					UserHomeDir: func() (string, error) { return home, nil },
				}
			},
			input:      `{}`,
			wantPath:   "/v1/sessions/sid-1/tool",
			wantBearer: "Bearer tok",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			tokDir := home + "/.config/cu-runtime"
			if err := mkdirAll(tokDir); err != nil {
				t.Fatalf("mkdir token dir: %v", err)
			}
			if err := writeFile0600(tokDir+"/agent.token", "file-agent-tok\n"); err != nil {
				t.Fatalf("write token: %v", err)
			}
			fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
				writeUnified(w, `{"observation_id":"obs-1","frame_seq":1}`, []map[string]any{imageBlockJSON(b64, 64, 64)}, nil, false)
			})
			reg := newTestRegistry(tc.opts(fake.server.URL, home))
			res := callRegistered(t, reg, ToolObserve, tc.input)
			if res.IsError {
				t.Fatalf("unexpected error: %s", res.Content)
			}
			reqs := fake.requests()
			if len(reqs) != 1 {
				t.Fatalf("requests=%d, want 1", len(reqs))
			}
			if reqs[0].Path != tc.wantPath {
				t.Errorf("path=%q, want %q", reqs[0].Path, tc.wantPath)
			}
			if reqs[0].Authorization != tc.wantBearer {
				t.Errorf("Authorization=%q, want %q", reqs[0].Authorization, tc.wantBearer)
			}
			if len(res.Images) != 1 {
				t.Errorf("Images=%d, want 1", len(res.Images))
			}
		})
	}
}

func TestConfigErrorsDoNotHitRuntimeOrLeakToken(t *testing.T) {
	home := t.TempDir()
	fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		t.Error("runtime must not be called for local config errors")
		writeUnified(w, `{}`, nil, nil, false)
	})
	base := Options{RuntimeURL: fake.server.URL, Token: "tok", Getenv: envMap(nil), UserHomeDir: func() (string, error) { return home, nil }}

	t.Run("missing session", func(t *testing.T) {
		reg := newTestRegistry(base)
		res := callRegistered(t, reg, ToolObserve, `{}`)
		e := requireError(t, res)
		if e["code"] != "session_id_required" {
			t.Errorf("code=%v, want session_id_required", e["code"])
		}
		if !strings.Contains(res.Content, "CU_SESSION_ID") {
			t.Errorf("error should mention CU_SESSION_ID: %s", res.Content)
		}
	})

	t.Run("invalid session ids", func(t *testing.T) {
		reg := newTestRegistry(base)
		badIDs := []string{"../etc", "has space", strings.Repeat("a", 65), "bad/slash", "sid;rm", "会话"}
		for _, sid := range badIDs {
			input, _ := json.Marshal(map[string]string{"session_id": sid})
			res := callRegistered(t, reg, ToolObserve, string(input))
			e := requireError(t, res)
			if e["code"] != "session_id_invalid" {
				t.Errorf("session %q: code=%v, want session_id_invalid", sid, e["code"])
			}
		}
	})

	t.Run("valid uuid and 64-char session ids accepted", func(t *testing.T) {
		good := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeUnified(w, `{"observation_id":"obs-1","frame_seq":1}`, nil, nil, false)
		})
		for _, sid := range []string{"123e4567-e89b-12d3-a456-426614174000", strings.Repeat("a", 64), "Sess_1-ok"} {
			opts := base
			opts.RuntimeURL = good.server.URL
			opts.SessionID = sid
			reg := newTestRegistry(opts)
			res := callRegistered(t, reg, ToolObserve, `{}`)
			if res.IsError {
				t.Errorf("session %q rejected: %s", sid, res.Content)
			}
		}
	})

	t.Run("missing token", func(t *testing.T) {
		opts := base
		opts.Token = ""
		opts.SessionID = "sid"
		reg := newTestRegistry(opts)
		res := callRegistered(t, reg, ToolObserve, `{}`)
		e := requireError(t, res)
		if e["code"] != "runtime_token_missing" {
			t.Errorf("code=%v, want runtime_token_missing", e["code"])
		}
		if !strings.Contains(res.Content, "CU_RUNTIME_AGENT_TOKEN") {
			t.Errorf("error should mention CU_RUNTIME_AGENT_TOKEN: %s", res.Content)
		}
	})

	t.Run("invalid token characters", func(t *testing.T) {
		opts := base
		opts.Token = "bad token with space"
		opts.SessionID = "sid"
		reg := newTestRegistry(opts)
		res := callRegistered(t, reg, ToolObserve, `{}`)
		e := requireError(t, res)
		if e["code"] != "runtime_token_invalid" {
			t.Errorf("code=%v, want runtime_token_invalid", e["code"])
		}
		if strings.Contains(res.Content, "bad token") {
			t.Errorf("error leaked token value: %s", res.Content)
		}
	})

	t.Run("invalid runtime url", func(t *testing.T) {
		opts := base
		opts.RuntimeURL = "ftp://example/"
		opts.SessionID = "sid"
		reg := newTestRegistry(opts)
		res := callRegistered(t, reg, ToolObserve, `{}`)
		e := requireError(t, res)
		if e["code"] != "runtime_url_invalid" {
			t.Errorf("code=%v, want runtime_url_invalid", e["code"])
		}
		if strings.Contains(res.Content, "ftp://example") {
			t.Errorf("error should not echo configured URL: %s", res.Content)
		}
	})

	t.Run("credentials in runtime url rejected without echo", func(t *testing.T) {
		opts := base
		opts.RuntimeURL = "http://user:supersecret@127.0.0.1:18490"
		opts.SessionID = "sid"
		reg := newTestRegistry(opts)
		res := callRegistered(t, reg, ToolObserve, `{}`)
		e := requireError(t, res)
		if e["code"] != "runtime_url_invalid" {
			t.Errorf("code=%v, want runtime_url_invalid", e["code"])
		}
		if strings.Contains(res.Content, "supersecret") {
			t.Errorf("error leaked URL credentials: %s", res.Content)
		}
	})

	if n := fake.requestCount(); n != 0 {
		t.Errorf("local config errors caused %d runtime requests, want 0", n)
	}
}

// ───────────────────────────── action ─────────────────────────────

func TestActionPendingApprovalAndExecutedImage(t *testing.T) {
	raw := fakeJPEG(0x33)
	b64 := base64.StdEncoding.EncodeToString(raw)

	t.Run("R2 pending approval merges structured IDs into compact content", func(t *testing.T) {
		fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			cb := parseCapturedBody(t, body)
			if cb.Tool != "action" {
				t.Errorf("runtime tool=%q, want action", cb.Tool)
			}
			want := map[string]string{
				"action":       `"click"`,
				"x":            `42`,
				"y":            `24`,
				"intent":       `"open the settings dialog"`,
				"target_label": `"Settings button"`,
				"action_id":    `"act_7f3a"`,
			}
			for k, wv := range want {
				if got := string(cb.Arguments[k]); got != wv {
					t.Errorf("argument %q raw=%q, want %q", k, got, wv)
				}
			}
			if _, ok := cb.Arguments["session_id"]; ok {
				t.Errorf("session_id leaked into action arguments")
			}
			writeUnified(w,
				"Action requires approval (R2): approve or deny approval ap-456 before it executes.",
				nil,
				map[string]any{
					"status":         "pending_approval",
					"action_id":      "act_7f3a",
					"approval_id":    "ap-456",
					"risk":           "R2",
					"requires_force": false,
				},
				false,
			)
		})
		reg := newTestRegistry(Options{
			RuntimeURL:  fake.server.URL,
			Token:       "tok",
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return t.TempDir(), nil },
		})
		res := callRegistered(t, reg, ToolAction,
			`{"action":"click","x":42,"y":24,"intent":"open the settings dialog","target_label":"Settings button","action_id":"act_7f3a","session_id":"sid-1"}`)
		if res.IsError {
			t.Fatalf("pending approval must not be an error result: %s", res.Content)
		}
		if len(res.Images) != 0 {
			t.Errorf("pending approval should carry no image, got %d", len(res.Images))
		}
		if strings.Contains(res.Content, "\n") {
			t.Errorf("content not compact: %q", res.Content)
		}
		parsed := requireContentJSON(t, res)
		for k, want := range map[string]any{
			"status":         "pending_approval",
			"action_id":      "act_7f3a",
			"approval_id":    "ap-456",
			"risk":           "R2",
			"requires_force": false,
		} {
			if got, ok := parsed[k]; !ok || got != want {
				t.Errorf("content[%q]=%v (present=%v), want %v (content=%s)", k, got, ok, want, res.Content)
			}
		}
		if msg, _ := parsed["message"].(string); !strings.Contains(msg, "ap-456") {
			t.Errorf("content message lost runtime text: %v", parsed)
		}
	})

	t.Run("executed action includes post-observation image in Images", func(t *testing.T) {
		fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			cb := parseCapturedBody(t, body)
			if cb.Tool != "action" {
				t.Errorf("runtime tool=%q, want action", cb.Tool)
			}
			if got := string(cb.Arguments["action"]); got != `"move"` {
				t.Errorf("action=%q", got)
			}
			if _, ok := cb.Arguments["x"]; !ok {
				t.Errorf("missing x argument")
			}
			writeUnified(w,
				`{"status":"executed","action_id":"act_1","risk":"R0","observation_id":"obs-8","frame_seq":8}`,
				[]map[string]any{imageBlockJSON(b64, 1280, 720)},
				map[string]any{"status": "executed", "action_id": "act_1", "risk": "R0", "observation_id": "obs-8", "frame_seq": 8},
				false,
			)
		})
		reg := newTestRegistry(Options{
			RuntimeURL:  fake.server.URL,
			Token:       "tok",
			SessionID:   "sid-1",
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return t.TempDir(), nil },
		})
		res := callRegistered(t, reg, ToolAction, `{"action":"move","x":100,"y":200}`)
		if res.IsError {
			t.Fatalf("unexpected error: %s", res.Content)
		}
		if len(res.Images) != 1 || res.Images[0].Data != b64 {
			t.Fatalf("post-action image missing/wrong: %+v", res.Images)
		}
		if strings.Contains(res.Content, b64) {
			t.Fatalf("content leaked image data")
		}
		parsed := requireContentJSON(t, res)
		if parsed["status"] != "executed" || parsed["risk"] != "R0" {
			t.Errorf("unexpected content: %v", parsed)
		}
	})

	t.Run("runtime unified is_error preserves error code and sets IsError", func(t *testing.T) {
		fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			writeUnified(w,
				"Element e2 is stale; take a fresh observation.",
				nil,
				map[string]any{
					"status": "not_applied",
					"error":  map[string]any{"code": "stale_element", "message": "element e2 expired"},
				},
				true,
			)
		})
		reg := newTestRegistry(Options{
			RuntimeURL:  fake.server.URL,
			Token:       "tok",
			SessionID:   "sid-1",
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return t.TempDir(), nil },
		})
		res := callRegistered(t, reg, ToolAction, `{"action":"click_element","element_id":"e2"}`)
		if !res.IsError {
			t.Fatalf("expected IsError=true, content=%s", res.Content)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(res.Content), &parsed); err != nil {
			t.Fatalf("content not JSON: %v", err)
		}
		if parsed["status"] != "not_applied" {
			t.Errorf("status=%v, want not_applied", parsed["status"])
		}
		errObj, _ := parsed["error"].(map[string]any)
		if errObj == nil || errObj["code"] != "stale_element" {
			t.Errorf("error code missing from content: %s", res.Content)
		}
	})
}

func TestArgumentValidationAndParsing(t *testing.T) {
	fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		t.Error("invalid arguments must not reach runtime")
		writeUnified(w, `{}`, nil, nil, false)
	})
	base := Options{
		RuntimeURL:  fake.server.URL,
		Token:       "tok",
		SessionID:   "sid-1",
		Getenv:      envMap(nil),
		UserHomeDir: func() (string, error) { return t.TempDir(), nil },
	}
	reg := newTestRegistry(base)

	cases := []struct {
		tool  string
		input string
		want  string
	}{
		{ToolAction, `{"x":1}`, `"action"`},
		{ToolAction, `{"action":"   "}`, `"action"`},
		{ToolAction, `{"action":123}`, `"action"`},
		{ToolFind, `{}`, `"query"`},
		{ToolFind, `{"query":""}`, `"query"`},
		{ToolDelegate, `{"planner":"auto"}`, `"instruction"`},
		{ToolTaskStatus, `{"wait_ms":10}`, `"task_id"`},
		{ToolObserve, `[]`, "JSON object"},
		{ToolObserve, `{"session_id":123}`, "session_id"},
		{ToolObserve, `{not json`, "parse"},
	}
	for _, tc := range cases {
		res := callRegistered(t, reg, tc.tool, tc.input)
		e := requireError(t, res)
		if e["code"] != "invalid_arguments" {
			t.Errorf("%s %s: code=%v, want invalid_arguments (content=%s)", tc.tool, tc.input, e["code"], res.Content)
		}
		msg, _ := e["message"].(string)
		if !strings.Contains(msg, tc.want) {
			t.Errorf("%s %s: message=%q, want substring %q", tc.tool, tc.input, msg, tc.want)
		}
	}
	if n := fake.requestCount(); n != 0 {
		t.Errorf("invalid args caused %d runtime calls, want 0", n)
	}
}

// ───────────────────────────── find/delegate/task/stop ─────────────────────────────

func TestFindDelegateTaskStatusStopPassThrough(t *testing.T) {
	raw := fakeJPEG(0x44)
	b64 := base64.StdEncoding.EncodeToString(raw)

	type tc struct {
		name        string
		tool        string
		input       string
		runtimeTool string
		checkArgs   func(t *testing.T, args map[string]json.RawMessage)
		respond     func(w http.ResponseWriter)
		assert      func(t *testing.T, res *tool.ToolResult)
	}

	cases := []tc{
		{
			name:        "find",
			tool:        ToolFind,
			input:       `{"query":"Send","role":"button","session_id":"sid-1"}`,
			runtimeTool: "find",
			checkArgs: func(t *testing.T, args map[string]json.RawMessage) {
				if string(args["query"]) != `"Send"` || string(args["role"]) != `"button"` {
					t.Errorf("find args wrong: %v", args)
				}
			},
			respond: func(w http.ResponseWriter) {
				writeUnified(w, `{"matches":[{"id":"e1","role":"button","title":"Send","score":1}],"query":"Send"}`, nil,
					map[string]any{"query": "Send"}, false)
			},
			assert: func(t *testing.T, res *tool.ToolResult) {
				m := requireContentJSON(t, res)
				if m["query"] != "Send" {
					t.Errorf("content=%v", m)
				}
			},
		},
		{
			name:        "delegate",
			tool:        ToolDelegate,
			input:       `{"instruction":"SCRIPT:\nclick 10 20","planner":"script","script":[{"action":"click","x":10,"y":20}],"session_id":"sid-1"}`,
			runtimeTool: "delegate",
			checkArgs: func(t *testing.T, args map[string]json.RawMessage) {
				if string(args["instruction"]) != `"SCRIPT:\nclick 10 20"` {
					t.Errorf("instruction raw=%s", args["instruction"])
				}
				if string(args["planner"]) != `"script"` {
					t.Errorf("planner raw=%s", args["planner"])
				}
				var script []map[string]any
				if err := json.Unmarshal(args["script"], &script); err != nil || len(script) != 1 || script[0]["action"] != "click" {
					t.Errorf("script not preserved as JSON array: %s err=%v", args["script"], err)
				}
			},
			respond: func(w http.ResponseWriter) {
				writeUnified(w, `{"task_id":"task-1","status":"running"}`, nil,
					map[string]any{"task_id": "task-1", "status": "running"}, false)
			},
			assert: func(t *testing.T, res *tool.ToolResult) {
				m := requireContentJSON(t, res)
				if m["task_id"] != "task-1" || m["status"] != "running" {
					t.Errorf("content=%v", m)
				}
			},
		},
		{
			name:        "task_status",
			tool:        ToolTaskStatus,
			input:       `{"task_id":"task-1","wait_ms":2500,"session_id":"sid-1"}`,
			runtimeTool: "task_status",
			checkArgs: func(t *testing.T, args map[string]json.RawMessage) {
				if string(args["task_id"]) != `"task-1"` {
					t.Errorf("task_id raw=%s", args["task_id"])
				}
				if string(args["wait_ms"]) != `2500` {
					t.Errorf("wait_ms raw=%q, want 2500", args["wait_ms"])
				}
			},
			respond: func(w http.ResponseWriter) {
				writeUnified(w, `{"task_id":"task-1","status":"done","result":"filled the form","evidence":{"observation_id":"obs-9","frame_seq":4}}`, nil,
					map[string]any{"task_id": "task-1", "status": "done"}, false)
			},
			assert: func(t *testing.T, res *tool.ToolResult) {
				m := requireContentJSON(t, res)
				if m["status"] != "done" || m["task_id"] != "task-1" {
					t.Errorf("content=%v", m)
				}
			},
		},
		{
			name:        "stop",
			tool:        ToolStop,
			input:       `{"reason":"emergency","session_id":"sid-1"}`,
			runtimeTool: "stop",
			checkArgs: func(t *testing.T, args map[string]json.RawMessage) {
				if string(args["reason"]) != `"emergency"` {
					t.Errorf("reason raw=%s", args["reason"])
				}
			},
			respond: func(w http.ResponseWriter) {
				writeUnified(w, `{"stopped":true,"stop_reason":"emergency","latency_ms":12}`, nil,
					map[string]any{"stopped": true, "stop_reason": "emergency", "latency_ms": 12}, false)
			},
			assert: func(t *testing.T, res *tool.ToolResult) {
				m := requireContentJSON(t, res)
				if m["stopped"] != true || m["stop_reason"] != "emergency" {
					t.Errorf("content=%v", m)
				}
			},
		},
		{
			name:        "observe empty input sends empty arguments object",
			tool:        ToolObserve,
			input:       ``,
			runtimeTool: "observe",
			checkArgs: func(t *testing.T, args map[string]json.RawMessage) {
				if len(args) != 0 {
					t.Errorf("observe args=%v, want empty", args)
				}
			},
			respond: func(w http.ResponseWriter) {
				writeUnified(w, `{"observation_id":"obs-1","frame_seq":2}`, []map[string]any{imageBlockJSON(b64, 1280, 720)}, nil, false)
			},
			assert: func(t *testing.T, res *tool.ToolResult) {
				if len(res.Images) != 1 {
					t.Errorf("Images=%d, want 1", len(res.Images))
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
				cb := parseCapturedBody(t, body)
				if cb.Tool != tc.runtimeTool {
					t.Errorf("runtime tool=%q, want %q", cb.Tool, tc.runtimeTool)
				}
				if cb.Source != "claude-go" {
					t.Errorf("source=%q, want claude-go", cb.Source)
				}
				if _, ok := cb.Arguments["session_id"]; ok {
					t.Errorf("session_id forwarded in arguments: %v", cb.Arguments)
				}
				tc.checkArgs(t, cb.Arguments)
				tc.respond(w)
			})
			reg := newTestRegistry(Options{
				RuntimeURL:  fake.server.URL,
				Token:       "tok",
				SessionID:   "sid-1",
				Getenv:      envMap(nil),
				UserHomeDir: func() (string, error) { return t.TempDir(), nil },
			})
			res := callRegistered(t, reg, tc.tool, tc.input)
			reqs := fake.requests()
			if len(reqs) != 1 {
				t.Fatalf("requests=%d, want 1", len(reqs))
			}
			if reqs[0].Path != "/v1/sessions/sid-1/tool" {
				t.Errorf("path=%q", reqs[0].Path)
			}
			if reqs[0].Authorization != "Bearer tok" {
				t.Errorf("Authorization=%q", reqs[0].Authorization)
			}
			tc.assert(t, res)
		})
	}
}

// ───────────────────────────── HTTP error mapping ─────────────────────────────

func TestHTTPErrorMapping(t *testing.T) {
	token := "super-secret-agent-token"

	type tc struct {
		name       string
		status     int
		body       string
		wantCode   string
		wantSubstr []string
		wantStatus float64
	}
	cases := []tc{
		{
			name:       "401 unauthorized redacts token and hints env",
			status:     http.StatusUnauthorized,
			body:       `{"error":{"code":"unauthorized","message":"bad Bearer super-secret-agent-token"}}`,
			wantCode:   "unauthorized",
			wantSubstr: []string{"super-secret-agent-token", "CU_RUNTIME_AGENT_TOKEN", "Bearer [REDACTED]"},
			wantStatus: 401,
		},
		{
			name:       "401 empty body keeps default bearer token wording",
			status:     http.StatusUnauthorized,
			body:       ``,
			wantCode:   "unauthorized",
			wantSubstr: []string{"bearer token", "CU_RUNTIME_AGENT_TOKEN"},
			wantStatus: 401,
		},
		{
			name:       "403 forbidden preserves body code and details",
			status:     http.StatusForbidden,
			body:       `{"error":{"code":"admin_required","message":"admin role required","details":{"role":"agent"}}}`,
			wantCode:   "admin_required",
			wantSubstr: []string{"admin role required", `"role":"agent"`},
			wantStatus: 403,
		},
		{
			name:       "423 session paused",
			status:     http.StatusLocked,
			body:       `{"error":{"code":"session_paused","message":"session paused after denial"}}`,
			wantCode:   "session_paused",
			wantSubstr: []string{"session paused after denial"},
			wantStatus: 423,
		},
		{
			name:       "409 session stopped",
			status:     http.StatusConflict,
			body:       `{"error":{"code":"session_stopped","message":"session is stopped"}}`,
			wantCode:   "session_stopped",
			wantSubstr: []string{"session is stopped"},
			wantStatus: 409,
		},
		{
			name:       "400 bad tool",
			status:     http.StatusBadRequest,
			body:       `{"error":{"code":"bad_tool","message":"unknown tool"}}`,
			wantCode:   "bad_tool",
			wantSubstr: []string{"unknown tool"},
			wantStatus: 400,
		},
		{
			name:       "404 non-JSON body gets default code and snippet",
			status:     http.StatusNotFound,
			body:       `not here`,
			wantCode:   "not_found",
			wantSubstr: []string{"HTTP 404", "not here"},
			wantStatus: 404,
		},
		{
			name:       "500 plain body maps to runtime_internal",
			status:     http.StatusInternalServerError,
			body:       `internal boom`,
			wantCode:   "runtime_internal",
			wantSubstr: []string{"HTTP 500", "internal boom"},
			wantStatus: 500,
		},
		{
			name:       "503 maps to runtime_unavailable",
			status:     http.StatusServiceUnavailable,
			body:       `{"error":{"code":"runtime_unavailable","message":"starting"}}`,
			wantCode:   "runtime_unavailable",
			wantSubstr: []string{"starting"},
			wantStatus: 503,
		},
		{
			name:       "error details scrub embedded bearer and base64",
			status:     http.StatusBadRequest,
			body:       `{"error":{"message":"echo","details":{"auth":"Bearer ` + token + `","blob":"` + strings.Repeat("A", 700) + `"}}}`,
			wantCode:   "bad_request",
			wantSubstr: []string{"Bearer [REDACTED]", "[base64-omitted]"},
			wantStatus: 400,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
				if got := r.Header.Get("Authorization"); got != "Bearer "+token {
					t.Errorf("Authorization=%q, want bearer token", got)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			reg := newTestRegistry(Options{
				RuntimeURL:  fake.server.URL,
				Token:       token,
				SessionID:   "sid-1",
				Getenv:      envMap(nil),
				UserHomeDir: func() (string, error) { return t.TempDir(), nil },
			})
			res := callRegistered(t, reg, ToolObserve, `{}`)
			e := requireError(t, res)
			if e["code"] != tc.wantCode {
				t.Errorf("code=%v, want %s (content=%s)", e["code"], tc.wantCode, res.Content)
			}
			if e["http_status"] != tc.wantStatus {
				t.Errorf("http_status=%v, want %v", e["http_status"], tc.wantStatus)
			}
			for _, sub := range tc.wantSubstr {
				if sub == token {
					if strings.Contains(res.Content, token) {
						t.Errorf("error leaked bearer token: %s", res.Content)
					}
					continue
				}
				if !strings.Contains(res.Content, sub) {
					t.Errorf("content missing %q: %s", sub, res.Content)
				}
			}
			if len(res.Images) != 0 {
				t.Errorf("error result must not carry images, got %d", len(res.Images))
			}
			if len(res.Content) > maxContentBytes {
				t.Errorf("error content too large: %d", len(res.Content))
			}
		})
	}
}

func TestRedirectIsRefusedAndDoesNotLeakToken(t *testing.T) {
	var targetHits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		writeUnified(w, `{"observation_id":"should-not-happen"}`, nil, nil, false)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	defer redirector.Close()

	reg := newTestRegistry(Options{
		RuntimeURL:  redirector.URL,
		Token:       "redirect-secret-token",
		SessionID:   "sid-1",
		Getenv:      envMap(nil),
		UserHomeDir: func() (string, error) { return t.TempDir(), nil },
	})
	res := callRegistered(t, reg, ToolObserve, `{}`)
	e := requireError(t, res)
	if e["code"] != "runtime_redirect" {
		t.Errorf("code=%v, want runtime_redirect (content=%s)", e["code"], res.Content)
	}
	if e["http_status"] != float64(http.StatusFound) {
		t.Errorf("http_status=%v, want 302", e["http_status"])
	}
	if targetHits != 0 {
		t.Errorf("redirect was followed (%d hits); bearer token would have leaked", targetHits)
	}
	if strings.Contains(res.Content, "redirect-secret-token") {
		t.Errorf("redirect error leaked token: %s", res.Content)
	}
}

func TestTransportErrorsAndMalformedResponses(t *testing.T) {
	home := t.TempDir()

	t.Run("runtime unavailable", func(t *testing.T) {
		dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		url := dead.URL
		dead.Close()
		reg := newTestRegistry(Options{
			RuntimeURL:  url,
			Token:       "tok",
			SessionID:   "sid-1",
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return home, nil },
		})
		res := callRegistered(t, reg, ToolObserve, `{}`)
		e := requireError(t, res)
		if e["code"] != "runtime_unavailable" {
			t.Errorf("code=%v, want runtime_unavailable (content=%s)", e["code"], res.Content)
		}
		if !strings.Contains(res.Content, "unavailable") || !strings.Contains(res.Content, "sid-1") {
			t.Errorf("error lacks clarity: %s", res.Content)
		}
	})

	t.Run("timeout maps to runtime_timeout", func(t *testing.T) {
		fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			writeUnified(w, `{}`, nil, nil, false)
		})
		reg := newTestRegistry(Options{
			RuntimeURL:  fake.server.URL,
			Token:       "tok",
			SessionID:   "sid-1",
			Timeout:     40 * time.Millisecond,
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return home, nil },
		})
		res := callRegistered(t, reg, ToolObserve, `{}`)
		e := requireError(t, res)
		if e["code"] != "runtime_timeout" {
			t.Errorf("code=%v, want runtime_timeout (content=%s)", e["code"], res.Content)
		}
	})

	t.Run("cancelled context maps to request_cancelled", func(t *testing.T) {
		fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			<-r.Context().Done()
		})
		reg := newTestRegistry(Options{
			RuntimeURL:  fake.server.URL,
			Token:       "tok",
			SessionID:   "sid-1",
			Getenv:      envMap(nil),
			UserHomeDir: func() (string, error) { return home, nil },
		})
		tl, _ := reg.Get(ToolObserve)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		res, err := tl.Call(ctx, json.RawMessage(`{}`), &tool.ToolContext{})
		if err != nil {
			t.Fatalf("Call returned Go error: %v", err)
		}
		e := requireError(t, res)
		if e["code"] != "request_cancelled" && e["code"] != "runtime_timeout" {
			t.Errorf("code=%v, want request_cancelled (content=%s)", e["code"], res.Content)
		}
	})

	malformed := []struct {
		name     string
		status   int
		body     string
		wantCode string
	}{
		{"empty body", 200, ``, "runtime_bad_response"},
		{"invalid json", 200, `not-json`, "runtime_bad_response"},
		{"content wrong type", 200, `{"content":42,"images":[],"structured":{}}`, "runtime_bad_response"},
		{"images wrong type", 200, `{"content":[],"images":"nope","structured":{}}`, "runtime_bad_response"},
		{"invalid image base64", 200, `{"content":[],"images":[{"media_type":"image/jpeg","data":"!!!not-base64!!!"}],"structured":{}}`, "runtime_bad_response"},
		{"non-image media type", 200, `{"content":[],"images":[{"media_type":"text/plain","data":"aGVsbG8="}],"structured":{}}`, "runtime_bad_response"},
		{"empty image data", 200, `{"content":[],"images":[{"media_type":"image/jpeg","data":""}],"structured":{}}`, "runtime_bad_response"},
		{"too many images", 200, `{"content":[],"images":[{"media_type":"image/jpeg","data":"AQ=="},{"media_type":"image/jpeg","data":"Ag=="},{"media_type":"image/jpeg","data":"Aw=="},{"media_type":"image/jpeg","data":"BA=="},{"media_type":"image/jpeg","data":"BQ=="}],"structured":{}}`, "runtime_bad_response"},
	}
	for _, tc := range malformed {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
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
			if e["code"] != tc.wantCode {
				t.Errorf("code=%v, want %s (content=%s)", e["code"], tc.wantCode, res.Content)
			}
			if len(res.Images) != 0 {
				t.Errorf("malformed image must not be returned: %+v", res.Images)
			}
		})
	}
}

func TestRuntimeErrorObjectWithHTTP200BecomesIsError(t *testing.T) {
	fake := newFakeRuntime(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"error":{"code":"internal","message":"node crashed"}}`))
	})
	reg := newTestRegistry(Options{
		RuntimeURL:  fake.server.URL,
		Token:       "tok",
		SessionID:   "sid-1",
		Getenv:      envMap(nil),
		UserHomeDir: func() (string, error) { return t.TempDir(), nil },
	})
	res := callRegistered(t, reg, ToolObserve, `{}`)
	if !res.IsError {
		t.Fatalf("expected IsError=true for embedded error object, content=%s", res.Content)
	}
	if !strings.Contains(res.Content, "node crashed") || !strings.Contains(res.Content, "internal") {
		t.Errorf("embedded error lost: %s", res.Content)
	}
}
