package backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

const (
	// playbackInfoMaxWorkers bounds concurrent upstream PlaybackInfo calls. It is
	// above any realistic upstream count so that no source queues behind another.
	playbackInfoMaxWorkers = 16
	// playbackInfoGraceWindow is how long the other upstreams get to answer once
	// the first usable PlaybackInfo has arrived.
	playbackInfoGraceWindow = 500 * time.Millisecond
)

// playbackInfoPayloadUsable reports whether an upstream answer already carries at
// least one MediaSource, i.e. is enough to start playback.
func playbackInfoPayloadUsable(payload any, err error) bool {
	if err != nil {
		return false
	}
	data, ok := payload.(map[string]any)
	if !ok {
		return false
	}
	sources, _ := data["MediaSources"].([]any)
	return len(sources) > 0
}

func directStreamTargetPath(rawDirectURL, streamBaseURL string) string {
	parsed, err := url.Parse(rawDirectURL)
	if err != nil || parsed.Path == "" || !strings.HasPrefix(parsed.Path, "/") {
		return ""
	}
	target := parsed.EscapedPath()
	if target == "" {
		target = parsed.Path
	}
	if base, err := url.Parse(streamBaseURL); err == nil {
		prefix := strings.TrimSuffix(base.EscapedPath(), "/")
		if prefix == "" {
			prefix = strings.TrimSuffix(base.Path, "/")
		}
		if prefix != "" && prefix != "/" {
			switch {
			case target == prefix:
				target = "/"
			case strings.HasPrefix(target, prefix+"/"):
				target = target[len(prefix):]
			}
		}
	}
	if !strings.HasPrefix(target, "/") {
		return ""
	}
	return target
}

type playbackInfoLeaseReservation struct {
	Applies  bool
	UserID   string
	ServerID string
	DeviceID string
	Result   playbackLeaseResult
}

// commitPlaybackInfoLease commits the successful upstream's PlaySessionID onto
// the lease that will own the playback. If PlaybackInfo fell back to another
// upstream, reserve that target first and only retire a source provisional lease
// when this request created it and still owns its exact revision.
func (a *App) commitPlaybackInfoLease(reqCtx *RequestContext, lease *playbackInfoLeaseReservation, itemID, serverID, playSessionID string) bool {
	if lease == nil || !lease.Applies {
		return true
	}

	sourceServerID := lease.ServerID
	sourceResult := lease.Result
	if serverID != sourceServerID {
		target := a.PlaybackLimiter.Reserve(lease.UserID, serverID, lease.DeviceID, itemID, "")
		if !target.Allowed {
			if sourceResult.Created {
				a.PlaybackLimiter.RollbackReservation(lease.UserID, sourceServerID, lease.DeviceID, sourceResult.Revision)
			}
			return false
		}
		lease.ServerID = serverID
		lease.Result = target
		a.notePlaybackClientMeta(reqCtx, serverID)
	}

	if playSessionID != "" {
		committed := a.PlaybackLimiter.Reserve(lease.UserID, lease.ServerID, lease.DeviceID, itemID, playSessionID)
		if !committed.Allowed {
			if lease.Result.Created {
				a.PlaybackLimiter.RollbackReservation(lease.UserID, lease.ServerID, lease.DeviceID, lease.Result.Revision)
			}
			if sourceServerID != lease.ServerID && sourceResult.Created {
				a.PlaybackLimiter.RollbackReservation(lease.UserID, sourceServerID, lease.DeviceID, sourceResult.Revision)
			}
			return false
		}
		lease.Result = committed
		a.notePlaybackClientMeta(reqCtx, lease.ServerID)
	}

	if sourceServerID != lease.ServerID && sourceResult.Created {
		a.PlaybackLimiter.RollbackReservation(lease.UserID, sourceServerID, lease.DeviceID, sourceResult.Revision)
	}
	return true
}

func (a *App) handlePlaybackInfo(w http.ResponseWriter, r *http.Request) {
	resolved, routeOK := a.resolveRequestRouteID(w, r, r.PathValue("itemId"))
	if !routeOK {
		return
	}
	if resolved == nil {
		if a.Logger != nil {
			a.Logger.Warnf("PlaybackInfo: itemId=%s not found in mappings", r.PathValue("itemId"))
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Item not found"})
		return
	}
	reqCtx := requestContextFrom(r.Context())
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	query := cloneValues(r.URL.Query())
	regularUser := isRegularProxyUser(r)
	body := map[string]any{}
	if r.Method == http.MethodPost && r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	sourceID, err := explicitMediaSourceID(query, body)
	if err != nil {
		writeMediaSelectionError(w, err)
		return
	}
	var selected *mediaSourceSelection
	if sourceID != "" {
		selected, err = a.selectAuthorizedMediaSource(r, r.PathValue("itemId"), sourceID, resolved)
		if errors.Is(err, errMediaMappingMissing) {
			if prepErr := a.prepareMergePlaybackItem(r, r.PathValue("itemId"), resolved); prepErr != nil {
				writeMediaSelectionError(w, prepErr)
				return
			}
			selected, err = a.selectAuthorizedMediaSource(r, r.PathValue("itemId"), sourceID, resolved)
		}
		if err != nil {
			writeMediaSelectionError(w, err)
			return
		}
		resolved = &routeResolution{OriginalID: selected.ItemOriginalID, ServerID: selected.ServerID, Client: selected.Client}
		setSelectedMediaSource(query, body, selected)
	} else {
		if err := a.prepareMergePlaybackItem(r, r.PathValue("itemId"), resolved); err != nil {
			writeMediaSelectionError(w, err)
			return
		}
	}
	instances := a.collectAllowedInstances(reqCtx, resolved)
	if a.Logger != nil {
		a.Logger.Debugf("PlaybackInfo: itemId=%s → server=[%s], instances=%d",
			r.PathValue("itemId"), resolved.Client.Name, len(instances))
	}
	// Keep the complete provisional reservation context for the rest of this
	// PlaybackInfo request. Device identity is consumed only from the centralized
	// RequestContext boundary, and Result carries the revision needed by commit/rollback.
	lease := playbackInfoLeaseReservation{ServerID: resolved.ServerID}
	if limiterUserID, ok := a.playbackLimiterKey(reqCtx, resolved.ServerID); ok {
		deviceID := playbackDeviceID(reqCtx)
		if deviceID == "" {
			writePlaybackDeviceIDRequired(w)
			return
		}
		lease.Applies = true
		lease.UserID = limiterUserID
		lease.DeviceID = deviceID
		if !a.publishPlaybackState(reqCtx, lease.ServerID, func() {
			lease.Result = a.PlaybackLimiter.Reserve(lease.UserID, lease.ServerID, lease.DeviceID, r.PathValue("itemId"), "")
			if lease.Result.Allowed {
				a.notePlaybackClientMeta(reqCtx, lease.ServerID)
			}
		}) {
			writeMediaSelectionError(w, errMediaAccessDenied)
			return
		}
		if !lease.Result.Allowed {
			writePlaybackDeviceLimit(w)
			return
		}
	}

	// Remove proxy token from query before forwarding to upstream
	query.Del("api_key")
	query.Del("ApiKey")

	var base map[string]any
	baseServerID := ""
	baseOriginalItemID := ""
	basePlaySessionID := ""
	clientPlaySessionID := ""
	allMediaSources := []map[string]any{}
	// Build all upstream request carriers in source order. This phase is
	// intentionally serial: only the independent network round trips below
	// run concurrently, never the ID/mapping/session or lease mutations.
	type playbackUpstreamRequest struct {
		params  url.Values
		body    any
		allowed bool
	}
	requests := make([]playbackUpstreamRequest, len(instances))
	for i, inst := range instances {
		if !a.isServerAllowed(reqCtx, inst.ServerID) {
			continue
		}
		instQuery := cloneValues(query)
		if selected == nil {
			if source := a.defaultMergeSource(r.PathValue("itemId"), inst.ServerID, inst.OriginalID); source != "" {
				instQuery.Set("MediaSourceId", source)
			}
		}
		source := instQuery.Get("MediaSourceId")
		for key := range instQuery {
			if strings.EqualFold(key, "UserId") ||
				(r.Method == http.MethodPost && strings.EqualFold(key, "MediaSourceId")) {
				delete(instQuery, key)
			}
		}
		var outboundBody any
		if r.Method == http.MethodGet {
			instQuery.Set("UserId", inst.Client.clientUserID())
		} else {
			// Only the top-level map is copied: UserId/MediaSourceId are top-level
			// overrides, so a large DeviceProfile is shared rather than deep-cloned.
			instBody := make(map[string]any, len(body)+2)
			for key, value := range body {
				if strings.EqualFold(key, "UserId") || strings.EqualFold(key, "MediaSourceId") {
					continue
				}
				instBody[key] = value
			}
			instBody["UserId"] = inst.Client.clientUserID()
			if source != "" {
				instBody["MediaSourceId"] = source
			}
			outboundBody = instBody
		}
		requests[i] = playbackUpstreamRequest{params: instQuery, body: outboundBody, allowed: true}
	}
	type playbackUpstreamResult struct {
		payload any
		status  int
		err     error
		done    bool
	}
	results := make([]playbackUpstreamResult, len(instances))
	fetchCtx, cancelFetch := context.WithCancel(r.Context())
	defer cancelFetch()
	type playbackFetchDone struct {
		idx    int
		result playbackUpstreamResult
	}
	doneCh := make(chan playbackFetchDone, len(instances))
	workerLimit := len(instances)
	if workerLimit > playbackInfoMaxWorkers {
		workerLimit = playbackInfoMaxWorkers
	}
	pending := 0
	if workerLimit > 0 {
		slots := make(chan struct{}, workerLimit)
		for i := range instances {
			if !requests[i].allowed {
				continue
			}
			pending++
			go func(idx int) {
				slots <- struct{}{}
				defer func() { <-slots }()
				res := playbackUpstreamResult{done: true}
				if err := fetchCtx.Err(); err != nil {
					res.err = err
				} else {
					inst := instances[idx]
					request := requests[idx]
					res.payload, res.status, res.err = inst.Client.requestJSONWithStatus(
						fetchCtx, reqCtx, a.Identity, r.Method,
						"/Items/"+inst.OriginalID+"/PlaybackInfo", request.params, request.body)
				}
				doneCh <- playbackFetchDone{idx: idx, result: res}
			}(i)
		}
	}
	// Collect results. Once the first usable upstream answers, the remaining ones
	// only get a short grace window; slower upstreams are abandoned (and cancelled)
	// instead of holding the whole start-up. Until a usable result exists the wait
	// continues for every upstream, bounded by each request's own timeout.
	var graceTimer *time.Timer
	var graceC <-chan time.Time
	defer func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()
collectPlayback:
	for received := 0; received < pending; {
		select {
		case item := <-doneCh:
			received++
			results[item.idx] = item.result
			if graceTimer == nil && playbackInfoPayloadUsable(item.result.payload, item.result.err) {
				graceTimer = time.NewTimer(playbackInfoGraceWindow)
				graceC = graceTimer.C
			}
		case <-graceC:
			break collectPlayback
		}
	}
	cancelFetch()

	// Preserve deterministic source priority, MediaSource routing, session
	// ownership and provisional lease handling regardless of network order.
	staleIDsByServer := map[string][]string{}
	liveIDByServer := map[string]string{}
	for i, inst := range instances {
		if !requests[i].allowed || !a.isServerAllowed(reqCtx, inst.ServerID) {
			continue
		}
		payload, err := results[i].payload, results[i].err
		if err != nil {
			if isStaleUpstreamItemStatus(err) {
				staleIDsByServer[inst.ServerID] = appendUniqueString(staleIDsByServer[inst.ServerID], inst.OriginalID)
			}
			if a.Logger != nil {
				a.Logger.Warnf("PlaybackInfo: server=[%s] failed: %s", inst.Client.Name, sanitizeUpstreamErrorForLog(err))
			}
			continue
		}
		data, ok := payload.(map[string]any)
		if !ok || !a.isServerAllowed(reqCtx, inst.ServerID) {
			continue
		}
		explicitSource := ""
		if selected != nil {
			explicitSource = selected.OriginalID
		}
		if err := a.observeMergePlaybackSources(reqCtx, r.PathValue("itemId"), inst.ServerID, inst.OriginalID, data); err != nil {
			a.logMergeHTTPError(err)
			continue
		}
		filtered := a.mergePlaybackSources(r.PathValue("itemId"), inst.ServerID, inst.OriginalID, asItems(map[string]any{"Items": data["MediaSources"]}), explicitSource)
		if len(filtered) == 0 {
			continue
		}
		if results[i].status == http.StatusOK && liveIDByServer[inst.ServerID] == "" {
			liveIDByServer[inst.ServerID] = inst.OriginalID
		}
		data["MediaSources"] = toAnySlice(filtered)
		instPlaySessionID, _ := data["PlaySessionId"].(string)
		a.rememberPlaybackInfoWatch(reqCtx, r.PathValue("itemId"), inst.ServerID, inst.OriginalID,
			instPlaySessionID, asItems(map[string]any{"Items": data["MediaSources"]}))
		virtualPlaySessionID := instPlaySessionID
		if instPlaySessionID != "" {
			virtualPlaySessionID = a.IDStore.GetOrCreateVirtualID(instPlaySessionID, inst.ServerID)
		}
		if base == nil {
			base = deepCloneMap(data)
			baseServerID = inst.ServerID
			baseOriginalItemID = inst.OriginalID
			basePlaySessionID = instPlaySessionID
			clientPlaySessionID = virtualPlaySessionID
		}
		serverName := ""
		if inst.Client != nil {
			serverName = inst.Client.Name
		}
		for _, raw := range asItems(map[string]any{"Items": data["MediaSources"]}) {
			mediaSource := deepCloneMap(raw)
			mediaSource["Name"] = formatMediaSourceDisplayName(mediaSource, serverName)
			originalMSID, _ := mediaSource["Id"].(string)
			virtualMSID := originalMSID
			if originalMSID != "" {
				virtualMSID, err = a.IDStore.GetMergeMediaSourceID(inst.ServerID, inst.OriginalID, originalMSID)
				if err != nil {
					a.logMergeHTTPError(err)
					continue
				}
				mediaSource["Id"] = virtualMSID
			}
			a.rememberSourceRoute(reqCtx, virtualMSID, r.PathValue("itemId"), inst.ServerID, instPlaySessionID, clientPlaySessionID)
			// MediaSource.ItemId refers to the item whose PlaybackInfo was requested. Keep it
			// on the same virtual item identity exposed to the client; leaving the upstream
			// ItemId here makes clients that construct external-subtitle URLs from this field
			// address an ID EIO cannot resolve.
			mediaSource["ItemId"] = r.PathValue("itemId")
			directURL, _ := mediaSource["DirectStreamUrl"].(string)
			addProxyStream := regularUser && directURL == "" &&
				strings.EqualFold(itemText(mediaSource, "Protocol"), "Http") &&
				!playbackRequiresTranscoding(query, body, mediaSource)
			if directURL != "" || addProxyStream {
				// Keep the client-facing URL on EIO's canonical route, but remember the exact
				// upstream business path. Some upstreams authorize that path verbatim and reject
				// the generic /Videos/{id}/stream.ext shape.
				cleanURL := directURL
				if qIdx := strings.IndexByte(cleanURL, '?'); qIdx >= 0 {
					cleanURL = cleanURL[:qIdx]
				}
				container := strings.TrimPrefix(path.Ext(cleanURL), ".")
				if container == "" {
					if rawContainer, ok := mediaSource["Container"].(string); ok {
						container = rawContainer
					}
				}
				if container == "" {
					container = "mp4"
				}
				clientRest := "stream." + container
				if targetPath := directStreamTargetPath(directURL, inst.Client.StreamBaseURL); targetPath != "" {
					a.rememberDirectStreamRoute(reqCtx, virtualMSID, r.PathValue("itemId"), inst.ServerID, targetPath, clientRest)
				}
				proxyURL := url.Values{}
				proxyURL.Set("MediaSourceId", virtualMSID)
				if virtualPlaySessionID != "" {
					proxyURL.Set("PlaySessionId", virtualPlaySessionID)
				}
				proxyURL.Set("Static", "true")
				if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyToken != "" {
					proxyURL.Set("api_key", reqCtx.ProxyToken)
				}
				mediaSource["DirectStreamUrl"] = "/Videos/" + r.PathValue("itemId") + "/" + clientRest + "?" + proxyURL.Encode()
				if addProxyStream {
					mediaSource["SupportsDirectPlay"] = false
					mediaSource["SupportsDirectStream"] = true
				}
			}
			if transcodingURL, ok := mediaSource["TranscodingUrl"].(string); ok && transcodingURL != "" {
				parsed, err := url.Parse(transcodingURL)
				if err != nil || parsed.Path == "" {
					delete(mediaSource, "TranscodingUrl")
				} else {
					proxyURL := localPlaybackURL(parsed.Path)
					proxyURL.Path = strings.Replace(proxyURL.Path, "/Videos/"+inst.OriginalID+"/", "/Videos/"+r.PathValue("itemId")+"/", 1)
					proxyURL.Path = strings.Replace(proxyURL.Path, "/Audio/"+inst.OriginalID+"/", "/Audio/"+r.PathValue("itemId")+"/", 1)
					queryValues := parsed.Query()
					for key := range queryValues {
						switch {
						case redirectCredentialQueryKey(key),
							strings.EqualFold(key, "MediaSourceId"),
							strings.EqualFold(key, "PlaySessionId"):
							queryValues.Del(key)
						}
					}
					if originalMSID != "" {
						queryValues.Set("MediaSourceId", virtualMSID)
					}
					if virtualPlaySessionID != "" {
						queryValues.Set("PlaySessionId", virtualPlaySessionID)
					}
					if reqCtx := requestContextFrom(r.Context()); reqCtx != nil && reqCtx.ProxyToken != "" {
						queryValues.Set("api_key", reqCtx.ProxyToken)
					}
					proxyURL.RawQuery = queryValues.Encode()
					mediaSource["TranscodingUrl"] = proxyURL.String()
				}
			}
			// Rewrite HTTP paths by exact path segment. MediaSource IDs can contain the
			// item ID (for example mediasource_15511), so whole-string replacement can
			// corrupt the MediaSource segment before it is virtualised.
			if protocol, _ := mediaSource["Protocol"].(string); !regularUser && protocol == "Http" {
				if msPath, ok := mediaSource["Path"].(string); ok && msPath != "" {
					mediaSource["Path"] = rewriteMediaPathIDs(msPath, inst.OriginalID, r.PathValue("itemId"), originalMSID, virtualMSID)
				}
			}
			if rawStreams, ok := mediaSource["MediaStreams"].([]any); ok {
				for _, rawStream := range rawStreams {
					if stream, ok := rawStream.(map[string]any); ok {
						if deliveryURL, ok := stream["DeliveryUrl"].(string); ok && deliveryURL != "" {
							deliveryURL = rewriteMediaPathIDs(deliveryURL, inst.OriginalID, r.PathValue("itemId"), originalMSID, virtualMSID)
							if parsed, err := url.Parse(deliveryURL); err == nil && parsed.Path != "" {
								queryValues := parsed.Query()
								hadSource := false
								for key := range queryValues {
									switch {
									case strings.EqualFold(key, "MediaSourceId"):
										hadSource = true
										queryValues.Del(key)
									case strings.EqualFold(key, "PlaySessionId"):
										queryValues.Del(key)
									}
								}
								if hadSource && virtualMSID != "" {
									queryValues.Set("MediaSourceId", virtualMSID)
								}
								for key := range queryValues {
									if redirectCredentialQueryKey(key) {
										queryValues.Del(key)
									}
								}
								if virtualPlaySessionID != "" {
									queryValues.Set("PlaySessionId", virtualPlaySessionID)
								}
								if reqCtx != nil && reqCtx.ProxyToken != "" {
									queryValues.Set("api_key", reqCtx.ProxyToken)
								}
								localURL := localPlaybackURL(parsed.Path)
								localURL.RawQuery = queryValues.Encode()
								deliveryURL = localURL.String()
							} else {
								delete(stream, "DeliveryUrl")
								continue
							}
							stream["DeliveryUrl"] = deliveryURL
						}
					}
				}
			}
			if regularUser {
				sanitizeMediaSourcePrivacy(mediaSource)
			}
			allMediaSources = append(allMediaSources, mediaSource)
		}
	}
	for serverID, staleIDs := range staleIDsByServer {
		if liveID := liveIDByServer[serverID]; liveID != "" {
			a.replaceStaleSameServerInstances(reqCtx, r.PathValue("itemId"), serverID, staleIDs, liveID)
		}
	}
	if base == nil || len(allMediaSources) == 0 {
		if a.Logger != nil {
			a.Logger.Errorf("PlaybackInfo: all upstream requests failed for itemId=%s", r.PathValue("itemId"))
		}
		// Roll back only a provisional lease this PlaybackInfo request actually
		// created, and only while its exact revision is still current. A failed
		// same-device retry reuses an older committed lease (Created=false), while a
		// later Reserve advances Revision and makes an older rollback harmless.
		if lease.Applies && lease.Result.Created {
			a.PlaybackLimiter.RollbackReservation(lease.UserID, lease.ServerID, lease.DeviceID, lease.Result.Revision)
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to fetch playback info from upstream"})
		return
	}
	if !a.isServerAllowed(reqCtx, baseServerID) {
		if lease.Applies && lease.Result.Created {
			a.PlaybackLimiter.RollbackReservation(lease.UserID, lease.ServerID, lease.DeviceID, lease.Result.Revision)
		}
		writeMediaSelectionError(w, errMediaAccessDenied)
		return
	}
	if !a.publishPlaybackInfoLease(reqCtx, &lease, r.PathValue("itemId"), baseServerID, basePlaySessionID) {
		writePlaybackDeviceLimit(w)
		return
	}
	// The first successful PlaybackInfo response owns the top-level PlaySessionId.
	// Track that server for later session routing instead of assuming the primary
	// mapping server answered successfully.
	if len(allMediaSources) > 0 {
		if virtualItemID := r.PathValue("itemId"); virtualItemID != "" {
			a.activatePlaybackRouteWithOriginal(reqCtx, virtualItemID, baseServerID, baseOriginalItemID, basePlaySessionID, clientPlaySessionID)
		}
	}
	if a.Logger != nil {
		a.Logger.Debugf("PlaybackInfo: returning %d MediaSources for itemId=%s", len(allMediaSources), r.PathValue("itemId"))
	}
	cfg := a.ConfigStore.Snapshot()
	// Rewrite top-level fields (excluding MediaSources which were already virtualised per-server above)
	delete(base, "MediaSources")
	rewriteResponseIDs(base, baseServerID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
	base["MediaSources"] = make([]any, 0, len(allMediaSources))
	for _, mediaSource := range allMediaSources {
		base["MediaSources"] = append(base["MediaSources"].([]any), mediaSource)
	}
	a.filterAuthorizedMediaSources(reqCtx, base)
	writeJSON(w, http.StatusOK, base)
}

// Reconstruct the URI from a path and query so playback and subtitle URLs
// always return through EIO, including URLs supplied as absolute references.
func localPlaybackURL(path string) url.URL {
	return url.URL{Path: "/" + strings.TrimLeft(path, "/\\")}
}

func playbackRequiresTranscoding(query url.Values, body, source map[string]any) bool {
	if strings.EqualFold(firstQueryValue(query, "EnableDirectStream", "enableDirectStream"), "false") {
		return true
	}
	for key, value := range body {
		if allowed, ok := value.(bool); ok && !allowed && strings.EqualFold(key, "EnableDirectStream") {
			return true
		}
	}
	directPlay, playPresent := source["SupportsDirectPlay"].(bool)
	directStream, streamPresent := source["SupportsDirectStream"].(bool)
	return playPresent && streamPresent && !directPlay && !directStream && itemText(source, "TranscodingUrl") != ""
}

func deepCloneMap(source map[string]any) map[string]any {
	encoded, _ := json.Marshal(source)
	var decoded map[string]any
	_ = json.Unmarshal(encoded, &decoded)
	return decoded
}

// rewriteMediaPathIDs virtualises item and media-source IDs only when they are
// complete URL path segments. This avoids substring collisions such as item
// "15511" inside media source "mediasource_15511" while preserving query data.
func rewriteMediaPathIDs(raw, originalItemID, virtualItemID, originalMSID, virtualMSID string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}

	segments := strings.Split(parsed.Path, "/")
	changed := false
	for i, segment := range segments {
		switch {
		case originalItemID != "" && virtualItemID != "" && segment == originalItemID &&
			i > 0 && (strings.EqualFold(segments[i-1], "Videos") || strings.EqualFold(segments[i-1], "Audio") || strings.EqualFold(segments[i-1], "Items")):
			segments[i] = virtualItemID
			changed = true
		case originalMSID != "" && virtualMSID != "" && segment == originalMSID:
			segments[i] = virtualMSID
			changed = true
		case originalItemID != "" && virtualItemID != "" && segment == originalItemID:
			segments[i] = virtualItemID
			changed = true
		}
	}
	if !changed {
		return raw
	}
	parsed.Path = strings.Join(segments, "/")
	parsed.RawPath = ""
	return parsed.String()
}

// resolveMediaSourceInPath resolves a virtual MediaSourceId embedded as the first path
// segment when followed by /Subtitles/ or /Attachments/ (e.g. "{msId}/Subtitles/0/Stream.srt").
func resolveMediaSourceInPath(rest string, idStore *IDStore) string {
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return rest
	}
	firstSeg := rest[:slash]
	after := rest[slash:] // includes leading '/'
	if !strings.HasPrefix(after, "/Subtitles/") && !strings.HasPrefix(after, "/Attachments/") {
		return rest
	}
	if resolved := idStore.ResolveVirtualID(firstSeg); resolved != nil {
		return resolved.OriginalID + after
	}
	return rest
}
