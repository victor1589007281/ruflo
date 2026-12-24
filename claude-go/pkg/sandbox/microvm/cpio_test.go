//go:build linux

package microvm

import (
	"bytes"
	"compress/gzip"
	"os"
	"testing"
)

func TestNewcRoundTripAndBuild(t *testing.T) {
	if basePath := os.Getenv("SBX_TEST_BASE_INITRAMFS"); basePath != "" {
		raw, err := os.ReadFile(basePath)
		if err != nil {
			t.Fatal(err)
		}
		initBin, _ := os.ReadFile(os.Getenv("SBX_TEST_INIT_BIN"))
		supBin, _ := os.ReadFile(os.Getenv("SBX_TEST_SUP_BIN"))
		out, err := buildGuestInitramfs(raw, initBin, supBin, "test-token-abc123")
		if err != nil {
			t.Fatal(err)
		}
		if dst := os.Getenv("SBX_TEST_OUT"); dst != "" {
			if err := os.WriteFile(dst, out, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	entries := []cpioEntry{
		{Name: "tmp", Mode: cpioModeDir | 0o1777},
		{Name: "./bin/sh", Mode: cpioModeLink | 0o777, Data: []byte("/bin/busybox")},
		{Name: "run/sbx/token", Mode: cpioModeReg | 0o600, Data: []byte("secret-tok")},
		{Name: "dup", Mode: cpioModeReg | 0o644, Data: []byte("v1")},
		{Name: "dup", Mode: cpioModeReg | 0o644, Data: []byte("v2-longer")},
	}
	var raw bytes.Buffer
	if err := writeNewc(&raw, entries); err != nil {
		t.Fatal(err)
	}
	got, err := readNewc(bytes.NewReader(raw.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("want 4 deduped entries, got %d: %+v", len(got), got)
	}
	if string(got[3].Data) != "v2-longer" {
		t.Fatalf("dedupe failed: %+v", got)
	}
	if got[1].Mode&0o170000 != cpioModeLink || string(got[1].Data) != "/bin/busybox" {
		t.Fatalf("symlink roundtrip failed: %+v", got[1])
	}
	// 校验 gzip 压缩 roundtrip
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	_, _ = gz.Write(raw.Bytes())
	_ = gz.Close()
	dec, err := decodeInitramfs(gzBuf.Bytes())
	if err != nil || len(dec) != 4 {
		t.Fatalf("gzip decode failed: n=%d err=%v", len(dec), err)
	}
}
