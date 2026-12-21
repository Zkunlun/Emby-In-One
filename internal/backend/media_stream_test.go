package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func TestStreamRequestHeaders(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/Videos/item/stream.mp4", nil)
	want := http.Header{}
	want.Set("If-Range", `"range-tag"`)
	want.Set("If-None-Match", `"cache-tag"`)
	want.Add("X-Custom-Client", "first")
	want.Add("X-Custom-Client", "second")
	req.Header = want.Clone()
	req.Header["connection"] = []string{"x-FIRST, , Keep-Alive, ", "X-Second"}
	for _, name := range []string{
		"X-First", "X-Second", "Keep-Alive", "Proxy-Connection", "TE", "Trailer",
		"Transfer-Encoding", "Upgrade", "Host", "Content-Length", "Cookie",
		"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-Ip",
		"Origin", "Referer",
		"User-Agent", "X-Emby-Client", "X-Emby-Client-Version", "X-Emby-Device-Name", "X-Emby-Device-Id",
		"X-Emby-Token", "X-MediaBrowser-Token", "X-Emby-Authorization", "Authorization", "Proxy-Authorization",
	} {
		req.Header.Set(name, "excluded")
	}
	before := req.Header.Clone()
	if got := streamRequestHeaders(req); !reflect.DeepEqual(got, want) {
		t.Errorf("stream headers = %v, want %v", got, want)
	}
	if !reflect.DeepEqual(req.Header, before) {
		t.Error("streamRequestHeaders modified the incoming headers")
	}
}

func TestStreamPassthroughKeepsCapturedIdentityForPlayerEngineUA(t *testing.T) {
	const (
		source     = "https://127.0.0.1"
		localToken = "local-proxy-token"
		upToken    = "upstream-token"
		upUser     = "upstream-user"
	)
	identity := NewClientIdentityService()
	captured := make(http.Header)
	captured.Set("User-Agent", "Hills/1.9.1 (android; 16)")
	captured.Set("X-Emby-Client", "Hills")
	captured.Set("X-Emby-Client-Version", "1.9.1")
	captured.Set("X-Emby-Device-Name", "fuxi")
	captured.Set("X-Emby-Device-Id", "hills-device")

	client := newUpstreamClient(Config{}, UpstreamConfig{URL: source, SpoofClient: "passthrough", FollowRedirects: true}, 0, nil)
	client.setOnline(upToken, upUser)
	identity.saveSuccessfulIdentity(client.serverKey, captured, true, identity.captureEpoch(), "")

	var gotHeader http.Header
	client.streamHTTPClient = newStreamHTTPClient(phase7BRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotHeader = req.Header.Clone()
		return &http.Response{Request: req, StatusCode: http.StatusPartialContent, Body: http.NoBody, Header: make(http.Header)}, nil
	}), true)

	req := httptest.NewRequest(http.MethodGet, "/Videos/item/stream.mp4?api_key="+localToken, nil)
	req.Header.Set("User-Agent", "Lavf/60.16.100")
	req.Header.Set("Range", "bytes=0-100")
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	req.Header.Set("Origin", "https://eio.example")
	ctx := &RequestContext{ProxyToken: localToken, Headers: req.Header}
	resp, err := client.Stream(req.Context(), ctx, identity, "/Videos/item/stream.mp4", req.URL.Query(), streamRequestHeaders(req))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if gotHeader.Get("User-Agent") != "Hills/1.9.1 (android; 16)" || gotHeader.Get("X-Emby-Client") != "Hills" {
		t.Fatalf("passthrough identity clobbered: UA=%q Client=%q", gotHeader.Get("User-Agent"), gotHeader.Get("X-Emby-Client"))
	}
	if gotHeader.Get("Range") != "bytes=0-100" {
		t.Fatalf("Range header lost: %q", gotHeader.Get("Range"))
	}
	if gotHeader.Get("X-Forwarded-For") != "" || gotHeader.Get("Origin") != "" {
		t.Fatalf("ingress/browser headers leaked upstream: XFF=%q Origin=%q", gotHeader.Get("X-Forwarded-For"), gotHeader.Get("Origin"))
	}
}

// TestVideoStreamSwitchesToMediaSourceServer covers the crossover where the named
// media source lives on another upstream: the stream must be served by that server,
// using that server's own copy of the item id and its access token.
func TestVideoStreamSwitchesToMediaSourceServer(t *testing.T) {
	var primaryStreams atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		default:
			if strings.HasPrefix(r.URL.Path, "/Videos/") {
				primaryStreams.Add(1)
			}
			http.NotFound(w, r)
		}
	}))
	defer primary.Close()

	var secondaryRequest atomic.Value
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-b", "User": map[string]any{"Id": "user-b"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/user-b/Items/episode-b":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "episode-b", "MediaSources": []any{map[string]any{"Id": "ms-b"}}})
		case r.Method == http.MethodGet && r.URL.Path == "/Videos/episode-b/stream.mkv":
			secondaryRequest.Store(r.URL.Path + "|" + r.URL.Query().Get("api_key"))
			w.Header().Set("Content-Type", "video/x-matroska")
			_, _ = w.Write([]byte("secondary-stream"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer secondary.Close()

	withTempAppConfig(t, dualUpstreamConfig(primary.URL, secondary.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualEpisode := app.IDStore.GetOrCreateVirtualID("episode-a", app.Upstream.Clients()[0].ID)
		virtualMediaSource := app.IDStore.GetOrCreateVirtualID("ms-b", app.Upstream.Clients()[1].ID)
		// Server B holds its own copy of the same episode.
		app.IDStore.AssociateAdditionalInstance(virtualEpisode, "episode-b", app.Upstream.Clients()[1].ID)

		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Videos/"+virtualEpisode+"/stream.mkv?MediaSourceId="+virtualMediaSource+"&api_key="+token, nil, "")
		if rr.Code != http.StatusOK {
			t.Fatalf("stream status = %d, body=%s", rr.Code, rr.Body.String())
		}
		if got := rr.Body.String(); got != "secondary-stream" {
			t.Fatalf("stream body = %q, want the secondary server's bytes", got)
		}
		if got, _ := secondaryRequest.Load().(string); got != "/Videos/episode-b/stream.mkv|tok-b" {
			t.Fatalf("secondary request = %q, want this server's item id and access token", got)
		}
		if n := primaryStreams.Load(); n != 0 {
			t.Fatalf("primary received %d stream request(s), want 0", n)
		}
	})
}

func TestVideoStreamFailsExplicitlyWhenMediaSourceTargetServerIsUnavailable(t *testing.T) {
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Items/episode-a/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources": []map[string]any{{
					"Id":        "ms-b",
					"Container": "mkv",
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer primary.Close()

	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-b", "User": map[string]any{"Id": "user-b"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer secondary.Close()

	withTempAppConfig(t, dualUpstreamConfig(primary.URL, secondary.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualEpisode := app.IDStore.GetOrCreateVirtualID("episode-a", app.Upstream.Clients()[0].ID)
		virtualMS := app.IDStore.GetOrCreateVirtualID("ms-b", app.Upstream.Clients()[1].ID)
		app.Upstream.GetClient(1).setOffline("test offline")

		rr := doJSONRequest(t, handler, http.MethodGet, "/Videos/"+virtualEpisode+"/stream.mkv?MediaSourceId="+virtualMS+"&api_key="+token, nil, "")
		if rr.Code == http.StatusOK {
			t.Fatalf("stream unexpectedly succeeded: %s", rr.Body.String())
		}
	})
}
