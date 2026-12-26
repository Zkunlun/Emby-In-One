package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"strings"
)

func (a *App) registerSessionAndUserStateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /Sessions/Playing", a.withContext(a.requireAuth(a.handleSessionPlaying)))
	mux.HandleFunc("POST /Sessions/Playing/Progress", a.withContext(a.requireAuth(a.handleSessionPlayingProgress)))
	mux.HandleFunc("POST /Sessions/Playing/Stopped", a.withContext(a.requireAuth(a.handleSessionPlayingStopped)))
	mux.HandleFunc("POST /Sessions/Capabilities", a.withContext(a.requireAuth(a.handleSessionsCapabilities)))
	mux.HandleFunc("POST /Sessions/Capabilities/Full", a.withContext(a.requireAuth(a.handleSessionsCapabilitiesFull)))
	mux.HandleFunc("POST /Users/{userId}/PlayingItems/{itemId}", a.withContext(a.requireAuth(a.handleUserPlayingItemStart)))
	mux.HandleFunc("DELETE /Users/{userId}/PlayingItems/{itemId}", a.withContext(a.requireAuth(a.handleUserPlayingItemStop)))
	mux.HandleFunc("POST /Users/{userId}/PlayingItems/{itemId}/Progress", a.withContext(a.requireAuth(a.handleUserPlayingItemProgress)))
	mux.HandleFunc("POST /Users/{userId}/PlayingItems/{itemId}/Delete", a.withContext(a.requireAuth(a.handleUserPlayingItemStopCompat)))
	mux.HandleFunc("POST /Users/{userId}/Items/{itemId}/UserData", a.withContext(a.requireAuth(a.handleUserItemUserData)))
	mux.HandleFunc("POST /Users/{userId}/Items/{itemId}/HideFromResume", a.withContext(a.requireAuth(a.handleHideFromResume)))
	mux.HandleFunc("POST /Users/{userId}/PlayedItems/{itemId}", a.withContext(a.requireAuth(a.handlePlayedItemAdd)))
	mux.HandleFunc("DELETE /Users/{userId}/PlayedItems/{itemId}", a.withContext(a.requireAuth(a.handlePlayedItemRemove)))
	mux.HandleFunc("POST /Users/{userId}/PlayedItems/{itemId}/Delete", a.withContext(a.requireAuth(a.handlePlayedItemRemoveCompat)))
	mux.HandleFunc("POST /Users/{userId}/FavoriteItems/{itemId}", a.withContext(a.requireAuth(a.handleFavoriteItemAdd)))
	mux.HandleFunc("DELETE /Users/{userId}/FavoriteItems/{itemId}", a.withContext(a.requireAuth(a.handleFavoriteItemRemove)))
}

func decodeOptionalJSON(r *http.Request) (any, error) {
	if r.Body == nil {
		return nil, nil
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, nil
	}
	var payload any
	if err := unmarshalJSONWithNumbers(raw, &payload); err != nil {
		return nil, err
	}
	return payload, nil
}

func resolvedOriginalIDForServer(resolved *ResolvedID, serverID string) string {
	if resolved == nil {
		return ""
	}
	if resolved.ServerID == serverID || serverID == "" {
		return resolved.OriginalID
	}
	for _, other := range resolved.OtherInstances {
		if other.ServerID == serverID {
			return other.OriginalID
		}
	}
	return "" // No instance on this source: never forward another source's raw ID.
}

func resolvedOriginalIDsForServer(resolved *ResolvedID, serverID string) []string {
	if resolved == nil {
		return nil
	}
	if serverID == "" {
		if resolved.OriginalID == "" {
			return nil
		}
		return []string{resolved.OriginalID}
	}
	var ids []string
	if resolved.ServerID == serverID && resolved.OriginalID != "" {
		ids = append(ids, resolved.OriginalID)
	}
	for _, other := range resolved.OtherInstances {
		if other.ServerID == serverID && other.OriginalID != "" && !containsString(ids, other.OriginalID) {
			ids = append(ids, other.OriginalID)
		}
	}
	return ids
}

func resolvedHasOriginalIDForServer(resolved *ResolvedID, serverID, originalID string) bool {
	if resolved == nil || serverID == "" || originalID == "" {
		return false
	}
	if resolved.ServerID == serverID && resolved.OriginalID == originalID {
		return true
	}
	for _, other := range resolved.OtherInstances {
		if other.ServerID == serverID && other.OriginalID == originalID {
			return true
		}
	}
	return false
}

func (a *App) translateSessionBodyIDs(reqCtx *RequestContext, body map[string]any) (string, bool) {
	rawItemID, _ := body["ItemId"].(string)
	rawMediaSourceID, _ := body["MediaSourceId"].(string)
	rawPlaySessionID, _ := body["PlaySessionId"].(string)
	if a.IDStore == nil || rawItemID == "" {
		return "", false
	}
	item := a.IDStore.ResolveVirtualID(rawItemID)
	media := a.IDStore.ResolveVirtualID(rawMediaSourceID)
	play := a.IDStore.ResolveVirtualID(rawPlaySessionID)
	owner := playbackRouteOwner(reqCtx)
	routeMatchesSession := func(route playbackRouteEntry) bool {
		if rawPlaySessionID == "" {
			return false // Never acquire the latest session from a missing identity.
		}
		if rawPlaySessionID == route.PlaySessionID || rawPlaySessionID == route.ClientPlaySessionID {
			return true
		}
		if play == nil {
			alias := a.IDStore.ResolveVirtualID(route.ClientPlaySessionID)
			return alias != nil && rawPlaySessionID == alias.OriginalID
		}
		if play.ServerID == route.ServerID && play.OriginalID == route.PlaySessionID {
			return true
		}
		alias := a.IDStore.ResolveVirtualID(route.ClientPlaySessionID)
		return alias != nil && alias.ServerID == play.ServerID && alias.OriginalID == play.OriginalID
	}
	serverID, targetSessionID, activeOriginalItemID := "", "", ""
	virtualSourceID := rawMediaSourceID
	if media != nil {
		serverID = media.ServerID
		if route, ok := a.playbackRoutes.MediaSource(owner, rawMediaSourceID); ok &&
			route.ItemID == rawItemID && route.ServerID == serverID && routeMatchesSession(route) {
			targetSessionID = route.PlaySessionID
		}
	}
	if serverID == "" && rawMediaSourceID == "" {
		if route, ok := a.playbackRoutes.Active(owner, rawItemID); ok && routeMatchesSession(route) {
			serverID, targetSessionID, activeOriginalItemID = route.ServerID, route.PlaySessionID, route.OriginalItemID
		}
	}
	if serverID == "" && play != nil {
		serverID, targetSessionID = play.ServerID, play.OriginalID
	}
	if serverID == "" && item != nil {
		if resolved, err := a.resolveAuthorizedSessionRouteID(reqCtx, rawItemID); err == nil && resolved != nil {
			serverID = resolved.ServerID
		}
	}
	if serverID == "" && item == nil {
		// A raw item has no global namespace. Accept only one proven mapping
		// among this request's authorized sources, never the oldest global ID.
		for _, client := range a.allowedClients(reqCtx) {
			if _, _, known := a.IDStore.ResolveOriginalIDForServer(rawItemID, client.ID); !known {
				continue
			}
			if rawMediaSourceID != "" {
				if _, _, known := a.IDStore.ResolveOriginalIDForServer(rawMediaSourceID, client.ID); !known {
					continue
				}
			}
			if serverID != "" {
				return "", false
			}
			serverID = client.ID
		}
	}
	if serverID == "" || !a.isServerAllowed(reqCtx, serverID) {
		return "", false
	}
	if item == nil {
		if media != nil && media.MediaItemID == rawItemID {
			if group := a.IDStore.ResolveMergeMember(serverID, rawItemID, media.OriginalID); group != "" {
				item = a.IDStore.ResolveVirtualID(group)
			}
		}
		if item == nil {
			if groups := a.IDStore.MergeGroupsForItem(serverID, rawItemID); len(groups) == 1 {
				item = a.IDStore.ResolveVirtualID(groups[0])
			}
		}
		if item == nil {
			_, mapped, ok := a.IDStore.ResolveOriginalIDForServer(rawItemID, serverID)
			if !ok {
				return "", false
			}
			item = mapped
		}
	}
	originalItemID := resolvedOriginalIDForServer(item, serverID)
	if media == nil && activeOriginalItemID != "" && resolvedHasOriginalIDForServer(item, serverID, activeOriginalItemID) {
		originalItemID = activeOriginalItemID
	}
	if media != nil && media.MediaItemID != "" {
		originalItemID = media.MediaItemID
	}
	if originalItemID == "" {
		return "", false
	}
	if rawMediaSourceID != "" {
		if media == nil {
			var known bool
			for _, candidateOrigID := range resolvedOriginalIDsForServer(item, serverID) {
				if vID, m, ok := a.IDStore.ResolveMergeMediaSourceForItem(rawMediaSourceID, serverID, candidateOrigID); ok {
					virtualSourceID, media, known = vID, m, true
					if m.MediaItemID != "" {
						originalItemID = m.MediaItemID
					} else {
						originalItemID = candidateOrigID
					}
					break
				}
			}
			if !known {
				return "", false
			}
			if route, ok := a.playbackRoutes.MediaSource(owner, virtualSourceID); ok &&
				route.ItemID == rawItemID && route.ServerID == serverID && routeMatchesSession(route) {
				targetSessionID = route.PlaySessionID
			}
		}
		if media.ServerID != serverID {
			return "", false
		}
		groupID := rawItemID
		if a.IDStore.ResolveVirtualID(rawItemID) == nil {
			groupID = a.IDStore.ResolveMergeMember(serverID, originalItemID, media.OriginalID)
		}
		if (media.MediaItemID != "" && media.MediaItemID != originalItemID) || !a.IDStore.MergeMemberAllowed(groupID, serverID, originalItemID, media.OriginalID) {
			return "", false
		}
		body["MediaSourceId"] = media.OriginalID
	}
	if targetSessionID == "" && play != nil {
		// An explicit source/session pair can cross namespaces only through a
		// proven owner/item-scoped PlaybackInfo alias, never the latest route.
		if play.ServerID != serverID {
			return "", false
		}
		targetSessionID = play.OriginalID
	}
	body["ItemId"] = originalItemID
	if rawPlaySessionID != "" && targetSessionID != "" {
		body["PlaySessionId"] = targetSessionID
	}
	// SessionId and PlaySessionId are distinct Emby fields. A virtual
	// SessionId can only be forwarded to the same proven source; arbitrary
	// client or foreign-source session IDs must not escape upstream.
	if rawSessionID, ok := body["SessionId"].(string); ok && rawSessionID != "" {
		if session := a.IDStore.ResolveVirtualID(rawSessionID); session != nil && session.ServerID == serverID {
			body["SessionId"] = session.OriginalID
		} else {
			delete(body, "SessionId")
		}
	} else {
		delete(body, "SessionId")
	}
	return serverID, true
}

// recordSessionWatchEvent consumes IDs after the existing session translation.
func (a *App) recordSessionWatchEvent(r *http.Request, virtualItemID string, body map[string]any, serverID string, kind playbackWatchEventKind) {
	event, playSessionID := sessionWatchEvent(body, serverID, kind)
	a.recordPlaybackWatchEvent(r, virtualItemID, playSessionID, event)
}

// enrichWatchProgressMetadata fetches item details from upstream and populates
// metadata fields on the WatchProgress (type, series info, name, etc.).
func (a *App) enrichWatchProgressMetadata(r *http.Request, reqCtx *RequestContext, p *WatchProgress, originalItemID string, serverID string) {
	if a.Upstream == nil {
		return
	}
	client := a.Upstream.ClientByID(serverID)
	if client == nil || !client.IsOnline() || originalItemID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), playbackWatchMetadataTimeout)
	defer cancel()
	q := url.Values{}
	q.Set("Fields", "ProviderIds")
	payload, err := client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, "/Users/"+client.clientUserID()+"/Items/"+originalItemID, q, nil)
	if err != nil {
		return
	}
	item, ok := payload.(map[string]any)
	if !ok {
		return
	}
	a.watchLifecycleMu.RLock()
	defer a.watchLifecycleMu.RUnlock()
	if !a.mediaAccessScopeLocked(reqCtx).allows(serverID) || !a.watchItemHasOriginalID(p.VirtualItemID, serverID, originalItemID) {
		return
	}
	a.populateWatchProgressMetadata(p, item, serverID)
}

func (a *App) populateWatchProgressMetadata(p *WatchProgress, item map[string]any, serverID string) {
	p.ItemType, _ = item["Type"].(string)
	p.Name, _ = item["Name"].(string)
	if year, ok := numericInt(item["ProductionYear"]); ok {
		p.ProductionYear = year
	}
	if providerIDs, ok := item["ProviderIds"].(map[string]any); ok {
		p.ProviderTmdb, _ = providerIDs["Tmdb"].(string)
	}
	if rt, ok := numericInt64(item["RunTimeTicks"]); ok && rt > 0 && p.RuntimeTicks == 0 {
		p.RuntimeTicks = rt
	}

	// Episode-specific: series info
	if p.ItemType == "Episode" {
		p.SeriesName, _ = item["SeriesName"].(string)
		if parentIdx, ok := numericInt(item["ParentIndexNumber"]); ok {
			p.ParentIndexNumber = parentIdx
		}
		if idx, ok := numericInt(item["IndexNumber"]); ok {
			p.IndexNumber = idx
		}
		// Map seriesId to virtual
		if seriesID, _ := item["SeriesId"].(string); seriesID != "" {
			p.SeriesOriginalID = seriesID
			p.SeriesVirtualID = a.IDStore.GetOrCreateVirtualID(seriesID, serverID)
		}
	}
}

// unmarshalJSONWithNumbers retains exact JSON number literals while decoding
// through any. A float64 intermediate would round Emby ticks beyond 2^53.
func unmarshalJSONWithNumbers(raw []byte, out any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return fmt.Errorf("trailing data after JSON value")
	}
	return nil
}

// numericInt64 extracts integer playback ticks while preserving json.Number.
func numericInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(math.Round(n)), true
	case json.Number:
		value, err := n.Int64()
		return value, err == nil
	case int64:
		return n, true
	case int:
		return int64(n), true
	}
	return 0, false
}

func (a *App) translateMediaSourceQuery(values url.Values) {
	if mediaSourceID := values.Get("MediaSourceId"); mediaSourceID != "" {
		if resolved := a.IDStore.ResolveVirtualID(mediaSourceID); resolved != nil {
			values.Set("MediaSourceId", resolved.OriginalID)
		}
	}
}

func (a *App) performUpstream(ctx *http.Request, client *UpstreamClient, method, path string, query url.Values, body any) (*http.Response, error) {
	reqCtx := requestContextFrom(ctx.Context())
	return client.doRequest(ctx.Context(), reqCtx, method, path, query, body, client.requestHeaders(reqCtx, a.Identity), false)
}

func readUpstreamJSONOrNoContent(resp *http.Response) (int, any, error) {
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		payload, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, nil, fmt.Errorf("upstream request failed: %s %s", resp.Status, string(bytes.TrimSpace(payload)))
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || resp.StatusCode == http.StatusNoContent {
		return resp.StatusCode, nil, nil
	}
	var payload any
	if err := unmarshalJSONWithNumbers(raw, &payload); err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, payload, nil
}

func (a *App) forwardNoContent(r *http.Request, client *UpstreamClient, method, path string, query url.Values, body any) error {
	resp, err := a.performUpstream(r, client, method, path, query, body)
	if err != nil {
		return classifySessionTransportError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return newSessionUpstreamRejectedError(resp.StatusCode)
	}
	// Session/no-content calls use the HTTP status as the upstream confirmation.
	// Some Emby-compatible servers return a small non-JSON body with 200; that is
	// still a successful session update and must not be reclassified as a failure.
	return nil
}

func (a *App) forwardJSONOrNoContent(r *http.Request, client *UpstreamClient, method, path string, query url.Values, body any) (int, any, error) {
	resp, err := a.performUpstream(r, client, method, path, query, body)
	if err != nil {
		return 0, nil, err
	}
	return readUpstreamJSONOrNoContent(resp)
}

func asBodyMap(payload any) (map[string]any, bool) {
	if payload == nil {
		return map[string]any{}, true
	}
	body, ok := payload.(map[string]any)
	return body, ok
}

func (a *App) heartbeatPlaybackLease(reqCtx *RequestContext, serverID string) bool {
	limiterUserID, ok := a.playbackLimiterKey(reqCtx, serverID)
	if !ok {
		return false
	}
	deviceID := playbackDeviceID(reqCtx)
	if deviceID == "" {
		return false
	}
	refreshed := a.PlaybackLimiter.Heartbeat(limiterUserID, serverID, deviceID)
	if refreshed {
		a.notePlaybackClientMeta(reqCtx, serverID)
	}
	return refreshed
}

func (a *App) notePlaybackClientMeta(reqCtx *RequestContext, serverID string) {
	if reqCtx == nil || reqCtx.ProxyUser == nil || a.PlaybackLimiter == nil {
		return
	}
	headers := normalizeCapturedHeaders(reqCtx.Headers)
	a.PlaybackLimiter.NoteClientMeta(reqCtx.ProxyUser.UserID, serverID, playbackDeviceID(reqCtx), headers.Get("X-Emby-Client"), headers.Get("X-Emby-Device-Name"))
}

// stopPlaybackLease releases only the lease owned by the resolved lifecycle
// device and the exact upstream PlaySessionID. Device identity comes from the
// request context; callers pass the session after virtual-ID translation.
func (a *App) stopPlaybackLease(reqCtx *RequestContext, serverID, playSessionID string) bool {
	limiterUserID, ok := a.playbackLimiterKey(reqCtx, serverID)
	if !ok {
		return false
	}
	deviceID := playbackDeviceID(reqCtx)
	if deviceID == "" {
		return false
	}
	return a.PlaybackLimiter.Stop(limiterUserID, serverID, deviceID, playSessionID)
}

// sessionUpstreamClient centralizes the lifecycle availability gate. A missing
// client and a configured-but-offline client are the same availability state to
// Playing/Progress; Stopped consumes the same gate but applies its own local
// finalization semantics.
func (a *App) sessionUpstreamClient(serverID string) (*UpstreamClient, bool) {
	if a == nil || a.Upstream == nil {
		return nil, false
	}
	client := a.Upstream.ClientByID(serverID)
	if client == nil {
		return nil, false
	}
	// Missing UserID must reach outbound preparation so its original 503
	// kind/field response and authentication recovery remain intact. IsOnline
	// includes UserID readiness and would incorrectly classify that failure as
	// offline, hiding it behind Stopped's best-effort 204 response.
	client.mu.RLock()
	available := client.Online && client.AccessToken != ""
	client.mu.RUnlock()
	return client, available
}

// finalizeStoppedPlayback applies the local half of a Stopped event exactly once.
// It intentionally runs even when outbound request preparation failed: the client
// has ended playback locally, so watch progress must be persisted and only the
// matching device/session lease may be released.
func (a *App) finalizeStoppedPlayback(r *http.Request, virtualItemID string, body map[string]any, serverID, playSessionID string) {
	a.recordSessionWatchEvent(r, virtualItemID, body, serverID, playbackWatchStopped)
	a.stopAdmittedPlaybackLease(r, serverID, playSessionID)
}

// handleStoppedPreparationError preserves the preparation error response while
// still finalizing the local Stopped lifecycle. Non-preparation errors are left to
// the existing best-effort upstream-error path.
func (a *App) handleStoppedPreparationError(w http.ResponseWriter, r *http.Request, virtualItemID string, body map[string]any, serverID, playSessionID string, err error) bool {
	status, ok := preparationErrorStatus(err)
	if !ok {
		return false
	}
	a.finalizeStoppedPlayback(r, virtualItemID, body, serverID, playSessionID)
	writeJSON(w, status, preparationErrorBody(err))
	return true
}

// normalizeTickFields converts integral floating-point/decimal JSON numbers
// (e.g. 12345.0) in the specified Emby tick fields to exact int64 values before
// forwarding upstream or parsing locally, while leaving non-numeric, negative,
// overflowing, and non-integral values untouched for validation.
func normalizeTickFields(body map[string]any, fields ...string) {
	if body == nil {
		return
	}
	for _, field := range fields {
		raw, exists := body[field]
		if !exists || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case json.Number:
			if _, err := v.Int64(); err == nil {
				continue
			}
			if r, ok := new(big.Rat).SetString(v.String()); ok && r.IsInt() && r.Num().IsInt64() {
				if n := r.Num().Int64(); n >= 0 {
					body[field] = n
				}
			}
		case float64:
			const exactIntegerLimit = 1 << 53
			if !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v < exactIntegerLimit && math.Trunc(v) == v {
				body[field] = int64(v)
			}
		}
	}
}

// normalizeSessionTickFields normalizes tick fields on Sessions/Playing* payloads.
func normalizeSessionTickFields(body map[string]any) {
	normalizeTickFields(body, "PositionTicks", "RunTimeTicks", "PlaybackStartTimeTicks")
}

func isClientInputPreparationError(err error) bool {
	prep, ok := asPreparationError(err)
	return ok && prep.Kind != "missing-upstream-auth-state"
}

func (a *App) handleSessionPlaying(w http.ResponseWriter, r *http.Request) {
	payload, err := decodeOptionalJSON(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}
	body, ok := asBodyMap(payload)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid session payload"})
		return
	}
	virtualItemID, _ := body["ItemId"].(string) // capture before translation
	mediaID, _ := body["MediaSourceId"].(string)
	if a.sessionTargetAccessDenied(requestContextFrom(r.Context()), virtualItemID, mediaID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	serverID, found := a.translateSessionBodyIDs(requestContextFrom(r.Context()), body)
	if !found {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Cannot determine target server"})
		return
	}
	if !a.isServerAllowed(requestContextFrom(r.Context()), serverID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	normalizeSessionTickFields(body)
	r = a.admitSessionWatchRequest(r, virtualItemID, body, serverID, playbackWatchStarted)
	if a.playbackDeviceIDRequired(requestContextFrom(r.Context()), serverID) {
		writePlaybackDeviceIDRequired(w)
		return
	}
	regular := isRegularProxyUser(r)
	client, available := a.sessionUpstreamClient(serverID)
	if !available {
		if !regular {
			writeSessionUpstreamUnavailable(w)
			return
		}
		if a.Logger != nil {
			a.Logger.Warnf("Sessions/Playing upstream unavailable (server %s), persisting locally", serverID)
		}
		a.recordSessionWatchEvent(r, virtualItemID, body, serverID, playbackWatchStarted)
		a.heartbeatPlaybackLease(requestContextFrom(r.Context()), serverID)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := a.forwardNoContent(r, client, http.MethodPost, "/Sessions/Playing", nil, body); err != nil {
		// A client-input preparation failure means the request never left the
		// process and reflects invalid request construction; preserve it without
		// recording local progress.
		if status, ok := preparationErrorStatus(err); ok {
			if !regular || isClientInputPreparationError(err) {
				writeJSON(w, status, preparationErrorBody(err))
				return
			}
		}
		if a.Logger != nil {
			a.Logger.Warnf("Sessions/Playing upstream error (server %s): %s", serverID, sessionUpstreamErrorLogDetail(err))
		}
		if !regular {
			if !writeSessionUpstreamError(w, err) {
				writeJSON(w, http.StatusBadGateway, map[string]any{
					"code":    upstreamSessionFailedCode,
					"message": "Upstream session request failed",
				})
			}
			return
		}
	}

	// Regular proxy users follow Option A (local-first reliable watch state):
	// commit local watch state and lease heartbeat even when the upstream is
	// unavailable or rejects the session update. Administrators keep strict
	// upstream-confirmation semantics above.
	a.recordSessionWatchEvent(r, virtualItemID, body, serverID, playbackWatchStarted)
	a.heartbeatPlaybackLease(requestContextFrom(r.Context()), serverID)
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleSessionPlayingProgress(w http.ResponseWriter, r *http.Request) {
	payload, err := decodeOptionalJSON(r)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	body, ok := asBodyMap(payload)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	virtualItemID, _ := body["ItemId"].(string)
	mediaID, _ := body["MediaSourceId"].(string)
	if a.sessionTargetAccessDenied(requestContextFrom(r.Context()), virtualItemID, mediaID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	serverID, found := a.translateSessionBodyIDs(requestContextFrom(r.Context()), body)
	if !found {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !a.isServerAllowed(requestContextFrom(r.Context()), serverID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	normalizeSessionTickFields(body)
	r = a.admitSessionWatchRequest(r, virtualItemID, body, serverID, playbackWatchProgress)
	if a.playbackDeviceIDRequired(requestContextFrom(r.Context()), serverID) {
		writePlaybackDeviceIDRequired(w)
		return
	}
	regular := isRegularProxyUser(r)
	client, available := a.sessionUpstreamClient(serverID)
	upstreamConfirmed := false
	if !available {
		if !regular {
			writeSessionUpstreamUnavailable(w)
			return
		}
		if a.Logger != nil {
			a.Logger.Warnf("Sessions/Playing/Progress upstream unavailable (server %s), persisting locally", serverID)
		}
	} else if err := a.forwardNoContent(r, client, http.MethodPost, "/Sessions/Playing/Progress", nil, body); err != nil {
		if status, ok := preparationErrorStatus(err); ok {
			if !regular || isClientInputPreparationError(err) {
				writeJSON(w, status, preparationErrorBody(err))
				return
			}
		}
		if a.Logger != nil {
			a.Logger.Warnf("Sessions/Playing/Progress upstream error (server %s): %s", serverID, sessionUpstreamErrorLogDetail(err))
		}
		if !regular {
			if !writeSessionUpstreamError(w, err) {
				writeJSON(w, http.StatusBadGateway, map[string]any{
					"code":    upstreamSessionFailedCode,
					"message": "Upstream session request failed",
				})
			}
			return
		}
	} else {
		upstreamConfirmed = true
	}

	// Regular proxy users commit local watch state and lease heartbeat even on
	// upstream failure/offline. Keepalive verification strictly requires an
	// upstream 2xx confirmation so offline local saves never spoof upstream activity.
	a.recordSessionWatchEvent(r, virtualItemID, body, serverID, playbackWatchProgress)
	if upstreamConfirmed {
		if upstreamItemID, ticks, played := sessionKeepalivePayloadFlags(body); ticks > 0 {
			a.scheduleKeepaliveVerification(requestContextFrom(r.Context()), serverID, upstreamItemID, "verified_progress", ticks, played)
		}
	}
	a.heartbeatPlaybackLease(requestContextFrom(r.Context()), serverID)
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleSessionPlayingStopped(w http.ResponseWriter, r *http.Request) {
	payload, err := decodeOptionalJSON(r)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	body, ok := asBodyMap(payload)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	virtualItemID, _ := body["ItemId"].(string)
	mediaID, _ := body["MediaSourceId"].(string)
	if a.sessionTargetAccessDenied(requestContextFrom(r.Context()), virtualItemID, mediaID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	serverID, found := a.translateSessionBodyIDs(requestContextFrom(r.Context()), body)
	if !found {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	playSessionID, _ := body["PlaySessionId"].(string)
	if !a.isServerAllowed(requestContextFrom(r.Context()), serverID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	normalizeSessionTickFields(body)
	r = a.admitSessionWatchRequest(r, virtualItemID, body, serverID, playbackWatchStopped)
	if a.playbackDeviceIDRequired(requestContextFrom(r.Context()), serverID) {
		// Preserve the terminal handler shape. Without an admitted device/session
		// identity, the shared writer skips this event and no lease is released.
		a.recordSessionWatchEvent(r, virtualItemID, body, serverID, playbackWatchStopped)
		writePlaybackDeviceIDRequired(w)
		return
	}
	client, available := a.sessionUpstreamClient(serverID)
	if !available {
		// Stopped is a client-observed terminal event. Even when the upstream is
		// unavailable, preserve the final local progress and release only the exact
		// matching device/session lease instead of stranding it until stale timeout.
		a.finalizeStoppedPlayback(r, virtualItemID, body, serverID, playSessionID)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	stoppedConfirmed := true
	if err := a.forwardNoContent(r, client, http.MethodPost, "/Sessions/Playing/Stopped", nil, body); err != nil {
		stoppedConfirmed = false
		if a.handleStoppedPreparationError(w, r, virtualItemID, body, serverID, playSessionID, err) {
			return
		}
		if a.Logger != nil {
			a.Logger.Warnf("Sessions/Playing/Stopped upstream error (server %s): %s", serverID, sessionUpstreamErrorLogDetail(err))
		}
	}
	if stoppedConfirmed {
		failed, _ := body["Failed"].(bool)
		if !failed {
			if upstreamItemID, ticks, played := sessionKeepalivePayloadFlags(body); ticks > 0 || played {
				a.scheduleKeepaliveVerification(requestContextFrom(r.Context()), serverID, upstreamItemID, "verified_stopped", ticks, played)
			}
		}
	}
	a.finalizeStoppedPlayback(r, virtualItemID, body, serverID, playSessionID)
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleSessionsCapabilities(w http.ResponseWriter, r *http.Request) {
	a.broadcastCapabilities(w, r, "/Sessions/Capabilities", false)
}

func (a *App) handleSessionsCapabilitiesFull(w http.ResponseWriter, r *http.Request) {
	a.broadcastCapabilities(w, r, "/Sessions/Capabilities/Full", true)
}

// capabilitiesQueryHasKey treats capitalization aliases as one Query field.
func capabilitiesQueryHasKey(query url.Values, name string) bool {
	for key := range query {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}

// Basic Capabilities has Query fields only. Explicit Query beats legacy
// clients' body values; no unknown fields or authentication data cross over.
func moveLegacyCapabilitiesToQuery(query url.Values, payload any) {
	fields, ok := payload.(map[string]any)
	if !ok {
		return
	}
	for _, key := range []string{"SupportsMediaControl", "SupportsSync"} {
		if capabilitiesQueryHasKey(query, key) {
			continue
		}
		if v, valid := fields[key].(bool); valid {
			query.Set(key, fmt.Sprint(v))
		}
	}
	for _, key := range []string{"PlayableMediaTypes", "SupportedCommands"} {
		if capabilitiesQueryHasKey(query, key) {
			continue
		}
		raw, ok := fields[key].([]any)
		if !ok {
			continue
		}
		values := make([]string, 0, len(raw))
		valid := true
		for _, entry := range raw {
			v, ok := entry.(string)
			if !ok {
				valid = false
				break
			}
			values = append(values, v)
		}
		if valid {
			query.Set(key, strings.Join(values, ","))
		}
	}
}

// Capabilities Id identifies an upstream session. A client-provided Id that
// cannot be proven to belong to one authorized upstream must never be blindly
// broadcast to multiple upstreams. Full retains JSON; Basic has no body.
func (a *App) broadcastCapabilities(w http.ResponseWriter, r *http.Request, path string, full bool) {
	body, err := decodeOptionalJSON(r)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	query := cloneValues(r.URL.Query())
	sessionID := ""
	seenSessionID := false
	for key, values := range query {
		if !strings.EqualFold(key, "Id") {
			continue
		}
		delete(query, key)
		if len(values) != 1 || (seenSessionID && sessionID != values[0]) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		seenSessionID = true
		sessionID = values[0]
	}
	if sessionID == "" || a.IDStore == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	resolved := a.IDStore.ResolveVirtualID(sessionID)
	reqCtx := requestContextFrom(r.Context())
	if resolved == nil || resolved.ServerID == "" || !a.isServerAllowed(reqCtx, resolved.ServerID) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	query.Set("Id", resolved.OriginalID)
	if !full {
		moveLegacyCapabilitiesToQuery(query, body)
		body = nil
	}
	for _, client := range a.allowedClients(reqCtx) {
		if client.ID != resolved.ServerID {
			continue
		}
		if err := a.forwardNoContent(r, client, http.MethodPost, path, query, body); err != nil {
			if status, ok := preparationErrorStatus(err); ok {
				writeJSON(w, status, preparationErrorBody(err))
				return
			}
		}
		break
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleUserPlayingItemStart(w http.ResponseWriter, r *http.Request) {
	a.handleUserPlayingItem(w, r, http.MethodPost)
}

func (a *App) handleUserPlayingItemStop(w http.ResponseWriter, r *http.Request) {
	a.handleUserPlayingItem(w, r, http.MethodDelete)
}

func (a *App) handleUserPlayingItem(w http.ResponseWriter, r *http.Request, method string) {
	mediaID, _ := explicitMediaSourceID(r.URL.Query(), nil)
	if a.sessionTargetAccessDenied(requestContextFrom(r.Context()), r.PathValue("itemId"), mediaID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	resolved, query, found := a.resolveLegacyWatchTarget(r)
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Cannot determine authorized playback source"})
		return
	}
	kind := playbackWatchStarted
	if method == http.MethodDelete {
		kind = playbackWatchStopped
	}
	// Ordering is captured before version qualification or lifecycle network I/O.
	r = a.admitLegacyWatchRequest(r, resolved.ServerID, resolved.OriginalID, query, kind)
	if kind == playbackWatchStopped {
		// Also finish the captured lease on a version/preparation rejection. The
		// revision fence makes a repeated successful finalization harmless.
		sessionID, _ := legacyPlaySessionID(query)
		defer a.stopAdmittedPlaybackLease(r, resolved.ServerID, sessionID)
	}
	if _, available := a.sessionUpstreamClient(resolved.ServerID); !available {
		if kind == playbackWatchStopped {
			a.recordLegacyWatchEvent(r, resolved.ServerID, resolved.OriginalID, query, kind)
			w.WriteHeader(http.StatusNoContent)
		} else {
			writeSessionUpstreamUnavailable(w)
		}
		return
	}
	if sourceID, err := explicitMediaSourceID(r.URL.Query(), nil); err != nil {
		writeMediaSelectionError(w, err)
		return
	} else if sourceID != "" {
		selection, err := a.selectAuthorizedMediaSource(r, r.PathValue("itemId"), sourceID, resolved)
		if err != nil {
			writeMediaSelectionError(w, err)
			return
		}
		if selection.ServerID != resolved.ServerID {
			writeMediaSelectionError(w, errMediaAccessDenied)
			return
		}
		setSelectedMediaSource(query, nil, selection)
	}
	path := "/Users/" + resolved.Client.clientUserID() + "/PlayingItems/" + resolved.OriginalID
	err := a.forwardNoContent(r, resolved.Client, method, path, query, nil)
	if err == nil || kind == playbackWatchStopped {
		a.recordLegacyWatchEvent(r, resolved.ServerID, resolved.OriginalID, query, kind)
	}
	if err == nil && kind == playbackWatchStopped {
		if ticks := legacyKeepalivePositionTicks(query); ticks > 0 {
			a.scheduleKeepaliveVerification(requestContextFrom(r.Context()), resolved.ServerID, resolved.OriginalID, "verified_stopped", ticks, false)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handlePlayedItemAdd(w http.ResponseWriter, r *http.Request) {
	a.handlePlayedItemState(w, r, http.MethodPost, true, false)
}

func (a *App) handlePlayedItemRemove(w http.ResponseWriter, r *http.Request) {
	a.handlePlayedItemState(w, r, http.MethodDelete, false, false)
}

func (a *App) handlePlayedItemRemoveCompat(w http.ResponseWriter, r *http.Request) {
	a.handlePlayedItemState(w, r, http.MethodPost, false, true)
}

type userStateForwardCandidate struct {
	ServerID   string
	OriginalID string
	Client     *UpstreamClient
}

func (a *App) onlineUserStateCandidates(resolved *routeResolution) []userStateForwardCandidate {
	if resolved == nil || a.Upstream == nil {
		return nil
	}
	candidates := make([]userStateForwardCandidate, 0, len(resolved.OtherInstances)+1)
	if resolved.Client != nil && resolved.Client.IsOnline() {
		candidates = append(candidates, userStateForwardCandidate{
			ServerID:   resolved.ServerID,
			OriginalID: resolved.OriginalID,
			Client:     resolved.Client,
		})
	}
	for _, other := range resolved.OtherInstances {
		if other.ServerID == "" || other.OriginalID == "" {
			continue
		}
		client := a.Upstream.ClientByID(other.ServerID)
		if client == nil || !client.IsOnline() {
			continue
		}
		candidates = append(candidates, userStateForwardCandidate{
			ServerID:   other.ServerID,
			OriginalID: other.OriginalID,
			Client:     client,
		})
	}
	return candidates
}

var errWatchAuthorizationRevoked = errors.New("watch authorization revoked")

func (a *App) watchItemInstanceAuthorizedLocked(scope mediaAccessScope, virtualItemID, serverID, originalID string) bool {
	if !scope.allows(serverID) || originalID == "" || a.IDStore == nil {
		return false
	}
	for _, inst := range authorizedMediaInstances(scope, a.IDStore.ResolveVirtualID(virtualItemID)) {
		if inst.ServerID == serverID && inst.OriginalID == originalID {
			return true
		}
	}
	return false
}

// forwardUserStateMutation tries the primary online instance first, and only if
// it fails falls back to remaining authorized online instances for merged items.
// Authorization is re-verified under watchLifecycleMu.RLock before each attempt
// so a revocation during an in-flight request stops fallback immediately.
func (a *App) forwardUserStateMutation(r *http.Request, virtualItemID string, resolved *routeResolution, method string, pathFor func(userID, itemID string) string, query url.Values, body any) (string, int, any, error) {
	candidates := a.onlineUserStateCandidates(resolved)
	if len(candidates) == 0 {
		return resolved.ServerID, 0, nil, errMediaSourceUnavailable
	}
	reqCtx := requestContextFrom(r.Context())
	var lastErr error
	var lastStatus int
	lastServerID := candidates[0].ServerID
	for _, cand := range candidates {
		a.watchLifecycleMu.RLock()
		scope := a.mediaAccessScopeLocked(reqCtx)
		authorized := a.requestAuthorizationValidLocked(reqCtx) &&
			a.watchItemInstanceAuthorizedLocked(scope, virtualItemID, cand.ServerID, cand.OriginalID)
		a.watchLifecycleMu.RUnlock()
		if !authorized {
			return cand.ServerID, 0, nil, errWatchAuthorizationRevoked
		}
		lastServerID = cand.ServerID
		status, payload, err := a.forwardJSONOrNoContent(r, cand.Client, method, pathFor(cand.Client.clientUserID(), cand.OriginalID), query, body)
		if err == nil {
			return cand.ServerID, status, payload, nil
		}
		if errors.Is(err, errMediaAccessDenied) {
			return cand.ServerID, 0, nil, errWatchAuthorizationRevoked
		}
		lastStatus = status
		lastErr = err
	}
	return lastServerID, lastStatus, nil, lastErr
}

func userStateUpstreamErrorLogDetail(status int, err error) string {
	if errors.Is(err, errMediaSourceUnavailable) {
		return "upstream unavailable"
	}
	if status > 0 {
		return fmt.Sprintf("upstream rejected (status %d)", status)
	}
	return classifySessionTransportError(err).Error()
}

func (a *App) mutateLocalPlayedSequenced(reqCtx *RequestContext, virtualItemID, initialCanonicalID string, played bool, playedAt int64, seq uint64) error {
	canonicalID := a.IDStore.CanonicalMergeID(virtualItemID)
	if initialCanonicalID == "" {
		initialCanonicalID = canonicalID
	}
	userID := reqCtx.ProxyUser.UserID
	return a.authenticatedWatchMutation(reqCtx, canonicalID, func() error {
		currentID := a.IDStore.CanonicalMergeID(virtualItemID)
		return a.watchPlayback.mutate(userID, currentID, false, func() error {
			// MarkPlayedAt always resets position_ticks = 0, so a played-only mutation
			// must be newer than both played and position commits and record both.
			if !a.watchPlayback.userStateAspectAllowedLocked(userID, initialCanonicalID, currentID, "played", seq) ||
				!a.watchPlayback.userStateAspectAllowedLocked(userID, initialCanonicalID, currentID, "position", seq) {
				return nil
			}
			a.watchPlayback.invalidateShared(userID, currentID)
			for key := range a.watchPlayback.entries {
				if key.Session.ProxyUserID == userID && key.VirtualItemID == currentID {
					delete(a.watchPlayback.entries, key)
				}
			}
			if err := a.WatchStore.SeedMergeState(userID, currentID); err != nil {
				return err
			}
			if err := a.WatchStore.MarkPlayedAt(userID, currentID, played, playedAt); err != nil {
				return err
			}
			a.watchPlayback.recordUserStateAspectLocked(userID, initialCanonicalID, currentID, "played", seq)
			a.watchPlayback.recordUserStateAspectLocked(userID, initialCanonicalID, currentID, "position", seq)
			return nil
		})
	})
}

func (a *App) mutateLocalFavoriteSequenced(reqCtx *RequestContext, virtualItemID, initialCanonicalID string, favorite bool, seq uint64) error {
	canonicalID := a.IDStore.CanonicalMergeID(virtualItemID)
	if initialCanonicalID == "" {
		initialCanonicalID = canonicalID
	}
	userID := reqCtx.ProxyUser.UserID
	return a.authenticatedWatchMutation(reqCtx, canonicalID, func() error {
		currentID := a.IDStore.CanonicalMergeID(virtualItemID)
		return a.watchPlayback.mutate(userID, currentID, false, func() error {
			if !a.watchPlayback.userStateAspectAllowedLocked(userID, initialCanonicalID, currentID, "favorite", seq) {
				return nil
			}
			if err := a.WatchStore.SeedMergeState(userID, currentID); err != nil {
				return err
			}
			if err := a.WatchStore.SetFavorite(userID, currentID, favorite); err != nil {
				return err
			}
			a.watchPlayback.recordUserStateAspectLocked(userID, initialCanonicalID, currentID, "favorite", seq)
			return nil
		})
	})
}

func (a *App) mutateLocalUserDataSequenced(reqCtx *RequestContext, virtualItemID, initialCanonicalID string, played *bool, position *int64, runtime int64, favorite *bool, playedAt int64, seq uint64) error {
	canonicalID := a.IDStore.CanonicalMergeID(virtualItemID)
	if initialCanonicalID == "" {
		initialCanonicalID = canonicalID
	}
	userID := reqCtx.ProxyUser.UserID
	return a.authenticatedWatchMutation(reqCtx, canonicalID, func() error {
		currentID := a.IDStore.CanonicalMergeID(virtualItemID)
		return a.watchPlayback.mutate(userID, currentID, false, func() error {
			playedAllowed := a.watchPlayback.userStateAspectAllowedLocked(userID, initialCanonicalID, currentID, "played", seq)
			positionAllowed := a.watchPlayback.userStateAspectAllowedLocked(userID, initialCanonicalID, currentID, "position", seq)
			// MarkPlayedAt always resets position_ticks = 0, so it must satisfy both played and position ordering.
			applyPlayed := played != nil && playedAllowed && positionAllowed
			applyPosition := position != nil && positionAllowed
			applyFavorite := favorite != nil && a.watchPlayback.userStateAspectAllowedLocked(userID, initialCanonicalID, currentID, "favorite", seq)
			if !applyPlayed && !applyPosition && !applyFavorite {
				return nil
			}
			if applyPlayed || applyPosition {
				a.watchPlayback.invalidateShared(userID, currentID)
				for key := range a.watchPlayback.entries {
					if key.Session.ProxyUserID == userID && key.VirtualItemID == currentID {
						delete(a.watchPlayback.entries, key)
					}
				}
			}
			if err := a.WatchStore.SeedMergeState(userID, currentID); err != nil {
				return err
			}
			if applyPlayed && !*played {
				if err := a.WatchStore.MarkPlayedAt(userID, currentID, false, playedAt); err != nil {
					return fmt.Errorf("Failed to update local watched state")
				}
				a.watchPlayback.recordUserStateAspectLocked(userID, initialCanonicalID, currentID, "played", seq)
				a.watchPlayback.recordUserStateAspectLocked(userID, initialCanonicalID, currentID, "position", seq)
			}
			if applyPosition {
				if err := a.WatchStore.UpdatePositionAt(userID, currentID, *position, runtime, playedAt); err != nil {
					return fmt.Errorf("Failed to update local playback position")
				}
				a.watchPlayback.recordUserStateAspectLocked(userID, initialCanonicalID, currentID, "position", seq)
			}
			if applyFavorite {
				if err := a.WatchStore.SetFavorite(userID, currentID, *favorite); err != nil {
					return fmt.Errorf("Failed to update local favorite state")
				}
				a.watchPlayback.recordUserStateAspectLocked(userID, initialCanonicalID, currentID, "favorite", seq)
			}
			if applyPlayed && *played {
				if err := a.WatchStore.MarkPlayedAt(userID, currentID, true, playedAt); err != nil {
					return fmt.Errorf("Failed to update local watched state")
				}
				a.watchPlayback.recordUserStateAspectLocked(userID, initialCanonicalID, currentID, "played", seq)
				a.watchPlayback.recordUserStateAspectLocked(userID, initialCanonicalID, currentID, "position", seq)
			}
			return nil
		})
	})
}

func decodeOptionalJSONPreservingContentType(r *http.Request) (any, error) {
	contentType := r.Header.Get("Content-Type")
	body, err := decodeOptionalJSON(r)
	if err != nil {
		return nil, err
	}
	if body == nil && contentType != "" {
		body = rawRequestBody{data: nil, contentType: contentType}
	}
	return body, nil
}

func (a *App) writeLocalUserDataResponse(w http.ResponseWriter, r *http.Request, virtualItemID string) {
	var row *WatchProgress
	if a.WatchStore != nil {
		loaded, err := a.visibleWatchProgress(r, virtualItemID)
		if err == nil {
			row = loaded
		}
	}
	dto := map[string]any{"ItemId": virtualItemID}
	applyUserDataState(dto, row)
	writeJSON(w, http.StatusOK, dto)
}

func (a *App) handlePlayedItemState(w http.ResponseWriter, r *http.Request, method string, played, deleteCompat bool) {
	virtualItemID := r.PathValue("itemId")
	resolved, routeOK := a.resolveRequestUserStateRouteID(w, r, virtualItemID)
	if !routeOK {
		return
	}
	if resolved == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Item not found"})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}

	// Hills sends the standard PlayedItems mutation with an empty JSON body
	// (Content-Type: application/json, Content-Length: 0). Preserve the declared
	// media type when forwarding the empty body.
	body, err := decodeOptionalJSONPreservingContentType(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}

	regular := isRegularProxyUser(r)
	query := cloneValues(r.URL.Query())
	pathFor := func(userID, itemID string) string {
		path := fmt.Sprintf("/Users/%s/PlayedItems/%s", userID, itemID)
		if deleteCompat {
			path += "/Delete"
		}
		return path
	}

	var (
		responseServerID   string
		status             int
		payload            any
		upstreamErr        error
		mutationSeq        uint64
		initialCanonicalID string
	)
	if regular && a.WatchStore != nil {
		if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyUser != nil {
			initialCanonicalID = a.IDStore.CanonicalMergeID(virtualItemID)
			mutationSeq = a.watchPlayback.beginUserStateMutation(reqCtx.ProxyUser.UserID, initialCanonicalID)
		}
	}
	if !regular {
		responseServerID = resolved.ServerID
		status, payload, upstreamErr = a.forwardJSONOrNoContent(r, resolved.Client, method, pathFor(resolved.Client.clientUserID(), resolved.OriginalID), query, body)
		if upstreamErr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "Upstream user state request failed"})
			return
		}
	} else {
		responseServerID, status, payload, upstreamErr = a.forwardUserStateMutation(r, virtualItemID, resolved, method, pathFor, query, body)
		if errors.Is(upstreamErr, errWatchAuthorizationRevoked) {
			writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
			return
		}
		if upstreamErr != nil && a.Logger != nil {
			a.Logger.Warnf("PlayedItems upstream error (server %s): %s", responseServerID, userStateUpstreamErrorLogDetail(status, upstreamErr))
		}
	}

	if a.WatchStore != nil && regular {
		if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyUser != nil {
			if err := a.ensureWatchRecordMetadata(r, reqCtx, virtualItemID, resolved); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "Failed to prepare local watched state"})
				return
			}
			playedAt := parseLocalPlayedAt(query.Get("DatePlayed"))
			if err := a.mutateLocalPlayedSequenced(reqCtx, virtualItemID, initialCanonicalID, played, playedAt, mutationSeq); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "Failed to update local watched state"})
				return
			}
		}
	}

	if upstreamErr != nil {
		if a.WatchStore != nil {
			a.writeLocalUserDataResponse(w, r, virtualItemID)
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": userStateUpstreamErrorLogDetail(status, upstreamErr)})
		return
	}

	if payload == nil {
		if status == 0 {
			status = http.StatusNoContent
		}
		w.WriteHeader(status)
		return
	}
	a.overlayLocalUserData(r, virtualItemID, payload)
	cfg := a.ConfigStore.Snapshot()
	rewriteResponseIDs(payload, responseServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	writeJSON(w, status, payload)
}

func (a *App) handleUserItemUserData(w http.ResponseWriter, r *http.Request) {
	virtualItemID := r.PathValue("itemId")
	resolved, routeOK := a.resolveRequestUserStateRouteID(w, r, virtualItemID)
	if !routeOK {
		return
	}
	if resolved == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Item not found"})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	body, err := decodeOptionalJSONPreservingContentType(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}
	var playedValue *bool
	var favoriteValue *bool
	var positionValue *int64
	var runtimeValue int64
	var localPlayedAt int64
	if bodyMap, ok := body.(map[string]any); ok {
		normalizeTickFields(bodyMap, "PlaybackPositionTicks", "RunTimeTicks", "RuntimeTicks")
		if played, ok := bodyMap["Played"].(bool); ok {
			playedValue = &played
		}
		if favorite, ok := bodyMap["IsFavorite"].(bool); ok {
			favoriteValue = &favorite
		}
		if position, ok := numericInt64(bodyMap["PlaybackPositionTicks"]); ok {
			positionValue = &position
		}
		if runtime, ok := numericInt64(bodyMap["RunTimeTicks"]); ok {
			runtimeValue = runtime
		} else if runtime, ok := numericInt64(bodyMap["RuntimeTicks"]); ok {
			runtimeValue = runtime
		}
		if text, _ := bodyMap["LastPlayedDate"].(string); text != "" {
			localPlayedAt = parseLocalPlayedAt(text)
		}
	}
	regular := isRegularProxyUser(r)
	pathFor := func(userID, itemID string) string {
		return fmt.Sprintf("/Users/%s/Items/%s/UserData", userID, itemID)
	}
	var (
		responseServerID   string
		status             int
		payload            any
		upstreamErr        error
		mutationSeq        uint64
		initialCanonicalID string
	)
	if regular && a.WatchStore != nil && (positionValue != nil || playedValue != nil || favoriteValue != nil) {
		if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyUser != nil {
			initialCanonicalID = a.IDStore.CanonicalMergeID(virtualItemID)
			mutationSeq = a.watchPlayback.beginUserStateMutation(reqCtx.ProxyUser.UserID, initialCanonicalID)
		}
	}
	if !regular {
		responseServerID = resolved.ServerID
		status, payload, upstreamErr = a.forwardJSONOrNoContent(r, resolved.Client, http.MethodPost, pathFor(resolved.Client.clientUserID(), resolved.OriginalID), nil, body)
		if upstreamErr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "Upstream user state request failed"})
			return
		}
	} else {
		responseServerID, status, payload, upstreamErr = a.forwardUserStateMutation(r, virtualItemID, resolved, http.MethodPost, pathFor, nil, body)
		if errors.Is(upstreamErr, errWatchAuthorizationRevoked) {
			writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
			return
		}
		if upstreamErr != nil && a.Logger != nil {
			a.Logger.Warnf("UserData upstream error (server %s): %s", responseServerID, userStateUpstreamErrorLogDetail(status, upstreamErr))
		}
	}
	if a.WatchStore != nil && regular {
		if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyUser != nil {
			if positionValue != nil || playedValue != nil || favoriteValue != nil {
				if err := a.ensureWatchRecordMetadata(r, reqCtx, virtualItemID, resolved); err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "Failed to prepare local user state"})
					return
				}
			}
			if err := a.mutateLocalUserDataSequenced(reqCtx, virtualItemID, initialCanonicalID,
				playedValue, positionValue, runtimeValue, favoriteValue, localPlayedAt, mutationSeq); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"message": err.Error()})
				return
			}
		}
	}
	if upstreamErr != nil {
		if a.WatchStore != nil {
			a.writeLocalUserDataResponse(w, r, virtualItemID)
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": userStateUpstreamErrorLogDetail(status, upstreamErr)})
		return
	}
	if payload == nil {
		if status == 0 {
			status = http.StatusNoContent
		}
		w.WriteHeader(status)
		return
	}
	// Overlay local UserData for non-admin users
	a.overlayLocalUserData(r, virtualItemID, payload)
	cfg := a.ConfigStore.Snapshot()
	rewriteResponseIDs(payload, responseServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	writeJSON(w, status, payload)
}

func (a *App) handleFavoriteItemAdd(w http.ResponseWriter, r *http.Request) {
	a.handleFavoriteItemState(w, r, http.MethodPost, true)
}

func (a *App) handleFavoriteItemRemove(w http.ResponseWriter, r *http.Request) {
	a.handleFavoriteItemState(w, r, http.MethodDelete, false)
}

func (a *App) handleFavoriteItemState(w http.ResponseWriter, r *http.Request, method string, favorite bool) {
	virtualItemID := r.PathValue("itemId")
	resolved, routeOK := a.resolveRequestUserStateRouteID(w, r, virtualItemID)
	if !routeOK {
		return
	}
	if resolved == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Item not found"})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	body, err := decodeOptionalJSONPreservingContentType(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"message": "Invalid JSON body"})
		return
	}
	regular := isRegularProxyUser(r)
	pathFor := func(userID, itemID string) string {
		return fmt.Sprintf("/Users/%s/FavoriteItems/%s", userID, itemID)
	}
	var (
		responseServerID   string
		status             int
		payload            any
		upstreamErr        error
		mutationSeq        uint64
		initialCanonicalID string
	)
	if regular && a.WatchStore != nil {
		if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyUser != nil {
			initialCanonicalID = a.IDStore.CanonicalMergeID(virtualItemID)
			mutationSeq = a.watchPlayback.beginUserStateMutation(reqCtx.ProxyUser.UserID, initialCanonicalID)
		}
	}
	if !regular {
		responseServerID = resolved.ServerID
		status, payload, upstreamErr = a.forwardJSONOrNoContent(r, resolved.Client, method, pathFor(resolved.Client.clientUserID(), resolved.OriginalID), nil, body)
		if upstreamErr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "Upstream user state request failed"})
			return
		}
	} else {
		responseServerID, status, payload, upstreamErr = a.forwardUserStateMutation(r, virtualItemID, resolved, method, pathFor, nil, body)
		if errors.Is(upstreamErr, errWatchAuthorizationRevoked) {
			writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
			return
		}
		if upstreamErr != nil && a.Logger != nil {
			a.Logger.Warnf("FavoriteItems upstream error (server %s): %s", responseServerID, userStateUpstreamErrorLogDetail(status, upstreamErr))
		}
	}
	if a.WatchStore != nil && regular {
		if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyUser != nil {
			if err := a.ensureWatchRecordMetadata(r, reqCtx, virtualItemID, resolved); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "Failed to prepare local favorite state"})
				return
			}
			if err := a.mutateLocalFavoriteSequenced(reqCtx, virtualItemID, initialCanonicalID, favorite, mutationSeq); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "Failed to update local favorite state"})
				return
			}
		}
	}
	if upstreamErr != nil {
		if a.WatchStore != nil {
			a.writeLocalUserDataResponse(w, r, virtualItemID)
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": userStateUpstreamErrorLogDetail(status, upstreamErr)})
		return
	}
	if payload == nil {
		if status == 0 {
			status = http.StatusNoContent
		}
		w.WriteHeader(status)
		return
	}
	a.overlayLocalUserData(r, virtualItemID, payload)
	cfg := a.ConfigStore.Snapshot()
	rewriteResponseIDs(payload, responseServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	writeJSON(w, status, payload)
}

// These compatibility wrappers keep existing explicit handlers small while all
// regular-user UserData semantics live in user_state.go.
func (a *App) overlayLocalUserDataItems(r *http.Request, items []map[string]any) {
	for _, item := range items {
		a.filterAuthorizedMediaSources(requestContextFrom(r.Context()), item)
	}
	sanitizeRegularMediaPayload(r, items)
	if a.WatchStore == nil || !isRegularProxyUser(r) || len(items) == 0 {
		return
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if id, _ := item["Id"].(string); id != "" {
			ids = append(ids, id)
		}
	}
	rows, err := a.visibleWatchProgressBatch(r, ids)
	if err != nil {
		a.logVisibleWatchReadError(err)
		for _, item := range items {
			clearPersonalUserState(item)
		}
		return
	}
	for _, item := range items {
		id, _ := item["Id"].(string)
		applyUserDataStateToItem(item, progressPtr(rows, id))
	}
}

func applyUserDataStateToItem(item map[string]any, row *WatchProgress) {
	if item == nil {
		return
	}
	if ud, ok := item["UserData"].(map[string]any); ok {
		applyUserDataState(ud, row)
	} else if row != nil && isBaseItemStateCandidate(item) {
		// Lists and explicit item responses need the same missing-UserData
		// behavior as the recursive fallback normalizer.
		ud := map[string]any{}
		if id, _ := item["Id"].(string); id != "" {
			ud["ItemId"] = id
		}
		applyUserDataState(ud, row)
		item["UserData"] = ud
	}
	if isUserDataMap(item) {
		applyUserDataState(item, row)
	}
}

func (a *App) overlayLocalUserData(r *http.Request, virtualItemID string, payload any) {
	a.normalizeLocalUserDataForItem(r, virtualItemID, payload)
}
