package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

type adminHealthTransportFunc struct {
	fn func(*http.Request) (*http.Response, error)
}

func adminHealthTransport(fn func(*http.Request) (*http.Response, error)) http.RoundTripper {
	return &adminHealthTransportFunc{fn: fn}
}

func (f *adminHealthTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f.fn(r)
}

func TestAdminHealthMetricsRecordCompletedChecks(t *testing.T) {
	cfg := Config{Timeouts: TimeoutsConfig{HealthCheck: 1000}}
	upstreamCfg := UpstreamConfig{ID: "srv-1", URL: "https://api.example.test/emby", APIKey: "fixture-api-key"}
	cfg.Upstream = []UpstreamConfig{upstreamCfg}
	c := newUpstreamClient(cfg, upstreamCfg, 0, nil)
	pool := &UpstreamPool{clients: []*UpstreamClient{c}}
	assertSample := func(s upstreamHealthSnapshot, after time.Time) {
		t.Helper()
		if s.latencyMs == nil || *s.latencyMs < 10 {
			t.Fatalf("check latency must include a 10 ms request, got %v", s.latencyMs)
		}
		if s.lastCheckAt == nil || s.lastCheckAt.Before(after) ||
			s.lastCheckAt.After(time.Now()) || s.lastCheckAt.Location() != time.UTC {
			t.Fatalf("check timestamp must be the UTC completion time, got %v", s.lastCheckAt)
		}
	}
	if s := c.healthSnapshot(nil); s.latencyMs != nil || s.lastCheckAt != nil || s.lastError != "" {
		t.Fatal("health sample was published before the first check")
	}

	attempt := 0
	c.httpClient.Transport = adminHealthTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/emby/Users/Me" {
			t.Errorf("unexpected re-login route: %s", r.URL.Path)
		}
		time.Sleep(10 * time.Millisecond)
		attempt++
		if attempt == 1 {
			return nil, errors.New(`dial failed at "https://url-user:url-password@api.example.test/emby?api_key=url-token#url-fragment"`)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"Id":"fixture-user"}`))}, nil
	})

	started := time.Now()
	pool.runHealthCheckCycle(context.Background())
	failed := c.healthSnapshot(nil)
	assertSample(failed, started)
	if failed.online || !strings.Contains(failed.lastError, "dial failed") ||
		strings.Contains(failed.lastError, "url-") || strings.Contains(failed.lastError, "fixture-api-key") {
		t.Fatal("failed check did not publish a redacted error")
	}

	started = time.Now()
	pool.runHealthCheckCycle(context.Background())
	recovered := c.healthSnapshot(nil)
	assertSample(recovered, started)
	if !recovered.online || recovered.lastError != "" || !recovered.lastCheckAt.After(*failed.lastCheckAt) {
		t.Fatal("successful re-login did not replace the failed check")
	}

	c.transport = adminHealthTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/emby/System/Info/Public" || r.URL.RawQuery != "" ||
			r.Header.Get("X-Emby-Token") != "" || r.Header.Get("X-Emby-Authorization") != "" || r.Header.Get("Authorization") != "" {
			t.Error("online health probe must use the public API without credentials")
		}
		if strings.HasPrefix(r.Header.Get("User-Agent"), "Go-http-client") || r.Header.Get("User-Agent") == "" {
			t.Errorf("online health probe must send an explicit non-default User-Agent, got %q", r.Header.Get("User-Agent"))
		}
		time.Sleep(10 * time.Millisecond)
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	})
	started = time.Now()
	pool.runHealthCheckCycle(context.Background())
	unreachable := c.healthSnapshot(nil)
	assertSample(unreachable, started)
	if !unreachable.online || unreachable.lastError != "upstream health check: HTTP 503" {
		t.Fatal("online probe must report failure without changing the upstream's routing state")
	}

	c.transport = adminHealthTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": {"/%invalid?token=relative-fixture-secret"}},
			Body:       http.NoBody,
		}, nil
	})
	pool.runHealthCheckCycle(context.Background())
	malformed := c.healthSnapshot(nil)
	if malformed.lastError != "failed to parse upstream redirect location" {
		t.Fatal("malformed redirect error did not discard the relative Location")
	}

	// Reload preserves the latest diagnostic sample for an unchanged upstream.
	pool.Reload(cfg)
	t.Cleanup(pool.stopHealthChecks)
	reloaded := pool.ClientByID("srv-1").healthSnapshot(nil)
	if reloaded.lastCheckAt == nil || reloaded.latencyMs == nil || reloaded.lastError != malformed.lastError {
		t.Fatalf("Reload dropped health sample: %+v", reloaded)
	}

	// Manual reconnect refreshes healthSample and clears any stale lastError.
	reconnectedClient := pool.ClientByID("srv-1")
	reconnectedClient.httpClient.Transport = adminHealthTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"Id":"fixture-user"}`)),
		}, nil
	})
	pool.ReconnectByID("srv-1")
	afterReconnect := reconnectedClient.healthSnapshot(nil)
	if !afterReconnect.online || afterReconnect.lastError != "" || afterReconnect.lastCheckAt == nil || afterReconnect.latencyMs == nil {
		t.Fatalf("ReconnectByID did not refresh health sample: %+v", afterReconnect)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pool.runHealthCheckCycle(ctx)
	if got := c.healthSnapshot(nil); !got.lastCheckAt.Equal(*malformed.lastCheckAt) {
		t.Fatal("cancelled check replaced the completed sample")
	}
}

func TestAdminHealthMetricsRoutesPreserveExistingFields(t *testing.T) {
	panelWorkspace(t)
	app, handler := newTestApp(t)
	bases := []string{
		"https://stream-user:stream-password@primary.example.test/emby?token=stream-token#stream-fragment",
		"https://secondary.example.test/emby",
		"https://invalid.example.test/%incomplete",
	}
	source := UpstreamConfig{
		ID: "health-source", Name: "Health fixture", URL: "https://api.example.test",
		Username: "fixture-user", Password: "fixture-password", PlaybackMode: "proxy",
		StreamingURL: bases[0], StreamingURLs: bases,
	}
	cfg := app.ConfigStore.Snapshot()
	cfg.Upstream = []UpstreamConfig{source}
	app.ConfigStore.Replace(cfg)
	c := newUpstreamClient(cfg, source, 0, nil)
	c.setOnline("fixture-session-token", "fixture-user")
	c.markStreamBaseAlive(bases[0])
	c.markStreamBaseFailed(bases[1])
	app.Upstream.mu.Lock()
	app.Upstream.clients = []*UpstreamClient{c}
	app.Upstream.mu.Unlock()
	token := loginToken(t, handler, "secret")

	fetch := func(path string, target any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Emby-Token", token)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s returned HTTP %d", path, rr.Code)
		}
		if err := json.Unmarshal(rr.Body.Bytes(), target); err != nil {
			t.Fatal(err)
		}
	}
	var status struct {
		UpstreamCount  int              `json:"upstreamCount"`
		UpstreamOnline int              `json:"upstreamOnline"`
		Upstream       []map[string]any `json:"upstream"`
	}
	var list []map[string]any
	checkedAt := time.Date(2026, time.December, 19, 3, 4, 5, 0, time.UTC)
	for _, checked := range []bool{false, true} {
		if checked {
			c.mu.Lock()
			c.healthSample = upstreamHealthSample{latencyMs: 40, lastCheckAt: checkedAt}
			c.mu.Unlock()
		}
		fetch("/admin/api/status", &status)
		fetch("/admin/api/upstream", &list)
		if status.UpstreamCount != 1 || status.UpstreamOnline != 1 || len(status.Upstream) != 1 || len(list) != 1 {
			t.Fatal("upstream route counts changed")
		}
		for _, item := range []map[string]any{status.Upstream[0], list[0]} {
			for key, value := range map[string]any{"id": source.ID, "index": float64(0), "name": source.Name, "url": source.URL, "online": true, "playbackMode": "proxy", "lastError": ""} {
				if item[key] != value {
					t.Errorf("%s = %v, want %v", key, item[key], value)
				}
			}
			latency, hasLatency := item["latencyMs"]
			timestamp, hasTimestamp := item["lastCheckAt"]
			if !hasLatency || !hasTimestamp {
				t.Fatal("health metrics are missing")
			}
			if checked {
				if latency != float64(40) || timestamp != checkedAt.Format(time.RFC3339) {
					t.Fatalf("incorrect JSON health metrics: latencyMs=%v, lastCheckAt=%v", latency, timestamp)
				}
			} else if latency != nil || timestamp != nil {
				t.Fatal("unavailable health metrics must be JSON null")
			}
		}
	}
	if list[0]["username"] != source.Username || list[0]["password"] != source.Password ||
		list[0]["authType"] != "password" || list[0]["streamingUrl"] != bases[0] ||
		!reflect.DeepEqual(list[0]["streamingUrls"], []any{bases[0], bases[1], bases[2]}) {
		t.Fatal("legacy upstream editor fields changed")
	}
	wantStates := []any{
		map[string]any{"url": "https://primary.example.test/emby", "state": "alive"},
		map[string]any{"url": "https://secondary.example.test/emby", "state": "dead"},
		map[string]any{"url": "", "state": "unknown"},
	}
	if !reflect.DeepEqual(list[0]["streamingUrlStates"], wantStates) {
		t.Fatal("stream state list lost configured order, liveness or URL sanitization")
	}
}
