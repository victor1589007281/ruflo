package k8sclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestUpdatePodDynamicConflictRetry(t *testing.T) {
	var getCount, putCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			n := atomic.AddInt32(&getCount, 1)
			writeJSON(w, 200, map[string]any{
				"apiVersion": "v1", "kind": "Pod",
				"metadata": map[string]any{"name": "p", "resourceVersion": fmt.Sprintf("rv%d", n)},
				"spec":     map[string]any{"nodeName": "n1"},
			})
		case http.MethodPut:
			n := atomic.AddInt32(&putCount, 1)
			b, _ := io.ReadAll(r.Body)
			var got map[string]any
			if err := json.Unmarshal(b, &got); err != nil {
				t.Errorf("PUT body JSON: %v", err)
			}
			meta := got["metadata"].(map[string]any)
			spec := got["spec"].(map[string]any)
			if n == 1 {
				// 第一次 PUT 时 rv 应为 rv1，返回 409 冲突
				if meta["resourceVersion"] != "rv1" || spec["nodeName"] != "gpu-node" {
					t.Errorf("first PUT body unexpected: rv=%v node=%v", meta["resourceVersion"], spec["nodeName"])
				}
				writeStatus(w, 409, "Conflict", "Operation cannot be fulfilled on pods/dynamic")
				return
			}
			// 第二次 PUT 必须使用第二次 GET 的最新 resourceVersion（rv2），不能被 mutate 篡改为旧值
			if meta["resourceVersion"] != "rv2" {
				t.Errorf("second PUT resourceVersion = %v, want rv2", meta["resourceVersion"])
			}
			writeJSON(w, 200, map[string]any{
				"apiVersion": "v1", "kind": "Pod",
				"metadata": map[string]any{"name": "p", "resourceVersion": "rv3"},
				"spec":     spec,
			})
		}
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, "")

	mutateCalls := 0
	pod, err := c.UpdatePodDynamic(context.Background(), "ns", "p", func(raw map[string]any) error {
		mutateCalls++
		raw["spec"].(map[string]any)["nodeName"] = "gpu-node"
		raw["metadata"].(map[string]any)["resourceVersion"] = "stale-rv" // 应被客户端覆盖为最新 GET rv
		return nil
	})
	if err != nil {
		t.Fatalf("UpdatePodDynamic: %v", err)
	}
	if getCount != 2 || putCount != 2 || mutateCalls != 2 {
		t.Fatalf("counts get=%d put=%d mutate=%d, want 2/2/2", getCount, putCount, mutateCalls)
	}
	if pod.Metadata.ResourceVersion != "rv3" {
		t.Fatalf("unexpected returned pod rv: %+v", pod.Metadata)
	}
}

func TestUpdatePodDynamicNoRetryOn403And422AndMutateError(t *testing.T) {
	for _, code := range []int{403, 422} {
		t.Run(fmt.Sprintf("status-%d", code), func(t *testing.T) {
			var puts int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					atomic.AddInt32(&puts, 1)
					writeStatus(w, code, http.StatusText(code), "rejected")
					return
				}
				writeJSON(w, 200, map[string]any{"metadata": map[string]any{"resourceVersion": "rv1"}})
			}))
			defer srv.Close()
			c := newTestClient(t, srv.URL, "")
			_, err := c.UpdatePodDynamic(context.Background(), "ns", "p", func(raw map[string]any) error { return nil })
			var se *StatusError
			if !errors.As(err, &se) || se.Code != code {
				t.Fatalf("want StatusError %d, got %v", code, err)
			}
			if puts != 1 {
				t.Fatalf("PUT count = %d, want exactly 1 (no retry)", puts)
			}
		})
	}

	t.Run("mutate-error-no-put", func(t *testing.T) {
		var puts int32
		sentinel := errors.New("mutate aborted")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut {
				atomic.AddInt32(&puts, 1)
			}
			writeJSON(w, 200, map[string]any{"metadata": map[string]any{"resourceVersion": "rv1"}})
		}))
		defer srv.Close()
		c := newTestClient(t, srv.URL, "")
		_, err := c.UpdatePodDynamic(context.Background(), "ns", "p", func(raw map[string]any) error {
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("want sentinel error, got %v", err)
		}
		if puts != 0 {
			t.Fatalf("PUT count = %d, want 0 when mutate returns error", puts)
		}
	})

	t.Run("persistent-409-capped-at-3", func(t *testing.T) {
		var puts int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut {
				atomic.AddInt32(&puts, 1)
				writeStatus(w, 409, "Conflict", "still conflicting")
				return
			}
			writeJSON(w, 200, map[string]any{"metadata": map[string]any{"resourceVersion": "rv1"}})
		}))
		defer srv.Close()
		c := newTestClient(t, srv.URL, "")
		_, err := c.UpdatePodDynamic(context.Background(), "ns", "p", func(raw map[string]any) error { return nil })
		var se *StatusError
		if !errors.As(err, &se) || se.Code != 409 {
			t.Fatalf("want last 409 StatusError, got %v", err)
		}
		if puts != 3 {
			t.Fatalf("PUT count = %d, want max 3 attempts", puts)
		}
	})
}

func TestListPodsPaginationAndAllNamespaces(t *testing.T) {
	var calls int32
	var gotQueries []map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		qm := map[string]string{}
		for k := range r.URL.Query() {
			qm[k] = r.URL.Query().Get(k)
		}
		gotQueries = append(gotQueries, qm)
		if r.URL.Path == "/api/v1/pods" {
			writeJSON(w, 200, PodList{Items: []Pod{{Metadata: ObjectMeta{Name: "all-ns-p"}}}})
			return
		}
		if r.URL.Path != "/api/v1/namespaces/sandbox/pods" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		switch n {
		case 1:
			writeJSON(w, 200, PodList{
				Metadata: ListMeta{ResourceVersion: "100", Continue: "tok page/2"},
				Items:    []Pod{{Metadata: ObjectMeta{Name: "p1"}}, {Metadata: ObjectMeta{Name: "p2"}}},
			})
		case 2:
			writeJSON(w, 200, PodList{
				Metadata: ListMeta{ResourceVersion: "100"},
				Items:    []Pod{{Metadata: ObjectMeta{Name: "p3"}}},
			})
		default:
			t.Errorf("unexpected extra ListPods page request %d", n)
		}
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, "")

	sel := "claude-go.sandbox=true, app in (a,b)"
	pl, err := c.ListPods(context.Background(), "sandbox", sel, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(pl.Items) != 3 || pl.Items[2].Metadata.Name != "p3" {
		t.Fatalf("ListPods items = %d, want all 3 across pages", len(pl.Items))
	}
	if gotQueries[0]["limit"] != "2" || gotQueries[0]["labelSelector"] != sel || gotQueries[0]["continue"] != "" {
		t.Fatalf("page 1 query wrong: %v", gotQueries[0])
	}
	if gotQueries[1]["continue"] != "tok page/2" || gotQueries[1]["limit"] != "2" {
		t.Fatalf("page 2 query wrong: %v", gotQueries[1])
	}

	all, err := c.ListPods(context.Background(), "", "", 0)
	if err != nil || len(all.Items) != 1 || all.Items[0].Metadata.Name != "all-ns-p" {
		t.Fatalf("all-namespace ListPods = %+v err=%v", all, err)
	}
}

func TestWatchPodsStreamBookmarkEOFErrorAndCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("watch") != "true" || q.Get("allowWatchBookmarks") != "true" || q.Get("resourceVersion") != "50" || q.Get("labelSelector") != "app=a" {
			t.Errorf("watch query wrong: %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		fl, _ := w.(http.Flusher)
		lines := []string{
			`{"type":"ADDED","object":{"metadata":{"name":"p1","resourceVersion":"51"},"spec":{"containers":[]}}}`,
			`{"type":"MODIFIED","object":{"metadata":{"name":"p1","resourceVersion":"52"},"spec":{"containers":[]}}}`,
			`{"type":"BOOKMARK","object":{"metadata":{"resourceVersion":"53"}}}`,
			`{"type":"DELETED","object":{"metadata":{"name":"p1","resourceVersion":"54"}}}`,
		}
		for _, l := range lines {
			fmt.Fprintln(w, l)
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, "")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, err := c.WatchPods(ctx, "ns", "app=a", "50")
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()

	wantTypes := []string{"ADDED", "MODIFIED", "BOOKMARK", "DELETED"}
	for i, wt := range wantTypes {
		et, p, err := ws.Next()
		if err != nil || et != wt {
			t.Fatalf("event %d = (%q, %v), want (%q, nil)", i, et, err, wt)
		}
		if wt == "BOOKMARK" {
			if p == nil || p.Metadata.ResourceVersion != "53" {
				t.Fatalf("BOOKMARK pod = %+v", p)
			}
		} else if p == nil || p.Metadata.Name != "p1" {
			t.Fatalf("event pod = %+v", p)
		}
	}
	_, _, err = ws.Next()
	if !errors.Is(err, io.EOF) {
		t.Fatalf("after stream end want io.EOF, got %v", err)
	}
	if err := ws.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := ws.Close(); err != nil {
		t.Fatalf("idempotent Close: %v", err)
	}

	// ERROR 事件（410 Gone）返回 *StatusError
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `{"type":"ERROR","object":{"kind":"Status","code":410,"reason":"Gone","message":"too old resource version"}}`)
	}))
	defer errSrv.Close()
	ec := newTestClient(t, errSrv.URL, "")
	ews, err := ec.WatchPods(context.Background(), "ns", "", "1")
	if err != nil {
		t.Fatal(err)
	}
	defer ews.Close()
	_, _, err = ews.Next()
	var se *StatusError
	if !errors.As(err, &se) || se.Code != 410 || se.Reason != "Gone" {
		t.Fatalf("ERROR event should yield 410 StatusError, got %v", err)
	}

	// ctx 取消时 Next 及时返回 ctx.Err()
	blockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer blockSrv.Close()
	bc := newTestClient(t, blockSrv.URL, "")
	bctx, bcancel := context.WithCancel(context.Background())
	bws, err := bc.WatchPods(bctx, "ns", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer bws.Close()
	go func() {
		time.Sleep(50 * time.Millisecond)
		bcancel()
	}()
	done := make(chan error, 1)
	go func() {
		_, _, err := bws.Next()
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled after cancel, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WatchPods.Next did not unblock promptly on ctx cancel")
	}
}

func TestPodLogDryRunEventsVersionSSARAndEscaping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/log"):
			if r.URL.Query().Get("tailLines") == "17" {
				if r.URL.Query().Get("container") != "main c" {
					t.Errorf("PodLog container query = %s", r.URL.RawQuery)
				}
				fmt.Fprint(w, "log body content")
				return
			}
			fmt.Fprint(w, "line1\nline2\n")
		case strings.HasSuffix(r.URL.Path, "/pods") && r.Method == http.MethodPost:
			if r.URL.Query().Get("dryRun") != "All" {
				// CreatePod（非 dry run）允许无 dryRun
				if strings.Contains(r.URL.RawQuery, "dryRun") {
					t.Errorf("unexpected dryRun query: %s", r.URL.RawQuery)
				}
			}
			writeJSON(w, 200, Pod{Metadata: ObjectMeta{Name: "created"}})
		case strings.HasSuffix(r.URL.Path, "/events"):
			if r.URL.Query().Get("fieldSelector") != "involvedObject.name=my pod" {
				t.Errorf("events fieldSelector = %q (raw %s)", r.URL.Query().Get("fieldSelector"), r.URL.RawQuery)
			}
			writeJSON(w, 200, EventList{Items: nil})
		case r.URL.Path == "/version":
			writeJSON(w, 200, map[string]string{"gitVersion": "v1.34.0", "gitCommit": "abc123"})
		case r.URL.Path == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			spec := req["spec"].(map[string]any)["resourceAttributes"].(map[string]any)
			if spec["verb"] != "put" || spec["resource"] != "pods" || spec["subresource"] != "dynamic" {
				t.Errorf("SSAR resourceAttributes = %v", spec)
			}
			writeJSON(w, 201, map[string]any{"status": map[string]any{"allowed": true, "reason": "RBAC allowed"}})
		case r.URL.Path == "/api/v1/nodes":
			writeJSON(w, 200, map[string]any{"items": []map[string]any{
				{"metadata": map[string]any{"name": "n1"}, "status": map[string]any{"declaredFeatures": []string{"DynamicContainers"}}},
			}})
		case strings.HasPrefix(r.URL.Path, "/apis/networking.k8s.io/v1/namespaces/ns/networkpolicies"):
			b, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(b), `"ingress":[]`) {
				t.Errorf("CreateNetworkPolicyRaw body missing explicit ingress:[]: %s", string(b))
			}
			writeJSON(w, 201, map[string]any{"metadata": map[string]any{"name": "np1"}})
		case r.Method == http.MethodGet && strings.Contains(r.URL.EscapedPath(), "%20"):
			// 验证 namespace/name path escape（服务端 URL.EscapedPath 保留 %20）
			writeJSON(w, 200, Pod{Metadata: ObjectMeta{Name: "esc"}})
		default:
			writeStatus(w, 404, "NotFound", "unexpected "+r.URL.Path)
		}
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, "")

	tl := int64(17)
	s, err := c.PodLog(context.Background(), "ns", "log-stream", "main c", &tl)
	if err != nil || s != "log body content" {
		t.Fatalf("PodLog = %q err=%v", s, err)
	}
	rc, err := c.PodLogStream(context.Background(), "ns", "log-stream", "")
	if err != nil {
		t.Fatal(err)
	}
	lr, _ := io.ReadAll(rc)
	rc.Close()
	if string(lr) != "line1\nline2\n" {
		t.Fatalf("PodLogStream body = %q", string(lr))
	}

	// PodLogStream 非 2xx 返回 StatusError 而不是把错误体当日志流
	errLogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeStatus(w, 403, "Forbidden", "no log permission")
	}))
	defer errLogSrv.Close()
	_, err = newTestClient(t, errLogSrv.URL, "").PodLogStream(context.Background(), "ns", "p", "c")
	var se *StatusError
	if !errors.As(err, &se) || se.Code != 403 {
		t.Fatalf("PodLogStream 403 = %v", err)
	}

	if _, err := c.CreatePodDryRun(context.Background(), "ns", &Pod{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreatePod(context.Background(), "ns", &Pod{}); err != nil {
		t.Fatal(err)
	}
	ev, err := c.ListPodEvents(context.Background(), "ns", "my pod")
	if err != nil || ev == nil || len(ev) != 0 {
		t.Fatalf("ListPodEvents empty = %v err=%v", ev, err)
	}
	gv, gc, err := c.ServerVersion(context.Background())
	if err != nil || gv != "v1.34.0" || gc != "abc123" {
		t.Fatalf("ServerVersion = %s %s %v", gv, gc, err)
	}
	allowed, reason, err := c.SelfSubjectAccess(context.Background(), "put", "", "pods", "dynamic", "ns")
	if err != nil || !allowed || reason != "RBAC allowed" {
		t.Fatalf("SelfSubjectAccess = %v %q %v", allowed, reason, err)
	}
	nodes, err := c.ListNodes(context.Background(), "")
	if err != nil || len(nodes.Items) != 1 {
		t.Fatalf("ListNodes = %+v %v", nodes, err)
	}
	if _, err := c.CreateNetworkPolicyRaw(context.Background(), "ns", map[string]any{
		"apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",
		"metadata": map[string]any{"name": "np1"},
		"spec":     map[string]any{"podSelector": map[string]any{}, "ingress": []any{}, "policyTypes": []string{"Ingress"}},
	}); err != nil {
		t.Fatalf("CreateNetworkPolicyRaw: %v", err)
	}

	// path escape 检查：namespace "a b" 在 RawPath 中为 a%20b
	escSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.EscapedPath(), "a%20b") || !strings.Contains(r.URL.EscapedPath(), "p%2Fq") {
			t.Errorf("escaped path = %s", r.URL.EscapedPath())
		}
		writeJSON(w, 200, Pod{})
	}))
	defer escSrv.Close()
	_, err = newTestClient(t, escSrv.URL, "").GetPod(context.Background(), "a b", "p/q")
	if err != nil {
		t.Fatalf("GetPod escaped: %v", err)
	}
}

func TestTokenNeverLeaksInErrors(t *testing.T) {
	const secret = "tok-supersecret-9f8e7d6c5b"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeStatus(w, 403, "Forbidden", "user cannot create pods")
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL, secret)
	_, err := c.CreatePod(context.Background(), "ns", &Pod{})
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked token or was nil: %v", err)
	}

	// 传输层错误（TLS 握手失败/拒绝连接）也不含 token
	c2 := newTestClient(t, "https://127.0.0.1:1", secret)
	_, _, err = c2.ServerVersion(context.Background())
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("transport error leaked token or was nil: %v", err)
	}

	// 无效 kubeconfig base64 不泄露原始串
	dir := t.TempDir()
	badKC := []byte("current-context: c\nclusters:\n- name: c\n  cluster:\n    server: https://example.invalid\n    certificate-authority-data: '" + secret + "!!'\ncontexts:\n- name: c\n  context:\n    cluster: c\n")
	p := dir + "/kc.yaml"
	if err := writeFile(p, badKC); err != nil {
		t.Fatal(err)
	}
	_, err = New(Config{Kubeconfig: p})
	if err != nil && strings.Contains(err.Error(), secret) {
		t.Fatalf("kubeconfig error leaked raw CA data: %v", err)
	}
}

func writeFile(p string, b []byte) error {
	return os.WriteFile(p, b, 0o600)
}
