//go:build linux

package microvm

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func startFakeQMPServer(t *testing.T, sock string) {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = conn.Write([]byte("{\"QMP\":{\"version\":{\"qemu\":{\"major\":10,\"minor\":2}}},\"capabilities\":[]}}\n"))
				br := bufio.NewReader(conn)
				for {
					line, err := br.ReadBytes('\n')
					if err != nil {
						return
					}
					var req map[string]any
					if json.Unmarshal(line, &req) != nil {
						continue
					}
					cmd, _ := req["execute"].(string)
					switch cmd {
					case "qmp_capabilities":
						_, _ = conn.Write([]byte("{\"return\":{}}\n"))
					case "stop":
						_, _ = conn.Write([]byte("{\"event\":\"STOP\"}\n{\"return\":{}}\n"))
					case "cont":
						_, _ = conn.Write([]byte("{\"event\":\"RESUME\"}\n{\"return\":{}}\n"))
					case "human-monitor-command":
						args, _ := req["arguments"].(map[string]any)
						cl, _ := args["command-line"].(string)
						if strings.HasPrefix(cl, "loadvm ") {
							_, _ = conn.Write([]byte("{\"return\":\"\"}\n"))
						} else {
							_, _ = conn.Write([]byte("{\"error\":{\"class\":\"GenericError\",\"desc\":\"bad command\"}}\n"))
						}
					default:
						_, _ = fmt.Fprintf(conn, "{\"error\":{\"class\":\"CommandNotFound\",\"desc\":\"unknown %s\"}}\n", cmd)
					}
				}
			}(c)
		}
	}()
}

func TestQMPClientParseEventsAndErrors(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "qmp.sock")
	startFakeQMPServer(t, sock)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q, err := dialQMP(ctx, sock)
	if err != nil {
		t.Fatalf("dialQMP: %v", err)
	}
	defer q.Close()

	if _, err := q.Exec(ctx, "stop", nil); err != nil {
		t.Fatalf("stop failed (must skip async STOP event): %v", err)
	}
	if err := q.humanMon(ctx, "loadvm sbx-clean-v1"); err != nil {
		t.Fatalf("loadvm failed: %v", err)
	}
	// 非致命 QMP error 帧不应毒化连接
	if _, err := q.Exec(ctx, "bogus", nil); err == nil || !strings.Contains(err.Error(), "CommandNotFound") {
		t.Fatalf("expected CommandNotFound error, got %v", err)
	}
	if _, err := q.Exec(ctx, "cont", nil); err != nil {
		t.Fatalf("cont after error failed: %v", err)
	}
	// 调用方 ctx 已取消时立即失败
	cctx, ccancel := context.WithCancel(ctx)
	ccancel()
	if _, err := q.Exec(cctx, "stop", nil); err == nil {
		t.Fatalf("expected error for canceled ctx")
	}
}

func TestQMPDialRespectsCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	t0 := time.Now()
	_, err := dialQMP(ctx, filepath.Join(t.TempDir(), "nonexistent.sock"))
	if err == nil || time.Since(t0) > 2*time.Second {
		t.Fatalf("expected fast timeout error, got err=%v elapsed=%v", err, time.Since(t0))
	}
}
