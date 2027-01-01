package backend

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// upstreamHeaderTimeout bounds how long an upstream may take to start answering. Without
// it a streaming request to an upstream that accepted the connection and then went quiet
// held its goroutine until the client disconnected. It is deliberately generous: this
// transport is shared with the API requests and the fallback proxy, whose own client
// timeouts are normally much shorter.
const upstreamHeaderTimeout = 5 * time.Minute

const (
	upstreamMaxIdleConns        = 256
	upstreamMaxIdleConnsPerHost = 64
	upstreamIOBufferSize        = 64 * 1024
	// streamHeaderTimeout bounds how long a streaming (video/audio/image) upstream
	// may take to start answering. It only applies to the dedicated stream
	// transport, so ordinary API requests keep upstreamHeaderTimeout.
	streamHeaderTimeout = 15 * time.Second
)

var sharedTransport = &http.Transport{
	Proxy:                 upstreamSSRFPolicy.validateProxyTarget(http.ProxyFromEnvironment),
	MaxIdleConns:          upstreamMaxIdleConns,
	MaxIdleConnsPerHost:   upstreamMaxIdleConnsPerHost,
	IdleConnTimeout:       90 * time.Second,
	TLSHandshakeTimeout:   10 * time.Second,
	ExpectContinueTimeout: 1 * time.Second,
	ResponseHeaderTimeout: upstreamHeaderTimeout,
	ReadBufferSize:        upstreamIOBufferSize,
	WriteBufferSize:       upstreamIOBufferSize,
	// Refuse link-local destinations (cloud instance metadata) while keeping
	// loopback and RFC1918 upstreams reachable.
	DialContext: upstreamTransportDialer(),
	// Disable automatic decompression to ensure we don't return decompressed bytes
	// with mismatching Content-Length headers back to the client.
	DisableCompression: true,
	ForceAttemptHTTP2:  true,
}

// sharedStreamTransport is the stream-side twin of sharedTransport: identical
// dialing/SSRF rules, but with a short response-header timeout.
var sharedStreamTransport = newStreamTransportFrom(sharedTransport)

func newStreamTransportFrom(base *http.Transport) *http.Transport {
	clone := base.Clone()
	clone.ResponseHeaderTimeout = streamHeaderTimeout
	return clone
}

// deriveStreamTransport returns the transport used for streaming requests that
// matches the API transport (same proxy and SSRF dialer).
func deriveStreamTransport(api http.RoundTripper) http.RoundTripper {
	if api == http.RoundTripper(sharedTransport) {
		return sharedStreamTransport
	}
	if t, ok := api.(*http.Transport); ok {
		return newStreamTransportFrom(t)
	}
	return api
}

func newStreamHTTPClient(rt http.RoundTripper, followRedirects bool) *http.Client {
	return &http.Client{Transport: rt, Timeout: 0, CheckRedirect: streamRedirectPolicy(followRedirects)}
}

func (p *UpstreamPool) refreshUserIDSnapshot() {
	p.snapshotMu.Lock()
	defer p.snapshotMu.Unlock()
	for {
		p.mu.RLock()
		gen := p.clientsGen
		clients := append([]*UpstreamClient(nil), p.clients...)
		p.mu.RUnlock()

		out := make(map[string]string, len(clients))
		for _, client := range clients {
			if client == nil {
				continue
			}
			if userID := client.clientUserID(); userID != "" && client.ID != "" {
				out[client.ID] = userID
			}
		}

		p.mu.RLock()
		if p.clientsGen != gen {
			p.mu.RUnlock()
			continue
		}
		p.userIDs.Store(&out)
		p.mu.RUnlock()
		return
	}
}

// upstreamUserIDsSnapshot returns the shared immutable map; callers must not
// modify it.
func (p *UpstreamPool) upstreamUserIDsSnapshot() map[string]string {
	if snapshot := p.userIDs.Load(); snapshot != nil {
		return *snapshot
	}
	p.refreshUserIDSnapshot()
	return *p.userIDs.Load()
}

func (c *UpstreamClient) notifyUserIDChanged() {
	c.mu.RLock()
	listener := c.onUserIDChanged
	c.mu.RUnlock()
	if listener != nil {
		listener()
	}
}

var embyClientHeaders = map[string]string{
	"User-Agent":            "Emby Aggregator/1.0",
	"X-Emby-Client":         "Emby Aggregator",
	"X-Emby-Client-Version": "1.0.0",
	"X-Emby-Device-Name":    "EmbyInOne",
	"X-Emby-Device-Id":      "emby-in-one-proxy",
	"Accept":                "application/json",
}

var spoofProfiles = map[string]map[string]string{
	"infuse": {
		"User-Agent":            "Infuse/7.7.1 (iPhone; iOS 17.4.1; Scale/3.00)",
		"X-Emby-Client":         "Infuse",
		"X-Emby-Client-Version": "7.7.1",
		"X-Emby-Device-Name":    "iPhone",
		"X-Emby-Device-Id":      "infuse-spoof-id",
	},
	"hills": {
		"User-Agent":            "Hills/1.9.1 (android; 16)",
		"X-Emby-Client":         "Hills",
		"X-Emby-Client-Version": "1.9.1",
		"X-Emby-Device-Name":    "fuxi",
		"X-Emby-Device-Id":      "hills-spoof-id",
	},
	"capyplayer": {
		"User-Agent":            "CapyPlayer/1.1.6",
		"X-Emby-Client":         "CapyPlayer",
		"X-Emby-Client-Version": "1.1.6",
		"X-Emby-Device-Name":    "2211133C",
		"X-Emby-Device-Id":      "capyplayer-spoof-id",
	},
}

const recoveryDebounce = 30 * time.Second

var errNoUsableStreamBase = errors.New("no usable stream base available")

func isUpstreamLoginPath(path string) bool {
	return path == "/Users/AuthenticateByName" || path == "/Users/Me"
}

func redactedUserStateMutationRoute(path string) (string, bool) {
	lower := strings.ToLower(path)
	if !strings.HasPrefix(lower, "/users/") {
		return "", false
	}
	switch {
	case strings.Contains(lower, "/playeditems/"):
		if strings.HasSuffix(lower, "/delete") {
			return "/Users/{uid}/PlayedItems/{id}/Delete", true
		}
		return "/Users/{uid}/PlayedItems/{id}", true
	case strings.HasSuffix(lower, "/playeditems"):
		return "/Users/{uid}/PlayedItems", true
	case strings.Contains(lower, "/favoriteitems/"):
		return "/Users/{uid}/FavoriteItems/{id}", true
	case strings.HasSuffix(lower, "/favoriteitems"):
		return "/Users/{uid}/FavoriteItems", true
	case strings.HasSuffix(lower, "/userdata") || strings.Contains(lower, "/userdata/"):
		if strings.Contains(lower, "/items/") {
			return "/Users/{uid}/Items/{id}/UserData", true
		}
		return "/Users/{uid}/UserData", true
	default:
		return "", false
	}
}

func isUserStateMutationPath(path string) bool {
	_, ok := redactedUserStateMutationRoute(path)
	return ok
}

// isStreamUnavailableStatus classifies HTTP responses that mean the stream
// route cannot currently fulfill media traffic. Keep this shared between
// background liveness probes and proxy playback so both paths use one health
// definition. Other HTTP responses, including 404 and 500, still prove that
// the configured route answered and are not line failures by themselves.
func isStreamUnavailableStatus(status int) bool {
	switch status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

type rawRequestBody struct {
	data        []byte
	contentType string
}

type streamBaseHealthState uint8

const (
	streamBaseUnknown streamBaseHealthState = iota
	streamBaseAlive
	streamBaseDead
)

type streamBaseHealth struct {
	state                    streamBaseHealthState
	lastFailure              time.Time
	observationGeneration    uint64
	completedProbeGeneration uint64 // Testable HTTP reachability, never playback evidence.
}

type UpstreamClient struct {
	mu             sync.RWMutex
	ID             string
	ServerIndex    int
	Name           string
	BaseURL        string
	StreamBaseURL  string   // effective stream base: first live entry of StreamBaseURLs
	StreamBaseURLs []string // ordered stream bases: [0] primary, [1:] fallbacks
	Online         bool
	UserID         string
	AccessToken    string
	LastError      string
	healthSample   upstreamHealthSample // Protected by mu.
	Config         UpstreamConfig
	serverKey      string
	uaLibrary      *UALibrary
	residentLogin  [5]string // Profile headers at generation publication.
	retired        bool
	apiObservation uint64 // Protected by mu; fences recovery from stale auth failures.
	httpClient     *http.Client
	transport      http.RoundTripper // per-client transport (shared or proxy-specific)
	logger         *Logger
	timeouts       TimeoutsConfig
	// recoveryMu is a leaf lock for login retry scheduling and admission.
	recoveryMu          sync.Mutex
	lastRecovery        time.Time
	authFailures        int
	nextAuthAttemptAt   time.Time
	retryAfterUntil     time.Time
	authAttemptInFlight bool
	authDone            chan struct{}    // Closed and cleared when the in-flight auth attempt ends.
	nowFn               func() time.Time // Immutable once published.
	onAuthError         func(c *UpstreamClient, observation uint64)
	onAuthRecover       func(c *UpstreamClient)
	canRetryRequest     func(reqCtx *RequestContext, serverID string) bool
	// streamHealth stores explicit per-stream-base liveness. Configured bases start
	// unknown; only a real successful media request can revive a dead base.
	// lastFailure only throttles when a dead base may be probed again.
	streamHealth map[string]streamBaseHealth
	// streamTransport/streamHTTPClient are built once at construction. The stream
	// client has no overall timeout; the transport bounds the response-header wait.
	// streamFor records the API transport they were derived from, so a test or caller
	// that swaps c.transport transparently falls back to a per-request client.
	streamTransport  http.RoundTripper
	streamHTTPClient *http.Client
	streamFor        http.RoundTripper
	onUserIDChanged  func() // Lock-free notification after UserID changes.
	// batchIDsDetailOnly caches whether both batch endpoints (/Items and
	// /Users/{uid}/Items) rejected or ignored Ids= while per-item detail reads
	// succeeded. Protected by mu; fenced by batchIDsGen and expired by TTL.
	batchIDsDetailOnly   bool
	batchIDsDetailOnlyAt time.Time
	batchIDsGen          uint64
	// maxQueryLimit caches a lower upstream Limit cap discovered when an
	// EIO-expanded candidate Limit (e.g. 5000 or 2000) returned HTTP 400 while a
	// smaller Limit (e.g. 500 or 100) succeeded. Protected by mu. 0 means no
	// lower cap is cached.
	maxQueryLimit    int
	maxQueryLimitAt  time.Time
	maxQueryLimitGen uint64
}

const batchIDsDetailOnlyTTL = 10 * time.Minute
const maxQueryLimitTTL = 10 * time.Minute

type UpstreamPool struct {
	mu              sync.RWMutex
	clients         []*UpstreamClient
	clientsGen      uint64 // Bumped under mu whenever clients changes.
	logger          *Logger
	identity        *ClientIdentityService
	uaLibrary       *UALibrary
	health          *healthCheckRunner
	retryAuthorizer func(reqCtx *RequestContext, serverID string) bool
	// snapshotMu serializes userIDs collection and publication so an older
	// refresh cannot overwrite a newer snapshot. Lock order: snapshotMu -> mu -> c.mu.
	snapshotMu sync.Mutex
	// userIDs is an immutable server-ID -> real upstream user-ID snapshot. It is
	// replaced (never mutated) whenever the client set or a client's UserID
	// changes, so hot paths can read it without locking or copying the pool.
	userIDs atomic.Pointer[map[string]string]
}

func NewUpstreamPool(cfg Config, logger *Logger, libraries ...*UALibrary) *UpstreamPool {
	identity := activeIdentityService()
	pool := &UpstreamPool{logger: logger, identity: identity}
	if len(libraries) != 0 {
		pool.uaLibrary = libraries[0]
	}
	if identity != nil {
		identity.RegisterCaptureListener(pool.handleCapturedIdentity)
	}
	pool.Reload(cfg)
	return pool
}

func (p *UpstreamPool) LoginAll() {
	p.mu.RLock()
	clients := append([]*UpstreamClient(nil), p.clients...)
	p.mu.RUnlock()
	identity := p.identityService()
	for _, client := range clients {
		if client.Config.SpoofClient == "passthrough" && client.Config.APIKey == "" {
			if identity == nil || !identity.HasCapturedHeaders(client.serverKey) {
				if p.logger != nil {
					p.logger.Infof("[%s] Passthrough upstream skipped initial login — waiting for real client", client.Name)
				}
				continue
			}
		}
		client.Login(context.Background(), nil, identity)
	}
	// Login completion is the first point at startup where stream lines are
	// meaningful to probe. Kick the health runner now instead of waiting for the
	// first periodic health interval.
	p.triggerStreamProbe()
	if p.logger != nil {
		online := 0
		for _, client := range clients {
			if client.IsOnline() {
				online++
			}
		}
		p.logger.Infof("Go upstream login complete: %d/%d configured server(s) online", online, len(clients))
	}
}

type upstreamCarryKey struct {
	stable, legacy string
	residentID     string
	resident       [5]string
}

func (c *UpstreamClient) carryKey() upstreamCarryKey {
	key := upstreamCarryKey{stable: StableUpstreamKey(c.Config), legacy: legacyUpstreamKey(c.Config)}
	if c.Config.SpoofClient == "resident" {
		key.residentID, key.resident = c.Config.ResidentProfileID, c.residentLogin
	}
	return key
}

func (p *UpstreamPool) SetRetryAuthorizer(fn func(reqCtx *RequestContext, serverID string) bool) {
	p.mu.Lock()
	p.retryAuthorizer = fn
	for _, c := range p.clients {
		if c == nil {
			continue
		}
		c.mu.Lock()
		c.canRetryRequest = fn
		c.mu.Unlock()
	}
	p.mu.Unlock()
}

func (c *UpstreamClient) allowAuthRetry(reqCtx *RequestContext) bool {
	c.mu.RLock()
	fn := c.canRetryRequest
	serverID := c.ID
	c.mu.RUnlock()
	if fn == nil {
		return true
	}
	return fn(reqCtx, serverID)
}

func (p *UpstreamPool) Reload(cfg Config) {
	p.mu.RLock()
	oldClients := append([]*UpstreamClient(nil), p.clients...)
	retryAuthorizer := p.retryAuthorizer
	p.mu.RUnlock()

	oldByKey := make(map[upstreamCarryKey]*UpstreamClient, len(oldClients))
	oldByStableKey := make(map[string]*UpstreamClient, len(oldClients))
	for _, c := range oldClients {
		if c == nil {
			continue
		}
		stableKey := StableUpstreamKey(c.Config)
		oldByKey[c.carryKey()] = c
		oldByStableKey[stableKey] = c
	}

	clients := make([]*UpstreamClient, 0, len(cfg.Upstream))
	for i, upstream := range cfg.Upstream {
		newClient := newUpstreamClient(cfg, upstream, i, p.logger, p.uaLibrary)
		newClient.onAuthError = p.handleUpstreamAuthError
		newClient.onAuthRecover = p.executeUpstreamAuthRecovery
		newClient.canRetryRequest = retryAuthorizer
		newClient.onUserIDChanged = p.refreshUserIDSnapshot
		newClient.inheritAuthRetry(oldByStableKey[StableUpstreamKey(newClient.Config)])
		if old, ok := oldByKey[newClient.carryKey()]; ok {
			old.mu.RLock()
			newClient.AccessToken = old.AccessToken
			newClient.UserID = old.UserID
			newClient.Online = old.Online
			newClient.LastError = old.LastError
			newClient.healthSample = old.healthSample
			// Preserve explicit liveness only for stream bases that still exist in
			// the rebuilt client. Removed lines must disappear, while newly added
			// lines keep the unknown state initialized by newUpstreamClient.
			for _, base := range newClient.StreamBaseURLs {
				if health, exists := old.streamHealth[base]; exists {
					newClient.streamHealth[base] = health
				}
			}
			old.mu.RUnlock()
		}
		clients = append(clients, newClient)
	}
	p.mu.Lock()
	if p.identity == nil {
		p.identity = activeIdentityService()
	}
	p.clients = clients
	p.clientsGen++
	p.mu.Unlock()
	p.refreshUserIDSnapshot()

	for _, old := range oldClients {
		if old == nil {
			continue
		}
		old.mu.Lock()
		old.retired = true
		old.AccessToken, old.UserID, old.Online = "", "", false
		old.mu.Unlock()
	}

	// Every reload builds fresh per-proxy transports, and once its client is replaced
	// nothing else holds a reference to the old one: its pooled connections stayed open
	// until IdleConnTimeout expired, so each config save left a set of idle sockets behind
	// for 90 seconds. The shared transport is excluded — it is shared with the fallback
	// proxy and outlives any single client.
	stillInUse := make(map[http.RoundTripper]bool, len(clients))
	for _, client := range clients {
		stillInUse[client.transport] = true
	}
	for _, old := range oldClients {
		if old == nil {
			continue
		}
		if old.streamTransport != nil && old.streamTransport != http.RoundTripper(sharedStreamTransport) && old.streamTransport != old.transport {
			if closer, ok := old.streamTransport.(interface{ CloseIdleConnections() }); ok {
				closer.CloseIdleConnections()
			}
		}
		if old.transport == nil || old.transport == sharedTransport || stillInUse[old.transport] {
			continue
		}
		if closer, ok := old.transport.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
	}

	p.restartHealthChecks(cfg.Timeouts)
	// Existing online sessions are carried into the rebuilt clients above. Probe
	// their stream lines immediately so a config/settings reload cannot leave
	// redirect selection on stale liveness data until the next ticker.
	p.triggerStreamProbe()
}

// ReplaceUpstream updates or appends a single upstream client while keeping all
// unrelated clients intact (same pointer, session, and active requests).
// When validated is non-nil it is published directly with its authenticated
// session so no second login or offline window occurs.
func (p *UpstreamPool) ReplaceUpstream(cfg Config, targetID string, validated *UpstreamClient) {
	p.mu.RLock()
	oldByID := make(map[string]*UpstreamClient, len(p.clients))
	for _, c := range p.clients {
		if c != nil && c.ID != "" {
			oldByID[c.ID] = c
		}
	}
	retryAuthorizer := p.retryAuthorizer
	p.mu.RUnlock()

	clients := make([]*UpstreamClient, 0, len(cfg.Upstream))
	var retiredOld *UpstreamClient
	for i, upstream := range cfg.Upstream {
		if upstream.ID != targetID {
			if existing, ok := oldByID[upstream.ID]; ok {
				clients = append(clients, existing)
				continue
			}
			fallback := newUpstreamClient(cfg, upstream, i, p.logger, p.uaLibrary)
			fallback.onAuthError = p.handleUpstreamAuthError
			fallback.onAuthRecover = p.executeUpstreamAuthRecovery
			fallback.canRetryRequest = retryAuthorizer
			fallback.onUserIDChanged = p.refreshUserIDSnapshot
			clients = append(clients, fallback)
			continue
		}

		old := oldByID[upstream.ID]
		var target *UpstreamClient
		if validated != nil {
			target = validated
			target.ServerIndex = i
		} else {
			target = newUpstreamClient(cfg, upstream, i, p.logger, p.uaLibrary)
		}
		target.onAuthError = p.handleUpstreamAuthError
		target.onAuthRecover = p.executeUpstreamAuthRecovery
		target.canRetryRequest = retryAuthorizer
		target.onUserIDChanged = p.refreshUserIDSnapshot
		if old != nil {
			if validated == nil {
				target.inheritAuthRetry(old)
			}
			if old.carryKey() == target.carryKey() {
				old.mu.RLock()
				if validated == nil {
					target.AccessToken = old.AccessToken
					target.UserID = old.UserID
					target.Online = old.Online
					target.LastError = old.LastError
					target.healthSample = old.healthSample
				}
				for _, base := range target.StreamBaseURLs {
					if health, exists := old.streamHealth[base]; exists {
						target.streamHealth[base] = health
					}
				}
				old.mu.RUnlock()
			}
			retiredOld = old
		}
		clients = append(clients, target)
	}

	p.mu.Lock()
	if p.identity == nil {
		p.identity = activeIdentityService()
	}
	p.clients = clients
	p.clientsGen++
	p.mu.Unlock()
	p.refreshUserIDSnapshot()

	if retiredOld != nil {
		retiredOld.mu.Lock()
		retiredOld.retired = true
		retiredOld.AccessToken, retiredOld.UserID, retiredOld.Online = "", "", false
		retiredOld.mu.Unlock()

		stillInUse := make(map[http.RoundTripper]bool, len(clients))
		for _, client := range clients {
			stillInUse[client.transport] = true
		}
		if retiredOld.streamTransport != nil && retiredOld.streamTransport != http.RoundTripper(sharedStreamTransport) && retiredOld.streamTransport != retiredOld.transport {
			if closer, ok := retiredOld.streamTransport.(interface{ CloseIdleConnections() }); ok {
				closer.CloseIdleConnections()
			}
		}
		if retiredOld.transport != nil && retiredOld.transport != sharedTransport && !stillInUse[retiredOld.transport] {
			if closer, ok := retiredOld.transport.(interface{ CloseIdleConnections() }); ok {
				closer.CloseIdleConnections()
			}
		}
	}

	p.triggerStreamProbe()
}

// RemoveUpstream removes a single upstream client while keeping all surviving
// clients intact (same pointer, session, transports, stream health, and active
// requests) without restarting health checks.
func (p *UpstreamPool) RemoveUpstream(cfg Config, removedID string) {
	p.mu.RLock()
	oldByID := make(map[string]*UpstreamClient, len(p.clients))
	for _, c := range p.clients {
		if c != nil && c.ID != "" {
			oldByID[c.ID] = c
		}
	}
	var retiredOld *UpstreamClient
	if removedID != "" {
		retiredOld = oldByID[removedID]
	}
	retryAuthorizer := p.retryAuthorizer
	p.mu.RUnlock()

	clients := make([]*UpstreamClient, 0, len(cfg.Upstream))
	for i, upstream := range cfg.Upstream {
		if removedID != "" && upstream.ID == removedID {
			continue
		}
		if existing, ok := oldByID[upstream.ID]; ok {
			clients = append(clients, existing)
			continue
		}
		fallback := newUpstreamClient(cfg, upstream, i, p.logger, p.uaLibrary)
		fallback.onAuthError = p.handleUpstreamAuthError
		fallback.onAuthRecover = p.executeUpstreamAuthRecovery
		fallback.canRetryRequest = retryAuthorizer
		fallback.onUserIDChanged = p.refreshUserIDSnapshot
		clients = append(clients, fallback)
	}

	p.mu.Lock()
	if p.identity == nil {
		p.identity = activeIdentityService()
	}
	for i, client := range clients {
		client.mu.Lock()
		client.ServerIndex = i
		client.mu.Unlock()
	}
	p.clients = clients
	p.clientsGen++
	p.mu.Unlock()
	p.refreshUserIDSnapshot()

	if retiredOld != nil {
		retiredOld.mu.Lock()
		retiredOld.retired = true
		retiredOld.AccessToken, retiredOld.UserID, retiredOld.Online = "", "", false
		retiredOld.mu.Unlock()

		stillInUse := make(map[http.RoundTripper]bool, len(clients))
		for _, client := range clients {
			stillInUse[client.transport] = true
		}
		if retiredOld.streamTransport != nil && retiredOld.streamTransport != http.RoundTripper(sharedStreamTransport) && retiredOld.streamTransport != retiredOld.transport {
			if closer, ok := retiredOld.streamTransport.(interface{ CloseIdleConnections() }); ok {
				closer.CloseIdleConnections()
			}
		}
		if retiredOld.transport != nil && retiredOld.transport != sharedTransport && !stillInUse[retiredOld.transport] {
			if closer, ok := retiredOld.transport.(interface{ CloseIdleConnections() }); ok {
				closer.CloseIdleConnections()
			}
		}
	}
}

func (p *UpstreamPool) handleUpstreamAuthError(c *UpstreamClient, observation uint64) {
	if !c.beginAuthRecovery(observation, c.loginRetryNow()) {
		return
	}
	defer c.endAuthAttempt()
	p.executeUpstreamAuthRecovery(c)
}

func (p *UpstreamPool) executeUpstreamAuthRecovery(c *UpstreamClient) {
	if !p.canAttemptPassthroughLogin(c) {
		if p.logger != nil {
			p.logger.Warnf("[%s] Upstream auth error but passthrough recovery skipped — waiting for real client", c.Name)
		}
		c.setOffline("upstream auth expired")
		return
	}
	if p.logger != nil {
		p.logger.Warnf("[%s] Upstream auth error on normal request, triggering recovery re-login", c.Name)
	}
	c.runAuthAttempt(context.Background(), nil, p.identityService(), nil)
	if c.IsOnline() && p.logger != nil {
		p.logger.Infof("[%s] Recovery re-login succeeded", c.Name)
	}
}

// findProxy looks up a proxy by ID in the proxy list. Returns nil if not found or id is empty.
func findProxy(proxies []ProxyConfig, id string) *ProxyConfig {
	if id == "" {
		return nil
	}
	for i := range proxies {
		if proxies[i].ID == id {
			return &proxies[i]
		}
	}
	return nil
}

// buildProxyTransport creates an http.Transport that routes requests through the given proxy URL.
// Returns (transport, true) on success, or (sharedTransport, false) on failure.
func buildProxyTransport(proxyURL string, logger *Logger, serverName string) (http.RoundTripper, bool) {
	parsed, err := url.Parse(proxyURL)
	if err != nil {
		if logger != nil {
			logger.Errorf("[%s] Invalid proxy URL %q: %s, falling back to direct", serverName, proxyURL, err)
		}
		return sharedTransport, false
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		if logger != nil {
			logger.Errorf("[%s] Proxy URL must be http or https, got %q, falling back to direct", serverName, parsed.Scheme)
		}
		return sharedTransport, false
	}
	return &http.Transport{
		Proxy:                 upstreamSSRFPolicy.validateProxyTarget(http.ProxyURL(parsed)),
		MaxIdleConns:          upstreamMaxIdleConns,
		MaxIdleConnsPerHost:   upstreamMaxIdleConnsPerHost,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: upstreamHeaderTimeout,
		ReadBufferSize:        upstreamIOBufferSize,
		WriteBufferSize:       upstreamIOBufferSize,
		DialContext:           upstreamTransportDialer(),
		DisableCompression:    true,
		ForceAttemptHTTP2:     true,
	}, true
}

func newUpstreamClient(cfg Config, upstream UpstreamConfig, index int, logger *Logger, libraries ...*UALibrary) *UpstreamClient {
	timeouts := cfg.Timeouts
	if timeouts.API == 0 {
		timeouts.API = 30000
	}
	if timeouts.Login == 0 {
		timeouts.Login = 30000
	}
	if timeouts.HealthCheck == 0 {
		timeouts.HealthCheck = 30000
	}
	baseURL := strings.TrimRight(upstream.URL, "/")
	streamBases := append([]string(nil), upstream.StreamingURLs...)
	if len(streamBases) == 0 {
		streamBases = []string{baseURL}
	}

	streamHealth := make(map[string]streamBaseHealth, len(streamBases))
	for _, base := range streamBases {
		streamHealth[base] = streamBaseHealth{state: streamBaseUnknown}
	}

	// Resolve proxy: per-upstream transport if proxyId is set, otherwise shared
	transport := http.RoundTripper(sharedTransport)
	if proxy := findProxy(cfg.Proxies, upstream.ProxyID); proxy != nil {
		if t, ok := buildProxyTransport(proxy.URL, logger, upstream.Name); ok {
			transport = t
			if logger != nil {
				// Log proxy usage (mask credentials in URL)
				masked := proxy.URL
				if p, err := url.Parse(proxy.URL); err == nil && p.User != nil {
					p.User = url.UserPassword("***", "***")
					masked = p.String()
				}
				logger.Infof("[%s] Using proxy: %s (%s)", upstream.Name, proxy.Name, masked)
			}
		}
	}

	streamTransport := deriveStreamTransport(transport)
	client := &UpstreamClient{
		ID:             upstream.ID,
		ServerIndex:    index,
		Name:           upstream.Name,
		BaseURL:        baseURL,
		StreamBaseURL:  streamBases[0],
		StreamBaseURLs: streamBases,
		Config:         upstream,
		serverKey:      StableUpstreamKey(upstream),
		httpClient: &http.Client{
			Transport:     transport,
			Timeout:       time.Duration(timeouts.API) * time.Millisecond,
			CheckRedirect: redirectPolicy(upstream.FollowRedirects),
		},
		transport:        transport,
		streamTransport:  streamTransport,
		streamHTTPClient: newStreamHTTPClient(streamTransport, upstream.FollowRedirects),
		streamFor:        transport,
		logger:           logger,
		timeouts:         timeouts,
		streamHealth:     streamHealth,
	}
	if len(libraries) != 0 {
		client.uaLibrary = libraries[0]
	}
	if upstream.SpoofClient == "resident" {
		identity, _ := client.configuredOutboundIdentity()
		client.residentLogin = identity.loginHeaders()
	}
	return client
}

// streamFailureCooldown is a revalidation throttle for a dead stream base.
// Time passing never makes a dead base healthy by itself; after this delay the
// background probe may test it again, and only a successful probe/request can
// transition it back to alive.
const streamFailureCooldown = 60 * time.Second

// beginStreamBaseObservation reserves the next observation generation for one
// stream base. Generations are intentionally per-base: activity on one line must
// never make an in-flight observation on another line stale. Reserving happens
// immediately before network I/O, so preparation failures do not supersede a
// valid observation that is already in flight.
func (c *UpstreamClient) beginStreamBaseObservation(base string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.streamHealth == nil {
		c.streamHealth = make(map[string]streamBaseHealth)
	}
	health := c.streamHealth[base]
	health.observationGeneration++
	if health.observationGeneration == 0 { // practically unreachable uint64 wraparound
		health.observationGeneration = 1
	}
	c.streamHealth[base] = health
	return health.observationGeneration
}

// markStreamBaseProbeComplete records that an anonymous probe has FINISHED,
// independent of its health evidence. HTTP reachability must not change the
// playback state. A later real request may have a larger observationGeneration.
func (c *UpstreamClient) markStreamBaseProbeComplete(base string, generation uint64) {
	if generation == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	health, ok := c.streamHealth[base]
	if !ok || generation <= health.completedProbeGeneration {
		return
	}
	health.completedProbeGeneration = generation
	c.streamHealth[base] = health
}

// markStreamBaseFailedObservation applies a network failure only if it belongs
// to the most recently started observation for this base. An older probe/request
// may finish later, but its stale result cannot overwrite newer evidence.
func (c *UpstreamClient) markStreamBaseFailedObservation(base string, generation uint64) bool {
	if generation == 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	health, ok := c.streamHealth[base]
	if !ok || health.observationGeneration != generation {
		return false
	}
	health.state = streamBaseDead
	health.lastFailure = time.Now()
	c.streamHealth[base] = health
	return true
}

// markStreamBaseAliveObservation applies reachable-line evidence under the same
// per-base generation fence used for failures.
func (c *UpstreamClient) markStreamBaseAliveObservation(base string, generation uint64) bool {
	if generation == 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	health, ok := c.streamHealth[base]
	if !ok || health.observationGeneration != generation {
		return false
	}
	health.state = streamBaseAlive
	health.lastFailure = time.Time{}
	c.streamHealth[base] = health
	return true
}

// markStreamBaseFailed is the direct/manual state mutation helper used by tests
// and non-network callers. Treat it as a new observation so any older in-flight
// network result cannot undo the explicit state change.
func (c *UpstreamClient) markStreamBaseFailed(base string) {
	generation := c.beginStreamBaseObservation(base)
	c.markStreamBaseFailedObservation(base, generation)
}

// markStreamBaseAlive is the symmetric direct/manual helper.
func (c *UpstreamClient) markStreamBaseAlive(base string) {
	generation := c.beginStreamBaseObservation(base)
	c.markStreamBaseAliveObservation(base, generation)
}

// streamBaseProbeCandidates returns configured bases that should be checked by
// the next background probe. Unknown/alive bases are always observed; dead bases
// are held until the cooldown expires, at which point their HTTP route can be checked without promoting Alive.
// Eligibility to probe is not eligibility for playback.
func (c *UpstreamClient) streamBaseProbeCandidates(now time.Time) []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.StreamBaseURLs) <= 1 {
		return nil
	}
	bases := make([]string, 0, len(c.StreamBaseURLs))
	for _, base := range c.StreamBaseURLs {
		health, ok := c.streamHealth[base]
		if !ok || health.state != streamBaseDead || health.lastFailure.IsZero() || now.Sub(health.lastFailure) >= streamFailureCooldown {
			bases = append(bases, base)
		}
	}
	return bases
}

// streamPlaybackAndRecoveryCandidates snapshots stream-line health in configured
// order. Unknown/alive lines are immediately playable. Dead lines never become
// playable merely because time passed; once their cooldown expires they appear
// only in the recovery list. Callers decide whether a recovery attempt is
// appropriate for their playback mode.
func (c *UpstreamClient) streamPlaybackAndRecoveryCandidates(now time.Time) ([]string, []string) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	bases := c.StreamBaseURLs
	if len(bases) == 0 {
		bases = []string{c.StreamBaseURL}
	}

	playback := make([]string, 0, len(bases))
	recovery := make([]string, 0, len(bases))
	for _, base := range bases {
		health, ok := c.streamHealth[base]
		if !ok || health.state != streamBaseDead {
			playback = append(playback, base)
			continue
		}
		if health.lastFailure.IsZero() || now.Sub(health.lastFailure) >= streamFailureCooldown {
			recovery = append(recovery, base)
		}
	}
	return playback, recovery
}

// streamBaseCandidates returns redirect playback candidates in configured order.
// Unknown and confirmed-alive bases remain eligible; confirmed-dead bases remain
// excluded until a successful real media request revives them. All-dead
// therefore returns an empty list rather than leaking a known-dead fallback URL.
func (c *UpstreamClient) streamBaseCandidates() []string {
	playback, _ := c.streamPlaybackAndRecoveryCandidates(time.Now())
	return playback
}

// streamRedirectRecoveryCandidates returns cooldown-expired dead lines only when
// redirect has no immediately playable line. Request-scoped recovery must never
// probe an aged dead line merely to restore its priority while another usable line
// already exists.
func (c *UpstreamClient) streamRedirectRecoveryCandidates(now time.Time) []string {
	playback, recovery := c.streamPlaybackAndRecoveryCandidates(now)
	if len(playback) > 0 {
		return nil
	}
	return recovery
}

// streamProxyCandidates returns the bases a proxied media request may actually
// contact. While any unknown/alive line exists, dead lines stay excluded even if
// their cooldown has elapsed; only real media traffic can restore
// them. Only when every configured line is dead may proxy playback perform a
// controlled recovery attempt, limited to dead lines whose cooldown has expired.
func (c *UpstreamClient) streamProxyCandidates(now time.Time) []string {
	playback, recovery := c.streamPlaybackAndRecoveryCandidates(now)
	if len(playback) > 0 {
		return playback
	}
	return recovery
}

func (p *UpstreamPool) GetClient(index int) *UpstreamClient {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if index < 0 || index >= len(p.clients) {
		return nil
	}
	return p.clients[index]
}

func (p *UpstreamPool) ClientByID(id string) *UpstreamClient {
	if id == "" {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, client := range p.clients {
		if client != nil && client.ID == id {
			return client
		}
	}
	return nil
}

func (p *UpstreamPool) ReconnectByID(id string) *UpstreamClient {
	client := p.ClientByID(id)
	if client == nil {
		return nil
	}
	client.resetAuthBackoff()
	client.resetBatchIDsCapability()
	client.resetQueryLimitCapability()
	identity := p.identityService()
	if !p.canAttemptPassthroughLogin(client) {
		if p.logger != nil {
			p.logger.Infof("[%s] Manual reconnect skipped passthrough login — waiting for real client", client.Name)
		}
		return client
	}
	client.loginAndRecordHealth(context.Background(), identity)
	return client
}

func (p *UpstreamPool) Reconnect(index int) *UpstreamClient {
	client := p.GetClient(index)
	if client == nil {
		return nil
	}
	client.resetAuthBackoff()
	client.resetBatchIDsCapability()
	client.resetQueryLimitCapability()
	identity := p.identityService()
	if !p.canAttemptPassthroughLogin(client) {
		if p.logger != nil {
			p.logger.Infof("[%s] Manual reconnect skipped passthrough login — waiting for real client", client.Name)
		}
		return client
	}
	client.loginAndRecordHealth(context.Background(), identity)
	return client
}

func (p *UpstreamPool) Clients() []*UpstreamClient {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]*UpstreamClient, len(p.clients))
	for i, client := range p.clients {
		copyClient := client.snapshot()
		out[i] = &copyClient
	}
	return out
}

func (p *UpstreamPool) canAttemptPassthroughLogin(client *UpstreamClient) bool {
	if client == nil || client.Config.SpoofClient != "passthrough" || strings.TrimSpace(client.Config.APIKey) != "" {
		return true
	}
	identity := p.identityService()
	return identity != nil && identity.HasCapturedHeaders(client.serverKey)
}

func (p *UpstreamPool) OnlineClients() []*UpstreamClient {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := []*UpstreamClient{}
	for _, client := range p.clients {
		if client.IsOnline() {
			out = append(out, client)
		}
	}
	return out
}

func (p *UpstreamPool) identityService() *ClientIdentityService {
	p.mu.RLock()
	identity := p.identity
	p.mu.RUnlock()
	if identity != nil {
		return identity
	}
	identity = activeIdentityService()
	if identity != nil {
		p.mu.Lock()
		if p.identity == nil {
			p.identity = identity
		}
		p.mu.Unlock()
	}
	return identity
}

func (p *UpstreamPool) handleCapturedIdentity(token string, headers http.Header) {
	go p.retryOfflinePassthrough(token, headers)
}

func (p *UpstreamPool) retryOfflinePassthrough(token string, headers http.Header) {
	identity := p.identityService()
	if identity == nil {
		return
	}
	var reqCtx *RequestContext
	if identity.captureRequest != nil {
		reqCtx = identity.captureRequest(token, headers)
		if reqCtx == nil {
			return
		}
	}
	p.mu.RLock()
	clients := append([]*UpstreamClient(nil), p.clients...)
	p.mu.RUnlock()
	for _, client := range clients {
		if client == nil || client.Config.SpoofClient != "passthrough" || client.IsOnline() {
			continue
		}
		if reqCtx != nil && reqCtx.ProxyUser.Role != "admin" && !containsString(reqCtx.ProxyUser.AllowedServers, client.ID) {
			continue
		}
		if client.shouldDeferAutoLogin(client.loginRetryNow()) {
			continue
		}
		client.loginWithHeaders(context.Background(), reqCtx, identity, cloneHeader(headers))
	}
}

func (c *UpstreamClient) batchIDsCapability() (bool, uint64) {
	if c == nil {
		return false, 0
	}
	now := c.loginRetryNow()
	c.mu.RLock()
	detailOnly := c.batchIDsDetailOnly && !c.batchIDsDetailOnlyAt.IsZero() && now.Sub(c.batchIDsDetailOnlyAt) < batchIDsDetailOnlyTTL
	gen := c.batchIDsGen
	c.mu.RUnlock()
	return detailOnly, gen
}

func (c *UpstreamClient) usesDetailOnlyBatchIDs() bool {
	detailOnly, _ := c.batchIDsCapability()
	return detailOnly
}

func (c *UpstreamClient) markDetailOnlyBatchIDsIfGen(gen uint64) {
	if c == nil {
		return
	}
	now := c.loginRetryNow()
	c.mu.Lock()
	if c.batchIDsGen == gen {
		c.batchIDsDetailOnly = true
		c.batchIDsDetailOnlyAt = now
	}
	c.mu.Unlock()
}

func (c *UpstreamClient) resetBatchIDsCapability() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.batchIDsDetailOnly = false
	c.batchIDsDetailOnlyAt = time.Time{}
	c.batchIDsGen++
	c.mu.Unlock()
}

func (c *UpstreamClient) queryLimitCapability() (int, uint64) {
	if c == nil {
		return 0, 0
	}
	now := c.loginRetryNow()
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.maxQueryLimit > 0 && !c.maxQueryLimitAt.IsZero() && now.Sub(c.maxQueryLimitAt) < maxQueryLimitTTL {
		return c.maxQueryLimit, c.maxQueryLimitGen
	}
	return 0, c.maxQueryLimitGen
}

func (c *UpstreamClient) setQueryLimitCapIfGen(limit int, gen uint64) {
	if c == nil || limit <= 0 {
		return
	}
	now := c.loginRetryNow()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.maxQueryLimitGen != gen {
		return
	}
	if c.maxQueryLimit == 0 || c.maxQueryLimitAt.IsZero() || now.Sub(c.maxQueryLimitAt) >= maxQueryLimitTTL || limit < c.maxQueryLimit {
		c.maxQueryLimit = limit
		c.maxQueryLimitAt = now
	} else if limit == c.maxQueryLimit {
		c.maxQueryLimitAt = now
	}
}

func (c *UpstreamClient) resetQueryLimitCapability() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.maxQueryLimit = 0
	c.maxQueryLimitAt = time.Time{}
	c.maxQueryLimitGen++
	c.mu.Unlock()
}

func (c *UpstreamClient) snapshot() UpstreamClient {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return UpstreamClient{
		ID:               c.ID,
		ServerIndex:      c.ServerIndex,
		Name:             c.Name,
		BaseURL:          c.BaseURL,
		StreamBaseURL:    c.StreamBaseURL,
		StreamBaseURLs:   append([]string(nil), c.StreamBaseURLs...),
		Online:           c.Online,
		UserID:           c.UserID,
		AccessToken:      c.AccessToken,
		LastError:        c.LastError,
		healthSample:     c.healthSample,
		streamHealth:     maps.Clone(c.streamHealth),
		Config:           c.Config,
		serverKey:        c.serverKey,
		httpClient:       c.httpClient,
		transport:        c.transport,
		streamHTTPClient: c.streamHTTPClient,
		streamTransport:  c.streamTransport,
		streamFor:        c.streamFor,
		logger:           c.logger,
		timeouts:         c.timeouts,
	}
}

func (c *UpstreamClient) IsOnline() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Online && c.AccessToken != "" && c.UserID != ""
}

func (c *UpstreamClient) Login(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService) {
	c.loginWithHeaders(ctx, reqCtx, identity, nil)
}

func (c *UpstreamClient) loginAndRecordHealth(ctx context.Context, identity *ClientIdentityService) {
	if !c.beginAuthAttempt(c.loginRetryNow()) {
		return
	}
	defer c.endAuthAttempt()
	started := time.Now()
	err := c.runAuthAttempt(ctx, nil, identity, nil)
	c.recordHealthCheck(ctx, started, err)
}

func (c *UpstreamClient) loginWithHeaders(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService, override http.Header) {
	if !c.beginAuthAttempt(c.loginRetryNow()) {
		return
	}
	defer c.endAuthAttempt()
	c.runAuthAttempt(ctx, reqCtx, identity, override)
}

func (c *UpstreamClient) runAuthAttempt(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService, override http.Header) error {
	if !c.advanceAuthObservation() {
		return context.Canceled
	}
	defer c.advanceAuthObservation()
	identityEpoch := identity.captureEpoch()
	if ctx == nil {
		ctx = context.Background()
	}
	// Bound the whole login attempt, API-key validation included, by timeouts.login.
	// That setting used to be ignored, so an upstream that logs in slowly now fails
	// earlier than it did when every request inherited timeouts.api.
	loginCtx, cancelLogin := context.WithTimeout(ctx, c.loginTimeout())
	defer cancelLogin()
	ctx = loginCtx

	if strings.TrimSpace(c.Config.APIKey) != "" {
		if c.logger != nil {
			c.logger.Infof("[%s] Authenticating with API key", c.Name)
		}
		c.mu.Lock()
		if c.retired {
			c.mu.Unlock()
			return context.Canceled
		}
		c.AccessToken = strings.TrimSpace(c.Config.APIKey)
		c.mu.Unlock()
		return c.validateAPIKey(ctx, reqCtx, identity)
	}

	body := map[string]any{
		"Username": c.Config.Username,
		"Pw":       c.Config.Password,
	}
	resolvedSource, headers := c.resolveIdentityHeaders(reqCtx, identity, override)
	if c.logger != nil {
		isPassthrough := c.Config.SpoofClient == "passthrough"
		mode := c.Config.SpoofClient
		if isPassthrough {
			mode = "passthrough"
		}
		c.logger.Infof("[%s] Authenticating: user=%q mode=%s source=%s", c.Name, c.Config.Username, mode, resolvedSource)
		if mode != "resident" {
			c.logger.Infof("[%s] Login identity: Client=%q Device=%q DeviceId=%q Version=%q",
				c.Name, headers.Get("X-Emby-Client"), headers.Get("X-Emby-Device-Name"),
				headers.Get("X-Emby-Device-Id"), headers.Get("X-Emby-Client-Version"))
			c.logger.Debugf("[%s] Login User-Agent: %s", c.Name, headers.Get("User-Agent"))
		}
	}
	headers.Set("Content-Type", "application/json")
	// A username/password login authenticates with the body and presents no user
	// ID, and must never reuse a client token or a previous upstream token.
	resp, err := c.doRequestForMode(ctx, reqCtx, http.MethodPost, "/Users/AuthenticateByName", nil, body, headers, false, authModePasswordLogin)
	if err != nil {
		if c.logger != nil {
			c.logger.Errorf("[%s] Login failed: %s", c.Name, err.Error())
		}
		c.setOffline(err.Error())
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.recordAuthFailure(resp)
		if c.logger != nil {
			c.logger.Errorf("[%s] Login failed: %s", c.Name, resp.Status)
			if c.Config.SpoofClient == "passthrough" && (resp.StatusCode == 401 || resp.StatusCode == 403) {
				c.logger.Warnf("[%s] Passthrough %d — sent identity: Client=%q, Device=%q, DeviceId=%q, UA=%q",
					c.Name, resp.StatusCode, headers.Get("X-Emby-Client"), headers.Get("X-Emby-Device-Name"),
					headers.Get("X-Emby-Device-Id"), headers.Get("User-Agent"))
				c.logger.Warnf("[%s] Passthrough %d — header source: %q", c.Name, resp.StatusCode, resolvedSource)
			}
		}
		c.setOffline(resp.Status)
		return fmt.Errorf("upstream login: HTTP %d", resp.StatusCode)
	}
	var payload map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		if c.logger != nil {
			c.logger.Errorf("[%s] Login response decode failed: %s", c.Name, err.Error())
		}
		c.setOffline(err.Error())
		return errors.New("AuthenticateByName response decode failed")
	}
	accessToken, _ := payload["AccessToken"].(string)
	userBlock, _ := payload["User"].(map[string]any)
	userID, _ := userBlock["Id"].(string)
	if accessToken == "" || userID == "" {
		if c.logger != nil {
			c.logger.Errorf("[%s] Login failed: response missing token or user id", c.Name)
		}
		c.setOffline("AuthenticateByName response missing token or user id")
		return errors.New("AuthenticateByName response missing token or user id")
	}
	if c.logger != nil {
		c.logger.Infof("[%s] Login success, userId=%s", c.Name, userID)
	}
	c.setOnline(accessToken, userID)
	c.recordSuccessfulIdentity(identity, resolvedSource, headers, identityEpoch, reqCtx)
	return nil
}

// validateAPIKey confirms an API key by reading the upstream user object. Only
// the HTTP status is surfaced to callers: LastError is returned to the admin API,
// and the body of an admin-supplied host is not something to reflect there.
func (c *UpstreamClient) validateAPIKey(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService) error {
	resp, err := c.doRequestForMode(ctx, reqCtx, http.MethodGet, "/Users/Me", nil, nil, c.requestHeaders(reqCtx, identity), false, authModeAPIKeyValidation)
	if err != nil {
		if c.logger != nil {
			c.logger.Errorf("[%s] API key validation failed: %s", c.Name, err.Error())
		}
		c.setOffline(err.Error())
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.recordAuthFailure(resp)
		if c.logger != nil {
			c.logger.Errorf("[%s] API key validation failed: %s", c.Name, resp.Status)
		}
		c.setOffline(resp.Status)
		return fmt.Errorf("upstream API key validation: HTTP %d", resp.StatusCode)
	}
	var data map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		if c.logger != nil {
			c.logger.Errorf("[%s] API key validation failed: decode Users/Me: %s", c.Name, err.Error())
		}
		c.setOffline("Users/Me response decode failed")
		return errors.New("Users/Me response decode failed")
	}
	userID, _ := data["Id"].(string)
	if userID == "" {
		if c.logger != nil {
			c.logger.Errorf("[%s] API key validation failed: Users/Me response missing Id", c.Name)
		}
		c.setOffline("Users/Me response missing Id")
		return errors.New("Users/Me response missing Id")
	}
	if c.logger != nil {
		c.logger.Infof("[%s] API key auth success, userId=%s", c.Name, userID)
	}
	c.setOnline(strings.TrimSpace(c.Config.APIKey), userID)
	return nil
}

func (c *UpstreamClient) setOnline(token, userID string) {
	defer c.notifyUserIDChanged()
	c.mu.Lock()
	if c.retired {
		c.mu.Unlock()
		return
	}
	c.apiObservation++
	c.AccessToken = token
	c.UserID = userID
	c.Online = true
	c.LastError = ""
	c.mu.Unlock()
	c.resetAuthBackoff()
}

func (c *UpstreamClient) setOffline(message string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.retired {
		return
	}
	c.apiObservation++
	c.Online = false
	c.LastError = message
}

// upstreamHTTPStatusError preserves the HTTP status for callers that need
// protocol-specific compatibility handling without matching an error string.
type upstreamHTTPStatusError struct {
	Method     string
	Path       string
	StatusCode int
	Status     string
	Body       string
}

func (e *upstreamHTTPStatusError) Error() string {
	return fmt.Sprintf("upstream %s %s failed: %s %s", e.Method, e.Path, e.Status, e.Body)
}

const (
	maxUpstreamJSONBytes  = 64 << 20
	maxUpstreamErrorBytes = 1 << 20
)

type upstreamGzipDecoder struct {
	buffer *bufio.Reader
	reader gzip.Reader
}

var upstreamGzipPool = sync.Pool{New: func() any {
	return &upstreamGzipDecoder{buffer: bufio.NewReader(http.NoBody)}
}}

func (c *UpstreamClient) RequestJSON(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService, method, path string, params url.Values, body any) (any, error) {
	decoded, _, err := c.requestJSONWithStatus(ctx, reqCtx, identity, method, path, params, body)
	return decoded, err
}

func (c *UpstreamClient) requestJSONWithStatus(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService, method, path string, params url.Values, body any) (any, int, error) {
	headers := c.requestHeaders(reqCtx, identity)
	headers.Set("Accept-Encoding", "gzip")
	resp, err := c.doRequest(ctx, reqCtx, method, path, params, body, headers, false)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	success := resp.StatusCode >= 200 && resp.StatusCode < 300
	var reader io.Reader = resp.Body
	if strings.EqualFold(strings.TrimSpace(resp.Header.Get("Content-Encoding")), "gzip") {
		decoder := upstreamGzipPool.Get().(*upstreamGzipDecoder)
		decoder.buffer.Reset(resp.Body)
		defer func() {
			decoder.buffer.Reset(http.NoBody)
			upstreamGzipPool.Put(decoder)
		}()
		if err = decoder.reader.Reset(decoder.buffer); err == nil {
			defer decoder.reader.Close()
			reader = &decoder.reader
		}
	}
	if !success {
		var payload []byte
		if err == nil {
			payload, _ = io.ReadAll(io.LimitReader(reader, maxUpstreamErrorBytes+1))
			payload = payload[:min(len(payload), maxUpstreamErrorBytes)]
		}
		return nil, resp.StatusCode, &upstreamHTTPStatusError{Method: method, Path: path, StatusCode: resp.StatusCode, Status: resp.Status, Body: strings.TrimSpace(string(payload))}
	}
	if err != nil {
		return nil, resp.StatusCode, err
	}
	raw, err := io.ReadAll(io.LimitReader(reader, maxUpstreamJSONBytes+1))
	if len(raw) > maxUpstreamJSONBytes {
		return nil, resp.StatusCode, fmt.Errorf("upstream JSON exceeds the %d-byte limit", maxUpstreamJSONBytes)
	}
	if err != nil {
		return nil, resp.StatusCode, err
	}
	var decoded any
	if err := unmarshalJSONWithNumbers(raw, &decoded); err != nil {
		return nil, resp.StatusCode, err
	}
	return decoded, resp.StatusCode, nil
}

// Stream keeps the historical GET-only helper for image, subtitle and test
// callers that do not supply an incoming HTTP method.
func (c *UpstreamClient) Stream(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService, path string, params url.Values, extraHeaders ...http.Header) (*http.Response, error) {
	return c.StreamWithMethod(ctx, reqCtx, identity, http.MethodGet, path, params, extraHeaders...)
}

// StreamWithMethod preserves GET/HEAD semantics for proxied video and audio.
// Other HTTP methods must not be accepted through the streaming transport.
func (c *UpstreamClient) StreamWithMethod(ctx context.Context, reqCtx *RequestContext, identity *ClientIdentityService, method, path string, params url.Values, extraHeaders ...http.Header) (*http.Response, error) {
	if method != http.MethodGet && method != http.MethodHead {
		return nil, fmt.Errorf("unsupported stream method %q", method)
	}
	headers := c.identityHeaders(reqCtx, identity)
	for _, extra := range extraHeaders {
		for key, values := range extra {
			if len(values) > 0 {
				headers[http.CanonicalHeaderKey(key)] = slices.Clone(values)
			}
		}
	}
	return c.doRequest(ctx, reqCtx, method, path, params, nil, headers, true)
}

func streamRedirectPolicy(follow bool) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if !follow {
			return errUpstreamRedirectNotFollowed
		}
		if err := checkHTTPRedirect(req, via); err != nil {
			return err
		}
		if err := upstreamSSRFPolicy.checkURLTarget(req.Context(), req.URL); err != nil {
			return err
		}
		// A stream redirect can use the upstream's credentials at the CDN.
		// net/http may drop Authorization when copying headers to another host.
		if _, present := req.Header["Authorization"]; !present && len(via) > 0 {
			if values := via[len(via)-1].Header.Values("Authorization"); len(values) > 0 {
				if req.Header == nil {
					req.Header = make(http.Header)
				}
				req.Header["Authorization"] = slices.Clone(values)
			}
		}
		return nil
	}
}

func redirectPolicy(follow bool) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if !follow {
			return errUpstreamRedirectNotFollowed
		}
		if err := checkHTTPRedirect(req, via); err != nil {
			return err
		}
		// With an outbound proxy the dialer validates the proxy's address,
		// so the redirect must also validate the destination hostname.
		if _, err := upstreamSSRFPolicy.resolveTarget(req.Context(), net.JoinHostPort(req.URL.Hostname(), req.URL.Port())); err != nil {
			return err
		}

		origin := upstreamRedirectOrigin(req.URL)
		for _, previous := range via {
			if upstreamRedirectOrigin(previous.URL) != origin {
				stripRedirectCredentials(req, via)
				break
			}
		}
		return nil
	}
}

// A response with a Client.Do error means CheckRedirect rejected the
// request. net/http puts the raw Location in the error, including relative
// query strings that are outside normal outbound URL redaction.
func withoutRedirectLocation(resp *http.Response, err error) error {
	if resp != nil {
		if redirectErr, ok := err.(*url.Error); ok {
			return redirectErr.Err
		}
	}
	return err
}

func upstreamRedirectOrigin(target *url.URL) string {
	scheme := strings.ToLower(target.Scheme)
	host := strings.ToLower(target.Hostname())
	if addr, err := netip.ParseAddr(host); err == nil {
		host = addr.String()
	}
	port := target.Port()
	if port == "" {
		port = "80"
		if scheme == "https" {
			port = "443"
		}
	} else if numeric, err := strconv.ParseUint(port, 10, 16); err == nil {
		port = strconv.FormatUint(numeric, 10)
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

func redirectCredentialQueryKey(key string) bool {
	switch strings.ToLower(key) {
	case "api_key", "apikey", "x-emby-token", "x-mediabrowser-token", "x-emby-authorization", "authorization", "access_token":
		return true
	}
	return false
}

func stripRedirectCredentials(req *http.Request, via []*http.Request) {
	credentials := make(map[string]bool)
	for _, previous := range via {
		for key, values := range previous.URL.Query() {
			if redirectCredentialQueryKey(key) {
				for _, value := range values {
					credentials[value] = value != ""
				}
			}
		}
		for key, values := range previous.Header {
			switch strings.ToLower(key) {
			case "x-emby-token", "x-mediabrowser-token", "x-emby-authorization", "authorization":
				for _, value := range values {
					if token := strings.TrimSpace(value); token != "" {
						credentials[token] = true
					}
					if token := extractTokenFromAuthHeader(value); token != "" {
						credentials[token] = true
					}
					if scheme, token, ok := strings.Cut(value, " "); ok && strings.EqualFold(scheme, "Bearer") {
						credentials[strings.TrimSpace(token)] = true
					}
				}
			}
		}
	}
	for key := range req.Header {
		switch strings.ToLower(key) {
		case "x-emby-token", "x-mediabrowser-token", "x-emby-authorization", "authorization", "cookie", "proxy-authorization", "referer":
			delete(req.Header, key)
		}
	}
	req.URL.User = nil

	// Keep the original spelling, encoding and order of the other query
	// parameters so that CDN signatures remain valid.
	parts := strings.Split(req.URL.RawQuery, "&")
	kept := parts[:0]
	for _, part := range parts {
		key, value, _ := strings.Cut(part, "=")
		decodedKey, keyErr := url.QueryUnescape(key)
		decodedValue, valueErr := url.QueryUnescape(value)
		if keyErr == nil && valueErr == nil && redirectCredentialQueryKey(decodedKey) && credentials[decodedValue] {
			continue
		}
		kept = append(kept, part)
	}
	req.URL.RawQuery = strings.Join(kept, "&")
}

// getAccessToken returns the upstream's access token in a thread-safe manner.
func (c *UpstreamClient) getAccessToken() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.AccessToken
}

// healthCheckTimeout bounds a single health-check login. c.timeouts is written once
// at construction, so it needs no lock. Note the http.Client timeout still applies,
// so this can shorten a probe but never extend it past timeouts.API.
func (c *UpstreamClient) healthCheckTimeout() time.Duration {
	return time.Duration(c.timeouts.HealthCheck) * time.Millisecond
}

// loginTimeout bounds a login attempt or an API-key validation for this upstream.
func (c *UpstreamClient) loginTimeout() time.Duration {
	return time.Duration(c.timeouts.Login) * time.Millisecond
}

// BuildURL prepares an upstream URL outside doRequest. It is used by the stream
// redirect path, whose client talks to the upstream directly, so it must apply
// exactly the same URL rules as a proxied request: identity normalization and one
// credential written from this snapshot.
func (c *UpstreamClient) BuildURL(path string, params url.Values, stream bool, reqCtx *RequestContext) (string, error) {
	return c.BuildURLForMode(path, params, stream, reqCtx, authModeNormal)
}

// BuildURLForMode is BuildURL with an explicit authentication mode.
func (c *UpstreamClient) BuildURLForMode(path string, params url.Values, stream bool, reqCtx *RequestContext, mode outboundAuthMode) (string, error) {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	base := c.BaseURL
	if stream {
		// A direct redirect hands one URL to the client for the whole playback.
		// Never manufacture that URL from a line already known dead; request-scoped
		// recovery must revive a line before URL construction reaches this point.
		candidates := c.streamBaseCandidates()
		if len(candidates) == 0 {
			return "", errNoUsableStreamBase
		}
		base = candidates[0]
	}
	fullURL, err := url.Parse(base + path)
	if err != nil {
		return "", newClientInputPreparationError("unparsable-url", "path")
	}
	query := fullURL.Query()
	for key, values := range params {
		for _, value := range values {
			query.Add(key, value)
		}
	}
	fullURL.RawQuery = query.Encode()

	auth := c.authSnapshot()
	businessPath := strings.TrimPrefix(fullURL.Path, urlPathPrefix(base))
	if businessPath == "" {
		businessPath = "/"
	}
	policy := resolveOutboundPolicy(businessPath, http.MethodGet, stream, mode, base)
	result, err := prepareOutboundURLWithReport(fullURL, reqCtx, auth, policy)
	if err != nil {
		return "", err
	}
	return result.url.String(), nil
}

func (c *UpstreamClient) doRequest(ctx context.Context, reqCtx *RequestContext, method, path string, params url.Values, body any, headers http.Header, stream bool) (*http.Response, error) {
	return c.doRequestForMode(ctx, reqCtx, method, path, params, body, headers, stream, authModeNormal)
}

// doRequestForMode is the single exit for every HTTP request this proxy makes to
// an upstream. It freezes one authentication snapshot per request and uses that
// same snapshot for the URL, the body and the authentication headers, so a user
// ID can never be paired with another login's token.
//
// For stream requests with fallback stream bases configured, transport failures
// (DNS, TCP, TLS — anything that never produced a response) and HTTP statuses
// classified as stream-unavailable are retried against the next base. Other HTTP
// responses stop the attempts because the configured route answered.
func (c *UpstreamClient) doRequestForMode(ctx context.Context, reqCtx *RequestContext, method, path string, params url.Values, body any, headers http.Header, stream bool, mode outboundAuthMode) (*http.Response, error) {
	if c.isRetired() {
		return nil, fmt.Errorf("upstream client is no longer configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if mode == "" {
		mode = authModeNormal
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if !stream {
		if mode == authModeNormal && !isUpstreamLoginPath(path) && c.onAuthError != nil {
			resp, usedToken, observation, err := c.doRequestOnceObserved(ctx, reqCtx, method, path, params, body, headers, stream, mode, c.BaseURL, false)
			if err == nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
				if c.recoverAuthForRetry(ctx, observation, usedToken) {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
					_ = resp.Body.Close()
					if !c.allowAuthRetry(reqCtx) {
						return nil, errMediaAccessDenied
					}
					retryResp, _, _, retryErr := c.doRequestOnceObserved(ctx, reqCtx, method, path, params, body, headers, stream, mode, c.BaseURL, false)
					return retryResp, retryErr
				}
			}
			return resp, err
		}
		return c.doRequestOnce(ctx, reqCtx, method, path, params, body, headers, stream, mode, c.BaseURL)
	}

	bases := c.streamProxyCandidates(time.Now())
	if len(bases) == 0 {
		return nil, errors.New("no eligible stream base; all known bases are dead and cooling down")
	}
	var lastErr error
	for _, base := range bases {
		resp, err := c.doRequestOnce(ctx, reqCtx, method, path, params, body, headers, stream, mode, base)
		if err == nil {
			if isStreamUnavailableStatus(resp.StatusCode) {
				status := resp.Status
				_ = resp.Body.Close()
				lastErr = fmt.Errorf("stream base returned %s", status)
				if c.logger != nil {
					c.logger.Warnf("[%s] Stream base %s returned %s; trying next fallback", c.Name, formatOutboundURLForLog(base), status)
				}
				continue
			}
			return resp, nil
		}
		lastErr = err
		// A cancelled request is the client going away, not a dead line; and a
		// preparation error never touched the network. Neither justifies a retry.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		if _, isPrep := asPreparationError(err); isPrep {
			return nil, err
		}
		if c.logger != nil {
			c.logger.Warnf("[%s] Stream base %s failed (%s); trying next fallback", c.Name, formatOutboundURLForLog(base), redactURLInError(err))
		}
	}
	return nil, lastErr
}

// doRequestOnce performs one outbound request against one base URL. It is the
// body of the pre-fallback doRequestForMode; every identity rule it applies is
// unchanged.
func (c *UpstreamClient) doRequestOnce(ctx context.Context, reqCtx *RequestContext, method, path string, params url.Values, body any, headers http.Header, stream bool, mode outboundAuthMode, base string) (*http.Response, error) {
	resp, _, _, err := c.doRequestOnceObserved(ctx, reqCtx, method, path, params, body, headers, stream, mode, base, true)
	return resp, err
}

func (c *UpstreamClient) doRequestOnceObserved(ctx context.Context, reqCtx *RequestContext, method, path string, params url.Values, body any, headers http.Header, stream bool, mode outboundAuthMode, base string, triggerAuthError bool) (*http.Response, string, uint64, error) {
	if c.isRetired() {
		return nil, "", 0, errNoUsableStreamBase
	}
	auth, observation := c.observedAuthSnapshot()
	clientIdentity, spoofIdentity := c.configuredOutboundIdentity()
	policy := resolveOutboundPolicy(path, method, stream, mode, base)

	fullURL, err := url.Parse(base + path)
	if err != nil {
		return nil, auth.AccessToken, observation, newClientInputPreparationError("unparsable-url", "path")
	}
	query := fullURL.Query()
	for key, values := range params {
		for _, value := range values {
			query.Add(key, value)
		}
	}
	fullURL.RawQuery = query.Encode()

	preparedURL, err := prepareOutboundURLWithReport(fullURL, reqCtx, auth, policy)
	if err != nil {
		c.scheduleRecoveryForPreparationError(err, observation)
		return nil, auth.AccessToken, observation, err
	}

	// Only actual EIO-to-upstream requests normalize client Query identity.
	// BuildURL/redirect Location preparation deliberately stays unchanged.
	if spoofIdentity {
		businessPath := strings.TrimPrefix(preparedURL.url.Path, urlPathPrefix(base))
		preparedQuery, identityChanged := clientIdentity.applyQuery(preparedURL.url.Query(), businessPath, method, stream)
		preparedURL.url.RawQuery = preparedQuery.Encode()
		if identityChanged {
			preparedURL.changed = append(preparedURL.changed, carrierQuery)
		}
	}

	preparedBody, bodyOutcome, err := prepareOutboundBodyWithReport(body, reqCtx, auth, policy)
	if err != nil {
		c.scheduleRecoveryForPreparationError(err, observation)
		return nil, auth.AccessToken, observation, err
	}

	var reader io.Reader
	bodyContentType := ""
	switch typed := preparedBody.(type) {
	case nil:
	case rawRequestBody:
		reader = bytes.NewReader(typed.data)
		bodyContentType = typed.contentType
	case *rawRequestBody:
		if typed != nil {
			reader = bytes.NewReader(typed.data)
			bodyContentType = typed.contentType
		}
	default:
		// The map decoder loses typed numbers, so an already-object body is
		// re-serialized directly rather than through the generic path.
		encoded, encodeErr := json.Marshal(preparedBody)
		if encodeErr != nil {
			return nil, auth.AccessToken, observation, encodeErr
		}
		reader = bytes.NewReader(encoded)
		bodyContentType = "application/json"
	}
	request, err := http.NewRequestWithContext(ctx, method, preparedURL.url.String(), reader)
	if err != nil {
		return nil, auth.AccessToken, observation, err
	}
	// Protect the configured identity after every caller/extra-header merge.
	// Passthrough keeps its existing real-identity and credential preparation.
	if spoofIdentity {
		if headers == nil {
			headers = clientIdentity.headers()
		} else {
			headers = clientIdentity.applyHeaders(headers)
		}
	}
	var requestHeaders http.Header
	if headers != nil {
		requestHeaders = prepareOutboundHeaders(headers, reqCtx, auth, mode)
	} else {
		requestHeaders = c.requestHeaders(reqCtx, nil)
	}
	if bodyContentType != "" && requestHeaders.Get("Content-Type") == "" {
		requestHeaders.Set("Content-Type", bodyContentType)
	}
	for key, values := range requestHeaders {
		for _, value := range values {
			request.Header.Add(key, value)
		}
	}
	client := c.httpClient
	if stream {
		// Timeout stays 0 on purpose: a stream is supposed to stay open for the length of a
		// film, and the overall deadline would cut long playback short. What is bounded is
		// the wait for response headers (stream transport, see streamHeaderTimeout)
		// and the request's own lifetime — the request carries the client's context, so a
		// client that goes away takes the upstream call with it.
		if c.streamHTTPClient != nil && c.streamFor == c.transport {
			client = c.streamHTTPClient
		} else {
			client = newStreamHTTPClient(c.transport, c.Config.FollowRedirects)
		}
	}
	if mode == authModePasswordLogin || mode == authModeAPIKeyValidation {
		// These requests carry configured credentials, including replayable
		// login bodies for 307 and 308 responses.
		authClient := *client
		checkRedirect := redirectPolicy(c.Config.FollowRedirects)
		authClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) == 0 || upstreamRedirectOrigin(req.URL) != upstreamRedirectOrigin(via[0].URL) {
				return errUpstreamRedirectNotFollowed
			}
			return checkRedirect(req, via)
		}
		client = &authClient
	}
	userStateRoute, isUserStateRoute := redactedUserStateMutationRoute(path)
	// Log only the route for lifecycle calls, user-state mutations, and Counts,
	// whose path or query can contain the upstream account ID. Transport errors
	// can also contain the full URL.
	logRouteOnly := isSessionLifecyclePath(path) || isUserStateRoute || path == "/Items/Counts"
	logTarget := path
	if isUserStateRoute {
		logTarget = userStateRoute
	} else if !logRouteOnly {
		logTarget = formatOutboundURLForLog(preparedURL.url.String())
	}
	if c.logger != nil {
		changed := preparedURL.changed
		if bodyOutcome.changed {
			changed = append(changed, carrierBody)
		}
		c.logger.Debugf("[%s] -> %s %s (stream=%v, changed=%s, body=%s)",
			c.Name, method, logTarget, stream,
			outboundChangeSummary(changed), bodyOutcome.support)
	}
	// Reserve stream observation ordering only after all request preparation has
	// succeeded and immediately before the network operation starts. A later-started
	// request/probe on this same base therefore supersedes this result even if the
	// earlier operation happens to finish last.
	streamObservation := uint64(0)
	if stream {
		streamObservation = c.beginStreamBaseObservation(base)
	}
	// This is a reverse proxy forwarding client requests to admin-configured upstream Emby
	// servers. The base URL (c.BaseURL/c.StreamBaseURL) is set by the administrator.
	// User-controlled path segments are inherent to proxy functionality.
	resp, doErr := client.Do(request) // CodeQL: intentional proxy forwarding to admin-configured upstream
	if doErr != nil {
		doErr = withoutRedirectLocation(resp, doErr)
		if stream && !errors.Is(doErr, context.Canceled) && !errors.Is(doErr, context.DeadlineExceeded) {
			c.markStreamBaseFailedObservation(base, streamObservation)
		}
		if c.logger != nil {
			var logError string
			if logRouteOnly {
				logError = classifySessionTransportError(doErr).Error()
			} else {
				logError = redactURLInError(doErr)
			}
			c.logger.Errorf("[%s] Request failed: %s %s: %s", c.Name, method, logTarget, logError)
		}
		// net/http builds this error from the request URL, which for a stream
		// request carries the upstream token. Handlers surface upstream errors to
		// the client, so the wrapped message is redacted here rather than at each
		// of them; Unwrap keeps errors.Is/As working for cancellation checks.
		return nil, auth.AccessToken, observation, &redactedError{err: doErr}
	}
	if stream {
		if isStreamUnavailableStatus(resp.StatusCode) {
			c.markStreamBaseFailedObservation(base, streamObservation)
		} else if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			// Only a successful real media response proves this base usable.
			// 401/403/404/500 alone establish no positive playback evidence.
			c.markStreamBaseAliveObservation(base, streamObservation)
		}
	}
	if c.logger != nil {
		c.logger.Debugf("[%s] <- %s %s %d", c.Name, method, logTarget, resp.StatusCode)
	}
	if triggerAuthError && (resp.StatusCode == 401 || resp.StatusCode == 403) &&
		!isUpstreamLoginPath(path) && c.onAuthError != nil {
		if stream && resp.Request != nil && resp.Request.URL != nil {
			if source, err := url.Parse(base); err == nil && upstreamRedirectOrigin(source) != upstreamRedirectOrigin(resp.Request.URL) {
				return resp, auth.AccessToken, observation, nil
			}
		}
		go c.onAuthError(c, observation)
	}
	return resp, auth.AccessToken, observation, nil
}

// scheduleRecoveryForPreparationError handles a preparation error that never
// reached the upstream. A missing authentication state has no upstream response
// to trigger the existing 401/403 recovery, so the debounced recovery callback is
// scheduled here instead. Client-input errors and unclassified values never
// trigger a reconnect.
func (c *UpstreamClient) scheduleRecoveryForPreparationError(err error, observation uint64) {
	prep, ok := asPreparationError(err)
	if !ok || prep.Kind != "missing-upstream-auth-state" {
		return
	}
	if c.onAuthError == nil {
		return
	}
	go c.onAuthError(c, observation)
}

func (c *UpstreamClient) identityHeaders(reqCtx *RequestContext, identity *ClientIdentityService) http.Header {
	_, headers := c.resolveIdentityHeaders(reqCtx, identity, nil)
	return headers
}

func (c *UpstreamClient) resolveIdentityHeaders(reqCtx *RequestContext, identity *ClientIdentityService, override http.Header) (string, http.Header) {
	if c.Config.SpoofClient == "passthrough" {
		if hasPassthroughIdentity(override) {
			return "override", mergePassthroughHeaders(override)
		}
		if identity != nil {
			var live http.Header
			var token string
			if reqCtx != nil {
				live = reqCtx.Headers
				token = reqCtx.ProxyToken
			}
			resolved := identity.ResolvePassthroughHeadersForServer(live, token, c.serverKey)
			return resolved.Source, resolved.Headers
		}
		return "infuse-fallback", mergePassthroughHeaders(http.Header{})
	}
	profile, _ := c.configuredOutboundIdentity()
	return c.Config.SpoofClient, profile.headers()
}

// requestHeaders builds the caller-side header set for one request from the same
// auth snapshot it will be sent with.
func (c *UpstreamClient) requestHeaders(reqCtx *RequestContext, identity *ClientIdentityService) http.Header {
	if c.Config.SpoofClient == "passthrough" {
		return c.passthroughRequestHeaders(reqCtx, identity)
	}
	headers := c.identityHeaders(reqCtx, identity)
	if snapshot := c.authSnapshot(); snapshot.AccessToken != "" {
		headers.Set("X-Emby-Token", snapshot.AccessToken)
	}
	return headers
}

// passthroughRequestHeaders resolves the identity a passthrough upstream should
// see and installs that snapshot's credential. The device parameters are kept in
// the compound header so the upstream still receives the client's real device
// identity; its UserId and Token are replaced by the snapshot's own.
func (c *UpstreamClient) passthroughRequestHeaders(reqCtx *RequestContext, identity *ClientIdentityService) http.Header {
	_, headers := c.resolveIdentityHeaders(reqCtx, identity, nil)
	snapshot := c.authSnapshot()
	if snapshot.AccessToken != "" {
		headers.Set("X-Emby-Token", snapshot.AccessToken)
	}
	compound := headers.Get("X-Emby-Authorization")
	if compound == "" {
		compound = headers.Get("Authorization")
	}
	headers.Del("Authorization")
	headers.Del("X-Emby-Authorization")
	if compound != "" {
		if parsed, ok := parseAuthorizationIdentityStrict(compound); ok {
			headers.Set("X-Emby-Authorization", canonicalAuthorizationHeader(snapshot.UserID,
				parsed["Device"], parsed["DeviceId"], parsed["Version"], parsed["Client"]))
		}
	}
	if headers.Get("X-Emby-Authorization") == "" && snapshot.UserID != "" {
		headers.Set("X-Emby-Authorization", canonicalAuthorizationHeader(snapshot.UserID, "", "", "", ""))
	}
	return headers
}

func (c *UpstreamClient) recordSuccessfulIdentity(identity *ClientIdentityService, source string, headers http.Header, epoch uint64, reqCtx *RequestContext) {
	if identity == nil || c.Config.SpoofClient != "passthrough" || !hasPassthroughIdentity(headers) {
		return
	}
	if source == "infuse-fallback" {
		return
	}
	if c.isRetired() {
		return
	}
	owner := ""
	if reqCtx != nil && reqCtx.ProxyUser != nil {
		owner = reqCtx.ProxyUser.UserID
	}
	promote := source == "live-request" || source == "captured-token" || source == "captured-latest" || source == "override"
	identity.saveSuccessfulIdentity(c.serverKey, headers, promote, epoch, owner)
}
