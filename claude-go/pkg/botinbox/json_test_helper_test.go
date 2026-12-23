package botinbox

import (
	"encoding/json"
	"testing"
)

func TestValidateResultCardMarshalRoundTrip(t *testing.T) {
	raw, err := json.Marshal(map[string]any{
		"title":     "t",
		"summary":   "s",
		"verdict":   "INFO",
		"artifacts": []string{"a.txt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	card, err := ValidateResultCard(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if card.Verdict != "info" || len(card.Artifacts) != 1 || card.Artifacts[0] != "a.txt" {
		t.Fatalf("unexpected card: %+v", card)
	}
}
