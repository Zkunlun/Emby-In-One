package backend

import (
	"context"
	"math"
	"net/http"
	"net/url"
	"sync"
	"time"
)

const (
	keepaliveVerifyThrottle     = 5 * time.Minute
	keepaliveStoppedThrottle    = time.Minute
	keepaliveVerifyTimeout      = 10 * time.Second
	keepaliveStoppedVerifyDelay = 2 * time.Second
	keepaliveLastPlayedSkew     = 15 * time.Minute
	keepaliveTicksTolerance     = int64(10 * 10_000_000) // 10s in Emby 100ns ticks
)

type keepaliveItemObservation struct {
	lastPlayedMs int64
	ticks        int64
	hasTicks     bool
	played       bool
	hasPlayed    bool
	seen         bool
}

type pendingStoppedVerify struct {
	reqCtx         *RequestContext
	serverID       string
	upstreamItemID string
	reportedTicks  int64
	reportedPlayed bool
}

type keepaliveVerifier struct {
	mu                  sync.Mutex
	stopped             bool
	ctx                 context.Context
	cancel              context.CancelFunc
	inFlight            map[string]bool
	pendingStopped      map[string]pendingStoppedVerify
	lastProgressAttempt map[string]time.Time
	lastStoppedAttempt  map[string]time.Time
	lastItemObs         map[string]keepaliveItemObservation
	nowFn               func() time.Time
	stoppedDelay        time.Duration
	wg                  sync.WaitGroup
}

func (a *App) ensureKeepaliveVerifierCtxLocked() context.Context {
	if a.keepaliveVerify.ctx == nil {
		a.keepaliveVerify.ctx, a.keepaliveVerify.cancel = context.WithCancel(context.Background())
	}
	return a.keepaliveVerify.ctx
}

// startKeepaliveScheduler registers the scheduler under the same lock and
// cancelable context as verification workers so Close() cannot deadlock or race.
func (a *App) startKeepaliveScheduler(parentCtx context.Context) {
	a.keepaliveVerify.mu.Lock()
	if a.keepaliveVerify.stopped {
		a.keepaliveVerify.mu.Unlock()
		return
	}
	workerCtx := a.ensureKeepaliveVerifierCtxLocked()
	a.keepaliveScheduler.wg.Add(1)
	a.keepaliveVerify.mu.Unlock()

	go func() {
		defer a.keepaliveScheduler.wg.Done()
		ctx, cancel := context.WithCancel(parentCtx)
		defer cancel()
		stop := context.AfterFunc(workerCtx, cancel)
		defer stop()

		keepaliveTicker := time.NewTicker(keepaliveCheckInterval)
		defer keepaliveTicker.Stop()
		a.runKeepaliveCheckOnce(ctx, a.keepaliveNow())
		for {
			select {
			case <-ctx.Done():
				return
			case <-keepaliveTicker.C:
				a.runKeepaliveCheckOnce(ctx, a.keepaliveNow())
			}
		}
	}()
}

// stopKeepaliveWorkers stops admitting new keepalive verification and scheduler
// work, cancels any in-flight timers/requests, and waits for all goroutines to
// exit before the SQLite handle is closed.
func (a *App) stopKeepaliveWorkers() {
	a.keepaliveVerify.mu.Lock()
	a.keepaliveVerify.stopped = true
	a.keepaliveVerify.pendingStopped = nil
	cancel := a.keepaliveVerify.cancel
	a.keepaliveVerify.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	a.keepaliveVerify.wg.Wait()
	a.keepaliveScheduler.wg.Wait()
}

func (a *App) keepaliveNow() time.Time {
	if a.keepaliveVerify.nowFn != nil {
		return a.keepaliveVerify.nowFn()
	}
	return time.Now()
}

func (a *App) keepaliveStoppedDelay() time.Duration {
	if a.keepaliveVerify.stoppedDelay < 0 {
		return 0
	}
	if a.keepaliveVerify.stoppedDelay > 0 {
		return a.keepaliveVerify.stoppedDelay
	}
	return keepaliveStoppedVerifyDelay
}

func (a *App) scheduleKeepaliveVerification(reqCtx *RequestContext, serverID, upstreamItemID, eventKind string, reportedTicks int64, reportedPlayed bool) {
	if a.ActivityStore == nil || a.Upstream == nil || serverID == "" || upstreamItemID == "" {
		return
	}
	if reportedTicks <= 0 && !reportedPlayed {
		return
	}
	src, ok := a.ConfigStore.upstreamKeepalive(serverID)
	if !ok || !src.KeepaliveEnabled {
		return
	}
	a.watchLifecycleMu.RLock()
	allowed := !a.lifecyclePending && a.mediaAccessScopeLocked(reqCtx).allows(serverID)
	a.watchLifecycleMu.RUnlock()
	if !allowed {
		return
	}

	now := a.keepaliveNow()
	prev := a.ActivityStore.get(serverID)
	if prev.lastWatchAt > 0 && now.Sub(time.UnixMilli(prev.lastWatchAt)) < keepaliveVerifyThrottle {
		return
	}

	client := a.Upstream.ClientByID(serverID)
	if client == nil {
		return
	}
	upstreamUserID := client.clientUserID()
	if upstreamUserID == "" {
		return
	}

	var reqSnapshot *RequestContext
	if reqCtx != nil {
		cp := *reqCtx
		reqSnapshot = &cp
	}

	itemKey := serverID + "\x00" + upstreamItemID
	isStopped := eventKind == "verified_stopped"
	a.keepaliveVerify.mu.Lock()
	if a.keepaliveVerify.stopped {
		a.keepaliveVerify.mu.Unlock()
		return
	}
	workerCtx := a.ensureKeepaliveVerifierCtxLocked()
	if a.keepaliveVerify.inFlight == nil {
		a.keepaliveVerify.inFlight = make(map[string]bool)
		a.keepaliveVerify.pendingStopped = make(map[string]pendingStoppedVerify)
		a.keepaliveVerify.lastProgressAttempt = make(map[string]time.Time)
		a.keepaliveVerify.lastStoppedAttempt = make(map[string]time.Time)
		a.keepaliveVerify.lastItemObs = make(map[string]keepaliveItemObservation)
	}
	if a.keepaliveVerify.inFlight[serverID] {
		// Retain the latest Stopped event while a slower Progress check is running
		// so the final watch confirmation is not silently dropped.
		if isStopped {
			a.keepaliveVerify.pendingStopped[serverID] = pendingStoppedVerify{
				reqCtx:         reqSnapshot,
				serverID:       serverID,
				upstreamItemID: upstreamItemID,
				reportedTicks:  reportedTicks,
				reportedPlayed: reportedPlayed,
			}
		}
		a.keepaliveVerify.mu.Unlock()
		return
	}
	// Throttle attempts (not just successes) so failing/stale sessions cannot
	// hammer upstreams with a GET on every 10s Progress report.
	if isStopped {
		if last := a.keepaliveVerify.lastStoppedAttempt[serverID]; !last.IsZero() && now.Sub(last) < keepaliveStoppedThrottle {
			a.keepaliveVerify.mu.Unlock()
			return
		}
		a.keepaliveVerify.lastStoppedAttempt[serverID] = now
	} else {
		if last := a.keepaliveVerify.lastProgressAttempt[serverID]; !last.IsZero() && now.Sub(last) < keepaliveVerifyThrottle {
			a.keepaliveVerify.mu.Unlock()
			return
		}
		a.keepaliveVerify.lastProgressAttempt[serverID] = now
	}
	prevObs := a.keepaliveVerify.lastItemObs[itemKey]
	a.keepaliveVerify.inFlight[serverID] = true
	a.keepaliveVerify.wg.Add(1)
	a.keepaliveVerify.mu.Unlock()

	delay := time.Duration(0)
	if isStopped {
		delay = a.keepaliveStoppedDelay()
	}

	go func() {
		var queued *pendingStoppedVerify
		defer func() {
			a.keepaliveVerify.mu.Lock()
			delete(a.keepaliveVerify.inFlight, serverID)
			if !a.keepaliveVerify.stopped {
				if p, ok := a.keepaliveVerify.pendingStopped[serverID]; ok {
					delete(a.keepaliveVerify.pendingStopped, serverID)
					cp := p
					queued = &cp
				}
			}
			a.keepaliveVerify.mu.Unlock()
			if queued != nil && workerCtx.Err() == nil {
				a.scheduleKeepaliveVerification(queued.reqCtx, queued.serverID, queued.upstreamItemID, "verified_stopped", queued.reportedTicks, queued.reportedPlayed)
			}
			a.keepaliveVerify.wg.Done()
		}()
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-workerCtx.Done():
				timer.Stop()
				return
			}
			timer.Stop()
		}
		if workerCtx.Err() != nil {
			return
		}
		ctx, cancel := context.WithTimeout(workerCtx, keepaliveVerifyTimeout)
		defer cancel()

		path := "/Users/" + url.PathEscape(upstreamUserID) + "/Items/" + url.PathEscape(upstreamItemID)
		raw, err := client.RequestJSON(ctx, reqSnapshot, a.Identity, http.MethodGet, path, url.Values{"Fields": {"UserData"}}, nil)
		if err != nil {
			if workerCtx.Err() == nil && a.Logger != nil {
				a.Logger.Debugf("Keepalive UserData verify failed (server %s): %s", serverID, redactURLInError(err))
			}
			return
		}
		if workerCtx.Err() != nil {
			return
		}
		confirmed, confirmedAtMs, nextObs := verifyUpstreamWatchObservation(raw, reportedTicks, reportedPlayed, now, prev.lastWatchAt, prevObs)

		if nextObs.seen {
			a.keepaliveVerify.mu.Lock()
			if a.keepaliveVerify.stopped {
				a.keepaliveVerify.mu.Unlock()
				return
			}
			a.keepaliveVerify.lastItemObs[itemKey] = nextObs
			a.keepaliveVerify.mu.Unlock()
		}
		if !confirmed {
			if a.Logger != nil {
				a.Logger.Debugf("Keepalive UserData verify did not confirm watch progress (server %s)", serverID)
			}
			return
		}

		a.watchLifecycleMu.RLock()
		defer a.watchLifecycleMu.RUnlock()
		if a.lifecyclePending || workerCtx.Err() != nil {
			return
		}
		current, stillExists := a.ConfigStore.upstreamKeepalive(serverID)
		if !stillExists || !current.KeepaliveEnabled {
			return
		}
		if err := a.ActivityStore.RecordVerifiedWatch(serverID, eventKind, confirmedAtMs); err != nil && a.Logger != nil {
			a.Logger.Warnf("Failed to record verified keepalive watch (server %s): %v", serverID, err)
		}
	}()
}

// hasVerifiedUpstreamWatch keeps the simple boolean view for unit tests that
// do not supply a prior per-item observation.
func hasVerifiedUpstreamWatch(raw any, reportedTicks int64, reportedPlayed bool, sessionRef time.Time, prevLastWatchMs int64) bool {
	ok, _, _ := verifyUpstreamWatchObservation(raw, reportedTicks, reportedPlayed, sessionRef, prevLastWatchMs, keepaliveItemObservation{})
	return ok
}

func verifyUpstreamWatchObservation(raw any, reportedTicks int64, reportedPlayed bool, sessionRef time.Time, prevLastWatchMs int64, prevObs keepaliveItemObservation) (bool, int64, keepaliveItemObservation) {
	obj, ok := raw.(map[string]any)
	if !ok {
		return false, 0, keepaliveItemObservation{}
	}
	ud, ok := obj["UserData"].(map[string]any)
	if !ok {
		return false, 0, keepaliveItemObservation{}
	}

	upstreamTicks, hasTicks := numericInt64(ud["PlaybackPositionTicks"])
	upstreamPlayed, hasPlayed := ud["Played"].(bool)
	nextObs := keepaliveItemObservation{
		ticks:     upstreamTicks,
		hasTicks:  hasTicks,
		played:    upstreamPlayed,
		hasPlayed: hasPlayed,
		seen:      hasTicks || hasPlayed,
	}

	if lpStr, ok := ud["LastPlayedDate"].(string); ok && lpStr != "" {
		if lp, err := parseEmbyTimestamp(lpStr); err == nil {
			lpMs := lp.UnixMilli()
			nextObs.lastPlayedMs = lpMs
			nextObs.seen = true
			// Require LastPlayedDate to be both recent (within clock-skew window)
			// AND strictly newer than the server's previous verified watch and
			// this item's previously observed LastPlayedDate.
			if lp.Before(sessionRef.Add(-keepaliveLastPlayedSkew)) || lp.After(sessionRef.Add(keepaliveLastPlayedSkew)) {
				return false, 0, nextObs
			}
			if prevLastWatchMs > 0 && lpMs <= prevLastWatchMs {
				return false, 0, nextObs
			}
			if prevObs.seen && prevObs.lastPlayedMs > 0 && lpMs <= prevObs.lastPlayedMs {
				return false, 0, nextObs
			}
			confirmedAt := min(lpMs, sessionRef.UnixMilli())
			return true, confirmedAt, nextObs
		}
	}

	// No valid LastPlayedDate returned: require a prior observation of this item
	// so pre-existing ticks or Played=true after a restart cannot falsely pass.
	if !prevObs.seen {
		return false, 0, nextObs
	}
	tickAdvanced := reportedTicks > 0 && hasTicks && prevObs.hasTicks && upstreamTicks > 0 &&
		math.Abs(float64(upstreamTicks-reportedTicks)) <= float64(keepaliveTicksTolerance) &&
		upstreamTicks > prevObs.ticks
	playedTransition := reportedPlayed && hasPlayed && prevObs.hasPlayed && upstreamPlayed && !prevObs.played
	if tickAdvanced || playedTransition {
		return true, sessionRef.UnixMilli(), nextObs
	}
	return false, 0, nextObs
}

func parseEmbyTimestamp(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, raw)
}

func sessionKeepalivePayloadFlags(body map[string]any) (string, int64, bool) {
	itemID, _ := body["ItemId"].(string)
	ticks := int64(0)
	if v := playbackTicksFromBody(body, "PositionTicks"); v.valid() && v.Ticks > 0 {
		ticks = v.Ticks
	}
	played, _ := body["Played"].(bool)
	return itemID, ticks, played
}

func legacyKeepalivePositionTicks(query url.Values) int64 {
	if v := playbackTicksFromQuery(query, "PositionTicks"); v.valid() && v.Ticks > 0 {
		return v.Ticks
	}
	return 0
}
