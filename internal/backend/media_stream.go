package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// streamRoute describes one media stream endpoint: the upstream path prefix
// ("/Videos" or "/Audio") and the label used in log lines.
type streamRoute struct {
	pathPrefix string
	label      string
}

var (
	videoStreamRoute = streamRoute{pathPrefix: "/Videos", label: "Stream"}
	audioStreamRoute = streamRoute{pathPrefix: "/Audio", label: "Audio stream"}
)

func (a *App) handleVideoProxy(w http.ResponseWriter, r *http.Request) {
	a.proxyStream(w, r, videoStreamRoute)
}

func (a *App) handleAudioProxy(w http.ResponseWriter, r *http.Request) {
	a.proxyStream(w, r, audioStreamRoute)
}

// proxyStream forwards a /Videos/{id}/... or /Audio/{id}/... request to the upstream
// that owns the item, keeping virtual IDs and the proxy token out of upstream URLs.
func (a *App) proxyStream(w http.ResponseWriter, r *http.Request, route streamRoute) {
	virtualItemID := r.PathValue("itemId")
	query := cloneValues(r.URL.Query())
	if a.Logger != nil {
		// The client's query may carry its own token; log only the safe shape.
		a.Logger.Debugf("%s request: itemId=%s, query=%s", route.label, virtualItemID, formatValuesForLog(query))
	}

	resolved, routeOK := a.resolveRequestRouteID(w, r, virtualItemID)
	if !routeOK {
		return
	}
	if resolved == nil {
		if a.Logger != nil {
			a.Logger.Warnf("%s: itemId=%s not found in mappings", route.label, virtualItemID)
		}
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Item not found"})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}

	rest := r.PathValue("rest")
	if rest == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Stream not found"})
		return
	}
	// Subtitle/attachment path source IDs are explicit version selections too.
	pathSourceID := ""
	pathTail := ""
	if slash := strings.IndexByte(rest, '/'); slash > 0 {
		tail := rest[slash:]
		if strings.HasPrefix(tail, "/Subtitles/") || strings.HasPrefix(tail, "/Attachments/") {
			pathSourceID, pathTail = rest[:slash], tail
			querySourceID, err := explicitMediaSourceID(query, nil)
			if err != nil || (querySourceID != "" && querySourceID != pathSourceID) {
				writeMediaSelectionError(w, errMediaMappingMissing)
				return
			}
			query.Set("MediaSourceId", pathSourceID)
		}
	}
	if selected, err := explicitMediaSourceID(query, nil); err == nil && selected == "" {
		if err := a.prepareMergePlaybackItem(r, virtualItemID, resolved); err != nil {
			writeMediaSelectionError(w, err)
			return
		}
		if source := a.defaultMergeSource(virtualItemID, resolved.ServerID, resolved.OriginalID); source != "" {
			virtual, err := a.IDStore.GetMergeMediaSourceID(resolved.ServerID, resolved.OriginalID, source)
			if err != nil {
				writeMediaSelectionError(w, err)
				return
			}
			query.Set("MediaSourceId", virtual)
		}
	}
	requestedSourceID, _ := explicitMediaSourceID(query, nil)
	client, originalID, ok := a.resolveStreamTargetWithAuxiliary(w, r, resolved, virtualItemID, query, isAuxiliaryStreamRest(rest))
	if !ok {
		return
	}
	if pathSourceID != "" {
		rest = query.Get("MediaSourceId") + pathTail
	}
	if !a.isServerAllowed(requestContextFrom(r.Context()), client.ID) {
		writeMediaSelectionError(w, errMediaAccessDenied)
		return
	}

	upstreamPath := route.pathPrefix + "/" + originalID + "/" + rest
	reqCtx := requestContextFrom(r.Context())
	if requestedSourceID != "" {
		if candidate, ok := a.playbackRoutes.MediaSource(playbackRouteOwner(reqCtx), requestedSourceID); ok &&
			candidate.ServerID == client.ID && candidate.ItemID == virtualItemID &&
			candidate.DirectStreamPath != "" && candidate.DirectStreamRest == rest {
			upstreamPath = candidate.DirectStreamPath
		}
	}
	if a.Logger != nil {
		a.Logger.Infof("%s: %s/%s/%s -> [%s] %s",
			route.label, route.pathPrefix, virtualItemID, rest, client.Name, upstreamPath)
	}

	// Redirect mode: hand the client a direct upstream stream URL. Unknown/alive
	// lines keep the zero-wait fast path. Only an all-dead set enters request-scoped
	// recovery; cooldown-expired dead lines are probed concurrently without
	// credentials, and a line must be explicitly revived before it can receive a 302.
	if a.streamPlaybackMode(client) == "redirect" {
		playback, recovery := client.streamPlaybackAndRecoveryCandidates(time.Now())
		if len(playback) == 0 {
			if len(recovery) == 0 {
				if a.Logger != nil {
					a.Logger.Warnf("%s redirect unavailable: all stream lines are dead and cooling down", route.label)
				}
				writeJSON(w, http.StatusBadGateway, map[string]any{"message": "No available upstream stream line"})
				return
			}
			client.probeSelectedStreamBases(r.Context(), recovery, client.redirectRecoveryProbeTimeout())
			if r.Context().Err() != nil {
				return
			}
			if len(client.streamBaseCandidates()) == 0 {
				if a.Logger != nil {
					a.Logger.Warnf("%s redirect recovery failed: no stream line recovered", route.label)
				}
				writeJSON(w, http.StatusBadGateway, map[string]any{"message": "No available upstream stream line"})
				return
			}
		}

		if !a.isServerAllowed(reqCtx, client.ID) {
			writeMediaSelectionError(w, errMediaAccessDenied)
			return
		}
		redirectURL, err := client.BuildURL(upstreamPath, query, true, reqCtx)
		if err != nil {
			if !writePreparationError(w, err) {
				writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to prepare upstream stream URL"})
			}
			return
		}
		if a.Logger != nil {
			a.Logger.Debugf("%s redirect: %s/%s/%s -> 302 %s", route.label, route.pathPrefix, virtualItemID, rest, formatOutboundURLForLog(redirectURL))
		}
		http.Redirect(w, r, redirectURL, http.StatusFound)
		return
	}

	a.forwardStream(w, r, client, upstreamPath, query, rest, virtualItemID)
}

func isPassivePlaybackStream(r *http.Request, upstreamPath string) bool {
	path := strings.ToLower(upstreamPath)
	return r.Method == http.MethodGet && !strings.Contains(path, "/subtitles/") && !strings.Contains(path, "/attachments/")
}

// forwardStream performs the upstream request and copies the response back,
// rewriting HLS manifests so their URLs keep pointing at this proxy.
func (a *App) forwardStream(w http.ResponseWriter, r *http.Request, client *UpstreamClient, upstreamPath string, query url.Values, rest, virtualItemID string) {
	reqCtx := requestContextFrom(r.Context())
	if a.Logger != nil {
		a.Logger.Debugf("Stream request headers: Range=%q, Accept=%q, AE=%q",
			r.Header.Get("Range"), r.Header.Get("Accept"), r.Header.Get("Accept-Encoding"))
	}

	// Capture the main stream's lease before network I/O so a failed request
	// cannot release a newer playback revision.
	streamCtx := r.Context()
	var cancelStream context.CancelFunc
	var limiterUserID, deviceID, playSessionID string
	var leaseRev uint64
	mainStream := isPassivePlaybackStream(r, upstreamPath)
	if mainStream {
		if userID, applies := a.playbackLimiterKey(reqCtx, client.ID); applies {
			limiterUserID = userID
			deviceID = playbackDeviceID(reqCtx)
			// Stream routing has translated the client-facing session ID.
			playSessionID = query.Get("PlaySessionId")
			leaseRev = a.PlaybackLimiter.PlaybackRevision(limiterUserID, client.ID, deviceID, virtualItemID, playSessionID)
		}
	}
	releaseLease := func() {
		if leaseRev != 0 {
			a.PlaybackLimiter.StopPlaybackRevision(limiterUserID, client.ID, deviceID, virtualItemID, playSessionID, leaseRev)
		}
	}

	idleMillis := client.timeouts.StreamIdle
	if idleMillis <= 0 {
		idleMillis = a.ConfigStore.Snapshot().Timeouts.StreamIdle
	}
	if idleMillis > 0 && r.Method != http.MethodHead {
		streamCtx, cancelStream = context.WithCancel(streamCtx)
		defer cancelStream()
	}

	resp, err := client.StreamWithMethod(streamCtx, reqCtx, a.Identity, r.Method, upstreamPath, query, streamRequestHeaders(r))
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return // client disconnected or timed out — not a server error
		}
		if _, preparationFailed := asPreparationError(err); !preparationFailed {
			releaseLease()
		}
		if a.Logger != nil {
			a.Logger.Errorf("Stream error: itemId=%s upstream=%s: %s", virtualItemID, upstreamPath, redactURLInError(err))
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": err.Error()})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusBadRequest && resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		releaseLease()
	}

	if !a.isServerAllowed(reqCtx, client.ID) {
		writeMediaSelectionError(w, errMediaAccessDenied)
		return
	}

	// HEAD is metadata only, including for HLS playlists: preserve the
	// upstream status and headers without reading or rewriting any body.
	if r.Method == http.MethodHead {
		copyStreamResponseHeaders(w, resp)
		w.WriteHeader(resp.StatusCode)
		return
	}

	var bodyReader io.Reader = resp.Body
	var watchdog *streamIdleReader
	if cancelStream != nil {
		watchdog = newStreamIdleReader(resp.Body)
		stop := watchdog.watch(r.Context(), cancelStream, time.Duration(idleMillis)*time.Millisecond)
		defer func() {
			stop()
			if watchdog.idleTimedOut.Load() {
				if a.Logger != nil {
					a.Logger.Warnf("Stream read idle timeout: itemId=%s server=%s", virtualItemID, client.ID)
				}
				releaseLease()
			}
		}()
		bodyReader = watchdog
	}

	contentType := resp.Header.Get("Content-Type")
	if isPlaylistResponse(contentType, rest) {
		body, _ := io.ReadAll(bodyReader)
		if watchdog != nil && watchdog.idleTimedOut.Load() {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream playlist read timed out"})
			return
		}
		proxyToken := ""
		if reqCtx != nil {
			proxyToken = reqCtx.ProxyToken
		}
		// The manifest's own response URL is the prepared one already sent, so the
		// base URL needs no second authentication read. A test-constructed response
		// has no Request, and falls back to preparing the URL once more.
		baseURL := ""
		if resp.Request != nil && resp.Request.URL != nil {
			baseURL = resp.Request.URL.String()
		} else {
			prepared, err := client.BuildURL(upstreamPath, query, true, reqCtx)
			if err != nil {
				if !writePreparationError(w, err) {
					writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Failed to prepare upstream stream URL"})
				}
				return
			}
			baseURL = prepared
		}
		qualifiedSource := ""
		if source := query.Get("MediaSourceId"); source != "" {
			business, ok := streamBusinessPath(upstreamPath)
			parts := strings.Split(strings.TrimPrefix(business, "/"), "/")
			if !ok || len(parts) < 3 {
				writeMediaSelectionError(w, errMediaMappingMissing)
				return
			}
			qualified, err := a.IDStore.GetMergeMediaSourceID(client.ID, parts[1], source)
			if err != nil {
				writeMediaSelectionError(w, err)
				return
			}
			qualifiedSource = qualified
		}
		// One pass: rewrite to proxy paths and pin the merge-qualified source.
		manifest := RewriteM3U8ForItemWithSource(string(body), baseURL, virtualItemID, proxyToken, qualifiedSource)
		w.Header().Set("Content-Type", "application/x-mpegURL")
		_, _ = io.WriteString(w, manifest)
		return
	}

	if a.Logger != nil {
		a.Logger.Infof("Stream upstream response: Status=%d, Type=%q, Len=%s, Encoding=%q, Range=%q",
			resp.StatusCode, contentType, resp.Header.Get("Content-Length"),
			resp.Header.Get("Content-Encoding"), resp.Header.Get("Content-Range"))
	}
	copyStreamResponseHeaders(w, resp)
	w.WriteHeader(resp.StatusCode)
	copyStreamBody(w, bodyReader)
}

// streamCopyBufferSize is the pooled copy buffer for proxied media bodies. Large
// buffers cut syscalls and goroutine wake-ups on high-bitrate direct streams.
const streamCopyBufferSize = 128 * 1024

var streamCopyBufferPool = sync.Pool{
	New: func() any {
		buf := make([]byte, streamCopyBufferSize)
		return &buf
	},
}

// copyStreamBody copies src to w with a pooled buffer. The first chunk is flushed
// immediately so the player sees headers and its first bytes without waiting for
// the HTTP server's internal buffer to fill.
func copyStreamBody(w http.ResponseWriter, src io.Reader) {
	bufPtr := streamCopyBufferPool.Get().(*[]byte)
	defer streamCopyBufferPool.Put(bufPtr)
	buf := *bufPtr
	flusher, _ := w.(http.Flusher)
	first := true
	for {
		n, readErr := src.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			if first {
				first = false
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
		if readErr != nil {
			return
		}
	}
}

func isAuxiliaryStreamRest(rest string) bool {
	lower := "/" + strings.ToLower(strings.TrimLeft(rest, "/"))
	return strings.Contains(lower, "/subtitles/") || strings.Contains(lower, "/attachments/")
}

// resolveStreamTarget binds an explicit version to its authorized source/item.
// Unknown or revoked versions never fall back to another copy of the film.
func (a *App) resolveStreamTarget(w http.ResponseWriter, r *http.Request, resolved *routeResolution, virtualItemID string, query url.Values) (*UpstreamClient, string, bool) {
	return a.resolveStreamTargetWithAuxiliary(w, r, resolved, virtualItemID, query, isAuxiliaryStreamRest(r.PathValue("rest")))
}

func (a *App) resolveStreamTargetWithAuxiliary(w http.ResponseWriter, r *http.Request, resolved *routeResolution, virtualItemID string, query url.Values, auxiliary bool) (*UpstreamClient, string, bool) {
	sourceID, err := explicitMediaSourceID(query, nil)
	if err != nil {
		writeMediaSelectionError(w, err)
		return nil, "", false
	}
	if sourceID == "" {
		if !a.translateStreamSession(w, r, query, resolved.ServerID) {
			return nil, "", false
		}
		return resolved.Client, resolved.OriginalID, true
	}
	selection, err := a.selectAuthorizedMediaSource(r, virtualItemID, sourceID, resolved)
	if err != nil {
		writeMediaSelectionError(w, err)
		return nil, "", false
	}
	reqCtx := requestContextFrom(r.Context())
	routeOwner := playbackRouteOwner(reqCtx)
	previousServerID := resolved.ServerID
	previousPlaySessionID := query.Get("PlaySessionId")
	if mapped := a.IDStore.ResolveVirtualID(previousPlaySessionID); mapped != nil {
		previousPlaySessionID = mapped.OriginalID
	}
	if active, ok := a.playbackRoutes.Active(routeOwner, virtualItemID); ok {
		previousServerID = active.ServerID
		if active.PlaySessionID != "" {
			previousPlaySessionID = active.PlaySessionID
		}
	}
	targetPlaySessionID := ""
	clientPlaySessionID := ""
	if candidate, ok := a.playbackRoutes.MediaSource(routeOwner, selection.VirtualID); ok &&
		candidate.ServerID == selection.ServerID && candidate.ItemID == virtualItemID {
		targetPlaySessionID = candidate.PlaySessionID
		clientPlaySessionID = candidate.ClientPlaySessionID
	}
	setSelectedMediaSource(query, nil, selection)
	if targetPlaySessionID != "" {
		query.Set("PlaySessionId", targetPlaySessionID)
	} else {
		rawClientSession := query.Get("PlaySessionId")
		if !a.translateStreamSession(w, r, query, selection.ServerID) {
			return nil, "", false
		}
		if translated := query.Get("PlaySessionId"); translated != "" {
			targetPlaySessionID = translated
			clientPlaySessionID = rawClientSession
		}
	}
	if auxiliary {
		return selection.Client, selection.ItemOriginalID, true
	}
	if previousServerID != selection.ServerID {
		if !a.switchPlaybackLeaseWithOriginal(w, r, selection.ServerID, previousServerID, virtualItemID, selection.ItemOriginalID,
			targetPlaySessionID, previousPlaySessionID, clientPlaySessionID) {
			return nil, "", false
		}
	} else {
		a.activatePlaybackRouteWithOriginal(reqCtx, virtualItemID, selection.ServerID, selection.ItemOriginalID, targetPlaySessionID, clientPlaySessionID)
	}
	return selection.Client, selection.ItemOriginalID, true
}

// A known upstream session cannot be sent to a different source. Raw session
// compatibility remains source-local; owner/item proof belongs to Phase3.
func (a *App) translateStreamSession(w http.ResponseWriter, r *http.Request, query url.Values, serverID string) bool {
	sessionID := query.Get("PlaySessionId")
	if mapped := a.IDStore.ResolveVirtualID(sessionID); mapped != nil {
		if mapped.ServerID != serverID || !a.isServerAllowed(requestContextFrom(r.Context()), mapped.ServerID) {
			writeMediaSelectionError(w, errMediaAccessDenied)
			return false
		}
		query.Set("PlaySessionId", mapped.OriginalID)
	}
	return true
}

// switchPlaybackLease moves the active route only after the target lease has been
// accepted. The target keeps its own upstream PlaySessionID; the previous lease is
// released only by the same resolved device and the previous exact session.
func (a *App) switchPlaybackLease(w http.ResponseWriter, r *http.Request, targetID, previousID, virtualItemID, targetPlaySessionID, previousPlaySessionID, clientPlaySessionID string) bool {
	return a.switchPlaybackLeaseWithOriginal(w, r, targetID, previousID, virtualItemID, "", targetPlaySessionID, previousPlaySessionID, clientPlaySessionID)
}

func (a *App) switchPlaybackLeaseWithOriginal(w http.ResponseWriter, r *http.Request, targetID, previousID, virtualItemID, targetOriginalID, targetPlaySessionID, previousPlaySessionID, clientPlaySessionID string) bool {
	reqCtx := requestContextFrom(r.Context())
	a.watchLifecycleMu.RLock()
	if !a.mediaAccessScopeLocked(reqCtx).allows(targetID) {
		a.watchLifecycleMu.RUnlock()
		writeMediaSelectionError(w, errMediaAccessDenied)
		return false
	}
	routeOwner := playbackRouteOwner(reqCtx)
	limiterUserID, applies := a.playbackLimiterKey(reqCtx, targetID)
	if applies {
		deviceID := playbackDeviceID(reqCtx)
		if deviceID == "" {
			a.watchLifecycleMu.RUnlock()
			writePlaybackDeviceIDRequired(w)
			return false
		}
		if !a.PlaybackLimiter.Reserve(limiterUserID, targetID, deviceID, virtualItemID, targetPlaySessionID).Allowed {
			a.watchLifecycleMu.RUnlock()
			writePlaybackDeviceLimit(w)
			return false
		}
		a.notePlaybackClientMeta(reqCtx, targetID)
		if previousID != "" && previousID != targetID {
			a.PlaybackLimiter.Stop(limiterUserID, previousID, deviceID, previousPlaySessionID)
		}
	}
	a.playbackRoutes.RegisterOwner(routeOwner, reqCtx.ProxyUser.UserID)
	a.playbackRoutes.ActivateWithOriginal(routeOwner, virtualItemID, targetID, targetOriginalID, targetPlaySessionID, clientPlaySessionID)
	a.IDStore.SetActiveStream(virtualItemID, targetID)
	a.watchLifecycleMu.RUnlock()
	return true
}

// streamPlaybackMode returns the effective playback mode for an upstream, falling
// back to the global setting.
func (a *App) streamPlaybackMode(client *UpstreamClient) string {
	if mode := client.Config.PlaybackMode; mode != "" {
		return mode
	}
	return a.ConfigStore.Snapshot().Playback.Mode
}

// resolvePlaySessionID rewrites a virtual PlaySessionId in place and reports the
// upstream server that owns it.
func (a *App) resolvePlaySessionID(query url.Values) (string, bool) {
	playSessionID := query.Get("PlaySessionId")
	if playSessionID == "" {
		return "", false
	}
	resolved := a.IDStore.ResolveVirtualID(playSessionID)
	if resolved == nil {
		return "", false
	}
	query.Set("PlaySessionId", resolved.OriginalID)
	return resolved.ServerID, true
}

// streamRequestHeaders forwards end-to-end client headers while leaving hop-by-hop,
// ingress-proxy, browser-origin, identity, and credential headers to the upstream
// request builder.
func streamRequestHeaders(r *http.Request) http.Header {
	excluded := map[string]bool{
		"Connection": true, "Keep-Alive": true, "Proxy-Connection": true,
		"Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
		"Host": true, "Content-Length": true, "Cookie": true,
		"Forwarded": true, "X-Forwarded-For": true, "X-Forwarded-Host": true,
		"X-Forwarded-Proto": true, "X-Real-Ip": true,
		"Origin": true, "Referer": true,
		"User-Agent": true, "X-Emby-Client": true, "X-Emby-Client-Version": true,
		"X-Emby-Device-Name": true, "X-Emby-Device-Id": true,
		"X-Emby-Token": true, "X-Mediabrowser-Token": true, "X-Emby-Authorization": true,
		"Authorization": true, "Proxy-Authorization": true,
	}
	for name, values := range r.Header {
		if strings.EqualFold(name, "Connection") {
			for _, value := range values {
				for _, token := range strings.Split(value, ",") {
					if token = strings.TrimSpace(token); token != "" {
						excluded[http.CanonicalHeaderKey(token)] = true
					}
				}
			}
		}
	}

	headers := http.Header{}
	for name, values := range r.Header {
		if excluded[http.CanonicalHeaderKey(name)] {
			continue
		}
		for _, value := range values {
			headers.Add(name, value)
		}
	}
	return headers
}

func isPlaylistResponse(contentType, rest string) bool {
	return strings.Contains(contentType, "mpegurl") || strings.HasSuffix(strings.ToLower(rest), ".m3u8")
}

// streamResponseHeaders are the upstream headers worth passing through. Chunked
// transfer encoding is skipped so the proxy sets its own framing.
var streamResponseHeaders = []string{
	"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges",
	"Cache-Control", "ETag", "Last-Modified", "Transfer-Encoding",
	"Content-Disposition", "Content-Encoding", "Date", "Server",
}

func copyStreamResponseHeaders(w http.ResponseWriter, resp *http.Response) {
	for _, name := range streamResponseHeaders {
		value := resp.Header.Get(name)
		if value == "" {
			continue
		}
		if strings.EqualFold(name, "Transfer-Encoding") && strings.Contains(strings.ToLower(value), "chunked") {
			continue
		}
		w.Header().Set(name, value)
	}
}

func (a *App) handleDeleteActiveEncodings(w http.ResponseWriter, r *http.Request) {
	query := cloneValues(r.URL.Query())
	serverID, found := a.resolvePlaySessionID(query)
	if !found {
		for _, client := range a.allowedClients(requestContextFrom(r.Context())) {
			_ = a.forwardNoContent(r, client, http.MethodDelete, "/Videos/ActiveEncodings", query, nil)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !a.isServerAllowed(requestContextFrom(r.Context()), serverID) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if client := a.Upstream.ClientByID(serverID); client != nil && client.IsOnline() {
		_ = a.forwardNoContent(r, client, http.MethodDelete, "/Videos/ActiveEncodings", query, nil)
	}
	w.WriteHeader(http.StatusNoContent)
}
