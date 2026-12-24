package k8sclient

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v2"
)

func newTestClient(t *testing.T, srvURL, token string) *Client {
	t.Helper()
	c, err := New(Config{Server: srvURL, Token: token, InsecureSkipTLSVerify: true, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func writeStatus(w http.ResponseWriter, code int, reason, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"kind": "Status", "apiVersion": "v1", "status": "Failure",
		"reason": reason, "message": msg, "code": code,
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func TestBearerAndDefaults(t *testing.T) {
	const token = "test-bearer-token-abc"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("bad Authorization header: %q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("User-Agent") != "claude-go-sandbox/2.0" {
			t.Errorf("bad User-Agent: %q", r.Header.Get("User-Agent"))
		}
		if r.URL.Path != "/api/v1/namespaces/default/pods/p1" {
			t.Errorf("bad path: %s", r.URL.Path)
		}
		writeJSON(w, 200, Pod{Metadata: ObjectMeta{Name: "p1", Namespace: "default"}})
	}))
	defer srv.Close()

	c, err := New(Config{Server: srv.URL, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	if c.Namespace() != "default" {
		t.Fatalf("Namespace() = %q, want default", c.Namespace())
	}
	p, err := c.GetPod(context.Background(), "", "p1")
	if err != nil || p.Metadata.Name != "p1" {
		t.Fatalf("GetPod = %v, %v", p, err)
	}
}

func TestKubeconfigResolutionAndMTLS(t *testing.T) {
	caPEM, caKey, caPool := genCA(t)
	certPEM, keyPEM := issueCert(t, caPEM, caKey, true)
	serverCertPEM, serverKeyPEM := issueCert(t, caPEM, caKey, false)
	serverKP := mustKeyPair(t, serverCertPEM, serverKeyPEM)

	newTLSHandlerSrv := func(checkNamespace string) *httptest.Server {
		s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
				t.Error("server did not receive client certificate")
			}
			if r.Header.Get("Authorization") != "" {
				t.Errorf("unexpected Authorization header with mTLS")
			}
			wantPath := "/api/v1/namespaces/" + checkNamespace + "/pods/mp"
			if r.URL.Path != wantPath {
				t.Errorf("path = %s, want %s", r.URL.Path, wantPath)
			}
			writeJSON(w, 200, Pod{Metadata: ObjectMeta{Name: "mp"}})
		}))
		s.TLS = &tls.Config{
			Certificates: []tls.Certificate{serverKP},
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    caPool,
		}
		s.StartTLS()
		t.Cleanup(s.Close)
		return s
	}

	srvKc := newTLSHandlerSrv("kc-ns")
	srvOverride := newTLSHandlerSrv("override-ns")

	dir := t.TempDir()
	for name, data := range map[string][]byte{
		"ca.pem":     caPEM,
		"client.crt": certPEM,
		"client.key": keyPEM,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "token.txt"), []byte("  file-token-123 \n"), 0o600); err != nil {
		t.Fatal(err)
	}

	kc := map[string]any{
		"apiVersion":      "v1",
		"kind":            "Config",
		"current-context": "ctx-token",
		"clusters": []map[string]any{
			{"name": "c1", "cluster": map[string]any{
				"server":                     srvKc.URL,
				"certificate-authority-data": base64.StdEncoding.EncodeToString(caPEM),
			}},
		},
		"contexts": []map[string]any{
			{"name": "ctx-mtls", "context": map[string]any{"cluster": "c1", "user": "u-cert", "namespace": "kc-ns"}},
			{"name": "ctx-token", "context": map[string]any{"cluster": "c1", "user": "u-tok", "namespace": "other-ns"}},
		},
		"users": []map[string]any{
			{"name": "u-cert", "user": map[string]any{
				"client-certificate": "client.crt",
				"client-key":         "client.key",
			}},
			{"name": "u-tok", "user": map[string]any{
				"tokenFile": "token.txt",
			}},
		},
	}

	// 1) 指定 Context=ctx-mtls：相对路径 client cert/key 加载 + kubeconfig context namespace
	kcFile := writeKC(t, filepath.Join(dir, "kc1.yaml"), kc)
	cFileCert, err := New(Config{Kubeconfig: kcFile, Context: "ctx-mtls"})
	if err != nil {
		t.Fatalf("New file cert kubeconfig: %v", err)
	}
	if cFileCert.Namespace() != "kc-ns" {
		t.Fatalf("Namespace from kubeconfig context = %q, want kc-ns", cFileCert.Namespace())
	}
	if _, err := cFileCert.GetPod(context.Background(), "", "mp"); err != nil {
		t.Fatalf("mTLS GetPod (file refs): %v", err)
	}

	// 2) client-certificate-data / client-key-data base64 + 显式 cfg.Namespace 覆盖
	kcData := map[string]any{
		"current-context": "ctx-cert",
		"clusters": []any{map[string]any{"name": "c1", "cluster": map[string]any{
			"server": srvOverride.URL, "certificate-authority-data": base64.StdEncoding.EncodeToString(caPEM),
		}}},
		"contexts": []any{map[string]any{"name": "ctx-cert", "context": map[string]any{
			"cluster": "c1", "user": "u1", "namespace": "kc-ns",
		}}},
		"users": []any{map[string]any{"name": "u1", "user": map[string]any{
			"client-certificate-data": base64.StdEncoding.EncodeToString(certPEM),
			"client-key-data":         base64.StdEncoding.EncodeToString(keyPEM),
		}}},
	}
	p3 := writeKC(t, filepath.Join(dir, "kc-data.yaml"), kcData)
	c3, err := New(Config{Kubeconfig: p3, Namespace: "override-ns"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c3.GetPod(context.Background(), "", "mp"); err != nil {
		t.Fatalf("mTLS GetPod (data refs): %v", err)
	}

	// 3) current-context=ctx-token：tokenFile 相对路径读取 + TrimSpace + context namespace other-ns
	tokSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer file-token-123" {
			t.Errorf("tokenFile token header mismatch")
		}
		if r.URL.Path != "/api/v1/namespaces/other-ns/pods/x" {
			t.Errorf("path = %s", r.URL.Path)
		}
		writeJSON(w, 200, Pod{Metadata: ObjectMeta{Name: "x"}})
	}))
	defer tokSrv.Close()
	kcTok := map[string]any{}
	for k, v := range kc {
		kcTok[k] = v
	}
	kcTok["clusters"] = []any{map[string]any{"name": "c1", "cluster": map[string]any{"server": tokSrv.URL}}}
	pTok := writeKC(t, filepath.Join(dir, "kc-tok.yaml"), kcTok)
	cTok, err := New(Config{Kubeconfig: pTok})
	if err != nil {
		t.Fatal(err)
	}
	if cTok.Namespace() != "other-ns" {
		t.Fatalf("token context namespace = %q, want other-ns", cTok.Namespace())
	}
	if _, err := cTok.GetPod(context.Background(), "", "x"); err != nil {
		t.Fatalf("tokenFile GetPod: %v", err)
	}

	// 4) KUBECONFIG 环境变量多路径（第一个不存在，取第二个存在的）
	t.Setenv("KUBECONFIG", filepath.Join(dir, "nope")+":"+p3)
	cEnv, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if cEnv.Namespace() != "kc-ns" {
		t.Fatalf("KUBECONFIG env Namespace = %q", cEnv.Namespace())
	}

	// 5) context 不存在返回明确错误；不泄露 token
	_, err = New(Config{Kubeconfig: p3, Context: "missing-ctx"})
	if err == nil || !strings.Contains(err.Error(), "missing-ctx") {
		t.Fatalf("expected missing context error, got %v", err)
	}

	// 6) context 无 namespace 时默认 default
	kcNoNS := map[string]any{
		"current-context": "n",
		"clusters":        []any{map[string]any{"name": "c", "cluster": map[string]any{"server": srvKc.URL}}},
		"contexts":        []any{map[string]any{"name": "n", "context": map[string]any{"cluster": "c"}}},
	}
	c5, err := New(Config{Kubeconfig: writeKC(t, filepath.Join(dir, "kc5.yaml"), kcNoNS)})
	if err != nil || c5.Namespace() != "default" {
		t.Fatalf("default namespace fallback = %q err=%v", c5.Namespace(), err)
	}
}

func writeKC(t *testing.T, path string, m map[string]any) string {
	t.Helper()
	b, err := yaml.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func genCA(t *testing.T) ([]byte, *ecdsa.PrivateKey, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pemBytes)
	return pemBytes, key, pool
}

func issueCert(t *testing.T, caPEM []byte, caKey *ecdsa.PrivateKey, isClient bool) ([]byte, []byte) {
	t.Helper()
	caBlock, _ := pem.Decode(caPEM)
	caCert, err := x509.ParseCertificate(caBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "test-leaf"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	if isClient {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	} else {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		tmpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
		tmpl.DNSNames = []string{"localhost"}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
}

func mustKeyPair(t *testing.T, certPEM, keyPEM []byte) tls.Certificate {
	t.Helper()
	p, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDeleteIdempotentAndStatusError422(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path+"?"+r.URL.RawQuery)
		switch r.URL.Path {
		case "/api/v1/namespaces/ns/pods/missing":
			writeStatus(w, 404, "NotFound", `pods "missing" not found`)
		case "/api/v1/namespaces/ns/pods/forbidden":
			writeStatus(w, 403, "Forbidden", "forbidden by RBAC")
		case "/api/v1/namespaces/ns/pods/bad":
			writeStatus(w, 422, "Invalid", "Pod \"bad\" is invalid: spec.containers[0].name: Required value")
		case "/apis/batch/v1/namespaces/ns/jobs/missing-job":
			b, _ := io.ReadAll(r.Body)
			var body map[string]any
			if err := json.Unmarshal(b, &body); err != nil {
				t.Errorf("DeleteJob body not JSON: %v (%q)", err, string(b))
			}
			if body["propagationPolicy"] != "Foreground" || r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("DeleteJob options = %v ct=%s", body, r.Header.Get("Content-Type"))
			}
			if r.URL.Query().Get("gracePeriodSeconds") != "5" {
				t.Errorf("DeleteJob gracePeriodSeconds query missing")
			}
			writeStatus(w, 404, "NotFound", "job not found")
		case "/apis/networking.k8s.io/v1/namespaces/ns/networkpolicies/missing-np":
			writeStatus(w, 404, "NotFound", "np not found")
		default:
			w.WriteHeader(200)
		}
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, "")

	grace := int64(5)
	if err := c.DeletePod(context.Background(), "ns", "missing", &grace); err != nil {
		t.Fatalf("DeletePod 404 must be nil: %v", err)
	}
	if !strings.Contains(paths[0], "gracePeriodSeconds=5") {
		t.Fatalf("gracePeriodSeconds missing in %s", paths[0])
	}
	err := c.DeletePod(context.Background(), "ns", "forbidden", nil)
	var se *StatusError
	if !errors.As(err, &se) || se.Code != 403 || se.Reason != "Forbidden" {
		t.Fatalf("DeletePod 403 got %v", err)
	}
	_, err = c.GetPod(context.Background(), "ns", "bad")
	if !errors.As(err, &se) || se.Code != 422 || se.Reason != "Invalid" || !strings.Contains(se.Message, "Required value") {
		t.Fatalf("422 StatusError fields wrong: %#v (err=%v)", se, err)
	}

	if err := c.DeleteJob(context.Background(), "ns", "missing-job", &grace); err != nil {
		t.Fatalf("DeleteJob 404 must be nil: %v", err)
	}
	if err := c.DeleteNetworkPolicy(context.Background(), "ns", "missing-np"); err != nil {
		t.Fatalf("DeleteNetworkPolicy 404 must be nil: %v", err)
	}
}
