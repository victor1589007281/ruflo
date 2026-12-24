package k8sshell

import (
	"sort"
	"strings"

	"github.com/anthropic/claude-go/pkg/sandbox"
)

func appendCapped(dst, add []byte, max int64) ([]byte, bool) {
	if max <= 0 {
		return dst, len(add) > 0
	}
	rem := max - int64(len(dst))
	if rem <= 0 {
		return dst, len(add) > 0
	}
	if int64(len(add)) > rem {
		dst = append(dst, add[:rem]...)
		return dst, true
	}
	return append(dst, add...), false
}

func headBytes(b []byte, max int) []byte {
	if max <= 0 || len(b) <= max {
		return b
	}
	return b[:max]
}

func combinedPreview(stdout, stderr []byte, max int) string {
	if max <= 0 {
		return ""
	}
	total := int64(len(stdout) + len(stderr))
	if total <= int64(max) {
		out := make([]byte, 0, int(total))
		out = append(out, stdout...)
		out = append(out, stderr...)
		return string(out)
	}
	// 超限时各给一半额度，尽量保留两侧信息。
	half := max / 2
	return string(headBytes(stdout, half)) + string(headBytes(stderr, max-half))
}

func mapExecFailureKind(raw string, exitCode int) sandbox.FailureKind {
	switch strings.TrimSpace(raw) {
	case "":
		if exitCode == 0 {
			return sandbox.FailureNone
		}
		return sandbox.FailureProcessFailed
	case "process_failed":
		return sandbox.FailureProcessFailed
	case string(sandbox.FailureTimeout), "timeout":
		return sandbox.FailureTimeout
	case string(sandbox.FailureOutputLimit), "output_limit":
		return sandbox.FailureOutputLimit
	case string(sandbox.FailureOOM), "oom":
		return sandbox.FailureOOM
	case string(sandbox.FailurePidsLimit), "pids_limit":
		return sandbox.FailurePidsLimit
	default:
		return sandbox.FailureProcessFailed
	}
}

func envPairs(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}
