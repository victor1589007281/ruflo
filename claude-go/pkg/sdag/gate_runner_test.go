package sdag

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func boolPtr(b bool) *bool { return &b }

func TestGateRunnerCwdExitCodesAndMustPass(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	runner := NewGateRunner()

	results := runner.RunGates(context.Background(), RunGatesRequest{
		Cwd: dir,
		Gates: []GateSpec{
			{ID: "pwd-default", Command: "pwd"},
			{ID: "pwd-override", Command: "pwd", Cwd: sub, MustPass: boolPtr(false)},
			{ID: "fail-7", Command: "echo out; echo err >&2; exit 7", MustPass: boolPtr(false)},
			{ID: "fail-default-must", Command: "exit 3"},
		},
	})
	if len(results) != 4 {
		t.Fatalf("got %d results, want 4", len(results))
	}
	if results[0].GateID != "pwd-default" || !results[0].Passed || results[0].ExitCode != 0 {
		t.Fatalf("unexpected gate 0: %+v", results[0])
	}
	if !results[0].MustPass {
		t.Fatalf("nil MustPass should default to required=true")
	}
	gotPwd := strings.TrimSpace(results[0].StdoutTail)
	wantPwd, _ := filepath.EvalSymlinks(dir)
	if gotPwd != dir && gotPwd != wantPwd {
		t.Fatalf("pwd = %q, want %q", gotPwd, dir)
	}
	if !results[1].Passed || results[1].MustPass {
		t.Fatalf("non-must-pass gate should have MustPass=false and Passed=true: %+v", results[1])
	}
	if results[2].MustPass || results[2].Passed || results[2].ExitCode != 7 {
		t.Fatalf("gate 2 unexpected: %+v", results[2])
	}
	if strings.TrimSpace(results[2].StdoutTail) != "out" || strings.TrimSpace(results[2].StderrTail) != "err" {
		t.Fatalf("gate 2 tails: stdout=%q stderr=%q", results[2].StdoutTail, results[2].StderrTail)
	}
	if !results[3].MustPass || results[3].Passed || results[3].ExitCode != 3 {
		t.Fatalf("gate 3 unexpected: %+v", results[3])
	}
}

func TestGateRunnerTimeoutKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "leaked-child-marker")
	runner := NewGateRunner()

	start := time.Now()
	res := runner.RunGates(context.Background(), RunGatesRequest{
		Cwd: dir,
		Gates: []GateSpec{
			// Spawn background child that would touch marker after 400ms, then sleep.
			{ID: "slow", Command: "(sleep 0.4; touch '" + marker + "') & sleep 30", TimeoutMs: 200},
		},
	})
	elapsed := time.Since(start)
	if len(res) != 1 {
		t.Fatalf("expected 1 result, got %d", len(res))
	}
	r := res[0]
	if r.Passed || r.ExitCode != -1 || r.Error == "" {
		t.Fatalf("expected timeout failure with ExitCode=-1 and Error, got %+v", r)
	}
	if !strings.Contains(r.Error, "timed out") {
		t.Fatalf("expected timeout note in Error, got %q", r.Error)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timeout took %v, want <2s", elapsed)
	}
	time.Sleep(700 * time.Millisecond)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("child process survived process-group kill (marker created)")
	}
}

func TestGateRunnerTailCapAndRedaction(t *testing.T) {
	runner := NewGateRunner()
	res := runner.RunGates(context.Background(), RunGatesRequest{
		Gates: []GateSpec{
			{ID: "big", Command: `for i in $(seq 1 1500); do printf 'abcdefghij'; done; printf 'END_MARKER'`},
			{ID: "secrets", Command: `echo "Authorization: Bearer supersecretbearertoken123 password=hunter2 api_key=sk-live-abcdef token: tok_999 secret=s3cr3t"; echo "Bearer stderrtoken api-token=tokerr" >&2`},
		},
	})
	if len(res) != 2 || !res[0].Passed || !res[1].Passed {
		t.Fatalf("unexpected results: %+v", res)
	}
	if len(res[0].StdoutTail) > 4096 {
		t.Fatalf("StdoutTail length = %d, want <= 4096", len(res[0].StdoutTail))
	}
	if !strings.HasSuffix(res[0].StdoutTail, "END_MARKER") {
		t.Fatalf("StdoutTail should keep the LAST bytes, got ending %q", res[0].StdoutTail[len(res[0].StdoutTail)-30:])
	}
	for _, leaked := range []string{"supersecretbearertoken123", "hunter2", "sk-live-abcdef", "tok_999", "s3cr3t"} {
		if strings.Contains(res[1].StdoutTail, leaked) {
			t.Fatalf("secret %q leaked in StdoutTail: %s", leaked, res[1].StdoutTail)
		}
	}
	for _, leaked := range []string{"stderrtoken", "tokerr"} {
		if strings.Contains(res[1].StderrTail, leaked) {
			t.Fatalf("secret %q leaked in StderrTail: %s", leaked, res[1].StderrTail)
		}
	}
	if !strings.Contains(res[1].StdoutTail, "Bearer <REDACTED>") || !strings.Contains(res[1].StderrTail, "Bearer <REDACTED>") {
		t.Fatalf("expected redaction placeholders, got out=%q err=%q", res[1].StdoutTail, res[1].StderrTail)
	}
}

func TestGateRunnerCancelledContextAndBadCwd(t *testing.T) {
	runner := NewGateRunner()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := runner.RunGates(ctx, RunGatesRequest{
		Gates: []GateSpec{{ID: "g1", Command: "echo hi", MustPass: boolPtr(false)}},
	})
	if len(res) != 1 || res[0].Passed || res[0].ExitCode != -1 || res[0].MustPass {
		t.Fatalf("unexpected cancelled gate result: %+v", res)
	}
	res2 := runner.RunGates(context.Background(), RunGatesRequest{
		Gates: []GateSpec{{ID: "badcwd", Command: "pwd", Cwd: "/nonexistent/sdag/path/xyz", TimeoutMs: 1000}},
	})
	if len(res2) != 1 || res2[0].Passed || res2[0].ExitCode == 0 {
		t.Fatalf("expected failure for nonexistent cwd: %+v", res2[0])
	}
}
