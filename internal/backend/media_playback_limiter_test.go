package backend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// playbackLimiterConfig gives the upstream one regular-user authorization slot.
// Playback-device leases are independent from maxConcurrent; these tests authenticate
// as the one authorized regular account.
func playbackLimiterConfig(url string) string {
	return `server:
  port: 8096
  name: "Test"
  id: "svr"
admin:
  username: "admin"
  password: "secret"
playback:
  mode: "proxy"
timeouts:
  api: 30000
  global: 15000
  login: 10000
  healthCheck: 10000
  healthInterval: 60000
proxies: []
upstream:
  - name: "A"
    url: ` + strconv.Quote(url) + `
    username: "u1"
    password: "p1"
    maxConcurrent: 1
`
}

// A PlaybackInfo request reserves a local playback lease before any upstream request.
// If every upstream attempt fails, that newly-created provisional lease must not be
// stranded for the three-minute heartbeat timeout.
func TestPlaybackInfoFailureReleasesPlaybackLease(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		default:
			// Every item request fails, so base stays nil and the handler answers 502.
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, playbackLimiterConfig(upstream.URL), func(app *App, handler http.Handler) {
		userToken := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverID)

		rr := doAuthJSON(t, handler, http.MethodGet, "/Items/"+virtualItem+"/PlaybackInfo", nil, userToken)
		if rr.Code != http.StatusBadGateway {
			t.Fatalf("playback info status = %d, want 502 (body=%s)", rr.Code, rr.Body.String())
		}
		if got := app.PlaybackLimiter.CountForServer(serverID); got != 0 {
			t.Fatalf("playback lease leaked: CountForServer = %d, want 0 after a failed PlaybackInfo", got)
		}

		// A retry must behave identically rather than accumulating provisional leases.
		rr = doAuthJSON(t, handler, http.MethodGet, "/Items/"+virtualItem+"/PlaybackInfo", nil, userToken)
		if rr.Code != http.StatusBadGateway {
			t.Fatalf("retry status = %d, want 502", rr.Code)
		}
		if got := app.PlaybackLimiter.CountForServer(serverID); got != 0 {
			t.Fatalf("playback lease leaked on retry: CountForServer = %d, want 0", got)
		}
	})
}

// The success path must keep the playback lease until lifecycle events release it.
func TestPlaybackInfoSuccessKeepsPlaybackLease(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Items/item-a/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources":  []map[string]any{{"Id": "ms-1", "Container": "mp4"}},
				"PlaySessionId": "play-1",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, playbackLimiterConfig(upstream.URL), func(app *App, handler http.Handler) {
		userToken := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		virtualItem := app.IDStore.GetOrCreateVirtualID("item-a", serverID)

		rr := doAuthJSON(t, handler, http.MethodGet, "/Items/"+virtualItem+"/PlaybackInfo", nil, userToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("playback info status = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
		}
		if got := app.PlaybackLimiter.CountForServer(serverID); got != 1 {
			t.Fatalf("CountForServer = %d, want 1 while a stream is active", got)
		}
	})
}

func TestStreamFailureReleasesMatchingPlaybackLease(t *testing.T) {
	const device, upstreamSession = "stream-device", "upstream-session"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case "/Items/item-a/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources":  []map[string]any{{"Id": "ms-1", "Container": "mp4"}},
				"PlaySessionId": upstreamSession,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, playbackLimiterConfig(upstream.URL), func(app *App, handler http.Handler) {
		userToken := createRegularUser(t, handler)
		userID := app.Auth.ValidateToken(userToken).UserID
		client := app.Upstream.GetClient(0)
		itemID := app.IDStore.GetOrCreateVirtualID("item-a", client.ID)
		for _, tc := range []struct {
			name, method, rest string
			status, wantLeases int
			wantCode           int
			refreshLease       bool
			canceled           bool
		}{
			{"unauthorized", http.MethodGet, "stream.mp4", http.StatusUnauthorized, 0, http.StatusUnauthorized, false, false},
			{"range not satisfiable", http.MethodGet, "stream.mp4", http.StatusRequestedRangeNotSatisfiable, 1, http.StatusRequestedRangeNotSatisfiable, false, false},
			{"complete", http.MethodGet, "stream.mp4", http.StatusOK, 1, http.StatusOK, false, false},
			{"partial", http.MethodGet, "stream.mp4", http.StatusPartialContent, 1, http.StatusPartialContent, false, false},
			{"new revision", http.MethodGet, "stream.mp4", http.StatusUnauthorized, 1, http.StatusUnauthorized, true, false},
			{"head", http.MethodHead, "stream.mp4", http.StatusUnauthorized, 1, http.StatusUnauthorized, false, false},
			{"subtitle", http.MethodGet, "Subtitles/0/Stream.srt", http.StatusUnauthorized, 1, http.StatusUnauthorized, false, false},
			{"context canceled", http.MethodGet, "stream.mp4", 0, 1, http.StatusOK, false, true},
			{"transport failure", http.MethodGet, "stream.mp4", http.StatusBadGateway, 0, http.StatusBadGateway, false, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				info := httptest.NewRequest(http.MethodGet, "/Items/"+itemID+"/PlaybackInfo", nil)
				info.Header.Set("X-Emby-Token", userToken)
				info.Header.Set("X-Emby-Device-Id", device)
				rr := httptest.NewRecorder()
				handler.ServeHTTP(rr, info)
				if rr.Code != http.StatusOK {
					t.Fatalf("PlaybackInfo status = %d, body=%s", rr.Code, rr.Body.String())
				}
				var playback struct{ PlaySessionId string }
				if err := json.Unmarshal(rr.Body.Bytes(), &playback); err != nil {
					t.Fatal(err)
				}
				if playback.PlaySessionId == "" || playback.PlaySessionId == upstreamSession ||
					app.PlaybackLimiter.PlaybackRevision(userID, client.ID, device, itemID, upstreamSession) == 0 {
					t.Fatal("PlaybackInfo did not return a virtual session and commit the upstream session to the lease")
				}

				calls := 0
				transport := phase7BRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					if req.URL.Query().Get("PlaySessionId") != upstreamSession {
						t.Error("stream request lost its translated PlaySessionId")
					}
					if tc.refreshLease && !app.PlaybackLimiter.Reserve(userID, client.ID, device, itemID, upstreamSession).Allowed {
						t.Fatal("could not refresh the lease while the stream was in flight")
					}
					if tc.canceled {
						return nil, context.Canceled
					}
					if tc.status == http.StatusBadGateway {
						return nil, errors.New("fixture transport failure")
					}
					return &http.Response{Request: req, StatusCode: tc.status, Body: http.NoBody}, nil
				})
				client.streamHTTPClient = newStreamHTTPClient(transport, true)
				stream := httptest.NewRequest(tc.method, "/Videos/"+itemID+"/"+tc.rest+"?PlaySessionId="+playback.PlaySessionId, nil)
				stream.Header = info.Header.Clone()
				rr = httptest.NewRecorder()
				handler.ServeHTTP(rr, stream)
				if rr.Code != tc.wantCode || calls != 1 {
					t.Fatalf("stream status = %d after %d upstream calls, want %d after one call", rr.Code, calls, tc.wantCode)
				}
				if got := app.PlaybackLimiter.CountForServer(client.ID); got != tc.wantLeases {
					t.Fatalf("live leases = %d, want %d", got, tc.wantLeases)
				}
			})
		}
	})
}
