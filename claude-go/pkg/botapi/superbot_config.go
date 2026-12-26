package botapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

// superBotConfigPort 是运行时可选的 Super Bot 模型配置接口。
// 窄 RuntimePort 之外的 fake/旧运行时未实现时，接口明确返回 501 而不是静默编造默认配置。
type superBotConfigPort interface {
	GetSuperBotConfig(context.Context) (*botcontract.SuperBotConfig, error)
	SetSuperBotConfig(context.Context, string) (*botcontract.SuperBotConfig, error)
}

func superBotConfigResponse(cfg *botcontract.SuperBotConfig) map[string]any {
	if cfg == nil {
		cfg = &botcontract.SuperBotConfig{}
	}
	return map[string]any{
		"ok":                  true,
		"modelAlias":          cfg.ModelAlias,
		"effectiveModelAlias": cfg.EffectiveModelAlias,
		"defaultModelAlias":   cfg.DefaultModelAlias,
		"source":              cfg.Source,
		"updatedAt":           cfg.UpdatedAt,
	}
}

func (s *Server) handleGetSuperBotConfig(w http.ResponseWriter, r *http.Request) {
	port, ok := s.rt.(superBotConfigPort)
	if !ok || s.rt == nil {
		writeJSONStatus(w, http.StatusNotImplemented, map[string]any{
			"ok":      false,
			"error":   "superbot_config_unsupported",
			"message": "当前运行时不支持 Super Bot 模型配置",
		})
		return
	}
	cfg, err := port.GetSuperBotConfig(r.Context())
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSONStatus(w, http.StatusOK, superBotConfigResponse(cfg))
}

func (s *Server) handlePutSuperBotConfig(w http.ResponseWriter, r *http.Request) {
	port, ok := s.rt.(superBotConfigPort)
	if !ok || s.rt == nil {
		writeJSONStatus(w, http.StatusNotImplemented, map[string]any{
			"ok":      false,
			"error":   "superbot_config_unsupported",
			"message": "当前运行时不支持 Super Bot 模型配置",
		})
		return
	}
	var patch botcontract.SuperBotConfigPatch
	if err := decodeJSONBody(r, &patch); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON body", "code": "invalid_json"})
		return
	}
	if patch.ModelAlias == nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "modelAlias 字段必填（传空串表示继承默认模型）", "code": "invalid_input"})
		return
	}
	cfg, err := port.SetSuperBotConfig(r.Context(), *patch.ModelAlias)
	if err != nil {
		if errors.Is(err, botcontract.ErrInvalidInput) {
			writeJSONStatus(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error(), "code": "invalid_model_alias"})
			return
		}
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSONStatus(w, http.StatusOK, superBotConfigResponse(cfg))
}
