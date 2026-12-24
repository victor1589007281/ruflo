//go:build linux

package microvm

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"sort"
	"strings"

	"github.com/anthropic/claude-go/pkg/sandbox"
)

func sha256Hasher() hash.Hash { return sha256.New() }
func hexEncode(b []byte) string { return hex.EncodeToString(b) }

func truncateDetail(s string) string {
	const max = 300
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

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
	if int64(len(stdout)+len(stderr)) <= int64(max) {
		out := make([]byte, 0, len(stdout)+len(stderr))
		out = append(out, stdout...)
		out = append(out, stderr...)
		return string(out)
	}
	half := max / 2
	return string(headBytes(stdout, half)) + string(headBytes(stderr, max-half))
}

func mapExecFailureKind(raw string, exitCode int) sandbox.FailureKind {
	switch strings.TrimSpace(raw) {
	case "":
		if exitCode == 0 {
			return sandbox.FailureNone
		}
		if exitCode == 137 {
			return sandbox.FailureOOM
		}
		return sandbox.FailureProcessFailed
	case "process_failed":
		if exitCode == 137 {
			return sandbox.FailureOOM
		}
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
		if k == "SBX_TOKEN" {
			continue // 绝不把 supervisor 凭证名传给 guest 用户命令
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}

func phaseForState(st string) string {
	switch st {
	case stIdleClean:
		return "IdleClean"
	case stPreparing:
		return "Preparing"
	case stActive:
		return "Active"
	case stCleaning:
		return "CleaningSlot"
	case stRetiring:
		return "Retiring"
	default:
		return "Terminated"
	}
}

func shortSocketPath(dir string, extra map[string]bool) string {
	p := dir + "/qmp.sock"
	if len(p) <= 100 {
		return p
	}
	sp := fmt.Sprintf("/tmp/sbx-mvm-%s.sock", randHex(8))
	if extra != nil {
		extra[sp] = true
	}
	return sp
}

func wrapErr(msg string, err error) error {
	if err == nil {
		return errors.New(msg)
	}
	return fmt.Errorf("%s: %w", msg, err)
}
