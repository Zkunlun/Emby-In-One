package backend

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	maxAuthRetryDelay = 15 * time.Minute
	maxRetryAfter     = time.Hour
	maxAuthFailures   = 6 // 30, 60, 120, 240, 480, then capped at 900 seconds.
)

func (c *UpstreamClient) loginRetryNow() time.Time {
	if c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

func (c *UpstreamClient) shouldDeferAutoLogin(now time.Time) bool {
	c.recoveryMu.Lock()
	defer c.recoveryMu.Unlock()
	return c.authAttemptInFlight || now.Before(c.nextAuthAttemptAt) || now.Before(c.retryAfterUntil)
}

func (c *UpstreamClient) beginAuthAttempt(now time.Time) bool {
	c.recoveryMu.Lock()
	defer c.recoveryMu.Unlock()
	if c.authAttemptInFlight || now.Before(c.nextAuthAttemptAt) || now.Before(c.retryAfterUntil) {
		return false
	}
	c.authAttemptInFlight = true
	return true
}

func (c *UpstreamClient) beginAuthRecovery(observation uint64, now time.Time) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.retired || c.apiObservation != observation {
		return false
	}
	c.recoveryMu.Lock()
	defer c.recoveryMu.Unlock()
	if c.authAttemptInFlight || now.Before(c.nextAuthAttemptAt) || now.Before(c.retryAfterUntil) ||
		(!c.lastRecovery.IsZero() && now.Sub(c.lastRecovery) < recoveryDebounce) {
		return false
	}
	c.lastRecovery = now
	c.authAttemptInFlight = true
	return true
}

func (c *UpstreamClient) loginRetryAfter() time.Time {
	now := c.loginRetryNow()
	c.recoveryMu.Lock()
	defer c.recoveryMu.Unlock()
	if now.Before(c.retryAfterUntil) {
		return c.retryAfterUntil
	}
	return time.Time{}
}

func (c *UpstreamClient) endAuthAttempt() {
	c.recoveryMu.Lock()
	c.authAttemptInFlight = false
	c.recoveryMu.Unlock()
}

func (c *UpstreamClient) resetAuthBackoff() {
	c.recoveryMu.Lock()
	c.authFailures = 0
	c.nextAuthAttemptAt = time.Time{}
	c.recoveryMu.Unlock()
}

func authRetryDelay(failures int) time.Duration {
	return min(recoveryDebounce<<max(0, failures-1), maxAuthRetryDelay)
}

func (c *UpstreamClient) recordAuthFailure(resp *http.Response) {
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		now := c.loginRetryNow()
		c.recoveryMu.Lock()
		c.authFailures = min(c.authFailures+1, maxAuthFailures)
		c.nextAuthAttemptAt = now.Add(authRetryDelay(c.authFailures))
		c.recoveryMu.Unlock()
	case http.StatusTooManyRequests:
		c.recordLoginRetryAfter(resp.Header)
	}
}

func (c *UpstreamClient) recordLoginRetryAfter(header http.Header) {
	now := c.loginRetryNow()
	delay := retryAfterDelay(header, now)
	c.recoveryMu.Lock()
	defer c.recoveryMu.Unlock()
	if delay <= 0 {
		c.authFailures = min(c.authFailures+1, maxAuthFailures)
		delay = authRetryDelay(c.authFailures)
	}
	if until := now.Add(delay); until.After(c.retryAfterUntil) {
		c.retryAfterUntil = until
	}
}

func retryAfterDelay(header http.Header, now time.Time) time.Duration {
	raw := strings.TrimSpace(header.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if strings.Trim(raw, "0123456789") == "" {
		seconds, _ := strconv.ParseUint(raw, 10, 64) // overflow saturates
		return time.Duration(min(seconds, uint64(maxRetryAfter/time.Second))) * time.Second
	}
	target, err := http.ParseTime(raw)
	if err != nil {
		return 0
	}
	if serverTime, err := http.ParseTime(header.Get("Date")); err == nil {
		now = serverTime
	}
	return min(target.Sub(now), maxRetryAfter)
}

func (c *UpstreamClient) inheritAuthRetry(old *UpstreamClient) {
	if old == nil {
		return
	}
	c.nowFn = old.nowFn
	if c.BaseURL != old.BaseURL ||
		c.Config.Username != old.Config.Username ||
		c.Config.Password != old.Config.Password ||
		c.Config.APIKey != old.Config.APIKey ||
		c.Config.SpoofClient != old.Config.SpoofClient ||
		c.Config.ProxyID != old.Config.ProxyID ||
		c.customLoginHeaders() != old.customLoginHeaders() {
		return
	}
	old.recoveryMu.Lock()
	c.authFailures = old.authFailures
	c.nextAuthAttemptAt = old.nextAuthAttemptAt
	c.lastRecovery = old.lastRecovery
	c.retryAfterUntil = old.retryAfterUntil
	old.recoveryMu.Unlock()
}

type loginIdentityBinding struct {
	residentProfileID string
	headers           [5]string
}

func (c *UpstreamClient) customLoginHeaders() loginIdentityBinding {
	cfg := c.Config
	if cfg.SpoofClient == "resident" {
		return loginIdentityBinding{residentProfileID: cfg.ResidentProfileID, headers: c.residentLogin}
	}
	return loginIdentityBinding{headers: [5]string{cfg.CustomUserAgent, cfg.CustomClient, cfg.CustomClientVersion, cfg.CustomDeviceName, cfg.CustomDeviceId}}
}
