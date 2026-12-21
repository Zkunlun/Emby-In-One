package backend

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const countsLocalToken = "fixture-local-token"
const countsCoreJSON = `{"MovieCount":4,"SeriesCount":2,"EpisodeCount":9}`

type countsUpstream struct {
	id        string
	offline   bool
	disabled  bool
	noUserID  bool
	transport testRoundTripper
}

func newCountsApp(allowed []string, sources ...countsUpstream) *App {
	cfg := &Config{Timeouts: TimeoutsConfig{Global: 3000}}
	pool := &UpstreamPool{}
	for _, source := range sources {
		upstream := UpstreamConfig{
			ID: source.id, Name: source.id, URL: "http://" + source.id + ".invalid",
			SpoofClient: "none", AggregationDisabled: source.disabled,
		}
		userID := "real-" + source.id
		if source.noUserID {
			userID = ""
		}
		cfg.Upstream = append(cfg.Upstream, upstream)
		pool.clients = append(pool.clients, &UpstreamClient{
			ID: upstream.ID, Name: upstream.Name, BaseURL: upstream.URL, Config: upstream,
			Online: !source.offline, UserID: userID, AccessToken: "fixture-upstream-token",
			httpClient: &http.Client{Transport: source.transport},
		})
	}
	users := &UserStore{users: map[string]*User{
		"alice": {ID: "alice", Enabled: true, AllowedServers: allowed, AuthRevision: 7},
	}}
	auth := &AuthManager{users: users, proxyUserID: "legacy", tokens: map[string]tokenInfo{
		countsLocalToken: {UserID: "alice", Role: "user", AllowedServers: allowed, AuthRevision: 7},
	}}
	return &App{ConfigStore: &ConfigStore{config: cfg}, UserStore: users, Auth: auth, Upstream: pool}
}

func countsReply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func countsStaticReply(status int, body string) testRoundTripper {
	return func(*http.Request) (*http.Response, error) {
		return countsReply(status, body), nil
	}
}

func requestMediaCounts(handler http.Handler, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("X-Emby-Token", countsLocalToken)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	return rr
}

func assertMediaCounts(t *testing.T, rr *httptest.ResponseRecorder, want map[string]int64) {
	t.Helper()
	var got map[string]int64
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &got) != nil || !maps.Equal(got, want) {
		t.Fatalf("status=%d body=%s, want counts %v", rr.Code, rr.Body.String(), want)
	}
	if rr.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("Cache-Control = %q", rr.Header().Get("Cache-Control"))
	}
}

func TestMediaCountsGetAndHeadRoutes(t *testing.T) {
	var calls atomic.Int32
	app := newCountsApp([]string{"a"}, countsUpstream{id: "a", transport: func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/Items/Counts" {
			t.Errorf("upstream request: %s %s", r.Method, r.URL.Path)
		}
		return countsReply(http.StatusOK, countsCoreJSON), nil
	}})
	server := httptest.NewServer(app.Handler())
	defer server.Close()

	for _, path := range []string{"/Items/Counts", "/emby/Items/Counts"} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			req, err := http.NewRequest(method, server.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Emby-Token", countsLocalToken)
			req.Header.Set("Accept-Encoding", "gzip")
			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusOK ||
				resp.Header.Get("Cache-Control") != "private, no-store" ||
				resp.Header.Get("Content-Type") != "application/json; charset=utf-8" ||
				resp.Header.Get("Content-Encoding") != "" {
				t.Fatalf("%s %s: status=%d headers=%v error=%v", method, path, resp.StatusCode, resp.Header, err)
			}
			if method == http.MethodHead {
				if len(body) != 0 {
					t.Fatalf("HEAD %s returned a body", path)
				}
			} else {
				var got map[string]int64
				if json.Unmarshal(body, &got) != nil || !maps.Equal(got, map[string]int64{"MovieCount": 4, "SeriesCount": 2, "EpisodeCount": 9}) {
					t.Fatalf("GET %s returned %s", path, body)
				}
			}
		}
	}
	if calls.Load() != 4 {
		t.Fatalf("expected one live upstream request per client request, got %d", calls.Load())
	}
}

func TestMediaCountsConcurrentSummation(t *testing.T) {
	started := make(chan string, 2)
	release := make(chan struct{})
	source := func(id, body string) countsUpstream {
		return countsUpstream{id: id, transport: func(r *http.Request) (*http.Response, error) {
			started <- id
			select {
			case <-release:
				return countsReply(http.StatusOK, body), nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}}
	}
	app := newCountsApp([]string{"a", "b"}, source("a", countsCoreJSON),
		source("b", `{"MovieCount":1,"SeriesCount":3,"EpisodeCount":11}`))
	handler := app.Handler()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- requestMediaCounts(handler, "/Items/Counts") }()
	watchdog := time.NewTimer(2 * time.Second)
	defer watchdog.Stop()
	for range 2 {
		select {
		case <-started:
		case <-watchdog.C:
			close(release)
			<-done
			t.Fatal("both upstream requests did not start before either was released")
		}
	}
	close(release)
	assertMediaCounts(t, <-done, map[string]int64{"MovieCount": 5, "SeriesCount": 5, "EpisodeCount": 20})
}

func TestMediaCountsOptionalFields(t *testing.T) {
	const full = `{"MovieCount":4,"SeriesCount":2,"EpisodeCount":9,
		"AlbumCount":1,"ArtistCount":2,"BookCount":3,"BoxSetCount":4,"GameCount":5,
		"GameSystemCount":6,"ItemCount":7,"MusicVideoCount":8,"ProgramCount":9,
		"SongCount":10,"TrailerCount":11,"UnofficialCount":12}`
	complete := map[string]int64{
		"MovieCount": 8, "SeriesCount": 4, "EpisodeCount": 18,
		"AlbumCount": 2, "ArtistCount": 4, "BookCount": 6, "BoxSetCount": 8,
		"GameCount": 10, "GameSystemCount": 12, "ItemCount": 14, "MusicVideoCount": 16,
		"ProgramCount": 18, "SongCount": 20, "TrailerCount": 22,
	}
	for _, tc := range []struct {
		name, body string
		want       map[string]int64
	}{
		{"all 14 fields", full, complete},
		{"missing and malformed", `{"MovieCount":4,"SeriesCount":2,"EpisodeCount":9,"AlbumCount":0,"ArtistCount":1.5,
			"BookCount":-1,"BoxSetCount":null,"GameCount":"2","GameSystemCount":9223372036854775808}`,
			map[string]int64{"MovieCount": 8, "SeriesCount": 4, "EpisodeCount": 18, "AlbumCount": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newCountsApp([]string{"a", "b"}, countsUpstream{id: "a", transport: countsStaticReply(200, full)},
				countsUpstream{id: "b", transport: countsStaticReply(200, tc.body)})
			assertMediaCounts(t, requestMediaCounts(app.Handler(), "/Items/Counts"), tc.want)
		})
	}
}

func TestMediaCountsWideTotalsAreExact(t *testing.T) {
	const large = `{"MovieCount":9223372036854775807,"SeriesCount":9007199254740993,"EpisodeCount":1}`
	reply := countsStaticReply(http.StatusOK, large)
	app := newCountsApp([]string{"a", "b"}, countsUpstream{id: "a", transport: reply}, countsUpstream{id: "b", transport: reply})
	rr := requestMediaCounts(app.Handler(), "/Items/Counts")
	var got map[string]json.Number
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &got) != nil ||
		got["MovieCount"] != "18446744073709551614" || got["SeriesCount"] != "18014398509481986" {
		t.Fatalf("expected exact integer totals, status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestMediaCountsUpstreamFailures(t *testing.T) {
	good := countsUpstream{id: "a", transport: countsStaticReply(200, `{"MovieCount":4,"SeriesCount":2,"EpisodeCount":9,"AlbumCount":1}`)}
	httpError := countsUpstream{id: "b", transport: countsStaticReply(503, "unavailable")}
	invalid := countsUpstream{id: "c", transport: countsStaticReply(200, `{"MovieCount":4,"SeriesCount":-2,"AlbumCount":20}`)}

	app := newCountsApp([]string{"a", "b", "c"}, good, httpError, invalid)
	assertMediaCounts(t, requestMediaCounts(app.Handler(), "/Items/Counts"),
		map[string]int64{"MovieCount": 4, "SeriesCount": 2, "EpisodeCount": 9, "AlbumCount": 1})

	app = newCountsApp([]string{"b", "c"}, httpError, invalid)
	rr := requestMediaCounts(app.Handler(), "/Items/Counts")
	if rr.Code != http.StatusBadGateway || strings.TrimSpace(rr.Body.String()) != `{"message":"Failed to fetch media counts from upstream"}` {
		t.Fatalf("expected 502, status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestMediaCountsScope(t *testing.T) {
	unexpected := func(*http.Request) (*http.Response, error) {
		t.Error("an excluded upstream received a request")
		return countsReply(http.StatusOK, countsCoreJSON), nil
	}
	sources := []countsUpstream{
		{id: "a", transport: countsStaticReply(200, countsCoreJSON)},
		{id: "b", transport: unexpected},
		{id: "offline", offline: true, transport: unexpected},
		{id: "disabled", disabled: true, transport: unexpected},
		{id: "missing-user", noUserID: true, transport: unexpected},
	}
	for _, tc := range []struct {
		name    string
		allowed []string
		want    map[string]int64
	}{
		{"eligible only", []string{"a", "offline", "disabled"}, map[string]int64{"MovieCount": 4, "SeriesCount": 2, "EpisodeCount": 9}},
		{"none eligible", []string{"offline", "disabled", "missing-user"}, map[string]int64{"MovieCount": 0, "SeriesCount": 0, "EpisodeCount": 0}},
		{"no grants", nil, map[string]int64{"MovieCount": 0, "SeriesCount": 0, "EpisodeCount": 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newCountsApp(tc.allowed, sources...)
			assertMediaCounts(t, requestMediaCounts(app.Handler(), "/Items/Counts"), tc.want)
		})
	}
}

func TestMediaCountsQueryAndAuthentication(t *testing.T) {
	var calls atomic.Int32
	transport := func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		wantQuery := "UserId=real-" + strings.TrimSuffix(r.URL.Host, ".invalid")
		if r.URL.RawQuery != wantQuery || r.Header.Get("X-Emby-Token") != "fixture-upstream-token" {
			t.Error("upstream received unexpected query parameters or credentials")
		}
		for _, values := range r.Header {
			if strings.Contains(strings.Join(values, ","), countsLocalToken) {
				t.Error("upstream received a local credential")
			}
		}
		return countsReply(200, countsCoreJSON), nil
	}
	app := newCountsApp([]string{"a", "b"}, countsUpstream{id: "a", transport: transport},
		countsUpstream{id: "b", transport: transport})
	app.Logger = &Logger{consoleLevel: 100, maxBuffer: 100}
	for _, client := range app.Upstream.clients {
		client.logger = app.Logger
	}
	handler := app.Handler()
	for _, alias := range []string{"alice", "legacy"} {
		rr := requestMediaCounts(handler, "/Items/Counts?uSeRiD="+alias+"&X-Emby-Language=zh-cn&X-Emby-Client=Hills&X-Emby-Device-Name=test&Filter=ignored&api_key="+countsLocalToken)
		assertMediaCounts(t, rr, map[string]int64{"MovieCount": 8, "SeriesCount": 4, "EpisodeCount": 18})
	}
	for _, query := range []string{"uSeRiD=bob", "UserId=alice&USERID=bob", "UserId=real-a"} {
		rr := requestMediaCounts(handler, "/Items/Counts?"+query)
		if rr.Code != http.StatusForbidden || strings.TrimSpace(rr.Body.String()) != `{"message":"Forbidden"}` {
			t.Fatalf("expected 403, status=%d body=%s", rr.Code, rr.Body.String())
		}
	}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/Items/Counts", nil))
	if rr.Code != http.StatusUnauthorized || calls.Load() != 4 {
		t.Fatalf("status=%d upstream calls=%d, want 401 and only the four authorized requests", rr.Code, calls.Load())
	}
	for _, entry := range app.Logger.Entries(0) {
		if strings.Contains(entry.Message, "UserId=real-") || strings.Contains(entry.Message, countsLocalToken) {
			t.Error("Counts logged an account ID or credential")
		}
	}
}

func TestMediaCountsOmitMissingUpstreamUserID(t *testing.T) {
	app := newCountsApp([]string{"a"}, countsUpstream{id: "a", noUserID: true, transport: func(r *http.Request) (*http.Response, error) {
		if r.URL.RawQuery != "" {
			t.Error("expected an empty upstream query when the user ID is absent")
		}
		return countsReply(http.StatusOK, countsCoreJSON), nil
	}})
	// A session may disappear between selecting online clients and preparing the request.
	got := app.fetchMediaCounts(context.Background(), &RequestContext{}, app.Upstream.ClientByID("a"))
	if !maps.Equal(got, map[string]int64{"MovieCount": 4, "SeriesCount": 2, "EpisodeCount": 9}) {
		t.Fatalf("unexpected upstream counts: %v", got)
	}
}

func TestMediaCountsGlobalTimeoutAndClientCancellation(t *testing.T) {
	for _, clientCancels := range []bool{false, true} {
		name := "global timeout"
		if clientCancels {
			name = "client cancellation"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			app := newCountsApp([]string{"a"}, countsUpstream{id: "a", transport: func(r *http.Request) (*http.Response, error) {
				if clientCancels {
					cancel()
				}
				<-r.Context().Done()
				return nil, r.Context().Err()
			}})
			app.ConfigStore.config.Timeouts.Global = 30
			req := httptest.NewRequest(http.MethodGet, "/Items/Counts", nil).WithContext(ctx)
			req.Header.Set("X-Emby-Token", countsLocalToken)
			rr := httptest.NewRecorder()
			rr.Code = 0
			app.Handler().ServeHTTP(rr, req)
			if clientCancels {
				if rr.Code != 0 || rr.Body.Len() != 0 {
					t.Fatalf("handler wrote a response after cancellation: %d %s", rr.Code, rr.Body.String())
				}
			} else if rr.Code != http.StatusBadGateway || ctx.Err() != nil {
				t.Fatalf("status=%d request context error=%v, want 502 before client timeout", rr.Code, ctx.Err())
			}
		})
	}
}
