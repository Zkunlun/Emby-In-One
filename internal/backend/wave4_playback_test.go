package backend

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestWave42ActivePlaybackIsAdminOnlyAndUsesVirtualSessions(t *testing.T) {
	upstream := phase1ELifecycleUpstream(t, "fixture-upstream-secret", "fixture-upstream-user")
	defer upstream.Close()
	withTempAppConfig(t, phase1EDualPlaybackConfig(upstream.URL, upstream.URL), func(app *App, handler http.Handler) {
		admin := loginToken(t, handler, "secret")
		user := phase1ECreateAuthorizedUser(t, handler, []string{"server-a"})
		uid := app.Auth.ValidateToken(user).UserID
		item := app.IDStore.GetOrCreateVirtualID("item-a", "server-a")
		session := app.IDStore.GetOrCreateVirtualID("fixture-upstream-session", "server-a")
		app.PlaybackLimiter.Reserve(uid, "server-a", "fixture-device", item, "fixture-upstream-session")
		app.PlaybackLimiter.Reserve(uid, "server-b", "fixture-device", item, "fixture-unmapped-session")
		if err := app.WatchStore.UpsertMetadata(&WatchProgress{ProxyUserID: uid, VirtualItemID: item, ServerID: "server-a", OriginalItemID: "item-a", ItemType: "Movie", Name: "Fixture title"}); err != nil {
			t.Fatal(err)
		}
		const path = "/admin/api/playback/active"
		for _, tc := range []struct {
			token string
			code  int
		}{{"", 401}, {user, 403}} {
			if r := doJSONRequest(t, handler, http.MethodGet, path, nil, tc.token); r.Code != tc.code {
				t.Errorf("playback access got %d, want %d", r.Code, tc.code)
			}
		}
		mappings := app.IDStore.Stats().MappingCount
		r := doJSONRequest(t, handler, http.MethodGet, path, nil, admin)
		if r.Code != 200 || r.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("active playback: %d %v %s", r.Code, r.Header(), r.Body.String())
		}
		body := r.Body.String()
		for _, want := range []string{session, item, "alice", "fixture-device", "Fixture title", "\"itemType\":\"Movie\"", "\"count\":2", "\"timeoutSeconds\":180", "\"adminExempt\":true", "\"playSessionId\":\"\""} {
			if !strings.Contains(body, want) {
				t.Errorf("active playback omitted %q", want)
			}
		}
		for _, secret := range []string{user, admin, upstream.URL, "fixture-upstream-secret", "fixture-upstream-user", "fixture-upstream-session", "fixture-unmapped-session", "\"proxyToken\"", "\"accessToken\"", "\"apiKey\"", "\"password\"", "\"url\"", "\"baseUrl\"", "\"streamingUrl\"", "\"upstreamUserId\""} {
			if strings.Contains(body, secret) {
				t.Error("active playback exposed a private field or value")
			}
		}
		if app.IDStore.Stats().MappingCount != mappings {
			t.Error("active playback wrote an ID mapping")
		}
	})
}

func TestWave42PlaybackSnapshotPreservesExpiryProof(t *testing.T) {
	limiter := NewPlaybackLimiter()
	limiter.Reserve("ended", "source", "device", "item", "session")
	limiter.Reserve("live", "source", "device", "item", "")
	limiter.mu.Lock()
	limiter.streams[streamKey{UserID: "ended", ServerID: "source"}].LastHeartbeat = time.Now().Add(-playbackHeartbeatTimeout)
	limiter.mu.Unlock()
	limiter.NoteClientMeta("live", "source", "device", "Fixture client", "Fixture device")
	limiter.NoteClientMeta("live", "source", "other", "Wrong client", "Wrong device")
	snapshot := limiter.Snapshot()
	if len(snapshot) != 1 || snapshot[0].Client != "Fixture client" || snapshot[0].DeviceName != "Fixture device" ||
		snapshot[0].StartedAt.IsZero() || snapshot[0].ExpiresAt.Sub(snapshot[0].LastSeenAt) != playbackHeartbeatTimeout {
		t.Fatalf("incorrect live lease: %+v", snapshot)
	}
	expired := limiter.takeExpired()
	if len(expired) != 1 || expired[0].Entry.PlaySessionID != "session" {
		t.Fatal("reading the active snapshot lost expiry proof")
	}
}
