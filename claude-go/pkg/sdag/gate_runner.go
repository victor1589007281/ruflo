package sdag

import (
	"context"
	"errors"
	"os/exec"
	"regexp"
	"strconv"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	defaultGateTimeoutMs = 120000
	gateTailMaxBytes     = 4096
	// Capture slightly more than the returned tail so a secret straddling the
	// 4KB cut is still matched by redaction before the final tail slice.
	gateTailCaptureBytes = gateTailMaxBytes + 1024
)

var (
	gateBearerRe = regexp.MustCompile(`(?i)Bearer\s+\S+`)
	gateSecretRe = regexp.MustCompile(`(?i)(password|token|api[_-]?key|secret)(\s*[=:]\s*)\S+`)
)

func redactGateOutput(s string) string {
	s = gateBearerRe.ReplaceAllString(s, "Bearer <REDACTED>")
	return gateSecretRe.ReplaceAllString(s, "${1}${2}<REDACTED>")
}

// tailWriter is a goroutine-safe io.Writer retaining only the last max bytes.
type tailWriter struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	w.buf = append(w.buf, p...)
	if len(w.buf) > w.max {
		drop := len(w.buf) - w.max
		// Avoid retaining huge backing arrays after a large burst.
		if cap(w.buf) > 4*w.max {
			nb := make([]byte, w.max)
			copy(nb, w.buf[drop:])
			w.buf = nb
		} else {
			w.buf = w.buf[drop:]
		}
	}
	return n, nil
}

func (w *tailWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.buf)
}

func lastUTF8Bytes(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	start := len(s) - max
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

type shellGateRunner struct {
	bashPath string
}

// NewGateRunner returns a GateRunner executing pre-declared gate commands via
// bash -c (falling back to sh -c when bash is absent).
func NewGateRunner() GateRunner {
	bash, _ := exec.LookPath("bash")
	if bash == "" {
		bash, _ = exec.LookPath("sh")
	}
	return &shellGateRunner{bashPath: bash}
}

func (r *shellGateRunner) RunGates(ctx context.Context, req RunGatesRequest) []GateResult {
	out := make([]GateResult, 0, len(req.Gates))
	for _, g := range req.Gates {
		out = append(out, r.runOne(ctx, req.Cwd, g))
	}
	return out
}

func (r *shellGateRunner) runOne(ctx context.Context, defaultCwd string, g GateSpec) GateResult {
	start := time.Now()
	cwd := g.Cwd
	if cwd == "" {
		cwd = defaultCwd
	}
	res := GateResult{
		GateID:   g.ID,
		Command:  g.Command,
		Cwd:      cwd,
		MustPass: g.Required(),
		ExitCode: -1,
	}
	defer func() {
		res.DurationMs = time.Since(start).Milliseconds()
	}()

	timeoutMs := g.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = defaultGateTimeoutMs
	}

	cctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()
	if err := cctx.Err(); err != nil {
		res.Error = err.Error()
		return res
	}

	shell := r.bashPath
	if shell == "" {
		if b, err := exec.LookPath("bash"); err == nil {
			shell = b
		} else if sh, err := exec.LookPath("sh"); err == nil {
			shell = sh
		} else {
			res.Error = "no shell (bash or sh) available"
			return res
		}
	}

	cmd := exec.CommandContext(cctx, shell, "-c", g.Command)
	cmd.Dir = cwd
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Override CommandContext's default single-process Kill so the whole
	// process group (subshells, sleep children, builds) dies immediately.
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 2 * time.Second

	stdout := &tailWriter{max: gateTailCaptureBytes}
	stderr := &tailWriter{max: gateTailCaptureBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	res.StdoutTail = lastUTF8Bytes(redactGateOutput(stdout.String()), gateTailMaxBytes)
	res.StderrTail = lastUTF8Bytes(redactGateOutput(stderr.String()), gateTailMaxBytes)
	res.DurationMs = time.Since(start).Milliseconds()

	if err == nil && cctx.Err() == nil {
		res.Passed = true
		res.ExitCode = 0
		return res
	}

	res.Passed = false
	if errors.Is(cctx.Err(), context.DeadlineExceeded) {
		res.Error = "gate timed out after " + strconv.FormatInt(timeoutMs, 10) + "ms"
		res.ExitCode = -1
		return res
	}
	if errors.Is(cctx.Err(), context.Canceled) {
		res.Error = cctx.Err().Error()
		res.ExitCode = -1
		return res
	}

	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code := ee.ExitCode()
		// Signal-killed processes have ExitCode() == -1; keep -1.
		res.ExitCode = code
		if code == 0 {
			res.ExitCode = -1
		}
		// Ordinary non-zero exit is not an infrastructure Error.
		return res
	}
	res.ExitCode = -1
	if err != nil {
		res.Error = err.Error()
	}
	return res
}
