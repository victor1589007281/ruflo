package botapi

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func TestRouterBootstrapLimitForwardingAndHasMore(t *testing.T) {
	tEnv := newTestEnv(t, nil)
	uid := "u_boot_http_limit"
	ctx := context.Background()
	for i := 0; i < 12; i++ {
		if _, err := tEnv.st.AppendChat(ctx, uid, &botcontract.ChatMessage{
			Role: "user", Kind: "text", Text: fmt.Sprintf("m%d", i),
		}); err != nil {
			t.Fatalf("AppendChat: %v", err)
		}
	}

	decode := func(target string) (int, botcontract.BootstrapData) {
		t.Helper()
		rec := doSigned(t, tEnv.srv, http.MethodGet, target, uid, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
		resp := decodeResp[struct {
			Data botcontract.BootstrapData `json:"data"`
		}](t, rec)
		return rec.Code, resp.Data
	}

	_, d5 := decode("/api/desk/bootstrap?limit=5")
	if len(d5.Messages) != 5 || !d5.MessagesHasMore {
		t.Fatalf("limit=5: len=%d hasMore=%v", len(d5.Messages), d5.MessagesHasMore)
	}
	if d5.Messages[0].Text != "m7" || d5.Messages[4].Text != "m11" {
		t.Fatalf("limit=5 page=%q..%q", d5.Messages[0].Text, d5.Messages[4].Text)
	}

	_, d20 := decode("/api/desk/bootstrap?limit=20")
	if len(d20.Messages) != 12 || d20.MessagesHasMore {
		t.Fatalf("limit=20: len=%d hasMore=%v", len(d20.Messages), d20.MessagesHasMore)
	}

	_, ddef := decode("/api/desk/bootstrap")
	if len(ddef.Messages) != 12 || ddef.MessagesHasMore {
		t.Fatalf("default: len=%d hasMore=%v", len(ddef.Messages), ddef.MessagesHasMore)
	}
}
