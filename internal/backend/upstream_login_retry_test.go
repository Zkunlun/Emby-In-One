package backend

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type testRoundTripper func(*http.Request) (*http.Response, error)

func (f testRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func newLoginRetryFixture(t *testing.T, status *int, header http.Header) (*UpstreamPool, *UpstreamClient, *int) {
	t.Helper()
	var calls int
	transport := testRoundTripper(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: *status, Status: http.StatusText(*status),
			Header: header.Clone(), Body: io.NopCloser(strings.NewReader(`{"Id":"fixture-user","AccessToken":"fixture-token","User":{"Id":"fixture-user"}}`)),
		}, nil
	})
	cfg := UpstreamConfig{ID: "retry-fixture", URL: "http://127.0.0.1", SpoofClient: "passthrough", APIKey: "fixture-api-key"}
	client := &UpstreamClient{
		ID: cfg.ID, BaseURL: cfg.URL, Config: cfg,
		httpClient: &http.Client{Transport: transport},
		timeouts:   TimeoutsConfig{Login: 1000, HealthCheck: 1000, API: 1000},
	}
	pool := &UpstreamPool{clients: []*UpstreamClient{client}, identity: NewClientIdentityService()}
	return pool, client, &calls
}

func TestUpstreamLoginRetryDefersAutomaticCallers(t *testing.T) {
	ctx := context.Background()
	status := http.StatusUnauthorized
	pool, client, calls := newLoginRetryFixture(t, &status, nil)
	client.Login(ctx, nil, pool.identity)
	if *calls != 1 || client.IsOnline() || !strings.Contains(client.LastError, "Unauthorized") {
		t.Fatal("initial API key validation did not record the auth failure")
	}
	_, observation := client.observedAuthSnapshot()
	pool.handleUpstreamAuthError(client, observation)
	pool.runHealthCheckCycle(ctx)
	pool.retryOfflinePassthrough("", nil)
	pool.LoginAll()
	if *calls != 1 {
		t.Errorf("automatic callers sent %d requests during auth backoff, want 1 total", *calls)
	}
	status = http.StatusOK
	if got := pool.ReconnectByID(client.ID); got != client || !got.IsOnline() || *calls != 2 {
		t.Error("manual reconnect could not bypass auth backoff")
	}
}

func TestUpstreamLoginRetryAfterIgnoresOrdinaryTraffic(t *testing.T) {
	status := http.StatusTooManyRequests
	header := http.Header{"Retry-After": {"120"}}
	pool, client, calls := newLoginRetryFixture(t, &status, header)
	client.Config.SpoofClient = "none"
	client.setOnline("fixture-valid-token", "fixture-user")
	resp, err := client.doRequest(context.Background(), nil, http.MethodGet, "/System/Info", nil, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	status = http.StatusOK
	if pool.Reconnect(0) != client || *calls != 2 || !client.IsOnline() {
		t.Error("normal traffic Retry-After deferred reconnect")
	}
}

func TestUpstreamLoginRetryAfterReportedByAdminReconnect(t *testing.T) {
	status := http.StatusTooManyRequests
	pool, client, calls := newLoginRetryFixture(t, &status, http.Header{"Retry-After": {"120"}})
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	client.nowFn = func() time.Time { return now }
	app := &App{ConfigStore: &ConfigStore{config: &Config{Upstream: []UpstreamConfig{client.Config}}}, Upstream: pool}
	for attempt := 0; attempt < 2; attempt++ {
		req := httptest.NewRequest(http.MethodPost, "/admin/api/upstream/"+client.ID+"/reconnect", nil)
		req.SetPathValue("id", client.ID)
		res := httptest.NewRecorder()
		app.handleAdminUpstreamReconnect(res, req)
		want := now.Add(2 * time.Minute).Format(http.TimeFormat)
		if res.Code != http.StatusTooManyRequests || res.Header().Get("Retry-After") != want || *calls != 1 {
			t.Fatalf("attempt %d: status=%d, Retry-After=%q, auth requests=%d", attempt+1, res.Code, res.Header().Get("Retry-After"), *calls)
		}
	}
}

func TestUpstreamLoginRetryKeepsSessionDuringAndAfterRefresh(t *testing.T) {
	status := http.StatusOK
	pool, client, calls := newLoginRetryFixture(t, &status, nil)
	client.setOnline("fixture-token", "fixture-user")
	_, observation := client.observedAuthSnapshot()
	if !client.beginAuthAttempt(client.loginRetryNow()) {
		t.Fatal("failed to reserve login for refresh")
	}
	pool.handleUpstreamAuthError(client, observation)
	if !client.IsOnline() || *calls != 0 {
		t.Fatal("recovery disturbed a login already in progress")
	}
	client.runAuthAttempt(context.Background(), nil, pool.identity, nil)
	client.endAuthAttempt()
	pool.handleUpstreamAuthError(client, observation)
	if !client.IsOnline() || *calls != 1 {
		t.Fatal("an older observation disturbed the refreshed login")
	}
}

func TestUpstreamLoginRetryClockBackoff(t *testing.T) {
	ctx := context.Background()
	status := http.StatusUnauthorized
	pool, client, calls := newLoginRetryFixture(t, &status, nil)
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	client.nowFn = func() time.Time { return now }
	client.setOnline("fixture-token", "fixture-user")

	_, observation := client.observedAuthSnapshot()
	pool.handleUpstreamAuthError(client, observation)
	if *calls != 1 || client.IsOnline() {
		t.Fatal("an auth error did not take the client offline and attempt recovery")
	}
	status = http.StatusForbidden
	for i, delay := range []time.Duration{30, 60, 120, 240, 480, 900, 900} {
		want := i + 1
		now = now.Add(delay*time.Second - time.Nanosecond)
		_, observation := client.observedAuthSnapshot()
		pool.handleUpstreamAuthError(client, observation)
		pool.runHealthCheckCycle(ctx)
		pool.retryOfflinePassthrough("", nil)
		if *calls != want {
			t.Fatalf("attempt %d ran before the %ds deadline", want+1, delay)
		}
		now = now.Add(time.Nanosecond)
		if i%2 == 0 {
			pool.runHealthCheckCycle(ctx)
		} else {
			pool.retryOfflinePassthrough("", nil)
		}
		if *calls != want+1 || !strings.Contains(client.LastError, "Forbidden") {
			t.Fatalf("attempt %d did not run at the %ds deadline", want+1, delay)
		}
	}
	status = http.StatusOK
	pool.Reconnect(0)
	if !client.IsOnline() || client.authFailures != 0 || !client.nextAuthAttemptAt.IsZero() {
		t.Fatal("successful forced reconnect did not reset auth backoff")
	}
}

func TestUpstreamLoginRetryAfterClock(t *testing.T) {
	local := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	server := local.Add(2 * time.Hour)
	for _, tc := range []struct {
		name, retryAfter string
		want             time.Duration
	}{
		{"delta seconds", "120", 2 * time.Minute},
		{"server date clock skew", server.Add(45 * time.Second).Format(http.TimeFormat), 45 * time.Second},
		{"date capped", server.Add(2 * time.Hour).Format(http.TimeFormat), time.Hour},
		{"seconds capped", "9999999999999999999999999", time.Hour},
		{"absent", "", 30 * time.Second},
		{"invalid", "unknown", 30 * time.Second},
		{"zero", "0", 30 * time.Second},
		{"past date", server.Add(-time.Second).Format(http.TimeFormat), 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := http.StatusTooManyRequests
			headers := http.Header{"Date": {server.Format(http.TimeFormat)}, "Retry-After": {tc.retryAfter}}
			pool, client, calls := newLoginRetryFixture(t, &status, headers)
			client.Config.APIKey = "" // Exercise password login as well as API-key validation.
			client.Config.SpoofClient = "none"
			now := local
			client.nowFn = func() time.Time { return now }
			client.Login(context.Background(), nil, pool.identity)
			status = http.StatusOK
			now = local.Add(tc.want - time.Nanosecond)
			pool.ReconnectByID(client.ID)
			if *calls != 1 || client.IsOnline() {
				t.Fatal("manual reconnect ignored the active rate-limit deadline")
			}
			now = local.Add(tc.want)
			pool.ReconnectByID(client.ID)
			if *calls != 2 || !client.IsOnline() {
				t.Fatal("manual reconnect did not resume at the rate-limit deadline")
			}
		})
	}
}

func TestUpstreamLoginRetryReloadCarriesMatchingState(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name                        string
		edit                        func(*UpstreamConfig)
		keepBackoff, keepRetryAfter bool
	}{
		{"unchanged", func(*UpstreamConfig) {}, true, true},
		{"password changed", func(cfg *UpstreamConfig) { cfg.Password = "different-fixture-password" }, false, false},
		{"spoof changed", func(cfg *UpstreamConfig) { cfg.SpoofClient = "custom" }, false, false},
		{"custom headers changed", func(cfg *UpstreamConfig) { cfg.CustomUserAgent = "new-fixture-UA" }, false, false},
		{"proxy changed", func(cfg *UpstreamConfig) { cfg.ProxyID = "replacement" }, false, false},
		{"new upstream ID at same base", func(cfg *UpstreamConfig) { cfg.ID = "replacement" }, false, false},
		{"new base", func(cfg *UpstreamConfig) { cfg.URL = "http://127.0.0.2" }, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := http.StatusForbidden
			headers := http.Header{}
			pool, client, _ := newLoginRetryFixture(t, &status, headers)
			client.nowFn = func() time.Time { return now }
			client.Login(context.Background(), nil, pool.identity)
			headers.Set("Retry-After", "300")
			client.recordAuthFailure(&http.Response{StatusCode: http.StatusTooManyRequests, Header: headers})
			cfg := client.Config
			tc.edit(&cfg)
			pool.Reload(Config{Upstream: []UpstreamConfig{cfg}})
			reloaded := pool.GetClient(0)
			hasBackoff := reloaded.authFailures == 1 && reloaded.nextAuthAttemptAt.Equal(now.Add(30*time.Second))
			hasRetryAfter := reloaded.retryAfterUntil.Equal(now.Add(5 * time.Minute))
			if hasBackoff != tc.keepBackoff || hasRetryAfter != tc.keepRetryAfter {
				t.Errorf("reload carried auth backoff=%v, Retry-After=%v", hasBackoff, hasRetryAfter)
			}
		})
	}
}
