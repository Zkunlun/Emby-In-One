package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestRegularMediaResponsePrivacyWithoutWatchStore(t *testing.T) {
	const rawMedia = `{"Id":"privacy-item","Name":"Privacy fixture","Type":"Movie","Path":"/private/library/item.strm","MediaSources":[{"Id":"privacy-http","Name":"https://cdn.invalid/path?api_key=fixture-upstream-key","Protocol":"Http","Container":"mkv","Path":"https://cdn.invalid/path?api_key=fixture-upstream-key","RequiredHttpHeaders":{"Authorization":"fixture-upstream-key"},"MediaStreams":[{"Type":"Subtitle","Path":"/private/subtitle","DeliveryUrl":"https://cdn.invalid/Videos/privacy-item/privacy-http/Subtitles/0/Stream.srt?api_key=fixture-upstream-key"}]},{"Id":"privacy-file","Name":"File fixture","Protocol":"File","Path":"/private/library/item.mkv","RequiredHttpHeaders":{"Cookie":"fixture-upstream-key"}}]}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/Users/AuthenticateByName":
			_, _ = w.Write([]byte(`{"AccessToken":"fixture-upstream-token","User":{"Id":"fixture-upstream-user"}}`))
		case strings.HasSuffix(r.URL.Path, "/PlaybackInfo"):
			var item map[string]any
			_ = json.Unmarshal([]byte(rawMedia), &item)
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaSources": item["MediaSources"], "PlaySessionId": "privacy-session"})
		case strings.HasSuffix(r.URL.Path, "/privacy-item"):
			_, _ = w.Write([]byte(rawMedia))
		default:
			_, _ = w.Write([]byte(`{"Items":[` + rawMedia + `],"TotalRecordCount":1}`))
		}
	}))
	defer up.Close()
	withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
		watchStore := app.WatchStore
		app.WatchStore = nil
		defer func() { app.WatchStore = watchStore }()
		server := app.Upstream.GetClient(0)
		user, err := app.UserStore.Create("privacy-user", "fixture-password", []string{server.ID})
		if err != nil {
			t.Fatal(err)
		}
		regular := phase6LLoginToken(t, handler, user.Username, "fixture-password", "fixture-device")
		admin := loginToken(t, handler, "secret")
		itemID := app.IDStore.GetOrCreateVirtualID("privacy-item", server.ID)
		playbackPath := "/Items/" + itemID + "/PlaybackInfo"

		type response struct {
			MediaSources []struct {
				ID                   string `json:"Id"`
				Name                 string
				Protocol             string
				DirectStreamURL      string `json:"DirectStreamUrl"`
				SupportsDirectStream bool
				SupportsDirectPlay   bool
				MediaStreams         []struct {
					DeliveryURL string `json:"DeliveryUrl"`
				}
			}
			PlaySessionID string `json:"PlaySessionId"`
		}
		rr := doJSONRequest(t, handler, http.MethodGet, playbackPath, nil, regular)
		var payload response
		if err := json.Unmarshal(rr.Body.Bytes(), &payload); rr.Code != http.StatusOK || err != nil || len(payload.MediaSources) != 2 {
			t.Fatalf("PlaybackInfo status=%d, source count=%d, decode error=%v", rr.Code, len(payload.MediaSources), err)
		}
		if strings.Contains(rr.Body.String(), "fixture-upstream-key") || strings.Contains(rr.Body.String(), `"Path"`) || strings.Contains(rr.Body.String(), `"RequiredHttpHeaders"`) {
			t.Error("regular PlaybackInfo exposed upstream media paths or credentials")
		}
		source := payload.MediaSources[0]
		stream, err := url.Parse(source.DirectStreamURL)
		if source.Name != "Version [A]" || source.Protocol != "File" || !source.SupportsDirectStream || source.SupportsDirectPlay ||
			err != nil || stream.Path != "/Videos/"+itemID+"/stream.mkv" ||
			stream.Query().Get("MediaSourceId") != source.ID || stream.Query().Get("PlaySessionId") != payload.PlaySessionID ||
			stream.Query().Get("Static") != "true" || stream.Query().Get("api_key") != regular {
			t.Error("HTTP source missing an authorized EIO direct-stream URL")
		}
		if len(source.MediaStreams) != 1 || !strings.HasPrefix(source.MediaStreams[0].DeliveryURL, "/Videos/"+itemID+"/"+source.ID+"/Subtitles/") {
			t.Error("rewritten subtitle delivery URL was lost")
		}
		rr = doJSONRequest(t, handler, http.MethodGet, playbackPath+"?EnableDirectStream=false", nil, regular)
		if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), `"DirectStreamUrl"`) {
			t.Error("PlaybackInfo generated a direct-stream URL when the request disabled direct streaming")
		}
		rr = doJSONRequest(t, handler, http.MethodGet, playbackPath, nil, admin)
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"Protocol":"Http"`) ||
			!strings.Contains(rr.Body.String(), `"RequiredHttpHeaders"`) || !strings.Contains(rr.Body.String(), "fixture-upstream-key") {
			t.Error("admin PlaybackInfo lost its upstream media fields")
		}

		for _, route := range []string{"/Items/" + itemID, "/Items?Fields=Path,MediaSources", "/Users/" + user.ID + "/Items/Resume", "/Shows/NextUp", "/Plugins/PrivacyFixture", "/Library/VirtualFolders", "/Library/MediaFolders", "/Artists"} {
			t.Run(route, func(t *testing.T) {
				rr := doJSONRequest(t, handler, http.MethodGet, route, nil, regular)
				body := rr.Body.String()
				if rr.Code != http.StatusOK || !strings.Contains(body, "Privacy fixture") {
					t.Fatalf("media fixture missing from response (status %d)", rr.Code)
				}
				for _, hidden := range []string{`"Path"`, `"RequiredHttpHeaders"`, `"DeliveryUrl"`, `"Protocol":"Http"`, "fixture-upstream-key"} {
					if strings.Contains(body, hidden) {
						t.Errorf("regular response exposes %s", hidden)
					}
				}
			})
		}
	})
}

func TestFallbackResponsePrivacyCacheHeaders(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Set("ETag", `"fixture"`)
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"fixture-upstream-token","User":{"Id":"fixture-upstream-user"}}`))
		case "/Plugins/Binary":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", "3")
			_, _ = w.Write([]byte{1, 2, 3})
		case "/Plugins/Error":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("fixture error"))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Name":"fixture"}`))
		}
	}))
	defer up.Close()
	withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
		user, err := app.UserStore.Create("privacy-cache-user", "fixture-password", []string{app.Upstream.GetClient(0).ID})
		if err != nil {
			t.Fatal(err)
		}
		regular := phase6LLoginToken(t, handler, user.Username, "fixture-password", "fixture-device")
		admin := loginToken(t, handler, "secret")
		for _, token := range []string{regular, admin} {
			for _, route := range []string{"/Plugins/JSON", "/Plugins/Error"} {
				rr := doJSONRequest(t, handler, http.MethodGet, route, nil, token)
				if rr.Header().Get("Cache-Control") != "private, no-store" || rr.Header().Get("ETag") != "" || rr.Header().Get("Last-Modified") != "" {
					t.Errorf("%s leaked cache validators or policy", route)
				}
			}
			rr := doJSONRequest(t, handler, http.MethodGet, "/Plugins/Binary", nil, token)
			wantCache := "public, max-age=60"
			if token == regular {
				wantCache = "private, max-age=60"
			}
			if rr.Code != http.StatusOK || rr.Body.Len() != 3 || rr.Header().Get("Content-Length") != "3" ||
				rr.Header().Get("ETag") != `"fixture"` || rr.Header().Get("Last-Modified") == "" || rr.Header().Get("Cache-Control") != wantCache {
				t.Error("binary fallback did not preserve byte framing and validators with the expected cache policy")
			}
		}
	})
}
