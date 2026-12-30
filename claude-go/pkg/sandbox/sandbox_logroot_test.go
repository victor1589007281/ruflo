package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProcessRunnerLogsOutsideWorkspace(t *testing.T) {
	cwd := t.TempDir()
	logRoot := filepath.Join(t.TempDir(), "sandbox-logs")
	r := &ProcessRunner{}
	res, err := r.Run(context.Background(), CommandSpec{
		Cwd:     cwd,
		LogRoot: logRoot,
		Args:    []string{"sh", "-c", "printf sandbox_ok"},
		Limits:  ResourceLimits{Timeout: 10 * time.Second},
	})
	if err != nil || res.Failed() {
		t.Fatalf("sandbox run failed: res=%+v err=%v", res, err)
	}
	if _, err := os.Stat(filepath.Join(cwd, ".claude-go")); !os.IsNotExist(err) {
		t.Fatalf("沙箱日志不应再在工作区创建 .claude-go 目录: stat err=%v", err)
	}
	out, err := os.ReadFile(filepath.Join(logRoot, res.ID, "stdout.log"))
	if err != nil {
		t.Fatalf("stdout.log 应在指定 LogRoot 下: %v", err)
	}
	if strings.TrimSpace(string(out)) != "sandbox_ok" {
		t.Fatalf("stdout.log 内容不符: %q", string(out))
	}

	// 默认（不传 LogRoot）也不能回退到工作目录下
	cwd2 := t.TempDir()
	res2, err := r.Run(context.Background(), CommandSpec{
		Cwd:    cwd2,
		Args:   []string{"sh", "-c", "true"},
		Limits: ResourceLimits{Timeout: 10 * time.Second},
	})
	if err != nil || res2.Failed() {
		t.Fatalf("second run failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cwd2, ".claude-go")); !os.IsNotExist(err) {
		t.Fatalf("默认日志目录也必须在工作区之外: stat err=%v", err)
	}
}
