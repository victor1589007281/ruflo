package botcontract

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseReportMarkdownForms(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantMD  string
		wantSum string
		isJSON  bool
	}{
		{
			name:    "bare contract json",
			in:      `{"kind":"ready","summary":"日报完成","markdown":"# 标题\n\n正文内容"}`,
			wantMD:  "# 标题\n\n正文内容",
			wantSum: "日报完成",
			isJSON:  true,
		},
		{
			name:    "fenced contract json with intro",
			in:      "以下是今日报告：\n\n```json\n{\"kind\":\"ready\",\"summary\":\"s\",\"markdown\":\"## 正文\"}\n```",
			wantMD:  "## 正文",
			wantSum: "s",
			isJSON:  true,
		},
		{
			name:    "trailing json after prose",
			in:      "说明文字前缀\n\n{\"kind\":\"done\",\"summary\":\"ok\",\"markdown\":\"完整正文\"}",
			wantMD:  "完整正文",
			wantSum: "ok",
			isJSON:  true,
		},
		{
			name:   "plain markdown untouched",
			in:     "# 普通 Markdown\n\n这里包含 `{ \"a\": 1 }` 代码示例。\n\n```go\nfmt.Println(1)\n```\n",
			wantMD: "# 普通 Markdown\n\n这里包含 `{ \"a\": 1 }` 代码示例。\n\n```go\nfmt.Println(1)\n```\n",
			isJSON: false,
		},
		{
			name:    "summary only contract falls back to summary not json",
			in:      `{"kind":"ready","summary":"只有摘要"}`,
			wantMD:  "只有摘要",
			wantSum: "只有摘要",
			isJSON:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseReportMarkdown(tc.in)
			if got.Markdown != tc.wantMD || got.Summary != tc.wantSum || got.IsJSON != tc.isJSON {
				t.Fatalf("got %+v want md=%q sum=%q isJSON=%v", got, tc.wantMD, tc.wantSum, tc.isJSON)
			}
		})
	}
}

func TestResultCardAndDispatchJSONNames(t *testing.T) {
	c := ResultCard{Title: "t", Summary: "s", ReportMarkdown: "# full", RunID: "run_1"}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]any{}
	_ = json.Unmarshal(raw, &m)
	for _, k := range []string{"report_markdown", "reportMarkdown", "run_id", "runId"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("missing JSON key %q in %s", k, raw)
		}
	}
	var back ResultCard
	if err := json.Unmarshal([]byte(`{"title":"a","summary":"b","reportMarkdown":"md","runId":"r2"}`), &back); err != nil {
		t.Fatal(err)
	}
	if back.ReportMarkdown != "md" || back.RunID != "r2" {
		t.Fatalf("camel unmarshal failed: %+v", back)
	}

	for _, body := range []string{
		`{"executorType":"claude_native","maxTurns":5,"maxTokens":9000,"oneShot":true}`,
		`{"executor_type":"claude_native","max_turns":5,"max_tokens":9000,"one_shot":true}`,
	} {
		var d DispatchRequest
		if err := json.Unmarshal([]byte(body), &d); err != nil {
			t.Fatal(err)
		}
		if d.ExecutorType != "claude_native" || d.MaxTurns != 5 || d.MaxTokens != 9000 || !d.IsOneShot() || !d.OneShot.Enabled {
			t.Fatalf("unmarshal failed for %s: %+v", body, d)
		}
		enc, _ := json.Marshal(d)
		if !strings.Contains(string(enc), `"maxTokens":9000`) || !strings.Contains(string(enc), `"executorType":"claude_native"`) {
			t.Fatalf("camel marshal failed: %s", enc)
		}
	}
}
