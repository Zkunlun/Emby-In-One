package backend

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type adminUpstreamInput struct {
	Name                *string   `json:"name"`
	URL                 *string   `json:"url"`
	Username            *string   `json:"username"`
	Password            *string   `json:"password"`
	APIKey              *string   `json:"apiKey"`
	AuthType            *string   `json:"authType"`
	PlaybackMode        *string   `json:"playbackMode"`
	SpoofClient         *string   `json:"spoofClient"`
	ResidentProfileID   *string   `json:"residentProfileId"`
	FollowRedirects     *bool     `json:"followRedirects"`
	ProxyID             *string   `json:"proxyId"`
	PriorityMetadata    *bool     `json:"priorityMetadata"`
	CustomUserAgent     *string   `json:"customUserAgent"`
	CustomClient        *string   `json:"customClient"`
	CustomClientVersion *string   `json:"customClientVersion"`
	CustomDeviceName    *string   `json:"customDeviceName"`
	CustomDeviceId      *string   `json:"customDeviceId"`
	MaxConcurrent       *int      `json:"maxConcurrent"`
	StreamingURL        *string   `json:"streamingUrl"`
	StreamingURLs       *[]string `json:"streamingUrls"`
	KeepaliveEnabled    *bool     `json:"keepaliveEnabled"`
	KeepaliveDays       *int      `json:"keepaliveDays"`
}

type adminSettingsInput struct {
	ServerName      *string              `json:"serverName"`
	PlaybackMode    *string              `json:"playbackMode"`
	AdminUsername   *string              `json:"adminUsername"`
	AdminPassword   *string              `json:"adminPassword"`
	CurrentPassword *string              `json:"currentPassword"`
	Timeouts        map[string]any       `json:"timeouts"`
	Keepalive       *adminKeepaliveInput `json:"keepalive"`
}

type adminProxyInput struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

func (a *App) handleAdminClientInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.Identity.GetInfo())
}

func (a *App) handleAdminStatus(w http.ResponseWriter, r *http.Request) {
	cfg := a.ConfigStore.Snapshot()
	clients := a.Upstream.Clients()
	upstream := make([]map[string]any, 0, len(clients))
	online := 0
	for _, client := range clients {
		health := client.healthSnapshot(nil)
		if health.online {
			online++
		}
		upstream = append(upstream, map[string]any{
			"id":                client.ID,
			"index":             client.serverIndexValue(),
			"name":              client.Name,
			"url":               sanitizeUpstreamURL(client.BaseURL),
			"online":            health.online,
			"latencyMs":         health.latencyMs,
			"lastCheckAt":       health.lastCheckAt,
			"lastError":         health.lastError,
			"playbackMode":      client.Config.PlaybackMode,
			"residentProfileId": client.Config.ResidentProfileID,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":        a.Version,
		"serverName":     cfg.Server.Name,
		"serverId":       cfg.Server.ID,
		"port":           cfg.Server.Port,
		"playbackMode":   cfg.Playback.Mode,
		"idMappings":     a.IDStore.Stats(),
		"upstreamCount":  len(clients),
		"upstreamOnline": online,
		"upstream":       upstream,
	})
}

type adminPlaybackSession struct {
	UserID        string    `json:"userId"`
	Username      string    `json:"username"`
	ServerID      string    `json:"serverId"`
	ServerName    string    `json:"serverName"`
	DeviceID      string    `json:"deviceId"`
	DeviceName    string    `json:"deviceName"`
	Client        string    `json:"client"`
	ItemID        string    `json:"itemId"`
	ItemTitle     string    `json:"itemTitle"`
	ItemType      string    `json:"itemType"`
	PlaySessionID string    `json:"playSessionId"`
	Provisional   bool      `json:"provisional"`
	StartedAt     time.Time `json:"startedAt"`
	LastSeenAt    time.Time `json:"lastSeenAt"`
	ExpiresAt     time.Time `json:"expiresAt"`
}

func (a *App) handleAdminPlaybackActive(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	a.watchLifecycleMu.RLock()
	defer a.watchLifecycleMu.RUnlock()

	serverNames := make(map[string]string)
	for _, source := range a.ConfigStore.Snapshot().Upstream {
		serverNames[source.ID] = source.Name
	}
	sessions := make([]adminPlaybackSession, 0)
	for _, lease := range a.PlaybackLimiter.Snapshot() {
		session := adminPlaybackSession{
			UserID: lease.UserID, ServerID: lease.ServerID, ServerName: serverNames[lease.ServerID],
			DeviceID: lease.DeviceID, DeviceName: lease.DeviceName, Client: lease.Client, ItemID: lease.ItemID,
			Provisional: lease.PlaySessionID == "", StartedAt: lease.StartedAt, LastSeenAt: lease.LastSeenAt, ExpiresAt: lease.ExpiresAt,
		}
		if a.UserStore != nil {
			if user := a.UserStore.Get(lease.UserID); user != nil {
				session.Username = user.Username
			}
		}
		if lease.PlaySessionID != "" {
			session.PlaySessionID = a.IDStore.LookupVirtualID(lease.PlaySessionID, lease.ServerID)
		}
		metadata := a.watchPlayback.leaseMetadata(lease)
		session.ItemTitle, session.ItemType = metadata.Name, metadata.ItemType
		if a.WatchStore != nil && (session.ItemTitle == "" || session.ItemType == "") {
			if row := a.WatchStore.GetProgress(lease.UserID, a.IDStore.CanonicalMergeID(lease.ItemID)); row != nil {
				if session.ItemTitle == "" {
					session.ItemTitle = row.Name
				}
				if session.ItemType == "" {
					session.ItemType = row.ItemType
				}
			}
		}
		sessions = append(sessions, session)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"timeoutSeconds": int(playbackHeartbeatTimeout / time.Second),
		"adminExempt":    true, "count": len(sessions), "sessions": sessions,
	})
}

func (a *App) handleAdminUpstreamList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	cfg := a.ConfigStore.Snapshot()
	clients := a.Upstream.Clients()
	clientsByID := make(map[string]*UpstreamClient, len(clients))
	clientsByIndex := make(map[int]*UpstreamClient, len(clients))
	for _, client := range clients {
		if client.ID != "" {
			clientsByID[client.ID] = client
		}
		clientsByIndex[client.serverIndexValue()] = client
	}
	assignedUsers := map[string]int{}
	if a.UserStore != nil {
		assignedUsers = a.UserStore.AssignedUserCounts()
	}
	out := make([]map[string]any, 0, len(cfg.Upstream))
	for index, upstream := range cfg.Upstream {
		authType := "password"
		username := upstream.Username
		password := upstream.Password
		apiKey := ""
		if upstream.APIKey != "" {
			authType = "apiKey"
			username = ""
			password = ""
			apiKey = upstream.APIKey
		}
		streamingURLs := append([]string(nil), upstream.StreamingURLs...)
		var client *UpstreamClient
		if upstream.ID != "" {
			client = clientsByID[upstream.ID]
		} else {
			client = clientsByIndex[index]
		}
		var health upstreamHealthSnapshot
		if client != nil && client.ID != upstream.ID {
			// Preserve the index-based online field while a reload publishes its pool.
			health = (*UpstreamClient)(nil).healthSnapshot(streamingURLs)
			health.online = client.IsOnline()
		} else {
			health = client.healthSnapshot(streamingURLs)
		}
		out = append(out, map[string]any{
			"id":                  upstream.ID,
			"index":               index,
			"name":                upstream.Name,
			"url":                 sanitizeUpstreamURL(upstream.URL),
			"username":            username,
			"password":            password,
			"apiKey":              apiKey,
			"authType":            authType,
			"online":              health.online,
			"latencyMs":           health.latencyMs,
			"lastCheckAt":         health.lastCheckAt,
			"lastError":           health.lastError,
			"playbackMode":        upstream.PlaybackMode,
			"spoofClient":         upstream.SpoofClient,
			"residentProfileId":   upstream.ResidentProfileID,
			"followRedirects":     upstream.FollowRedirects,
			"proxyId":             valueOrNil(upstream.ProxyID),
			"priorityMetadata":    upstream.PriorityMetadata,
			"customUserAgent":     upstream.CustomUserAgent,
			"customClient":        upstream.CustomClient,
			"customClientVersion": upstream.CustomClientVersion,
			"customDeviceName":    upstream.CustomDeviceName,
			"customDeviceId":      upstream.CustomDeviceId,
			"maxConcurrent":       upstream.MaxConcurrent,
			"assignedUsers":       assignedUsers[upstream.ID],
			"streamingUrl":        upstream.StreamingURL,
			"streamingUrls":       streamingURLs,
			"streamingUrlStates":  health.streamingURLStates,
			"keepaliveEnabled":    upstream.KeepaliveEnabled,
			"keepaliveDays":       upstream.KeepaliveDays,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *App) handleAdminUpstreamCreate(w http.ResponseWriter, r *http.Request) {
	a.grantCapacityMu.Lock()
	defer a.grantCapacityMu.Unlock()

	var body adminUpstreamInput
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}

	cfg := a.ConfigStore.Snapshot()
	draft := UpstreamConfig{FollowRedirects: true}
	applyAdminUpstreamInput(&draft, body, true)
	normalizeUpstream(&draft, len(cfg.Upstream), &cfg)
	if err := validateUpstreamDraft(draft); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := a.validateResidentProfile(draft); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	validation, err := a.validateUpstreamConnectivity(cfg, draft, len(cfg.Upstream), requestContextFrom(r.Context()))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}

	if draft.KeepaliveEnabled && a.ActivityStore != nil {
		if err := a.ActivityStore.EnsureBaseline(draft.ID, a.keepaliveNow().UnixMilli()); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to initialize keepalive baseline"})
			return
		}
	}
	nextCfg := cfg
	nextCfg.Upstream = append(append([]UpstreamConfig(nil), cfg.Upstream...), draft)
	if err := a.commitConfigForUpstream(nextCfg, draft.ID, validation.Client); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	online := validation.Online
	if client := a.Upstream.GetClient(len(cfg.Upstream)); client != nil {
		online = client.IsOnline()
	}
	payload := map[string]any{"success": true, "index": len(cfg.Upstream), "name": draft.Name, "online": online}
	if validation.Warning != "" {
		payload["warning"] = validation.Warning
	}
	writeJSON(w, http.StatusOK, payload)
}

func parsePathUpstream(r *http.Request, cfg *Config) (int, *UpstreamConfig, bool) {
	id := r.PathValue("id")
	if id == "" {
		id = r.PathValue("index")
	}
	if id == "" {
		return -1, nil, false
	}
	for i := range cfg.Upstream {
		if cfg.Upstream[i].ID == id {
			return i, &cfg.Upstream[i], true
		}
	}
	if idx, err := strconv.Atoi(id); err == nil && idx >= 0 && idx < len(cfg.Upstream) {
		return idx, &cfg.Upstream[idx], true
	}
	return -1, nil, false
}

func (a *App) validateUpstreamAssignedCapacity(upstream UpstreamConfig, maxConcurrentSubmitted bool) error {
	if !maxConcurrentSubmitted || a.UserStore == nil || upstream.ID == "" || upstream.MaxConcurrent <= 0 {
		return nil
	}
	assigned := a.UserStore.CountUsersForServer(upstream.ID)
	if assigned > upstream.MaxConcurrent {
		return newUpstreamCapacityBelowAssignedError(upstream.ID, upstream.MaxConcurrent, assigned)
	}
	return nil
}

func (a *App) handleAdminUpstreamUpdate(w http.ResponseWriter, r *http.Request) {
	a.grantCapacityMu.Lock()
	defer a.grantCapacityMu.Unlock()

	cfg := a.ConfigStore.Snapshot()
	index, existing, ok := parsePathUpstream(r, &cfg)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	var body adminUpstreamInput
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}

	draft := *existing
	applyAdminUpstreamInput(&draft, body, false)
	draft.ID = existing.ID // Keep existing persistent ID
	normalizeUpstream(&draft, index, &cfg)
	if err := validateUpstreamDraft(draft); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := a.validateResidentProfile(draft); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := a.validateUpstreamAssignedCapacity(draft, body.MaxConcurrent != nil); err != nil {
		if writeAdminUpstreamCapacityError(w, cfg, err) {
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	validation, err := a.validateUpstreamConnectivity(cfg, draft, index, requestContextFrom(r.Context()))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}

	if !existing.KeepaliveEnabled && draft.KeepaliveEnabled && a.ActivityStore != nil {
		// Persist baseline reset BEFORE publishing KeepaliveEnabled=true so the
		// scheduler cannot observe the enabled flag alongside a stale watch time.
		if err := a.ActivityStore.ResetBaseline(draft.ID, a.keepaliveNow().UnixMilli()); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to reset keepalive baseline"})
			return
		}
	}
	nextCfg := cfg
	nextCfg.Upstream = append([]UpstreamConfig(nil), cfg.Upstream...)
	nextCfg.Upstream[index] = draft
	if err := a.commitConfigForUpstream(nextCfg, draft.ID, validation.Client); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	// The saved connection details may point somewhere else now; a cached
	// library list from the old target must not keep answering.
	a.invalidateUpstreamLibraryCache(draft.ID)
	online := validation.Online
	if client := a.Upstream.ClientByID(draft.ID); client != nil {
		online = client.IsOnline()
	}
	payload := map[string]any{"success": true, "id": draft.ID, "index": index, "name": draft.Name, "online": online}
	if validation.Warning != "" {
		payload["warning"] = validation.Warning
	}
	writeJSON(w, http.StatusOK, payload)
}

func (a *App) handleAdminUpstreamReorder(w http.ResponseWriter, r *http.Request) {
	a.grantCapacityMu.Lock()
	defer a.grantCapacityMu.Unlock()

	var body struct {
		FromIndex int `json:"fromIndex"`
		ToIndex   int `json:"toIndex"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}
	cfg := a.ConfigStore.Snapshot()
	if body.FromIndex < 0 || body.FromIndex >= len(cfg.Upstream) || body.ToIndex < 0 || body.ToIndex >= len(cfg.Upstream) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Index out of bounds"})
		return
	}
	nextCfg := cfg
	nextCfg.Upstream = append([]UpstreamConfig(nil), cfg.Upstream...)
	item := nextCfg.Upstream[body.FromIndex]
	nextCfg.Upstream = append(nextCfg.Upstream[:body.FromIndex], nextCfg.Upstream[body.FromIndex+1:]...)
	reordered := append([]UpstreamConfig(nil), nextCfg.Upstream[:body.ToIndex]...)
	reordered = append(reordered, item)
	reordered = append(reordered, nextCfg.Upstream[body.ToIndex:]...)
	nextCfg.Upstream = reordered
	if err := a.commitConfig(nextCfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (a *App) handleAdminUpstreamDelete(w http.ResponseWriter, r *http.Request) {
	a.grantCapacityMu.Lock()
	defer a.grantCapacityMu.Unlock()
	a.watchLifecycleMu.Lock()
	defer a.watchLifecycleMu.Unlock()
	if err := a.recoverWatchLifecycleLocked(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "cleanupPending": a.lifecyclePending})
		return
	}
	cfg := a.ConfigStore.Snapshot()
	index, existing, ok := parsePathUpstream(r, &cfg)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Server not found"})
		return
	}
	next := cfg
	next.Upstream = append(append([]UpstreamConfig{}, cfg.Upstream[:index]...), cfg.Upstream[index+1:]...)
	if err := a.deleteUpstreamLifecycleLocked(next, *existing); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "cleanupPending": a.lifecyclePending})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (a *App) handleAdminUpstreamReconnect(w http.ResponseWriter, r *http.Request) {
	cfg := a.ConfigStore.Snapshot()
	index, existing, ok := parsePathUpstream(r, &cfg)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid upstream identifier"})
		return
	}
	var client *UpstreamClient
	if existing.ID != "" {
		client = a.Upstream.ReconnectByID(existing.ID)
	} else {
		client = a.Upstream.Reconnect(index)
	}
	if client == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Server not found"})
		return
	}
	if until := client.loginRetryAfter(); !until.IsZero() {
		until = until.UTC()
		w.Header().Set("Retry-After", until.Format(http.TimeFormat))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error":   "Upstream login deferred until " + until.Format(time.RFC3339),
			"retryAt": until,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "online": client.IsOnline()})
}

func (a *App) handleAdminProxiesList(w http.ResponseWriter, r *http.Request) {
	cfg := a.ConfigStore.Snapshot()
	out := make([]map[string]any, 0, len(cfg.Proxies))
	for _, proxy := range cfg.Proxies {
		out = append(out, map[string]any{
			"id":   proxy.ID,
			"name": proxy.Name,
			"url":  sanitizeProxyURL(proxy.URL),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *App) handleAdminProxiesCreate(w http.ResponseWriter, r *http.Request) {
	a.grantCapacityMu.Lock()
	defer a.grantCapacityMu.Unlock()

	var body adminProxyInput
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}
	if err := validateHTTPURL(body.URL); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	proxy := ProxyConfig{ID: randomHex(16), Name: body.Name, URL: strings.TrimRight(body.URL, "/")}
	if proxy.Name == "" {
		proxy.Name = "Proxy"
	}
	cfg := a.ConfigStore.Snapshot()
	nextCfg := cfg
	nextCfg.Proxies = append(append([]ProxyConfig(nil), cfg.Proxies...), proxy)
	if err := a.commitConfig(nextCfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": proxy.ID, "name": proxy.Name, "url": sanitizeProxyURL(proxy.URL)})
}

func (a *App) handleAdminProxiesDelete(w http.ResponseWriter, r *http.Request) {
	a.grantCapacityMu.Lock()
	defer a.grantCapacityMu.Unlock()

	id := r.PathValue("id")
	cfg := a.ConfigStore.Snapshot()
	next := make([]ProxyConfig, 0, len(cfg.Proxies))
	for _, proxy := range cfg.Proxies {
		if proxy.ID != id {
			next = append(next, proxy)
		}
	}
	nextCfg := cfg
	nextCfg.Proxies = next
	if nextCfg.Keepalive.ProxyID == id {
		nextCfg.Keepalive.ProxyID = ""
		if a.Logger != nil {
			a.Logger.Warnf("Deleted proxy %s was bound to keepalive Telegram notifier; reset keepalive.proxyId to direct", id)
		}
	}
	if err := a.commitConfig(nextCfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (a *App) handleAdminProxyTest(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ProxyURL  string `json:"proxyUrl"`
		ProxyID   string `json:"proxyId"`
		TargetURL string `json:"targetUrl"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}
	// Resolve proxy URL: prefer proxyId lookup (avoids sanitized/masked URL issue), fall back to direct proxyUrl.
	proxyURL := strings.TrimSpace(body.ProxyURL)
	if strings.TrimSpace(body.ProxyID) != "" {
		cfg := a.ConfigStore.Snapshot()
		proxy := findProxy(cfg.Proxies, body.ProxyID)
		if proxy == nil {
			writeJSON(w, http.StatusOK, map[string]any{"success": false, "latency": int64(0), "error": "Proxy not found"})
			return
		}
		proxyURL = proxy.URL
	}
	if err := validateHTTPURL(proxyURL); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid proxy URL: " + err.Error()})
		return
	}
	if err := validateHTTPURL(body.TargetURL); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid target URL: " + err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSpace(body.TargetURL), nil)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid target URL"})
		return
	}
	if err := validateProxyProbeTarget(ctx, req.URL); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	transport, ok := buildProxyTransport(proxyURL, a.Logger, "proxy-test")
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "latency": int64(0), "error": "Failed to create proxy transport (invalid URL or scheme)"})
		return
	}
	safeTransport := wrapTransportWithSSRFCheck(transport)
	client := &http.Client{
		Transport: safeTransport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if err := checkHTTPRedirect(req, via); err != nil {
				return err
			}
			return validateProxyProbeTarget(req.Context(), req.URL)
		},
	}
	start := time.Now()
	// This is a probe-only exit: it talks to an administrator-supplied URL and
	// carries no client request identity, so it deliberately does not go through
	// the shared outbound preparation layer. If it is ever changed to forward a
	// real business request, it must be wired into that layer instead of relying
	// on this comment.
	resp, err := client.Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "latency": latency, "error": redactURLInError(withoutRedirectLocation(resp, err))})
		return
	}
	resp.Body.Close()
	// TCP connection succeeded if we got any HTTP response (even 403/5xx)
	result := map[string]any{"success": true, "latency": latency, "statusCode": resp.StatusCode}
	writeJSON(w, http.StatusOK, result)
}

func validateProxyProbeTarget(ctx context.Context, target *url.URL) error {
	err := strictSSRFPolicy.checkURLTarget(ctx, target)
	var blocked *blockedTargetError
	if errors.As(err, &blocked) {
		return errors.New(probeTargetBlockedMessage(target.Hostname(), blocked.reason))
	}
	return err
}

func (a *App) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	cfg := a.ConfigStore.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"serverName":    cfg.Server.Name,
		"port":          cfg.Server.Port,
		"playbackMode":  cfg.Playback.Mode,
		"adminUsername": cfg.Admin.Username,
		"keepalive":     keepaliveSettingsView(cfg.Keepalive),
		"timeouts": map[string]any{
			"api":                 cfg.Timeouts.API,
			"global":              cfg.Timeouts.Global,
			"login":               cfg.Timeouts.Login,
			"healthCheck":         cfg.Timeouts.HealthCheck,
			"healthInterval":      cfg.Timeouts.HealthInterval,
			"searchGracePeriod":   cfg.Timeouts.SearchGracePeriod,
			"metadataGracePeriod": cfg.Timeouts.MetadataGracePeriod,
			"latestGracePeriod":   cfg.Timeouts.LatestGracePeriod,
			"streamIdle":          cfg.Timeouts.StreamIdle,
		},
	})
}

func (a *App) handleAdminSettingsUpdate(w http.ResponseWriter, r *http.Request) {
	a.grantCapacityMu.Lock()
	defer a.grantCapacityMu.Unlock()

	var body adminSettingsInput
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}
	cfg := a.ConfigStore.Snapshot()
	nextCfg := cfg

	if body.Keepalive != nil {
		if err := body.Keepalive.apply(&nextCfg.Keepalive, nextCfg.Proxies); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
	}
	if body.ServerName != nil {
		name := strings.TrimSpace(*body.ServerName)
		if err := validateRequiredLength("serverName", name, 1, 100); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		nextCfg.Server.Name = name
	}
	if body.PlaybackMode != nil && strings.TrimSpace(*body.PlaybackMode) != "" {
		mode := strings.TrimSpace(*body.PlaybackMode)
		if err := validatePlaybackMode(mode); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		nextCfg.Playback.Mode = mode
	}
	if body.AdminUsername != nil && strings.TrimSpace(*body.AdminUsername) != "" {
		username := strings.TrimSpace(*body.AdminUsername)
		if err := validateRequiredLength("adminUsername", username, 1, 50); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if username != cfg.Admin.Username {
			currentPassword := ""
			if body.CurrentPassword != nil {
				currentPassword = *body.CurrentPassword
			}
			if !VerifyPassword(currentPassword, cfg.Admin.Password) {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "当前密码不正确"})
				return
			}
		}
		nextCfg.Admin.Username = username
	}
	if body.AdminPassword != nil && *body.AdminPassword != "" {
		currentPassword := ""
		if body.CurrentPassword != nil {
			currentPassword = *body.CurrentPassword
		}
		if !VerifyPassword(currentPassword, cfg.Admin.Password) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "当前密码不正确"})
			return
		}
		if err := validatePassword("adminPassword", *body.AdminPassword); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		hashed, err := HashPassword(*body.AdminPassword)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		nextCfg.Admin.Password = hashed
	}
	for _, key := range positiveTimeoutKeys {
		if raw, ok := body.Timeouts[key]; ok {
			if parsed, ok := toTimeoutInt(raw); ok {
				assignTimeout(&nextCfg.Timeouts, key, parsed)
			}
		}
	}
	for _, key := range nonNegativeTimeoutKeys {
		if raw, ok := body.Timeouts[key]; ok {
			if parsed, ok := toTimeoutInt(raw); ok {
				assignTimeout(&nextCfg.Timeouts, key, parsed)
			}
		}
	}
	if err := validateTimeouts(nextCfg.Timeouts); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	passwordChanged := nextCfg.Admin.Password != cfg.Admin.Password

	if passwordChanged {
		a.Auth.adminCredentialsMu.Lock()
		defer a.Auth.adminCredentialsMu.Unlock()
		if err := a.Auth.RevokeAllTokensDurably(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Failed to revoke login tokens before password change"})
			return
		}
	}
	if err := a.commitConfigSettingsOnly(nextCfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if passwordChanged && a.Logger != nil {
		a.Logger.Infof("Admin password changed — all proxy tokens revoked")
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (a *App) handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	writeJSON(w, http.StatusOK, a.Logger.Entries(limit))
}

func (a *App) handleAdminLogsDownload(w http.ResponseWriter, r *http.Request) {
	logFile := a.Logger.FilePath()
	if logFile == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Log file not found"})
		return
	}
	if _, err := os.Stat(logFile); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Log file not found"})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=\"emby-in-one.log\"")
	http.ServeFile(w, r, logFile)
}

func (a *App) handleAdminLogsClear(w http.ResponseWriter, r *http.Request) {
	if err := a.Logger.ClearFile(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	a.Logger.Infof("Log file cleared by admin")
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (a *App) handleAdminUsersList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if a.UserStore == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	users := a.UserStore.List()
	cfg := a.ConfigStore.Snapshot()
	result := make([]map[string]any, 0, len(users))
	for _, u := range users {
		serverNames := make([]string, 0, len(u.AllowedServers))
		for _, serverID := range u.AllowedServers {
			for _, us := range cfg.Upstream {
				if us.ID == serverID {
					serverNames = append(serverNames, us.Name)
					break
				}
			}
		}
		password, err := a.UserStore.passwordPlaintext(u)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to decrypt user password"})
			return
		}
		result = append(result, map[string]any{
			"id":                  u.ID,
			"username":            u.Username,
			"password":            password,
			"enabled":             u.Enabled,
			"allowedServers":      u.AllowedServers,
			"hiddenLibraries":     a.hiddenLibrariesJSONFor(u.ID),
			"serverNames":         serverNames,
			"createdAt":           u.CreatedAt,
			"resumeRetentionDays": u.ResumeRetentionDays,
		})
	}
	writeJSON(w, http.StatusOK, result)
}

func adminUserGrantContext(cfg Config, requested []string) ([]string, ServerGrantLimits, string) {
	limits := make(ServerGrantLimits, len(cfg.Upstream))
	known := make(map[string]struct{}, len(cfg.Upstream))
	for _, upstream := range cfg.Upstream {
		if upstream.ID == "" {
			continue
		}
		known[upstream.ID] = struct{}{}
		limits[upstream.ID] = upstream.MaxConcurrent
	}

	normalized := make([]string, 0, len(requested))
	seen := make(map[string]struct{}, len(requested))
	for _, serverID := range requested {
		if _, ok := known[serverID]; !ok {
			return nil, nil, serverID
		}
		if _, duplicate := seen[serverID]; duplicate {
			continue
		}
		seen[serverID] = struct{}{}
		normalized = append(normalized, serverID)
	}
	return normalized, limits, ""
}

func upstreamDisplayName(cfg Config, serverID string) string {
	for _, upstream := range cfg.Upstream {
		if upstream.ID == serverID {
			if strings.TrimSpace(upstream.Name) != "" {
				return upstream.Name
			}
			break
		}
	}
	return serverID
}

func adminUpstreamCapacityError(cfg Config, err error) (int, map[string]any, bool) {
	capacityErr, ok := asUpstreamCapacityError(err)
	if !ok {
		return 0, nil, false
	}

	name := upstreamDisplayName(cfg, capacityErr.ServerID)
	message := capacityErr.Error()
	switch capacityErr.Code {
	case UpstreamCapacityFull:
		message = name + " 已达到授权上限（" + strconv.Itoa(capacityErr.Assigned) + "/" + strconv.Itoa(capacityErr.Limit) + "）"
	case UpstreamCapacityBelowAssigned:
		message = name + " 的最大允许数量不能低于当前已授权用户数（" + strconv.Itoa(capacityErr.Assigned) + "/" + strconv.Itoa(capacityErr.Limit) + "）"
	}
	return http.StatusConflict, map[string]any{
		"code":     string(capacityErr.Code),
		"message":  message,
		"serverId": capacityErr.ServerID,
		"limit":    capacityErr.Limit,
		"assigned": capacityErr.Assigned,
	}, true
}

func writeAdminUpstreamCapacityError(w http.ResponseWriter, cfg Config, err error) bool {
	status, payload, ok := adminUpstreamCapacityError(cfg, err)
	if !ok {
		return false
	}
	writeJSON(w, status, payload)
	return true
}

func (a *App) handleAdminUsersCreate(w http.ResponseWriter, r *http.Request) {
	if a.UserStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "multi-user disabled"})
		return
	}
	var input struct {
		Username            string   `json:"username"`
		Password            string   `json:"password"`
		AllowedServers      []string `json:"allowedServers"`
		ResumeRetentionDays *int     `json:"resumeRetentionDays"`
	}
	if err := decodeJSONBody(r, &input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}
	if input.Username == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "用户名不能为空"})
		return
	}
	if input.Password != "" {
		if err := validatePassword("password", input.Password); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
	}
	resumeRetentionDays := 0
	if input.ResumeRetentionDays != nil {
		if err := validateResumeRetentionDays(*input.ResumeRetentionDays); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		resumeRetentionDays = *input.ResumeRetentionDays
	}
	cfg := a.ConfigStore.Snapshot()
	if strings.EqualFold(input.Username, cfg.Admin.Username) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "用户名与管理员冲突"})
		return
	}
	normalizedAllowed, limits, unknownServerID := adminUserGrantContext(cfg, input.AllowedServers)
	if unknownServerID != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"code":     "UNKNOWN_UPSTREAM",
			"message":  "未知的上游服务器",
			"serverId": unknownServerID,
		})
		return
	}
	a.watchLifecycleMu.RLock()
	pending := a.lifecyclePending
	a.watchLifecycleMu.RUnlock()
	if !pending {
		if err := a.UserStore.precheckCreate(input.Username, normalizedAllowed, limits); err != nil {
			if writeAdminUpstreamCapacityError(w, cfg, err) {
				return
			}
			if strings.Contains(err.Error(), "already exists") {
				writeJSON(w, http.StatusConflict, map[string]any{"error": "用户名已存在"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
	}
	// Hash password outside grantCapacityMu, watchLifecycleMu, and UserStore.mu.
	hashed, err := HashPassword(input.Password)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	statusCode, payload := func() (int, map[string]any) {
		a.grantCapacityMu.Lock()
		defer a.grantCapacityMu.Unlock()

		cfg = a.ConfigStore.Snapshot()
		if strings.EqualFold(input.Username, cfg.Admin.Username) {
			return http.StatusConflict, map[string]any{"error": "用户名与管理员冲突"}
		}
		normalizedAllowed, limits, unknownServerID = adminUserGrantContext(cfg, input.AllowedServers)
		if unknownServerID != "" {
			return http.StatusBadRequest, map[string]any{
				"code":     "UNKNOWN_UPSTREAM",
				"message":  "未知的上游服务器",
				"serverId": unknownServerID,
			}
		}
		a.watchLifecycleMu.Lock()
		defer a.watchLifecycleMu.Unlock()
		if a.lifecyclePending {
			if err := a.recoverWatchLifecycleLocked(); err != nil {
				return http.StatusInternalServerError, map[string]any{"error": err.Error(), "cleanupPending": true}
			}
		}
		user, err := a.UserStore.createWithServerLimitsPrehashedAndRetention(input.Username, input.Password, hashed, normalizedAllowed, limits, resumeRetentionDays)
		if err != nil {
			if status, body, ok := adminUpstreamCapacityError(cfg, err); ok {
				return status, body
			}
			if strings.Contains(err.Error(), "UNIQUE") || strings.Contains(err.Error(), "already exists") {
				return http.StatusConflict, map[string]any{"error": "用户名已存在"}
			}
			return http.StatusInternalServerError, map[string]any{"error": err.Error()}
		}
		return http.StatusCreated, map[string]any{"id": user.ID, "username": user.Username}
	}()
	writeJSON(w, statusCode, payload)
}

func (a *App) handleAdminUsersUpdate(w http.ResponseWriter, r *http.Request) {
	if a.UserStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "multi-user disabled"})
		return
	}
	id := r.PathValue("id")
	var input struct {
		Username            *string              `json:"username"`
		Password            *string              `json:"password"`
		Enabled             *bool                `json:"enabled"`
		AllowedServers      *[]string            `json:"allowedServers"`
		HiddenLibraries     map[string]*[]string `json:"hiddenLibraries"`
		ResumeRetentionDays *int                 `json:"resumeRetentionDays"`
	}
	if err := decodeJSONBody(r, &input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid request body"})
		return
	}
	if input.Password != nil && *input.Password != "" {
		if err := validatePassword("password", *input.Password); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
	}
	if input.ResumeRetentionDays != nil {
		if err := validateResumeRetentionDays(*input.ResumeRetentionDays); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
	}
	prehashed := ""
	if input.Password != nil {
		cfg := a.ConfigStore.Snapshot()
		if input.Username != nil && strings.EqualFold(*input.Username, cfg.Admin.Username) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "用户名与管理员冲突"})
			return
		}
		var preNormalizedAllowed *[]string
		preLimits := ServerGrantLimits(nil)
		if input.AllowedServers != nil {
			normalized, currentLimits, unknownServerID := adminUserGrantContext(cfg, *input.AllowedServers)
			if unknownServerID != "" {
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"code":     "UNKNOWN_UPSTREAM",
					"message":  "未知的上游服务器",
					"serverId": unknownServerID,
				})
				return
			}
			preNormalizedAllowed = &normalized
			preLimits = currentLimits
		}
		a.watchLifecycleMu.RLock()
		pending := a.lifecyclePending
		a.watchLifecycleMu.RUnlock()
		if !pending {
			if err := a.UserStore.precheckUpdate(id, input.Username, preNormalizedAllowed, preLimits); err != nil {
				if writeAdminUpstreamCapacityError(w, cfg, err) {
					return
				}
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			sourceSet := configuredSourceIDs(cfg)
			for source, libraries := range input.HiddenLibraries {
				if source != "" && libraries != nil && len(*libraries) > 0 && !sourceSet[source] {
					writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "hidden library source is no longer configured", "cleanupPending": false})
					return
				}
			}
		}
		// Hash password outside grantCapacityMu, watchLifecycleMu, and UserStore.mu.
		hashed, err := HashPassword(*input.Password)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		prehashed = hashed
	}
	shouldTriggerCleanup := false
	statusCode, payload := func() (int, map[string]any) {
		a.grantCapacityMu.Lock()
		defer a.grantCapacityMu.Unlock()

		cfg := a.ConfigStore.Snapshot()
		if input.Username != nil {
			if strings.EqualFold(*input.Username, cfg.Admin.Username) {
				return http.StatusConflict, map[string]any{"error": "用户名与管理员冲突"}
			}
		}
		var normalizedAllowed *[]string
		limits := ServerGrantLimits(nil)
		if input.AllowedServers != nil {
			normalized, currentLimits, unknownServerID := adminUserGrantContext(cfg, *input.AllowedServers)
			if unknownServerID != "" {
				return http.StatusBadRequest, map[string]any{
					"code":     "UNKNOWN_UPSTREAM",
					"message":  "未知的上游服务器",
					"serverId": unknownServerID,
				}
			}
			normalizedAllowed = &normalized
			limits = currentLimits
		}
		a.watchLifecycleMu.Lock()
		defer a.watchLifecycleMu.Unlock()
		oldRetentionDays := 0
		if prev := a.UserStore.Get(id); prev != nil {
			oldRetentionDays = prev.ResumeRetentionDays
		}
		if err := a.updateUserLifecycleWithRetentionLocked(id, input.Username, input.Password, prehashed, input.Enabled,
			normalizedAllowed, limits, input.ResumeRetentionDays, input.HiddenLibraries); err != nil {
			if status, body, ok := adminUpstreamCapacityError(cfg, err); ok {
				return status, body
			}
			return http.StatusInternalServerError, map[string]any{"error": err.Error(), "cleanupPending": a.lifecyclePending}
		}
		if input.ResumeRetentionDays != nil {
			newRetentionDays := *input.ResumeRetentionDays
			if newRetentionDays > 0 && (oldRetentionDays == 0 || newRetentionDays < oldRetentionDays) {
				shouldTriggerCleanup = true
			}
		}
		return http.StatusOK, map[string]any{"success": true}
	}()
	if shouldTriggerCleanup {
		a.triggerResumeRetentionCleanup()
	}
	writeJSON(w, statusCode, payload)
}

func (a *App) handleAdminUsersDelete(w http.ResponseWriter, r *http.Request) {
	a.grantCapacityMu.Lock()
	defer a.grantCapacityMu.Unlock()
	a.watchLifecycleMu.Lock()
	defer a.watchLifecycleMu.Unlock()
	if err := a.deleteUserLifecycleLocked(r.PathValue("id")); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "cleanupPending": a.lifecyclePending})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (a *App) commitConfig(nextCfg Config) error {
	return a.commitConfigFull(nextCfg, true)
}

// commitConfigSettingsOnly applies a change to the global settings. The pool is
// rebuilt but not re-authenticated: the credentials carry over unchanged, and a
// re-login would only interrupt upstreams that are working.
func (a *App) commitConfigSettingsOnly(nextCfg Config) error {
	return a.commitConfigFull(nextCfg, false)
}

// commitConfigForUpstream saves config and swaps only the target upstream
// client (publishing its already-validated authenticated session directly) so
// unrelated upstreams keep their exact client instance, sessions, and in-flight
// requests untouched.
func (a *App) commitConfigForUpstream(nextCfg Config, targetID string, validated *UpstreamClient) error {
	a.watchLifecycleMu.Lock()
	defer a.watchLifecycleMu.Unlock()
	if a.lifecyclePending {
		if err := a.recoverWatchLifecycleLocked(); err != nil {
			return err
		}
	}
	previous := a.ConfigStore.Snapshot()
	a.ConfigStore.Replace(nextCfg)
	if err := a.ConfigStore.Save(); err != nil {
		a.ConfigStore.Replace(previous)
		return err
	}
	a.publishConfiguredSourcesLocked(nextCfg)
	a.Upstream.ReplaceUpstream(nextCfg, targetID, validated)
	return nil
}

// commitConfigFull writes the new config and rebuilds the upstream pool.
//
// Every save rebuilds the pool, because several settings (the API and login
// timeouts, the health-check interval) are read while a client is built: without
// the rebuild a save would report success and leave the running clients on the
// old values. reLogin additionally re-authenticates, which an upstream's own
// connection details need; a settings save leaves the existing sessions alone.
func (a *App) commitConfigFull(nextCfg Config, reLogin bool) error {
	a.watchLifecycleMu.Lock()
	defer a.watchLifecycleMu.Unlock()
	if a.lifecyclePending {
		if err := a.recoverWatchLifecycleLocked(); err != nil {
			return err
		}
	}
	previous := a.ConfigStore.Snapshot()
	a.ConfigStore.Replace(nextCfg)
	if err := a.ConfigStore.Save(); err != nil {
		a.ConfigStore.Replace(previous)
		return err
	}
	a.publishConfiguredSourcesLocked(nextCfg)
	a.Upstream.Reload(nextCfg)
	if reLogin {
		go a.Upstream.LoginAll()
	}
	return nil
}
