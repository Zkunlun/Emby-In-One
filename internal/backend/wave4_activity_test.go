package backend

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestWave43ActivityWriteThrottleBoundary(t *testing.T) {
	db, err := openSQLite(filepath.Join(t.TempDir(), "activity.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer closeSQLite(db)
	store, err := newUpstreamActivityStore(db)
	if err != nil {
		t.Fatal(err)
	}
	const start = int64(1_000_000)
	for _, event := range []struct {
		server, kind string
		at           int64
	}{{"a", "playing", start}, {"a", "progress", start + 59_999}, {"b", "stream", start + 59_999}} {
		if err := store.RecordPassiveWatch(event.server, event.kind, event.at); err != nil {
			t.Fatal(err)
		}
	}
	if got := store.snapshot()["a"].lastWatchAt; got != start+59_999 {
		t.Fatalf("latest in-memory activity = %d", got)
	}
	reopened, err := newUpstreamActivityStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if rows := reopened.snapshot(); rows["a"].lastWatchAt != start || rows["b"].lastWatchAt != start+59_999 {
		t.Fatalf("unexpected persisted rows inside the throttle interval: %+v", rows)
	}
	if err := store.RecordPassiveWatch("a", "stream", start+60_000); err != nil {
		t.Fatal(err)
	}
	reopened, err = newUpstreamActivityStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if row := reopened.snapshot()["a"]; row.lastWatchAt != start+60_000 || row.lastEventKind != "stream" {
		t.Fatalf("unexpected persisted row at the throttle boundary: %+v", row)
	}
}

func TestWave43UpstreamActivityIsPassiveAndDefaultOff(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			writeJSON(w, 200, map[string]any{"AccessToken": "activity-fixture-token", "User": map[string]any{"Id": "up-user"}})
		case "/Sessions/Playing", "/Sessions/Playing/Progress":
			w.WriteHeader(http.StatusNoContent)
		case "/Videos/item/stream.mp4", "/Videos/item/Subtitles/0/Stream.srt":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("media"))
		default:
			writeJSON(w, 200, map[string]any{"Id": "item", "Type": "Movie", "Items": []any{}})
		}
	}))
	defer upstream.Close()
	withTempAppConfig(t, phase1EDualPlaybackConfig(upstream.URL, upstream.URL), func(app *App, handler http.Handler) {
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
		expect("GET", path, admin, nil, 200, "\"enabled\":false", "\"thresholdDays\":7", "\"status\":\"disabled\"")
		expect("GET", "/Videos/"+item+"/stream.mp4", user, nil, 200)
		expect("GET", path, admin, nil, 200, "\"lastWatchAt\":null")
		expect("PUT", path+"/settings", admin, map[string]any{"thresholdDays": 366}, 400)
		expect("PUT", path+"/settings", admin, map[string]any{"enabled": true, "thresholdDays": 2}, 200)
		expect("GET", "/admin/api/settings", admin, nil, 200, "\"keepalive\":{\"enabled\":true,\"thresholdDays\":2}")
		expect("HEAD", "/Videos/"+item+"/stream.mp4", user, nil, 200)
		expect("GET", "/Videos/"+item+"/Subtitles/0/Stream.srt", user, nil, 200)
		expect("GET", "/Items/"+item, user, nil, 200)
		unknown := doJSONRequest(t, handler, "GET", path, nil, admin)
		if got := strings.Count(unknown.Body.String(), "\"status\":\"unknown\""); unknown.Code != 200 || got != 2 {
			t.Errorf("non-playback activity was recorded: %d %s", unknown.Code, unknown.Body.String())
		}
		expect("POST", "/Sessions/Playing", admin, map[string]any{"ItemId": item}, 204)
		expect("GET", path, admin, nil, 200, "\"status\":\"healthy\"", "\"lastEventKind\":\"playing\"")
		expect("GET", "/Videos/"+item+"/stream.mp4", user, nil, 200)
		expect("GET", path, admin, nil, 200, "\"lastEventKind\":\"stream\"")
		func() {
			stmt, err := app.IDStore.DB().prepare("SELECT last_event_kind FROM upstream_watch_activity WHERE server_id = 'server-a'")
			if err != nil {
				t.Fatal(err)
			}
			defer stmt.finalize()
			if row, err := stmt.step(); err != nil || !row || stmt.columnText(0) != "playing" {
				t.Fatalf("throttled watch replaced the durable first event (row=%v, err=%v)", row, err)
			}
		}()
		expect("DELETE", "/admin/api/upstream/server-a", admin, nil, 200)
		expect("GET", path, admin, nil, 200, "\"serverId\":\"server-b\"")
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
