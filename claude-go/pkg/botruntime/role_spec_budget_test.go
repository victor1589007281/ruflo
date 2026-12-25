package botruntime

import (
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func assertPromptBudgetConsistent(t *testing.T, label, prompt string, maxTurns, timeoutSec int) {
	t.Helper()
	for _, bad := range []string{"没有最大轮数限制", "无限制", "无 --max-turns 限制"} {
		if strings.Contains(prompt, bad) {
			t.Fatalf("%s 提示词仍含不实表述 %q:\n%s", label, bad, prompt)
		}
	}
	if maxTurns > 0 {
		if !strings.Contains(prompt, "上限为 "+itoaForTest(maxTurns)+" 轮") {
			t.Fatalf("%s 提示词未写明真实轮数上限 %d:\n%s", label, maxTurns, prompt)
		}
	} else {
		if !strings.Contains(prompt, "默认上限 40 轮") || !strings.Contains(prompt, "默认") {
			t.Fatalf("%s 提示词未如实说明按默认预算执行:\n%s", label, prompt)
		}
	}
	if timeoutSec > 0 && !strings.Contains(prompt, itoaForTest(timeoutSec)+" 秒") {
		t.Fatalf("%s 提示词未写明超时秒数 %d:\n%s", label, timeoutSec, prompt)
	}
}

func itoaForTest(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func TestP15BuildRoleWorkerSpecBudgetTextMatchesConfig(t *testing.T) {
	t.Run("MaxTurns=80 TimeoutSec=1800 native", func(t *testing.T) {
		req := botcontract.DispatchRequest{Role: "行研官", MaxTurns: 80, TimeoutSec: 1800}
		spec := buildRoleWorkerSpec("s1", req, "subj", "opencode:deepseek-v4.1-flash", "/tmp", false, false)
		assertPromptBudgetConsistent(t, "native80", spec.SystemPrompt, 80, 1800)
		if spec.MaxTurns != 80 || spec.Executor != "native" {
			t.Fatalf("Spec.MaxTurns/Executor 不符: %+v", spec)
		}
	})

	t.Run("MaxTurns=80 TimeoutSec=1800 webappClaude=true", func(t *testing.T) {
		req := botcontract.DispatchRequest{Role: "行研官", MaxTurns: 80, TimeoutSec: 1800}
		spec := buildRoleWorkerSpec("s2", req, "subj", "opencode:deepseek-v4.1-flash", "/tmp", false, true)
		assertPromptBudgetConsistent(t, "webappClaude80", spec.SystemPrompt, 80, 1800)
		if spec.Executor != "claude-cli" || spec.MaxTurns != 80 {
			t.Fatalf("Executor/MaxTurns 不符: %+v", spec)
		}
	})

	t.Run("ExecutorType=webapp_claude 也走 claude-cli 分支", func(t *testing.T) {
		req := botcontract.DispatchRequest{Role: "行研官", MaxTurns: 80, TimeoutSec: 600, ExecutorType: "webapp_claude"}
		spec := buildRoleWorkerSpec("s3", req, "subj", "opencode:deepseek-v4.1-flash", "/tmp", false, false)
		if spec.Executor != "claude-cli" {
			t.Fatalf("Executor = %q, want claude-cli", spec.Executor)
		}
		assertPromptBudgetConsistent(t, "executorField", spec.SystemPrompt, 80, 600)
	})

	t.Run("MaxTurns=0 如实说明默认 40 轮预算", func(t *testing.T) {
		for _, webappClaude := range []bool{false, true} {
			req := botcontract.DispatchRequest{Role: "行研官", MaxTurns: 0, TimeoutSec: 0}
			spec := buildRoleWorkerSpec("s4", req, "subj", "opencode:deepseek-v4.1-flash", "/tmp", false, webappClaude)
			assertPromptBudgetConsistent(t, "default0", spec.SystemPrompt, 0, 0)
			if !strings.Contains(spec.SystemPrompt, "单次运行未单独指定轮数上限") {
				t.Fatalf("缺少未单独指定的如实说明:\n%s", spec.SystemPrompt)
			}
		}
	})

	t.Run("MaxTurns=0 TimeoutSec=900 默认轮数+显式超时", func(t *testing.T) {
		req := botcontract.DispatchRequest{Role: "行研官", MaxTurns: -1, TimeoutSec: 900}
		spec := buildRoleWorkerSpec("s5", req, "subj", "opencode:deepseek-v4.1-flash", "/tmp", false, false)
		assertPromptBudgetConsistent(t, "defaultWithTimeout", spec.SystemPrompt, 0, 900)
	})

	t.Run("buildRcWorkerSpec 同步修正", func(t *testing.T) {
		for _, mt := range []int{80, 0} {
			req := botcontract.DispatchRequest{Role: "行研官", MaxTurns: mt, TimeoutSec: 1800}
			spec := buildRcWorkerSpec("rc1", req, "subj", "opencode:deepseek-v4.1-flash", "/tmp")
			assertPromptBudgetConsistent(t, "rcWorker", spec.SystemPrompt, mt, 1800)
			if spec.MaxTurns != mt {
				t.Fatalf("buildRcWorkerSpec MaxTurns = %d, want %d", spec.MaxTurns, mt)
			}
		}
	})
}
