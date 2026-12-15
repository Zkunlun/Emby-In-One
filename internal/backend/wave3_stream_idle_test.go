package backend

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestWave3StreamIdleAdminSettings(t *testing.T) {
	withTempApp(t, func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		for _, tc := range []struct{ value, status int }{{-1, 400}, {3600001, 400}, {125, 200}, {0, 200}} {
			rr := doJSONRequest(t, handler, "PUT", "/admin/api/settings",
				map[string]any{"timeouts": map[string]any{"streamIdle": tc.value}}, token)
			if rr.Code != tc.status {
				t.Errorf("streamIdle=%d: status=%d want %d (%s)", tc.value, rr.Code, tc.status, rr.Body.String())
				continue
			}
			if tc.status == 400 {
				if !strings.Contains(rr.Body.String(), "timeouts.streamIdle") {
					t.Error("missing streamIdle validation error")
				}
				continue
			}
			rr = doJSONRequest(t, handler, "GET", "/admin/api/settings", nil, token)
			var settings struct{ Timeouts map[string]int }
			if err := json.Unmarshal(rr.Body.Bytes(), &settings); err != nil {
				t.Fatal(err)
			}
			if value, exists := settings.Timeouts["streamIdle"]; !exists || value != tc.value {
				t.Errorf("settings streamIdle=%d (exists=%v), want %d", value, exists, tc.value)
			}
			raw, err := os.ReadFile("config.yaml")
			if err != nil {
				t.Fatal(err)
			}
			persisted, err := parseConfigYAML(string(raw))
			if err != nil {
				t.Fatal(err)
			}
			if got := renderConfigYAML(persisted); !strings.Contains(got, "  streamIdle:") {
				t.Error("saved YAML omitted streamIdle")
			}
		}
	})
}

func TestWave3StreamIdleLeaseFencing(t *testing.T) {
	for _, tc := range []struct {
		name, rest                                 string
		enabled, stall, seek, replace, wantRelease bool
	}{
		{name: "stalled media", rest: "stream.mp4", enabled: true, stall: true, wantRelease: true},
		{name: "stalled playlist", rest: "main.m3u8", enabled: true, stall: true, wantRelease: true},
		{name: "normal EOF", rest: "stream.mp4", enabled: true},
		{name: "client Range seek", rest: "stream.mp4", enabled: true, stall: true, seek: true},
		{name: "new revision", rest: "stream.mp4", enabled: true, stall: true, replace: true},
		{name: "disabled", rest: "stream.mp4", stall: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{})
			unblock := make(chan struct{})
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/Users/AuthenticateByName":
					_, _ = io.WriteString(w, "{\"AccessToken\":\"fixture-upstream-token\",\"User\":{\"Id\":\"fixture-user\"}}")
				case r.URL.Path == "/Videos/idle-item/"+tc.rest:
					w.Header().Set("Content-Type", "video/mp4")
					if tc.seek {
						if r.Header.Get("Range") == "" {
							t.Error("seek range was dropped")
						}
						w.WriteHeader(http.StatusPartialContent)
					}
					_, _ = io.WriteString(w, "first")
					w.(http.Flusher).Flush()
					close(started)
					if tc.stall {
						select {
						case <-r.Context().Done():
						case <-unblock:
						}
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer up.Close()
			defer close(unblock)
			cfg := playbackLimiterConfig(up.URL)
			if tc.enabled {
				cfg = strings.Replace(cfg, "timeouts:\n", "timeouts:\n  streamIdle: 140\n", 1)
			}
			withTempAppConfig(t, cfg, func(app *App, handler http.Handler) {
				token := createRegularUser(t, handler)
				user := app.Auth.ValidateToken(token)
				server := app.Upstream.Clients()[0].ID
				item := app.IDStore.GetOrCreateVirtualID("idle-item", server)
				const device, session = "idle-device", "idle-session"
				if !app.PlaybackLimiter.Reserve(user.UserID, server, device, item, session).Allowed {
					t.Fatal("failed to set up playback lease")
				}

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				r := httptest.NewRequest("GET", "/Videos/"+item+"/"+tc.rest+"?PlaySessionId="+session, nil).WithContext(ctx)
				r.Header.Set("X-Emby-Token", token)
				r.Header.Set("X-Emby-Device-Id", device)
				if tc.seek {
					r.Header.Set("Range", "bytes=10-")
				}
				rr := httptest.NewRecorder()
				done := make(chan struct{})
				go func() {
					defer close(done)
					handler.ServeHTTP(rr, r)
				}()
				defer func() { cancel(); <-done }()
				select {
				case <-started:
				case <-time.After(2 * time.Second):
					t.Fatal("upstream stream did not start")
				}
				switch {
				case tc.seek:
					cancel()
				case tc.replace:
					if !app.PlaybackLimiter.Reserve(user.UserID, server, device, item, session).Allowed {
						t.Fatal("refresh denied")
					}
				case !tc.enabled:
					select {
					case <-done:
						t.Fatal("idle watchdog ran with streamIdle omitted")
					case <-time.After(280 * time.Millisecond):
					}
					cancel()
				}
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Fatal("stalled stream did not stop")
				}
				want := 1
				if tc.wantRelease {
					want = 0
				}
				if got := app.PlaybackLimiter.CountForServer(server); got != want {
					t.Fatalf("live leases=%d, want %d", got, want)
				}
			})
		})
	}
}
