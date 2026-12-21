package backend

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHasVerifiedUpstreamWatch(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	fresh := now.Add(-1 * time.Minute).Format(time.RFC3339Nano)
	stale := now.Add(-24 * time.Hour).Format(time.RFC3339Nano)

	cases := []struct {
		name           string
		raw            any
		reportedTicks  int64
		reportedPlayed bool
		prevWatchMs    int64
		want           bool
	}{
		{"fresh LastPlayedDate", map[string]any{"UserData": map[string]any{"LastPlayedDate": fresh}}, 100, false, 0, true},
		{"stale LastPlayedDate rejected even with ticks", map[string]any{"UserData": map[string]any{"LastPlayedDate": stale, "PlaybackPositionTicks": float64(500)}}, 500, false, 0, false},
		{"no LastPlayedDate first matching ticks rejected without prior obs", map[string]any{"UserData": map[string]any{"PlaybackPositionTicks": float64(50_000_000)}}, 60_000_000, false, 0, false},
		{"no LastPlayedDate mismatched ticks", map[string]any{"UserData": map[string]any{"PlaybackPositionTicks": float64(50_000_000)}}, 500_000_000, false, 0, false},
		{"no LastPlayedDate first played flag rejected without prior obs", map[string]any{"UserData": map[string]any{"Played": true}}, 0, true, 0, false},
		{"empty UserData", map[string]any{"UserData": map[string]any{}}, 50_000_000, false, 0, false},
		{"missing UserData", map[string]any{"Id": "x"}, 50_000_000, false, 0, false},
	}
	if got := hasVerifiedUpstreamWatch(map[string]any{"UserData": map[string]any{"LastPlayedDate": fresh}}, 100, false, now, now.Add(-30*time.Second).UnixMilli()); got {
		t.Errorf("LastPlayedDate older than prevLastWatchMs must be rejected even if within clock-skew window")
	}
	// First check without LastPlayedDate establishes observation without confirming;
	// subsequent tick advance and Played false->true confirm; unchanged ticks reject.
	ok1, _, obs1 := verifyUpstreamWatchObservation(map[string]any{"UserData": map[string]any{"PlaybackPositionTicks": float64(50_000_000), "Played": false}}, 50_000_000, false, now, 0, keepaliveItemObservation{})
	if ok1 || !obs1.seen {
		t.Fatalf("first no-LastPlayedDate check must record observation without confirming: ok=%v obs=%+v", ok1, obs1)
	}
	if okUnchanged, _, _ := verifyUpstreamWatchObservation(map[string]any{"UserData": map[string]any{"PlaybackPositionTicks": float64(50_000_000), "Played": false}}, 50_000_000, false, now.Add(time.Minute), 0, obs1); okUnchanged {
		t.Errorf("unchanged ticks without LastPlayedDate must be rejected")
	}
	if okAdv, _, _ := verifyUpstreamWatchObservation(map[string]any{"UserData": map[string]any{"PlaybackPositionTicks": float64(90_000_000), "Played": false}}, 90_000_000, false, now.Add(time.Minute), 0, obs1); !okAdv {
		t.Errorf("advanced matching ticks without LastPlayedDate should verify")
	}
	if okPlayed, _, _ := verifyUpstreamWatchObservation(map[string]any{"UserData": map[string]any{"PlaybackPositionTicks": float64(50_000_000), "Played": true}}, 0, true, now.Add(time.Minute), 0, obs1); !okPlayed {
		t.Errorf("Played false->true transition without LastPlayedDate should verify")
	}
	if okBackward, _, _ := verifyUpstreamWatchObservation(map[string]any{"UserData": map[string]any{"PlaybackPositionTicks": float64(30_000_000), "Played": false}}, 30_000_000, false, now.Add(time.Minute), 0, obs1); okBackward {
		t.Errorf("backward ticks (50s->30s) without LastPlayedDate must be rejected")
	}
	_, _, obsNoPlayed := verifyUpstreamWatchObservation(map[string]any{"UserData": map[string]any{"PlaybackPositionTicks": float64(50_000_000)}}, 50_000_000, false, now, 0, keepaliveItemObservation{})
	if okMissingPlayed, _, _ := verifyUpstreamWatchObservation(map[string]any{"UserData": map[string]any{"PlaybackPositionTicks": float64(50_000_000), "Played": true}}, 0, true, now.Add(time.Minute), 0, obsNoPlayed); okMissingPlayed {
		t.Errorf("Played=true after omitted prior Played field must be rejected")
	}
	for _, tc := range cases {
		if got := hasVerifiedUpstreamWatch(tc.raw, tc.reportedTicks, tc.reportedPlayed, now, tc.prevWatchMs); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestKeepaliveVerifyReadsUpstreamBypassingLocalWatchStore(t *testing.T) {
	var mu sync.Mutex
	upstreamUserData := map[string]any{}
	verifyHits := 0
	upstreamStatus := http.StatusOK
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users/AuthenticateByName":
			writeJSON(w, 200, map[string]any{"AccessToken": "tok-verify", "User": map[string]any{"Id": "up-user"}})
		case r.URL.Path == "/Sessions/Playing", r.URL.Path == "/Sessions/Playing/Progress", r.URL.Path == "/Sessions/Playing/Stopped", strings.Contains(r.URL.Path, "/PlayingItems/"):
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/Users/up-user/Items/"):
			mu.Lock()
			verifyHits++
			status := upstreamStatus
			ud := upstreamUserData
			mu.Unlock()
			if status != http.StatusOK {
				w.WriteHeader(status)
				return
			}
			writeJSON(w, 200, map[string]any{"Id": "item-1", "UserData": ud})
		case r.URL.Path == "/Videos/item-1/stream.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("media"))
		default:
			writeJSON(w, 200, map[string]any{"Id": "item-1", "Type": "Movie"})
		}
	}))
	defer upstream.Close()

	cfg := phase1EDualPlaybackConfig(upstream.URL, upstream.URL)
	withTempAppConfig(t, cfg, func(app *App, handler http.Handler) {
		app.keepaliveVerify.nowFn = func() time.Time { return now }
		app.keepaliveVerify.stoppedDelay = -1
		admin := loginToken(t, handler, "secret")
		user := phase1ECreateAuthorizedUser(t, handler, []string{"server-a"})
		item := app.IDStore.GetOrCreateVirtualID("item-1", "server-a")

		// Enable keepalive on server-a only (server-b stays disabled).
		next := app.ConfigStore.Snapshot()
		next.Upstream[0].KeepaliveEnabled = true
		next.Upstream[0].KeepaliveDays = 20
		if err := app.commitConfigSettingsOnly(next); err != nil {
			t.Fatal(err)
		}

		// Local WatchStore has progress, but upstream does NOT.
		if err := app.WatchStore.UpdatePosition("admin", item, 900_000_000, 1_800_000_000); err != nil {
			t.Fatal(err)
		}

		// Stream and Playing must NOT trigger verification.
		_ = doJSONRequest(t, handler, "GET", "/Videos/"+item+"/stream.mp4", nil, user)
		_ = doJSONRequest(t, handler, "POST", "/Sessions/Playing", map[string]any{"ItemId": item}, admin)
		app.keepaliveVerify.wg.Wait()
		if app.ActivityStore.get("server-a").lastWatchAt != 0 || verifyHits != 0 {
			t.Fatalf("stream/playing must not trigger verification (hits=%d, last=%d)", verifyHits, app.ActivityStore.get("server-a").lastWatchAt)
		}

		// Progress when upstream returns empty UserData -> NOT confirmed.
		r := doJSONRequest(t, handler, "POST", "/Sessions/Playing/Progress", map[string]any{"ItemId": item, "PositionTicks": int64(900_000_000)}, admin)
		if r.Code != http.StatusNoContent {
			t.Fatalf("progress status = %d", r.Code)
		}
		app.keepaliveVerify.wg.Wait()
		if app.ActivityStore.get("server-a").lastWatchAt != 0 {
			t.Fatalf("empty upstream UserData must not confirm keepalive")
		}

		// Upstream returns HTTP 500 -> NOT confirmed (advance past 5m attempt throttle first).
		now = now.Add(6 * time.Minute)
		mu.Lock()
		upstreamStatus = http.StatusInternalServerError
		hitsAfterEmpty := verifyHits
		mu.Unlock()
		_ = doJSONRequest(t, handler, "POST", "/Sessions/Playing/Progress", map[string]any{"ItemId": item, "PositionTicks": int64(900_000_000)}, admin)
		app.keepaliveVerify.wg.Wait()
		if app.ActivityStore.get("server-a").lastWatchAt != 0 {
			t.Fatalf("upstream 500 must not confirm keepalive")
		}
		// Another Progress immediately after the failed 500 must be throttled (B2 fix).
		_ = doJSONRequest(t, handler, "POST", "/Sessions/Playing/Progress", map[string]any{"ItemId": item, "PositionTicks": int64(910_000_000)}, admin)
		app.keepaliveVerify.wg.Wait()
		if verifyHits != hitsAfterEmpty+1 {
			t.Fatalf("failed verify must still throttle subsequent Progress GETs (before=%d, after=%d)", hitsAfterEmpty, verifyHits)
		}

		// Advance past 5m throttle: upstream returns fresh LastPlayedDate -> CONFIRMED!
		now = now.Add(6 * time.Minute)
		mu.Lock()
		upstreamStatus = http.StatusOK
		upstreamUserData = map[string]any{"LastPlayedDate": now.Format(time.RFC3339Nano), "PlaybackPositionTicks": float64(900_000_000)}
		hitsBefore := verifyHits
		mu.Unlock()
		_ = doJSONRequest(t, handler, "POST", "/Sessions/Playing/Progress", map[string]any{"ItemId": item, "PositionTicks": int64(900_000_000)}, admin)
		app.keepaliveVerify.wg.Wait()
		row := app.ActivityStore.get("server-a")
		if row.lastWatchAt != now.UnixMilli() || row.lastEventKind != "verified_progress" {
			t.Fatalf("expected verified progress, got %+v", row)
		}

		// Within 5-minute throttle window -> skip duplicate upstream GET.
		_ = doJSONRequest(t, handler, "POST", "/Sessions/Playing/Progress", map[string]any{"ItemId": item, "PositionTicks": int64(950_000_000)}, admin)
		app.keepaliveVerify.wg.Wait()
		if verifyHits != hitsBefore+1 {
			t.Fatalf("expected throttle to skip second verify GET (before=%d, after=%d)", hitsBefore, verifyHits)
		}

		// After 6 minutes, Stopped with Played=true -> CONFIRMED as verified_stopped!
		now = now.Add(6 * time.Minute)
		mu.Lock()
		upstreamUserData = map[string]any{"LastPlayedDate": now.Format(time.RFC3339Nano), "Played": true}
		mu.Unlock()
		_ = doJSONRequest(t, handler, "POST", "/Sessions/Playing/Stopped", map[string]any{"ItemId": item, "Played": true}, admin)
		app.keepaliveVerify.wg.Wait()
		if row := app.ActivityStore.get("server-a"); row.lastEventKind != "verified_stopped" || row.lastWatchAt != now.UnixMilli() {
			t.Fatalf("expected verified_stopped, got %+v", row)
		}

		// After 6 more minutes, legacy compatibility stop route POST /Users/{uid}/PlayingItems/{id}/Delete verifies.
		now = now.Add(6 * time.Minute)
		mu.Lock()
		upstreamUserData = map[string]any{"LastPlayedDate": now.Format(time.RFC3339Nano), "PlaybackPositionTicks": float64(990_000_000)}
		mu.Unlock()
		legacyStop := doJSONRequest(t, handler, "POST", "/Users/admin/PlayingItems/"+item+"/Delete?PositionTicks=990000000", nil, admin)
		if legacyStop.Code != http.StatusNoContent {
			t.Fatalf("legacy compat stop status = %d: %s", legacyStop.Code, legacyStop.Body.String())
		}
		app.keepaliveVerify.wg.Wait()
		if row := app.ActivityStore.get("server-a"); row.lastEventKind != "verified_stopped" || row.lastWatchAt != now.UnixMilli() {
			t.Fatalf("legacy compat stop did not verify: %+v", row)
		}
	})
}
