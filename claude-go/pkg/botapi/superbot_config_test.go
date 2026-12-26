package botapi

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

type superBotConfigRuntime struct {
	*fakeRuntime
	cfg      botcontract.SuperBotConfig
	getErr   error
	setErr   error
	setAlias []string
}

func (r *superBotConfigRuntime) GetSuperBotConfig(context.Context) (*botcontract.SuperBotConfig, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	cp := r.cfg
	return &cp, nil
}

func (r *superBotConfigRuntime) SetSuperBotConfig(_ context.Context, alias string) (*botcontract.SuperBotConfig, error) {
	r.setAlias = append(r.setAlias, alias)
	if r.setErr != nil {
		return nil, r.setErr
	}
	r.cfg.ModelAlias = alias
	r.cfg.UpdatedAt = "2026-12-26T00:00:00Z"
	if alias == "" {
		r.cfg.Source = "default"
		r.cfg.EffectiveModelAlias = r.cfg.DefaultModelAlias
	} else {
		r.cfg.Source = "override"
		r.cfg.EffectiveModelAlias = alias
	}
	cp := r.cfg
	return &cp, nil
}

func TestSuperBotConfigAPIGetPut(t *testing.T) {
	cfgRt := &superBotConfigRuntime{
		fakeRuntime: &fakeRuntime{},
		cfg: botcontract.SuperBotConfig{
			EffectiveModelAlias: "kimi:k3.2-flash",
			DefaultModelAlias:   "kimi:k3.2-flash",
			Source:              "default",
		},
	}
	env := newTestEnv(t, func(d *Deps) { d.Runtime = cfgRt })

	rec := doSigned(t, env.srv, http.MethodGet, "/api/bot/superbot/config", "u_cfg", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status=%d body=%s", rec.Code, rec.Body.String())
	}
	got := decodeResp[map[string]any](t, rec)
	if got["ok"] != true || got["effectiveModelAlias"] != "kimi:k3.2-flash" || got["source"] != "default" {
		t.Fatalf("GET 响应不符: %+v", got)
	}

	rec = doSigned(t, env.srv, http.MethodPut, "/api/bot/superbot/config", "u_cfg", map[string]any{"modelAlias": "opencode:deepseek-v4.1-flash"})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT status=%d body=%s", rec.Code, rec.Body.String())
	}
	got = decodeResp[map[string]any](t, rec)
	if got["ok"] != true || got["modelAlias"] != "opencode:deepseek-v4.1-flash" || got["effectiveModelAlias"] != "opencode:deepseek-v4.1-flash" || got["source"] != "override" {
		t.Fatalf("PUT 响应不符: %+v", got)
	}
	if len(cfgRt.setAlias) != 1 || cfgRt.setAlias[0] != "opencode:deepseek-v4.1-flash" {
		t.Fatalf("SetSuperBotConfig 入参不符: %+v", cfgRt.setAlias)
	}

	// 显式空串合法：清空覆盖恢复默认。
	rec = doSigned(t, env.srv, http.MethodPut, "/api/bot/superbot/config", "u_cfg", map[string]any{"modelAlias": ""})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT clear status=%d body=%s", rec.Code, rec.Body.String())
	}
	got = decodeResp[map[string]any](t, rec)
	if got["modelAlias"] != "" || got["source"] != "default" {
		t.Fatalf("清空覆盖响应不符: %+v", got)
	}

	// 缺少 modelAlias 字段 → 400，且不调用运行时。
	rec = doSigned(t, env.srv, http.MethodPut, "/api/bot/superbot/config", "u_cfg", map[string]any{})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("缺字段应 400，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 非法值由运行时 ErrInvalidInput 映射 400。
	cfgRt.setErr = botcontract.ErrInvalidInput
	rec = doSigned(t, env.srv, http.MethodPut, "/api/bot/superbot/config", "u_cfg", map[string]any{"modelAlias": "bad model"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法值应 400，实际 %d %s", rec.Code, rec.Body.String())
	}
	got = decodeResp[map[string]any](t, rec)
	if got["code"] != "invalid_model_alias" {
		t.Fatalf("非法值错误码不符: %+v", got)
	}
	// 其它运行时错误 → 500。
	cfgRt.setErr = errors.New("db down")
	rec = doSigned(t, env.srv, http.MethodPut, "/api/bot/superbot/config", "u_cfg", map[string]any{"modelAlias": "opencode:x"})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("内部错误应 500，实际 %d %s", rec.Code, rec.Body.String())
	}
	cfgRt.setErr = nil
	cfgRt.getErr = errors.New("db down")
	rec = doSigned(t, env.srv, http.MethodGet, "/api/bot/superbot/config", "u_cfg", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("GET 内部错误应 500，实际 %d %s", rec.Code, rec.Body.String())
	}
}

func TestSuperBotConfigAPIUnsupportedRuntime(t *testing.T) {
	env := newTestEnv(t, nil)
	rec := doSigned(t, env.srv, http.MethodGet, "/api/bot/superbot/config", "u_cfg", nil)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("未实现接口的运行时 GET 应 501，实际 %d %s", rec.Code, rec.Body.String())
	}
	got := decodeResp[map[string]any](t, rec)
	if got["ok"] != false || got["error"] != "superbot_config_unsupported" {
		t.Fatalf("501 响应不符: %+v", got)
	}
	rec = doSigned(t, env.srv, http.MethodPut, "/api/bot/superbot/config", "u_cfg", map[string]any{"modelAlias": "opencode:x"})
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("未实现接口的运行时 PUT 应 501，实际 %d %s", rec.Code, rec.Body.String())
	}
}
