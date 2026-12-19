package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type upstreamHealthSample struct {
	latencyMs   int64
	lastCheckAt time.Time
	lastError   string
}

type adminStreamURLState struct {
	URL   string `json:"url"`
	State string `json:"state"`
}

type upstreamHealthSnapshot struct {
	online             bool
	latencyMs          *int64
	lastCheckAt        *time.Time
	lastError          string
	streamingURLStates []adminStreamURLState
}

// healthSnapshot accepts the stream addresses from the config snapshot being
// rendered, which can briefly precede publication of the matching client.
func (c *UpstreamClient) healthSnapshot(streamingURLs []string) upstreamHealthSnapshot {
	var snapshot upstreamHealthSnapshot
	if c != nil {
		c.mu.RLock()
		defer c.mu.RUnlock()
		snapshot.online = c.Online && c.AccessToken != "" && c.UserID != ""
		sample := c.healthSample
		if !sample.lastCheckAt.IsZero() {
			snapshot.latencyMs = &sample.latencyMs
			snapshot.lastCheckAt = &sample.lastCheckAt
			snapshot.lastError = sample.lastError
		}
	}
	snapshot.streamingURLStates = make([]adminStreamURLState, 0, len(streamingURLs))
	for _, base := range streamingURLs {
		state := "unknown"
		if c != nil {
			switch c.streamHealth[base].state {
			case streamBaseAlive:
				state = "alive"
			case streamBaseDead:
				state = "dead"
			}
		}
		u := healthDisplayURL(base)
		address := ""
		if u != nil {
			address = u.String()
		}
		snapshot.streamingURLStates = append(snapshot.streamingURLStates, adminStreamURLState{URL: address, State: state})
	}
	return snapshot
}

// healthDisplayURL discards credential carriers and rejects malformed input.
func healthDisplayURL(raw string) *url.URL {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil
	}
	u.User = nil
	u.RawQuery, u.ForceQuery = "", false
	u.Fragment, u.RawFragment = "", ""
	return u
}

func (c *UpstreamClient) recordHealthCheck(ctx context.Context, started time.Time, err error) {
	finished := time.Now()
	lastError := redactURLInError(err)
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil || c.retired || finished.Before(c.healthSample.lastCheckAt) {
		return
	}
	c.healthSample = upstreamHealthSample{
		latencyMs:   finished.Sub(started).Milliseconds(),
		lastCheckAt: finished.UTC(),
		lastError:   lastError,
	}
}

// checkOnlineAPI measures the primary API, independently of the optional
// streaming addresses. Its observation is diagnostic and cannot change routing.
func (c *UpstreamClient) checkOnlineAPI(ctx context.Context) {
	started := time.Now()
	c.recordHealthCheck(ctx, started, c.probeOnlineAPI(ctx))
}

func (c *UpstreamClient) healthProbeUserAgent() string {
	if identity, ok := c.configuredOutboundIdentity(); ok {
		if ua := strings.TrimSpace(identity.UserAgent); ua != "" {
			return ua
		}
	}
	return "Emby-In-One-Health/1.0"
}

func (c *UpstreamClient) probeOnlineAPI(ctx context.Context) error {
	target := healthDisplayURL(c.BaseURL)
	if target == nil {
		return errors.New("invalid upstream health-check URL")
	}
	target = target.JoinPath("System", "Info", "Public")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", c.healthProbeUserAgent())
	client := &http.Client{
		Transport:     c.transport,
		Timeout:       c.healthCheckTimeout(),
		CheckRedirect: redirectPolicy(c.Config.FollowRedirects),
	}
	resp, err := client.Do(req)
	if err != nil {
		return withoutRedirectLocation(resp, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("upstream health check: HTTP %d", resp.StatusCode)
	}
	return nil
}

// retryHealthLogin uses the same admission and authentication path as Login.
// Keep admission until the diagnostic has sampled the outcome of this attempt.
func (c *UpstreamClient) retryHealthLogin(ctx context.Context, identity *ClientIdentityService) {
	if !c.beginAuthAttempt(c.loginRetryNow()) {
		return
	}
	defer c.endAuthAttempt()
	started := time.Now()
	probeCtx, cancel := context.WithTimeout(ctx, c.healthCheckTimeout())
	defer cancel()
	err := c.runAuthAttempt(probeCtx, nil, identity, nil)
	c.recordHealthCheck(ctx, started, err)
}

// liveHealthCheckRunners counts the health-check goroutines that are currently running.
// restartHealthChecks supersedes a runner by cancelling it, and the only way to tell a
// runner that exited from one that was dropped without ever being cancelled is to count
// them: a superseded runner decrements this, a leaked one never does.
var liveHealthCheckRunners atomic.Int64

func liveHealthCheckRunnerCount() int {
	return int(liveHealthCheckRunners.Load())
}

type healthCheckRunner struct {
	cancel   context.CancelFunc
	done     chan struct{}
	probeNow chan struct{}
}

// restartHealthChecks swaps in a fresh health-check runner. Stopping the previous
// runner and installing the new one happen inside a single critical section: with the
// two steps split, two concurrent restarts (a config save racing a shutdown, or two
// admin requests) could interleave as "A stops, B stops, B installs, A installs",
// which dropped B's runner without ever cancelling it. Its goroutine then ran for the
// rest of the process lifetime, re-logging in to every offline upstream beside the
// live runner, leaking one more goroutine per lost race.
//
// The old runner is cancelled after the lock is released. Waiting for its done channel
// while holding p.mu would deadlock: the runner calls runHealthCheckCycle, which takes
// p.mu itself.
func (p *UpstreamPool) restartHealthChecks(timeouts TimeoutsConfig) {
	interval := time.Duration(timeouts.HealthInterval) * time.Millisecond
	var runner *healthCheckRunner
	var ctx context.Context
	if interval > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.Background())
		runner = &healthCheckRunner{cancel: cancel, done: make(chan struct{}), probeNow: make(chan struct{}, 1)}
	}

	p.mu.Lock()
	previous := p.health
	p.health = runner
	p.mu.Unlock()

	if previous != nil {
		previous.cancel()
	}
	if runner == nil {
		// interval <= 0 disables periodic health checks; the previous runner is gone.
		return
	}
	go func() {
		liveHealthCheckRunners.Add(1)
		defer liveHealthCheckRunners.Add(-1)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		defer close(runner.done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-runner.probeNow:
				p.probeOnlineStreamBases(ctx)
			case <-ticker.C:
				p.runHealthCheckCycle(ctx)
			}
		}
	}()
}

// triggerStreamProbe requests an immediate stream-only probe on the current
// health runner. The buffered signal coalesces repeated startup/reload/login
// triggers so configuration churn cannot build an unbounded probe backlog.
func (p *UpstreamPool) triggerStreamProbe() {
	p.mu.RLock()
	runner := p.health
	p.mu.RUnlock()
	if runner == nil {
		return
	}
	select {
	case runner.probeNow <- struct{}{}:
	default:
	}
}

// probeOnlineStreamBases refreshes stream-line health without attempting any
// offline re-logins. It is used by the immediate startup/reload trigger, where
// authentication has its own lifecycle and must not be raced by a health pass.
func (p *UpstreamPool) probeOnlineStreamBases(ctx context.Context) {
	p.mu.RLock()
	clients := append([]*UpstreamClient(nil), p.clients...)
	p.mu.RUnlock()

	var wg sync.WaitGroup
	for _, client := range clients {
		if client == nil || !client.IsOnline() {
			continue
		}
		wg.Add(1)
		go func(client *UpstreamClient) {
			defer wg.Done()
			client.probeStreamBases(ctx)
		}(client)
	}
	wg.Wait()
}

func (p *UpstreamPool) stopHealthChecks() {
	p.mu.Lock()
	runner := p.health
	p.health = nil
	p.mu.Unlock()
	if runner != nil {
		runner.cancel()
		<-runner.done
	}
}

func (p *UpstreamPool) runHealthCheckCycle(ctx context.Context) {
	p.mu.RLock()
	clients := append([]*UpstreamClient(nil), p.clients...)
	logger := p.logger
	p.mu.RUnlock()
	identity := p.identityService()
	offline := 0
	var onlineChecks sync.WaitGroup
	for _, client := range clients {
		if client == nil {
			continue
		}
		// Stream-line liveness probes run concurrently for online upstreams with
		// fallback bases configured; the offline re-login path below is skipped
		// for them. Probing offline upstreams' lines would mark them dead on a
		// server that is merely logged out.
		if client.IsOnline() {
			onlineChecks.Add(2)
			go func(client *UpstreamClient) {
				defer onlineChecks.Done()
				client.probeStreamBases(ctx)
			}(client)
			go func(client *UpstreamClient) {
				defer onlineChecks.Done()
				client.checkOnlineAPI(ctx)
			}(client)
			continue
		}
		if client.shouldDeferAutoLogin(client.loginRetryNow()) {
			continue
		}
		// Skip passthrough upstreams without any captured client identity
		if client.Config.SpoofClient == "passthrough" && client.Config.APIKey == "" {
			if identity == nil || !identity.HasCapturedHeaders(client.serverKey) {
				if logger != nil {
					logger.Debugf("[%s] Health check: passthrough skip — no captured client identity yet", client.Name)
				}
				continue
			}
		}
		offline++
		if logger != nil {
			logger.Debugf("[%s] Health check: offline, attempting re-login...", client.Name)
		}
		wasBefore := client.IsOnline()
		client.retryHealthLogin(ctx, identity)
		isNow := client.IsOnline()
		if !wasBefore && isNow && logger != nil {
			logger.Infof("[%s] Health status changed: OFFLINE → ONLINE", client.Name)
		}
	}
	onlineChecks.Wait()
	if logger != nil && offline > 0 {
		logger.Debugf("Health check cycle: %d/%d servers offline, retried", offline, len(clients))
	}
}
