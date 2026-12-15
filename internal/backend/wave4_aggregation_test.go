package backend

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWave41AggregationPatchWorksOffline(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "offline", http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	withTempAppConfig(t, phase1EDualPlaybackConfig(upstream.URL, upstream.URL), func(app *App, handler http.Handler) {
		admin := loginToken(t, handler, "secret")
		path := "/admin/api/upstream/server-a/aggregation"
		before := calls.Load()
		for _, tc := range []struct {
			path string
			body map[string]any
			code int
		}{
			{path, map[string]any{}, 400},
			{path, map[string]any{"aggregationDisabled": "true"}, 400},
			{"/admin/api/upstream/missing/aggregation", map[string]any{"aggregationDisabled": true}, 404},
			{path, map[string]any{"aggregationDisabled": true}, 200},
		} {
			r := doJSONRequest(t, handler, http.MethodPatch, tc.path, tc.body, admin)
			if r.Code != tc.code {
				t.Errorf("PATCH %s %v: got %d, want %d: %s", tc.path, tc.body, r.Code, tc.code, r.Body.String())
			}
		}
		for _, p := range []string{"/admin/api/upstream", "/admin/api/status"} {
			r := doJSONRequest(t, handler, http.MethodGet, p, nil, admin)
			if !strings.Contains(r.Body.String(), `"aggregationDisabled":true`) {
				t.Errorf("GET %s omitted paused state: %s", p, r.Body.String())
			}
		}
		snapshot := app.ConfigStore.Snapshot()
		if got := renderConfigYAML(&snapshot); strings.Count(got, "    aggregationDisabled: true\n") != 1 {
			t.Error("YAML must emit the flag only for the paused source")
		}
		if got := calls.Load(); got != before {
			t.Errorf("settings mutation made %d new upstream calls", got-before)
		}
	})
}

func TestWave41AggregationKeepsExplicitRoutes(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			writeJSON(w, 200, map[string]any{"AccessToken": "upstream-test-token", "User": map[string]any{"Id": "up-user"}})
		case "/Items/movie":
			writeJSON(w, 200, map[string]any{"Id": "movie", "Name": "Paused detail", "Type": "Movie"})
		case "/Items/movie/Images/Primary":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("paused-image"))
		case "/Videos/movie/stream.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("paused-stream"))
		case "/Genres":
			if r.URL.Query().Get("ParentId") != "library" {
				http.Error(w, "missing translated parent", 400)
				return
			}
			writeJSON(w, 200, map[string]any{"Items": []any{map[string]any{"Id": "genre", "Name": "Paused genre"}}})
		case "/Items/Counts":
			writeJSON(w, 200, map[string]any{"MovieCount": 12, "SeriesCount": 1, "EpisodeCount": 2})
		case "/Search/Hints":
			writeJSON(w, 200, map[string]any{"SearchHints": []any{map[string]any{"Id": "movie", "Name": "Paused hint"}}})
		default:
			writeJSON(w, 200, map[string]any{"Items": []any{map[string]any{"Id": "movie", "Name": "Paused row", "Type": "Movie"}}})
		}
	}))
	defer upstream.Close()
	cfg := strings.ReplaceAll(phase1EDualPlaybackConfig(upstream.URL, upstream.URL), "    maxConcurrent: 1", "    maxConcurrent: 1\n    aggregationDisabled: true")
	withTempAppConfig(t, cfg, func(app *App, handler http.Handler) {
		admin := loginToken(t, handler, "secret")
		regular := phase1ECreateAuthorizedUser(t, handler, []string{"server-a"})
		regularID := app.Auth.ValidateToken(regular).UserID
		item := app.IDStore.GetOrCreateVirtualID("movie", "server-a")
		library := app.IDStore.GetOrCreateVirtualID("library", "server-a")
		if err := app.HiddenLibraries.SetServerHidden(regularID, "server-a", []string{"hidden"}); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct{ path, token, want string }{
			{"/Users/" + app.Auth.ProxyUserID() + "/Views", admin, `"Items":[]`},
			{"/Search/Hints?SearchTerm=x", admin, `"SearchHints":[]`},
			{"/Items/Counts", admin, `"MovieCount":0`},
			{"/Users/" + app.Auth.ProxyUserID() + "/Items/Resume", admin, `"Items":[]`},
			{"/Shows/NextUp", admin, `"Items":[]`},
			{"/Items/" + item, regular, "Paused detail"},
			{"/Items?Ids=" + item, regular, "Paused row"},
			{"/Items/" + item + "/Images/Primary", regular, "paused-image"},
			{"/Videos/" + item + "/stream.mp4", regular, "paused-stream"},
			{"/Genres?parentid=" + library, regular, "Paused genre"},
		} {
			r := doJSONRequest(t, handler, http.MethodGet, tc.path, nil, tc.token)
			if r.Code != 200 || !strings.Contains(r.Body.String(), tc.want) {
				t.Errorf("GET %s: got %d %s, want %q", tc.path, r.Code, r.Body.String(), tc.want)
			}
		}
		if got := app.HiddenLibraries.UserHiddenJSON(regularID)["server-a"]; len(got) != 1 || got[0] != "hidden" {
			t.Errorf("hidden libraries changed: %v", got)
		}
	})
}
