package botdesk

import (
	"strings"
	"testing"
)

func TestParseFastPathTable(t *testing.T) {
	ctxKeys := []string{"sub_1"}
	cases := []struct {
		name        string
		in          string
		wantOK      bool
		wantKind    string
		wantSpecies string
		wantSubj    string
		wantText    string // 非空时断言 cmd.Text 等于它
		wantTextSub string // 非空时断言 cmd.Text 包含它
		wantIdx     int
		wantMin     int
		wantFocus   bool
	}{
		// approve_all
		{"approve_all_1", "批准全部", true, "approve_all", "", "", "", "", -1, 0, false},
		{"approve_all_2", "全部批准", true, "approve_all", "", "", "", "", -1, 0, false},
		{"approve_all_3", "通过全部", true, "approve_all", "", "", "", "", -1, 0, false},
		{"approve_all_4", "全部通过", true, "approve_all", "", "", "", "", -1, 0, false},
		{"approve_all_5", "请全部通过吧", true, "approve_all", "", "", "", "", -1, 0, false},
		// dispatch
		{"dispatch_bee_50k", "派只蜜蜂压测50k", true, "dispatch", "bee", "", "压测50k", "", -1, 0, false},
		{"dispatch_bee_space", "派只蜜蜂压测 50k", true, "dispatch", "bee", "", "压测 50k", "", -1, 0, false},
		{"dispatch_fox", "派个赤狐诊断一下支付", true, "dispatch", "fox", "", "诊断一下支付", "", -1, 0, false},
		{"dispatch_owl", "派猫头鹰审一下", true, "dispatch", "owl", "", "审一下", "", -1, 0, false},
		{"dispatch_bee_default", "派只蜜蜂", true, "dispatch", "bee", "", cmdDefaultDispatchPrompt, "", -1, 0, false},
		{"dispatch_dog", "帮我派个边牧去写单测", true, "dispatch", "dog", "", "", "写单测", -1, 0, false},
		{"dispatch_squirrel", "派只松鼠整理资料", true, "dispatch", "squirrel", "", "", "整理资料", -1, 0, false},
		{"dispatch_otter", "派个水獭排查会话", true, "dispatch", "otter", "", "", "排查会话", -1, 0, false},
		{"dispatch_octopus", "派只章鱼编排流程", true, "dispatch", "octopus", "", "", "编排流程", -1, 0, false},
		// nudge
		{"nudge_1", "催一下水獭", true, "nudge", "otter", "水獭", cmdDefaultNudgeText, "", -1, 0, false},
		{"nudge_2", "催水獭", true, "nudge", "otter", "水獭", cmdDefaultNudgeText, "", -1, 0, false},
		{"nudge_3", "催一下 边牧", true, "nudge", "dog", "边牧", cmdDefaultNudgeText, "", -1, 0, false},
		{"nudge_4", "催一下赤狐", true, "nudge", "fox", "赤狐", cmdDefaultNudgeText, "", -1, 0, false},
		{"nudge_extra", "催一下水獭，把报告发了", true, "nudge", "otter", "水獭", "把报告发了", "", -1, 0, false},
		// approve_option
		{"approve_plain_1", "批准", true, "approve_option", "", "", "", "", -1, 0, false},
		{"approve_plain_2", "同意", true, "approve_option", "", "", "", "", -1, 0, false},
		{"approve_plain_3", "通过", true, "approve_option", "", "", "", "", -1, 0, false},
		{"approve_sel_space", "选 1", true, "approve_option", "", "", "", "", 0, 0, false},
		{"approve_sel_ordinal", "选第2个", true, "approve_option", "", "", "", "", 1, 0, false},
		{"approve_sel_digit", "选2", true, "approve_option", "", "", "", "", 1, 0, false},
		{"approve_sel_cn", "选第一个", true, "approve_option", "", "", "", "", 0, 0, false},
		// snooze
		{"snooze_1", "延后30分", true, "snooze", "", "", "", "", -1, 30, false},
		{"snooze_2", "延后 30 分钟", true, "snooze", "", "", "", "", -1, 30, false},
		{"snooze_3", "稍后半小时", true, "snooze", "", "", "", "", -1, 30, false},
		{"snooze_4", "半小时后再说", true, "snooze", "", "", "", "", -1, 30, false},
		{"snooze_5", "推迟60分钟", true, "snooze", "", "", "", "", -1, 60, false},
		// focus
		{"focus_on_1", "开始专注", true, "focus", "", "", "", "", -1, 25, true},
		{"focus_on_2", "进入专注", true, "focus", "", "", "", "", -1, 25, true},
		{"focus_on_3", "专注一下", true, "focus", "", "", "", "", -1, 25, true},
		{"focus_off_1", "结束专注", true, "focus", "", "", "", "", -1, 0, false},
		{"focus_off_2", "关闭专注", true, "focus", "", "", "", "", -1, 0, false},
		{"focus_off_3", "退出专注", true, "focus", "", "", "", "", -1, 0, false},
		{"focus_toggle", "专注", true, "focus", "", "", "", "", -1, -1, true},
		// supersede
		{"supersede_1", "这条不用管", true, "supersede", "", "", "", "", -1, 0, false},
		{"supersede_2", "忽略这条", true, "supersede", "", "", "", "", -1, 0, false},
		{"supersede_3", "跳过这项", true, "supersede", "", "", "", "", -1, 0, false},
		// 未命中
		{"fallback_weather", "今天天气怎么样", false, "chat_fallback", "", "", "", "今天天气怎么样", -1, 0, false},
		{"fallback_llm_task", "帮我分析一下支付延迟为什么升高", false, "chat_fallback", "", "", "", "支付延迟", -1, 0, false},
		{"fallback_disagree", "不同意", false, "chat_fallback", "", "", "", "", -1, 0, false},
		{"fallback_label_like", "先灰度百分之十", false, "chat_fallback", "", "", "", "", -1, 0, false},
		{"fallback_empty", "   ", false, "chat_fallback", "", "", "", "", -1, 0, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, ok := ParseFastPath(tc.in, ctxKeys)
			if ok != tc.wantOK {
				t.Fatalf("ParseFastPath(%q) ok=%v, want %v (cmd=%+v)", tc.in, ok, tc.wantOK, cmd)
			}
			if cmd.Kind != tc.wantKind {
				t.Fatalf("Kind=%q, want %q (input=%q)", cmd.Kind, tc.wantKind, tc.in)
			}
			if tc.wantSpecies != "" && cmd.Species != tc.wantSpecies {
				t.Fatalf("Species=%q, want %q", cmd.Species, tc.wantSpecies)
			}
			if tc.wantSubj != "" && cmd.SubjectName != tc.wantSubj {
				t.Fatalf("SubjectName=%q, want %q", cmd.SubjectName, tc.wantSubj)
			}
			if tc.wantText != "" && cmd.Text != tc.wantText {
				t.Fatalf("Text=%q, want %q", cmd.Text, tc.wantText)
			}
			if tc.wantTextSub != "" && !strings.Contains(cmd.Text, tc.wantTextSub) {
				t.Fatalf("Text=%q, want contains %q", cmd.Text, tc.wantTextSub)
			}
			if cmd.OptionIndex != tc.wantIdx {
				t.Fatalf("OptionIndex=%d, want %d", cmd.OptionIndex, tc.wantIdx)
			}
			if cmd.Minutes != tc.wantMin {
				t.Fatalf("Minutes=%d, want %d", cmd.Minutes, tc.wantMin)
			}
			if cmd.FocusActive != tc.wantFocus {
				t.Fatalf("FocusActive=%v, want %v", cmd.FocusActive, tc.wantFocus)
			}
			if len(cmd.ContextKeys) != 1 || cmd.ContextKeys[0] != "sub_1" {
				t.Fatalf("ContextKeys 未透传: %+v", cmd.ContextKeys)
			}
		})
	}
}
