package backend

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
)

type adminKeepaliveInput struct {
	Enabled       *bool     `json:"enabled"`
	BotToken      *string   `json:"botToken"`
	ClearBotToken *bool     `json:"clearBotToken"`
	ChatIDs       *[]string `json:"chatIds"`
	ProxyID       *string   `json:"proxyId"`
}

func keepaliveSettingsView(cfg KeepaliveConfig) map[string]any {
	chatIDs := cfg.ChatIDs
	if chatIDs == nil {
		chatIDs = []string{}
	}
	return map[string]any{
		"enabled":        cfg.Enabled,
		"hasBotToken":    strings.TrimSpace(cfg.BotToken) != "",
		"botTokenMasked": maskBotToken(cfg.BotToken),
		"chatIds":        chatIDs,
		"proxyId":        cfg.ProxyID,
	}
}

func (input adminKeepaliveInput) apply(cfg *KeepaliveConfig, proxies []ProxyConfig) error {
	if input.Enabled != nil {
		cfg.Enabled = *input.Enabled
	}
	if input.ClearBotToken != nil && *input.ClearBotToken {
		cfg.BotToken = ""
	}
	if input.BotToken != nil {
		if trimmed := strings.TrimSpace(*input.BotToken); trimmed != "" {
			if err := validateTelegramBotToken(trimmed); err != nil {
				return err
			}
			cfg.BotToken = trimmed
		}
	}
	if input.ChatIDs != nil {
		cfg.ChatIDs = normalizeChatIDs(*input.ChatIDs)
	}
	if input.ProxyID != nil {
		proxyID := strings.TrimSpace(*input.ProxyID)
		if proxyID != "" && proxyID != cfg.ProxyID && findProxy(proxies, proxyID) == nil {
			return errors.New("所选网络代理不存在")
		}
		cfg.ProxyID = proxyID
	}
	return cfg.normalize()
}

type adminUpstreamActivity struct {
	ServerID         string     `json:"serverId"`
	ServerName       string     `json:"serverName"`
	Online           bool       `json:"online"`
	KeepaliveEnabled bool       `json:"keepaliveEnabled"`
	KeepaliveDays    int        `json:"keepaliveDays"`
	LastWatchAt      *time.Time `json:"lastWatchAt"`
	BaselineAt       *time.Time `json:"baselineAt"`
	LastEventKind    string     `json:"lastEventKind"`
	IdleDays         *int       `json:"idleDays"`
	RemainingDays    *int       `json:"remainingDays"`
	Status           string     `json:"status"`
}

func (a *App) handleAdminUpstreamActivity(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	a.watchLifecycleMu.RLock()
	defer a.watchLifecycleMu.RUnlock()

	cfg := a.ConfigStore.Snapshot()
	var activity map[string]upstreamWatchActivity
	if a.ActivityStore != nil {
		activity = a.ActivityStore.snapshot()
	}
	items := make([]adminUpstreamActivity, 0, len(cfg.Upstream))
	now := a.keepaliveNow()
	for _, source := range cfg.Upstream {
		row := activity[source.ID]
		eval := evaluateKeepaliveStatus(source, row, now)
		item := adminUpstreamActivity{
			ServerID:         source.ID,
			ServerName:       source.Name,
			KeepaliveEnabled: source.KeepaliveEnabled,
			KeepaliveDays:    source.KeepaliveDays,
			LastEventKind:    row.lastEventKind,
			IdleDays:         eval.IdleDays,
			RemainingDays:    eval.RemainingDays,
			Status:           eval.Status,
		}
		if client := a.Upstream.ClientByID(source.ID); client != nil {
			item.Online = client.IsOnline()
		}
		if row.lastWatchAt > 0 {
			last := time.UnixMilli(row.lastWatchAt).UTC()
			item.LastWatchAt = &last
		}
		if row.baselineAt > 0 {
			base := time.UnixMilli(row.baselineAt).UTC()
			item.BaselineAt = &base
		}
		items = append(items, item)
	}
	lastRemindedDate := ""
	if a.ActivityStore != nil {
		if d, err := a.ActivityStore.LastRemindedDate(); err == nil {
			lastRemindedDate = d
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":          cfg.Keepalive.Enabled,
		"lastRemindedDate": lastRemindedDate,
		"items":            items,
	})
}

func (a *App) handleAdminUpstreamActivitySettings(w http.ResponseWriter, r *http.Request) {
	a.grantCapacityMu.Lock()
	defer a.grantCapacityMu.Unlock()

	var body adminKeepaliveInput
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}
	nextCfg := a.ConfigStore.Snapshot()
	if err := body.apply(&nextCfg.Keepalive, nextCfg.Proxies); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := a.commitConfigSettingsOnly(nextCfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save keepalive settings"})
		return
	}
	resp := keepaliveSettingsView(nextCfg.Keepalive)
	resp["success"] = true
	writeJSON(w, http.StatusOK, resp)
}

func (a *App) handleAdminKeepaliveTest(w http.ResponseWriter, r *http.Request) {
	var body adminKeepaliveInput
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}
	cfg := a.ConfigStore.Snapshot()
	draft := cfg.Keepalive
	draft.ChatIDs = append([]string(nil), draft.ChatIDs...)
	if err := body.apply(&draft, cfg.Proxies); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if strings.TrimSpace(draft.BotToken) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请先填写 Bot Token"})
		return
	}
	if len(draft.ChatIDs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请先填写至少一个 Chat ID"})
		return
	}

	nowBJ := a.keepaliveNow().In(beijingLocation)
	text := "【" + cfg.Server.Name + "】Telegram 保号提醒测试消息（" + nowBJ.Format("2006-01-02 15:04") + " 北京时间）"
	ctx, cancel := context.WithTimeout(r.Context(), telegramSendTimeout+2*time.Second)
	defer cancel()
	results := a.sendTelegramMessage(ctx, draft, cfg.Proxies, text)
	allOK := len(results) > 0
	for _, res := range results {
		if !res.Success {
			allOK = false
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": allOK,
		"results": results,
	})
}

func (a *App) handleAdminUpstreamKeepaliveReset(w http.ResponseWriter, r *http.Request) {
	a.grantCapacityMu.Lock()
	defer a.grantCapacityMu.Unlock()

	cfg := a.ConfigStore.Snapshot()
	_, existing, ok := parsePathUpstream(r, &cfg)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Server not found"})
		return
	}
	if !existing.KeepaliveEnabled {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "该上游未启用保号提醒"})
		return
	}
	if a.ActivityStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Activity store unavailable"})
		return
	}
	nowMs := a.keepaliveNow().UnixMilli()
	if err := a.ActivityStore.ResetBaseline(existing.ID, nowMs); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to reset keepalive baseline"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":    true,
		"id":         existing.ID,
		"baselineAt": time.UnixMilli(nowMs).UTC(),
	})
}
