package backend

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWave43UpstreamActivityPerUpstreamAndReset(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/Users/AuthenticateByName":
			writeJSON(w, 200, map[string]any{"AccessToken": "activity-fixture-token", "User": map[string]any{"Id": "up-user"}})
		case r.URL.Path == "/Sessions/Playing", r.URL.Path == "/Sessions/Playing/Progress":
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/Users/up-user/Items/"):
			writeJSON(w, 200, map[string]any{
				"Id":       "item",
				"UserData": map[string]any{"LastPlayedDate": now.Format(time.RFC3339Nano), "PlaybackPositionTicks": float64(120_000_000)},
			})
		case r.URL.Path == "/Videos/item/stream.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("media"))
		default:
			writeJSON(w, 200, map[string]any{"Id": "item", "Type": "Movie", "Items": []any{}})
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, phase1EDualPlaybackConfig(upstream.URL, upstream.URL), func(app *App, handler http.Handler) {
		app.keepaliveVerify.nowFn = func() time.Time { return now }
		admin := loginToken(t, handler, "secret")
		user := phase1ECreateAuthorizedUser(t, handler, []string{"server-a"})
		item := app.IDStore.GetOrCreateVirtualID("item", "server-a")
		const path = "/admin/api/upstream-activity"
		expect := func(method, route, token string, body any, code int, fields ...string) {
			t.Helper()
			r := doJSONRequest(t, handler, method, route, body, token)
			if r.Code != code {
				t.Errorf("%s %s: got %d, want %d: %s", method, route, r.Code, code, r.Body.String())
			}
			for _, field := range fields {
				if !strings.Contains(r.Body.String(), field) {
					t.Errorf("%s %s omitted %s: %s", method, route, field, r.Body.String())
				}
			}
		}

		expect("GET", path, user, nil, 403)
		expect("GET", path, admin, nil, 200, "\"enabled\":false", "\"status\":\"disabled\"")

		// Enable per-upstream keepalive on server-a via PUT /admin/api/upstream/server-a.
		expect("PUT", "/admin/api/upstream/server-a", admin, map[string]any{
			"keepaliveEnabled": true,
			"keepaliveDays":    20,
		}, 200)
		// Stream, HEAD, subtitles and item detail reads must not record keepalive activity; baseline starts healthy.
		expect("GET", "/Videos/"+item+"/stream.mp4", user, nil, 200)
		expect("HEAD", "/Videos/"+item+"/stream.mp4", user, nil, 200)
		expect("GET", "/Videos/"+item+"/Subtitles/0/Stream.srt", user, nil, 200)
		expect("GET", "/Items/"+item, user, nil, 200)
		expect("GET", path, admin, nil, 200, "\"keepaliveDays\":20", "\"status\":\"healthy\"", "\"lastWatchAt\":null")

		// Verified progress updates lastWatchAt even though global TG push is disabled.
		expect("POST", "/Sessions/Playing/Progress", admin, map[string]any{"ItemId": item, "PositionTicks": int64(120_000_000)}, 204)
		app.keepaliveVerify.wg.Wait()
		expect("GET", path, admin, nil, 200, "\"lastEventKind\":\"verified_progress\"", "\"status\":\"healthy\"")

		// Manual reset works on enabled server and rejects disabled server.
		expect("POST", "/admin/api/upstream/server-b/keepalive-reset", admin, nil, 400)
		expect("POST", "/admin/api/upstream/server-a/keepalive-reset", admin, nil, 200, "\"success\":true")

		// Reject invalid keepaliveDays when enabling.
		expect("PUT", "/admin/api/upstream/server-b", admin, map[string]any{
			"keepaliveEnabled": true,
			"keepaliveDays":    0,
		}, 400)

		// Delete server-a cleans up its activity row.
		expect("DELETE", "/admin/api/upstream/server-a", admin, nil, 200)
		stmt, err := app.IDStore.DB().prepare("SELECT count(*) FROM upstream_watch_activity WHERE server_id = 'server-a'")
		if err != nil {
			t.Fatal(err)
		}
		defer stmt.finalize()
		if row, err := stmt.step(); err != nil || !row || stmt.columnInt64(0) != 0 {
			t.Fatalf("deleted upstream retained a persisted activity row (row=%v, err=%v)", row, err)
		}
	})
}
