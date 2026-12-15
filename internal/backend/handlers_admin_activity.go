package backend

import (
	"net/http"
	"time"
)

type adminKeepaliveInput struct {
	Enabled       *bool `json:"enabled"`
	ThresholdDays *int  `json:"thresholdDays"`
}

func (input adminKeepaliveInput) apply(cfg *KeepaliveConfig) error {
	if input.Enabled != nil {
		cfg.Enabled = *input.Enabled
	}
	if input.ThresholdDays != nil {
		cfg.ThresholdDays = *input.ThresholdDays
	}
	return cfg.normalize()
}

type adminUpstreamActivity struct {
	ServerID      string     `json:"serverId"`
	ServerName    string     `json:"serverName"`
	Online        bool       `json:"online"`
	LastWatchAt   *time.Time `json:"lastWatchAt"`
	LastEventKind string     `json:"lastEventKind"`
	IdleDays      *int       `json:"idleDays"`
	Status        string     `json:"status"`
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
	now := time.Now()
	for _, source := range cfg.Upstream {
		item := adminUpstreamActivity{ServerID: source.ID, ServerName: source.Name, Status: "unknown"}
		if client := a.Upstream.ClientByID(source.ID); client != nil {
			item.Online = client.IsOnline()
		}
		if row := activity[source.ID]; row.lastWatchAt > 0 {
			last := time.UnixMilli(row.lastWatchAt).UTC()
			idleDays := max(0, int(now.Sub(last)/(24*time.Hour)))
			item.LastWatchAt, item.IdleDays, item.LastEventKind = &last, &idleDays, row.lastEventKind
			item.Status = "healthy"
			if idleDays >= cfg.Keepalive.ThresholdDays {
				item.Status = "due"
			}
		}
		if !cfg.Keepalive.Enabled {
			item.Status = "disabled"
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled": cfg.Keepalive.Enabled, "thresholdDays": cfg.Keepalive.ThresholdDays, "items": items,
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
	if err := body.apply(&nextCfg.Keepalive); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := a.commitConfigSettingsOnly(nextCfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to save keepalive settings"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "enabled": nextCfg.Keepalive.Enabled, "thresholdDays": nextCfg.Keepalive.ThresholdDays})
}
