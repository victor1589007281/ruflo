package botinbox

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func TestBuildDedupeKeyDeterministicAndOrderSensitive(t *testing.T) {
	k1 := BuildDedupeKey("u1", "run1", "question")
	k2 := BuildDedupeKey("u1", "run1", "question")
	k3 := BuildDedupeKey("run1", "u1", "question")
	k4 := BuildDedupeKey("u1", "run1question")
	if k1 != k2 {
		t.Fatalf("expected deterministic key, got %s vs %s", k1, k2)
	}
	if k1 == k3 {
		t.Fatalf("expected order-sensitive key, both %s", k1)
	}
	if k1 == k4 {
		t.Fatalf("expected separator to avoid boundary collision, both %s", k1)
	}
	if !strings.HasPrefix(k1, "dk_") || len(k1) != 3+24 {
		t.Fatalf("unexpected key format %q (len=%d)", k1, len(k1))
	}
	if BuildDedupeKey() == BuildDedupeKey("") {
		// 0 个 parts 与 1 个空 part 经 strings.Join 都是空串，属预期一致。
		t.Log("empty join collision is expected")
	}
}

func TestNewIDFormatAndUniqueness(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		id := NewID("item")
		if !strings.HasPrefix(id, "item_") || len(id) != len("item_")+32 {
			t.Fatalf("bad id format %q", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id %s", id)
		}
		seen[id] = true
	}
}

func TestValidateResultCard(t *testing.T) {
	t.Run("valid with normalization and extra fields", func(t *testing.T) {
		raw := []byte(`{"title":"  压测报告  ","summary":" p99 达标 ","verdict":"PASS","metrics":[" p99=39ms ","","  "],"checks":["ok"],"risks":[],"artifacts":[],"note":"模型多给的字段允许保留"}`)
		card, err := ValidateResultCard(raw)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if card.Title != "压测报告" || card.Summary != "p99 达标" || card.Verdict != "pass" {
			t.Fatalf("unexpected card: %+v", card)
		}
		if len(card.Metrics) != 1 || card.Metrics[0] != "p99=39ms" || len(card.Checks) != 1 || card.Risks != nil {
			t.Fatalf("unexpected lists: %+v", card)
		}
	})

	t.Run("valid without verdict", func(t *testing.T) {
		card, err := ValidateResultCard([]byte(`{"title":"t","summary":"s"}`))
		if err != nil || card.Verdict != "" {
			t.Fatalf("expected ok with empty verdict, got %+v err=%v", card, err)
		}
	})

	cases := []struct {
		name string
		raw  string
	}{
		{"missing title", `{"summary":"s"}`},
		{"blank title", `{"title":"   ","summary":"s"}`},
		{"missing summary", `{"title":"t"}`},
		{"blank summary", `{"title":"t","summary":"  "}`},
		{"bad verdict value", `{"title":"t","summary":"s","verdict":"maybe"}`},
		{"wrong verdict type", `{"title":"t","summary":"s","verdict":123}`},
		{"wrong metrics type string", `{"title":"t","summary":"s","metrics":"p99=1ms"}`},
		{"wrong metrics element type", `{"title":"t","summary":"s","metrics":[123]}`},
		{"root array", `[{"title":"t","summary":"s"}]`},
		{"root null", `null`},
		{"empty input", ``},
		{"trailing garbage", `{"title":"t","summary":"s"} trailing`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateResultCard([]byte(tc.raw))
			if err == nil {
				t.Fatalf("expected error for %s", tc.raw)
			}
			if !errors.Is(err, botcontract.ErrInvalidInput) {
				t.Fatalf("expected ErrInvalidInput wrap, got %v", err)
			}
		})
	}
}

func TestValidateResultCardTruncationAndLimits(t *testing.T) {
	longTitle := strings.Repeat("标", 150)
	longSummary := strings.Repeat("s", 2100)
	longItem := strings.Repeat("m", 230)
	items := make([]string, 25)
	for i := range items {
		items[i] = longItem
	}
	payload, err := json.Marshal(map[string]any{
		"title":   longTitle,
		"summary": longSummary,
		"metrics": items,
	})
	if err != nil {
		t.Fatal(err)
	}
	card, err := ValidateResultCard(payload)
	if err != nil {
		t.Fatal(err)
	}
	if utf8.RuneCountInString(card.Title) != 120 {
		t.Fatalf("title runes = %d, want 120", utf8.RuneCountInString(card.Title))
	}
	if utf8.RuneCountInString(card.Summary) != 2000 {
		t.Fatalf("summary runes = %d, want 2000", utf8.RuneCountInString(card.Summary))
	}
	if len(card.Metrics) != 20 {
		t.Fatalf("metrics len = %d, want 20", len(card.Metrics))
	}
	if utf8.RuneCountInString(card.Metrics[0]) != 200 {
		t.Fatalf("metric item runes = %d, want 200", utf8.RuneCountInString(card.Metrics[0]))
	}
}
