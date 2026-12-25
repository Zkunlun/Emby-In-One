package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestNormalizeSessionTickFields(t *testing.T) {
	body := map[string]any{
		"PositionTicks":          json.Number("12345.0"),
		"RunTimeTicks":           float64(67890),
		"PlaybackStartTimeTicks": json.Number("9007199254740993.0"),
		"NonIntegral":            json.Number("1.5"),
	}
	normalizeSessionTickFields(body)

	if got, ok := body["PositionTicks"].(int64); !ok || got != 12345 {
		t.Fatalf("PositionTicks = %T(%v), want int64(12345)", body["PositionTicks"], body["PositionTicks"])
	}
	if got, ok := body["RunTimeTicks"].(int64); !ok || got != 67890 {
		t.Fatalf("RunTimeTicks = %T(%v), want int64(67890)", body["RunTimeTicks"], body["RunTimeTicks"])
	}
	if got, ok := body["PlaybackStartTimeTicks"].(int64); !ok || got != 9007199254740993 {
		t.Fatalf("PlaybackStartTimeTicks = %T(%v), want int64(9007199254740993)", body["PlaybackStartTimeTicks"], body["PlaybackStartTimeTicks"])
	}

	// Non-integral, negative, overflowing, and non-numeric values remain untouched.
	untouched := map[string]any{
		"PositionTicks":          json.Number("123.5"),
		"RunTimeTicks":           json.Number("-10.0"),
		"PlaybackStartTimeTicks": "not-a-number",
	}
	normalizeSessionTickFields(untouched)
	if got, ok := untouched["PositionTicks"].(json.Number); !ok || got.String() != "123.5" {
		t.Fatalf("non-integral PositionTicks mutated: %T(%v)", untouched["PositionTicks"], untouched["PositionTicks"])
	}
	if got, ok := untouched["RunTimeTicks"].(json.Number); !ok || got.String() != "-10.0" {
		t.Fatalf("negative RunTimeTicks mutated: %T(%v)", untouched["RunTimeTicks"], untouched["RunTimeTicks"])
	}
	if got, ok := untouched["PlaybackStartTimeTicks"].(string); !ok || got != "not-a-number" {
		t.Fatalf("string PlaybackStartTimeTicks mutated: %T(%v)", untouched["PlaybackStartTimeTicks"], untouched["PlaybackStartTimeTicks"])
	}
}

func TestSessionPlayingAndProgressNormalizeFloatTicksBeforeForward(t *testing.T) {
	var seenPosition atomic.Value
	var seenRuntime atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodPost && (r.URL.Path == "/Sessions/Playing" || r.URL.Path == "/Sessions/Playing/Progress"):
			var raw map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			seenPosition.Store(string(raw["PositionTicks"]))
			seenRuntime.Store(string(raw["RunTimeTicks"]))
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, phase1DPlaybackConfig(upstream.URL, 1), func(app *App, handler http.Handler) {
		token, info, itemID, _ := phase7BSeedSessionState(t, app, handler)
		for _, path := range []string{"/Sessions/Playing", "/Sessions/Playing/Progress"} {
			rawBody := `{"ItemId":"` + itemID + `","PlaySessionId":"play-a","MediaSourceId":"ms-a","PositionTicks":12345.0,"RunTimeTicks":67890.00}`
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(rawBody))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Emby-Token", token)
			req.Header.Set("X-Emby-Device-Id", "xbox-001")
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			if rr.Code != http.StatusNoContent {
				t.Fatalf("%s status=%d body=%s", path, rr.Code, rr.Body.String())
			}
			if got, _ := seenPosition.Load().(string); got != "12345" {
				t.Fatalf("%s forwarded PositionTicks=%q, want 12345", path, got)
			}
			if got, _ := seenRuntime.Load().(string); got != "67890" {
				t.Fatalf("%s forwarded RunTimeTicks=%q, want 67890", path, got)
			}
		}
		progress := app.WatchStore.GetProgress(info.UserID, itemID)
		if progress == nil || progress.PositionTicks != 12345 || progress.RuntimeTicks != 67890 {
			t.Fatalf("WatchStore progress=%#v, want 12345/67890", progress)
		}
	})
}

func TestOptionARegularProgressFailureDoesNotUpdateKeepaliveActivity(t *testing.T) {
	for _, mode := range []string{"offline", "rejected"} {
		t.Run(mode, func(t *testing.T) {
			status := http.StatusInternalServerError
			if mode == "offline" {
				status = http.StatusNoContent
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
					_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
				case r.Method == http.MethodPost && r.URL.Path == "/Sessions/Playing/Progress":
					w.WriteHeader(status)
					_, _ = w.Write([]byte("secret-upstream-detail"))
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/Items/"):
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Id": "item-a",
						"UserData": map[string]any{
							"PlaybackPositionTicks": 900,
							"Played":                false,
						},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()

			cfg := strings.ReplaceAll(phase1DPlaybackConfig(upstream.URL, 1), "maxConcurrent: 1", "maxConcurrent: 1\n    keepaliveEnabled: true\n    keepaliveDays: 7")
			withTempAppConfig(t, cfg, func(app *App, handler http.Handler) {
				token, info, itemID, before := phase7BSeedSessionState(t, app, handler)
				if mode == "offline" {
					app.Upstream.ClientByID("server-a").setOffline("test offline")
				}
				rr := phase7BPostSession(t, handler, "/Sessions/Playing/Progress", token, itemID, 900)
				if rr.Code != http.StatusNoContent {
					t.Fatalf("status=%d want=204 body=%s", rr.Code, rr.Body.String())
				}
				progress := app.WatchStore.GetProgress(info.UserID, itemID)
				if progress == nil || progress.PositionTicks != 900 || progress.RuntimeTicks != 1000 {
					t.Fatalf("Option A regular Progress did not commit locally: %#v", progress)
				}
				if after := phase1ELeaseHeartbeat(t, app, info.UserID, "server-a"); !after.After(before) {
					t.Fatalf("Option A regular Progress did not refresh heartbeat: before=%v after=%v", before, after)
				}
				// Wait briefly to confirm no background keepalive verification ran.
				time.Sleep(100 * time.Millisecond)
				if app.ActivityStore != nil {
					if act := app.ActivityStore.get("server-a"); act.lastWatchAt != 0 {
						t.Fatalf("failed/offline Progress unexpectedly recorded keepalive activity: %+v", act)
					}
				}
				if mode == "rejected" {
					foundStatus := false
					for _, entry := range app.Logger.Entries(0) {
						if strings.Contains(entry.Message, "secret-upstream-detail") {
							t.Fatalf("log leaked upstream body: %s", entry.Message)
						}
						if strings.Contains(entry.Message, "status 500") {
							foundStatus = true
						}
					}
					if !foundStatus {
						t.Fatal("WARN log did not include redacted numeric HTTP status 500")
					}
				}
			})
		})
	}
}

func TestOptionAUserStateOfflineAndFallbackAndAuthChecks(t *testing.T) {
	var primaryHits atomic.Int32
	var secondaryHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName" {
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/Users/user-a/PlayedItems/item-a" {
			primaryHits.Add(1)
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer primary.Close()

	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-b", "User": map[string]any{"Id": "user-b"}})
		case r.Method == http.MethodPost && r.URL.Path == "/Users/user-b/PlayedItems/item-b":
			secondaryHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"ItemId": "item-b", "Played": true})
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer secondary.Close()

	withTempAppConfig(t, dualUpstreamConfig(primary.URL, secondary.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		clients := app.Upstream.Clients()
		serverA, serverB := clients[0].ID, clients[1].ID

		rr := doAuthJSON(t, handler, http.MethodPost, "/admin/api/users", map[string]any{
			"username":       "only-a",
			"password":       "password123",
			"allowedServers": []string{serverA},
		}, adminToken)
		if rr.Code != http.StatusCreated {
			t.Fatalf("create only-a: status=%d body=%s", rr.Code, rr.Body.String())
		}
		userAToken := loginTokenAs(t, handler, "only-a", "password123")
		userAID := watchUserID(t, app, "only-a")

		mergedUser := phase1ECreateAuthorizedUser(t, handler, []string{serverA, serverB})
		mergedItem := app.IDStore.GetOrCreateVirtualID("item-a", serverA)
		app.IDStore.AssociateAdditionalInstance(mergedItem, "item-b", serverB)
		onlyBItem := app.IDStore.GetOrCreateVirtualID("only-b", serverB)

		// 1. Merged item: primary fails 500 -> falls back to secondary and rewrites IDs.
		rr = doAuthJSON(t, handler, http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/PlayedItems/"+mergedItem, nil, mergedUser)
		if rr.Code != http.StatusOK {
			t.Fatalf("merged fallback PlayedItems status=%d body=%s", rr.Code, rr.Body.String())
		}
		if primaryHits.Load() != 1 || secondaryHits.Load() != 1 {
			t.Fatalf("expected primary=1 secondary=1, got %d/%d", primaryHits.Load(), secondaryHits.Load())
		}
		var fallbackPayload map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &fallbackPayload); err != nil {
			t.Fatal(err)
		}
		if fallbackPayload["ItemId"] == "item-b" {
			t.Fatalf("secondary fallback response ItemId not rewritten: %#v", fallbackPayload)
		}

		// 2. Unauthorized item -> 403.
		rr = doAuthJSON(t, handler, http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/FavoriteItems/"+onlyBItem, nil, userAToken)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("unauthorized FavoriteItems status=%d want=403", rr.Code)
		}

		// 3. Unknown virtual ID -> 404.
		rr = doAuthJSON(t, handler, http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/PlayedItems/nonexistent-virtual-id", nil, userAToken)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("unknown PlayedItems status=%d want=404", rr.Code)
		}

		// 4. All authorized upstreams offline:
		app.Upstream.ClientByID(serverA).setOffline("primary offline")
		app.Upstream.ClientByID(serverB).setOffline("secondary offline")

		// Regular user persists Played, Favorite, and UserData locally with synthesized 200 DTO.
		rr = doAuthJSON(t, handler, http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/PlayedItems/"+mergedItem, nil, userAToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("offline PlayedItems regular status=%d body=%s", rr.Code, rr.Body.String())
		}
		var dto map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &dto); err != nil {
			t.Fatal(err)
		}
		if dto["ItemId"] != mergedItem || dto["Played"] != true {
			t.Fatalf("offline PlayedItems DTO=%#v", dto)
		}

		rr = doAuthJSON(t, handler, http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/FavoriteItems/"+mergedItem, nil, userAToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("offline FavoriteItems regular status=%d body=%s", rr.Code, rr.Body.String())
		}
		dto = map[string]any{}
		if err := json.Unmarshal(rr.Body.Bytes(), &dto); err != nil {
			t.Fatal(err)
		}
		if dto["ItemId"] != mergedItem || dto["IsFavorite"] != true {
			t.Fatalf("offline FavoriteItems DTO=%#v", dto)
		}

		rr = doAuthJSON(t, handler, http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/Items/"+mergedItem+"/UserData", map[string]any{
			"Played":                false,
			"PlaybackPositionTicks": 4200,
			"RunTimeTicks":          10000,
		}, userAToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("offline UserData regular status=%d body=%s", rr.Code, rr.Body.String())
		}
		dto = map[string]any{}
		if err := json.Unmarshal(rr.Body.Bytes(), &dto); err != nil {
			t.Fatal(err)
		}
		if dto["ItemId"] != mergedItem || dto["Played"] != false {
			t.Fatalf("offline UserData DTO=%#v", dto)
		}
		if got, _ := numericInt64(dto["PlaybackPositionTicks"]); got != 4200 {
			t.Fatalf("offline UserData PlaybackPositionTicks=%v want=4200", dto["PlaybackPositionTicks"])
		}

		row := app.WatchStore.GetProgress(userAID, mergedItem)
		if row == nil || row.Played || !row.IsFavorite || row.PositionTicks != 4200 || row.RuntimeTicks != 10000 {
			t.Fatalf("offline persisted WatchStore row=%#v", row)
		}

		// Admin user still receives 404 when all upstreams are offline.
		rr = doAuthJSON(t, handler, http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/PlayedItems/"+mergedItem, nil, adminToken)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("offline PlayedItems admin status=%d want=404", rr.Code)
		}
	})
}

func TestUserStatePreservesEmptyJSONContentTypeOnFavoriteAndUserData(t *testing.T) {
	type recordedReq struct {
		contentType   string
		contentLength int64
	}
	var mu sync.Mutex
	seen := map[string][]recordedReq{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case r.URL.Path == "/Users/user-a/FavoriteItems/item-a" || r.URL.Path == "/Users/user-a/Items/item-a/UserData":
			key := r.Method + " " + r.URL.Path
			mu.Lock()
			seen[key] = append(seen[key], recordedReq{
				contentType:   r.Header.Get("Content-Type"),
				contentLength: r.ContentLength,
			})
			mu.Unlock()
			if r.Header.Get("Content-Type") != "application/json" || r.ContentLength != 0 {
				w.WriteHeader(http.StatusUnsupportedMediaType)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ItemId": "item-a", "IsFavorite": r.Method == http.MethodPost})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		itemID := app.IDStore.GetOrCreateVirtualID("item-a", app.Upstream.Clients()[0].ID)

		for _, tc := range []struct {
			method   string
			path     string
			upstream string
		}{
			{http.MethodPost, "/Users/" + app.Auth.ProxyUserID() + "/FavoriteItems/" + itemID, "POST /Users/user-a/FavoriteItems/item-a"},
			{http.MethodDelete, "/Users/" + app.Auth.ProxyUserID() + "/FavoriteItems/" + itemID, "DELETE /Users/user-a/FavoriteItems/item-a"},
			{http.MethodPost, "/Users/" + app.Auth.ProxyUserID() + "/Items/" + itemID + "/UserData", "POST /Users/user-a/Items/item-a/UserData"},
		} {
			req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(nil))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Emby-Token", token)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("%s %s status=%d body=%s", tc.method, tc.path, rr.Code, rr.Body.String())
			}
			mu.Lock()
			records := append([]recordedReq(nil), seen[tc.upstream]...)
			mu.Unlock()
			if len(records) != 1 {
				t.Fatalf("%s upstream hit count=%d, want 1", tc.upstream, len(records))
			}
			if records[0].contentType != "application/json" || records[0].contentLength != 0 {
				t.Fatalf("%s upstream got Content-Type=%q ContentLength=%d, want application/json and 0",
					tc.upstream, records[0].contentType, records[0].contentLength)
			}
		}
	})
}

func TestPlaybackWatchCacheImplicitStartAfterPlaybackInfo(t *testing.T) {
	t.Run("direct progress and stopped without started", func(t *testing.T) {
		cache := &playbackWatchCache{}
		src := playbackWatchSource{ServerID: "s1", OriginalItemID: "i1", MediaSourceID: "m1"}
		sess := playbackWatchSession{ProxyUserID: "u1", PlaybackDeviceID: "d1", PlaySessionID: "p1", Source: src}
		key := playbackWatchCacheKey{VirtualItemID: "v1", Session: sess}
		cache.remember(key, WatchProgress{ItemType: "Movie"}, playbackRuntimeCandidate{Source: src, Ticks: 1000, SingleMediaSource: true}, false)

		omitted := key
		omitted.Session.Source.MediaSourceID = ""
		cache.remember(omitted, WatchProgress{ItemType: "Movie"}, playbackRuntimeCandidate{Source: src, Ticks: 1000, SingleMediaSource: true}, false)

		// Direct Progress omitting MediaSourceId on single-source PlaybackInfo preload.
		prog := cache.admit(omitted, playbackWatchProgress)
		if prog == nil || !prog.ImplicitStart || prog.Session.Source.MediaSourceID != "m1" {
			t.Fatalf("expected implicit start admission, got %#v", prog)
		}
		var saved int64
		if err := cache.commitAdmitted(prog, WatchProgress{ItemType: "Movie"}, playbackWatchEvent{
			Kind: playbackWatchProgress, Source: src, Position: validPlaybackTicks(400),
		}, sess, func() error { saved = 400; return nil }); err != nil {
			t.Fatal(err)
		}
		if saved != 400 {
			t.Fatalf("saved=%d want=400", saved)
		}

		// Stopped closes p1.
		stop := cache.admit(key, playbackWatchStopped)
		if stop == nil || stop.ImplicitStart {
			t.Fatalf("expected active-session stop admission, got %#v", stop)
		}
		if err := cache.commitAdmitted(stop, WatchProgress{ItemType: "Movie"}, playbackWatchEvent{
			Kind: playbackWatchStopped, Source: src, Position: validPlaybackTicks(950),
		}, sess, func() error { saved = 950; return nil }); err != nil {
			t.Fatal(err)
		}
		if saved != 950 {
			t.Fatalf("saved=%d want=950", saved)
		}

		// Replay of terminated p1 is still dropped.
		if replay := cache.admit(key, playbackWatchProgress); replay != nil {
			t.Fatalf("replayed terminated session must be dropped, got %#v", replay)
		}

		// New PlaybackInfo with p2 allows direct Progress without Started.
		sess2 := sess
		sess2.PlaySessionID = "p2"
		key2 := playbackWatchCacheKey{VirtualItemID: "v1", Session: sess2}
		cache.remember(key2, WatchProgress{ItemType: "Movie"}, playbackRuntimeCandidate{Source: src, Ticks: 1000, SingleMediaSource: true}, false)

		prog2 := cache.admit(key2, playbackWatchProgress)
		if prog2 == nil || !prog2.ImplicitStart {
			t.Fatalf("expected implicit start for p2 after p1 stopped, got %#v", prog2)
		}
		if err := cache.commitAdmitted(prog2, WatchProgress{ItemType: "Movie"}, playbackWatchEvent{
			Kind: playbackWatchProgress, Source: src, Position: validPlaybackTicks(250),
		}, sess2, func() error { saved = 250; return nil }); err != nil {
			t.Fatal(err)
		}
		if saved != 250 {
			t.Fatalf("p2 saved=%d want=250", saved)
		}
	})

	t.Run("multi-source omitted mediaSourceId is rejected as ambiguous", func(t *testing.T) {
		cache := &playbackWatchCache{}
		src1 := playbackWatchSource{ServerID: "s1", OriginalItemID: "i1", MediaSourceID: "m1"}
		src2 := playbackWatchSource{ServerID: "s1", OriginalItemID: "i1", MediaSourceID: "m2"}
		sess1 := playbackWatchSession{ProxyUserID: "u1", PlaybackDeviceID: "d1", PlaySessionID: "p1", Source: src1}
		sess2 := playbackWatchSession{ProxyUserID: "u1", PlaybackDeviceID: "d1", PlaySessionID: "p1", Source: src2}
		cache.remember(playbackWatchCacheKey{VirtualItemID: "v1", Session: sess1}, WatchProgress{ItemType: "Movie"}, playbackRuntimeCandidate{Source: src1, Ticks: 1000}, false)
		cache.remember(playbackWatchCacheKey{VirtualItemID: "v1", Session: sess2}, WatchProgress{ItemType: "Movie"}, playbackRuntimeCandidate{Source: src2, Ticks: 1000}, false)

		omitted := playbackWatchCacheKey{VirtualItemID: "v1", Session: playbackWatchSession{
			ProxyUserID: "u1", PlaybackDeviceID: "d1", PlaySessionID: "p1",
			Source: playbackWatchSource{ServerID: "s1", OriginalItemID: "i1"},
		}}
		if got := cache.admit(omitted, playbackWatchProgress); got != nil {
			t.Fatalf("ambiguous multi-source omitted MediaSourceId must be rejected, got %#v", got)
		}
	})

	t.Run("concurrent implicit progress keeps newer and drops older", func(t *testing.T) {
		cache := &playbackWatchCache{}
		src := playbackWatchSource{ServerID: "s1", OriginalItemID: "i1", MediaSourceID: "m1"}
		sess := playbackWatchSession{ProxyUserID: "u1", PlaybackDeviceID: "d1", PlaySessionID: "p1", Source: src}
		key := playbackWatchCacheKey{VirtualItemID: "v1", Session: sess}
		cache.remember(key, WatchProgress{ItemType: "Movie"}, playbackRuntimeCandidate{Source: src, Ticks: 1000, SingleMediaSource: true}, false)

		first := cache.admit(key, playbackWatchProgress)
		second := cache.admit(key, playbackWatchProgress)
		if first == nil || second == nil || !first.ImplicitStart || !second.ImplicitStart {
			t.Fatalf("expected both implicit admissions, got first=%#v second=%#v", first, second)
		}
		var saved int64
		var writes int
		// Older commits first, then newer commits -> newer MUST also be saved.
		if err := cache.commitAdmitted(first, WatchProgress{ItemType: "Movie"}, playbackWatchEvent{
			Kind: playbackWatchProgress, Source: src, Position: validPlaybackTicks(100),
		}, sess, func() error { saved = 100; writes++; return nil }); err != nil {
			t.Fatal(err)
		}
		if err := cache.commitAdmitted(second, WatchProgress{ItemType: "Movie"}, playbackWatchEvent{
			Kind: playbackWatchProgress, Source: src, Position: validPlaybackTicks(300),
		}, sess, func() error { saved = 300; writes++; return nil }); err != nil {
			t.Fatal(err)
		}
		if saved != 300 || writes != 2 {
			t.Fatalf("concurrent implicit progress saved=%d writes=%d, want 300/2", saved, writes)
		}
	})
}

func TestPlaybackInfoDirectProgressAndStoppedEndToEnd(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case (r.Method == http.MethodGet || r.Method == http.MethodPost) && r.URL.Path == "/Items/item-a/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources":  []map[string]any{{"Id": "ms-a", "ItemId": "item-a", "Container": "mp4", "RunTimeTicks": 1000}},
				"PlaySessionId": "play-direct",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/user-a/Items/item-a":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":           "item-a",
				"Type":         "Movie",
				"Name":         "Direct Progress Movie",
				"RunTimeTicks": 1000,
				"MediaSources": []map[string]any{{"Id": "ms-a", "ItemId": "item-a", "RunTimeTicks": 1000}},
			})
		case r.Method == http.MethodPost && (r.URL.Path == "/Sessions/Playing/Progress" || r.URL.Path == "/Sessions/Playing/Stopped"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, phase1DPlaybackConfig(upstream.URL, 1), func(app *App, handler http.Handler) {
		token := phase1ECreateAuthorizedUser(t, handler, []string{"server-a"})
		info := app.Auth.ValidateToken(token)
		itemID := app.IDStore.GetOrCreateVirtualID("item-a", "server-a")

		rr := phase1DPlaybackInfo(t, handler, token, itemID, "senplayer-001")
		if rr.Code != http.StatusOK {
			t.Fatalf("PlaybackInfo status=%d body=%s", rr.Code, rr.Body.String())
		}
		var pb map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &pb); err != nil {
			t.Fatal(err)
		}
		playSessionID, _ := pb["PlaySessionId"].(string)

		// Skip /Sessions/Playing entirely, send Progress directly.
		rr = phase1ESessionPost(t, handler, "/Sessions/Playing/Progress", token, "senplayer-001", map[string]any{
			"ItemId":        itemID,
			"PlaySessionId": playSessionID,
			"PositionTicks": 450,
			"RunTimeTicks":  1000,
		})
		if rr.Code != http.StatusNoContent {
			t.Fatalf("direct Progress status=%d body=%s", rr.Code, rr.Body.String())
		}
		p := app.WatchStore.GetProgress(info.UserID, itemID)
		if p == nil || p.PositionTicks != 450 || p.RuntimeTicks != 1000 {
			t.Fatalf("direct Progress without Started dropped: %#v", p)
		}

		// Stopped >= 90% marks Played.
		rr = phase1ESessionPost(t, handler, "/Sessions/Playing/Stopped", token, "senplayer-001", map[string]any{
			"ItemId":        itemID,
			"PlaySessionId": playSessionID,
			"PositionTicks": 950,
			"RunTimeTicks":  1000,
		})
		if rr.Code != http.StatusNoContent {
			t.Fatalf("direct Stopped status=%d body=%s", rr.Code, rr.Body.String())
		}
		p = app.WatchStore.GetProgress(info.UserID, itemID)
		if p == nil || !p.Played || p.PositionTicks != 0 {
			t.Fatalf("direct Stopped did not mark played: %#v", p)
		}
	})
}

func TestPlaybackWatchCacheSupersededSessionCannotImplicitStart(t *testing.T) {
	cache := &playbackWatchCache{}
	src := playbackWatchSource{ServerID: "s1", OriginalItemID: "i1", MediaSourceID: "m1"}
	sessA := playbackWatchSession{ProxyUserID: "u1", PlaybackDeviceID: "dA", PlaySessionID: "pA", Source: src}
	sessB := playbackWatchSession{ProxyUserID: "u1", PlaybackDeviceID: "dB", PlaySessionID: "pB", Source: src}
	keyA := playbackWatchCacheKey{VirtualItemID: "v1", Session: sessA}
	keyB := playbackWatchCacheKey{VirtualItemID: "v1", Session: sessB}

	// A PlaybackInfo -> A Started -> A Progress.
	cache.remember(keyA, WatchProgress{ItemType: "Movie"}, playbackRuntimeCandidate{Source: src, Ticks: 1000, SingleMediaSource: true}, false)
	omittedA := keyA
	omittedA.Session.Source.MediaSourceID = ""
	cache.remember(omittedA, WatchProgress{ItemType: "Movie"}, playbackRuntimeCandidate{Source: src, Ticks: 1000, SingleMediaSource: true}, false)

	startA := cache.admit(keyA, playbackWatchStarted)
	if startA == nil || !cache.confirmStarted(startA, sessA) {
		t.Fatal("failed to start session A")
	}
	var saved int64
	if err := cache.commitAdmitted(startA, WatchProgress{ItemType: "Movie"}, playbackWatchEvent{
		Kind: playbackWatchStarted, Source: src, Position: validPlaybackTicks(10),
	}, sessA, func() error { saved = 10; return nil }); err != nil {
		t.Fatal(err)
	}
	progA := cache.admit(keyA, playbackWatchProgress)
	if progA == nil {
		t.Fatal("failed to admit progress for A")
	}
	if err := cache.commitAdmitted(progA, WatchProgress{ItemType: "Movie"}, playbackWatchEvent{
		Kind: playbackWatchProgress, Source: src, Position: validPlaybackTicks(200),
	}, sessA, func() error { saved = 200; return nil }); err != nil {
		t.Fatal(err)
	}

	// B PlaybackInfo -> B Started -> B Stopped.
	cache.remember(keyB, WatchProgress{ItemType: "Movie"}, playbackRuntimeCandidate{Source: src, Ticks: 1000, SingleMediaSource: true}, false)
	startB := cache.admit(keyB, playbackWatchStarted)
	if startB == nil || !cache.confirmStarted(startB, sessB) {
		t.Fatal("failed to start session B")
	}
	if err := cache.commitAdmitted(startB, WatchProgress{ItemType: "Movie"}, playbackWatchEvent{
		Kind: playbackWatchStarted, Source: src, Position: validPlaybackTicks(500),
	}, sessB, func() error { saved = 500; return nil }); err != nil {
		t.Fatal(err)
	}
	stopB := cache.admit(keyB, playbackWatchStopped)
	if stopB == nil {
		t.Fatal("failed to admit stopped for B")
	}
	if err := cache.commitAdmitted(stopB, WatchProgress{ItemType: "Movie"}, playbackWatchEvent{
		Kind: playbackWatchStopped, Source: src, Position: validPlaybackTicks(777),
	}, sessB, func() error { saved = 777; return nil }); err != nil {
		t.Fatal(err)
	}

	// Delayed A Progress (full key and omitted MediaSourceId) and A Stopped MUST be rejected.
	for _, tc := range []struct {
		name string
		key  playbackWatchCacheKey
		kind playbackWatchEventKind
	}{
		{"delayed A Progress", keyA, playbackWatchProgress},
		{"delayed A Progress omitted mediaSource", omittedA, playbackWatchProgress},
		{"delayed A Stopped", keyA, playbackWatchStopped},
	} {
		if adm := cache.admit(tc.key, tc.kind); adm != nil {
			t.Fatalf("%s unexpectedly admitted after B superseded A: %#v", tc.name, adm)
		}
	}
	if saved != 777 {
		t.Fatalf("saved=%d, want B's final state 777", saved)
	}
}

func TestPlaybackWatchCacheFinishFetchCannotImplicitStart(t *testing.T) {
	cache := &playbackWatchCache{}
	src := playbackWatchSource{ServerID: "s1", OriginalItemID: "i1", MediaSourceID: "m1"}
	sess := playbackWatchSession{ProxyUserID: "u1", PlaybackDeviceID: "d1", PlaySessionID: "p1", Source: src}
	key := playbackWatchCacheKey{VirtualItemID: "v1", Session: sess}

	// Simulate an entry populated ONLY by finishFetch (no PlaybackInfo remember).
	snap, ok := cache.begin(key, playbackWatchStarted)
	if !ok {
		t.Fatal("begin failed")
	}
	if !cache.claimFetch(snap, playbackWatchStarted) {
		t.Fatal("claimFetch failed")
	}
	cache.finishFetch(snap, WatchProgress{ItemType: "Movie"}, playbackRuntimeCandidate{Source: src, Ticks: 1000, SingleMediaSource: true}, false, true)

	if adm := cache.admit(key, playbackWatchProgress); adm != nil {
		t.Fatalf("finishFetch-only entry must not authorize implicit Progress start: %#v", adm)
	}
	if adm := cache.admit(key, playbackWatchStopped); adm != nil {
		t.Fatalf("finishFetch-only entry must not authorize implicit Stopped start: %#v", adm)
	}
}

func TestPlaybackWatchCacheConcurrentStartedAndImplicitProgressOrStopped(t *testing.T) {
	t.Run("started finishes first then implicit progress commits", func(t *testing.T) {
		cache := &playbackWatchCache{}
		src := playbackWatchSource{ServerID: "s1", OriginalItemID: "i1", MediaSourceID: "m1"}
		sess := playbackWatchSession{ProxyUserID: "u1", PlaybackDeviceID: "d1", PlaySessionID: "p1", Source: src}
		key := playbackWatchCacheKey{VirtualItemID: "v1", Session: sess}
		cache.remember(key, WatchProgress{ItemType: "Movie"}, playbackRuntimeCandidate{Source: src, Ticks: 1000, SingleMediaSource: true}, false)

		started := cache.admit(key, playbackWatchStarted)
		prog := cache.admit(key, playbackWatchProgress)
		if started == nil || prog == nil || !prog.ImplicitStart {
			t.Fatalf("unexpected admissions: started=%#v prog=%#v", started, prog)
		}

		var saved int64
		if !cache.confirmStarted(started, sess) {
			t.Fatal("confirmStarted failed")
		}
		if err := cache.commitAdmitted(started, WatchProgress{ItemType: "Movie"}, playbackWatchEvent{
			Kind: playbackWatchStarted, Source: src, Position: validPlaybackTicks(10),
		}, sess, func() error { saved = 10; return nil }); err != nil {
			t.Fatal(err)
		}
		if err := cache.commitAdmitted(prog, WatchProgress{ItemType: "Movie"}, playbackWatchEvent{
			Kind: playbackWatchProgress, Source: src, Position: validPlaybackTicks(320),
		}, sess, func() error { saved = 320; return nil }); err != nil {
			t.Fatal(err)
		}
		if saved != 320 {
			t.Fatalf("implicit Progress after explicit Started was dropped: saved=%d want=320", saved)
		}
	})

	t.Run("implicit progress finishes first then older started is dropped", func(t *testing.T) {
		cache := &playbackWatchCache{}
		src := playbackWatchSource{ServerID: "s1", OriginalItemID: "i1", MediaSourceID: "m1"}
		sess := playbackWatchSession{ProxyUserID: "u1", PlaybackDeviceID: "d1", PlaySessionID: "p1", Source: src}
		key := playbackWatchCacheKey{VirtualItemID: "v1", Session: sess}
		cache.remember(key, WatchProgress{ItemType: "Movie"}, playbackRuntimeCandidate{Source: src, Ticks: 1000, SingleMediaSource: true}, false)

		started := cache.admit(key, playbackWatchStarted)
		prog := cache.admit(key, playbackWatchProgress)
		if started == nil || prog == nil || !prog.ImplicitStart {
			t.Fatalf("unexpected admissions: started=%#v prog=%#v", started, prog)
		}

		var saved int64
		if err := cache.commitAdmitted(prog, WatchProgress{ItemType: "Movie"}, playbackWatchEvent{
			Kind: playbackWatchProgress, Source: src, Position: validPlaybackTicks(320),
		}, sess, func() error { saved = 320; return nil }); err != nil {
			t.Fatal(err)
		}
		if cache.confirmStarted(started, sess) {
			t.Fatal("older Started must not overwrite newer committed implicit Progress")
		}
		if saved != 320 {
			t.Fatalf("saved=%d want=320", saved)
		}
	})

	t.Run("started finishes first then implicit stopped commits and releases lease", func(t *testing.T) {
		idStore, err := NewIDStore(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer idStore.Close()
		app := &App{
			IDStore:         idStore,
			PlaybackLimiter: NewPlaybackLimiter(),
		}
		itemID := app.IDStore.GetOrCreateVirtualID("i1", "s1")
		src := playbackWatchSource{ServerID: "s1", OriginalItemID: "i1", MediaSourceID: "m1"}
		sess := playbackWatchSession{ProxyUserID: "u1", PlaybackDeviceID: "d1", PlaySessionID: "p1", Source: src}
		key := playbackWatchCacheKey{VirtualItemID: itemID, Session: sess}
		app.watchPlayback.remember(key, WatchProgress{ItemType: "Movie"}, playbackRuntimeCandidate{Source: src, Ticks: 1000, SingleMediaSource: true}, false)

		if res := app.PlaybackLimiter.Reserve("u1", "s1", "d1", itemID, "p1"); !res.Allowed {
			t.Fatal("failed to acquire playback lease")
		}
		rev := app.PlaybackLimiter.PlaybackRevision("u1", "s1", "d1", itemID, "p1")
		if rev == 0 {
			t.Fatal("expected non-zero lease revision")
		}

		started := app.watchPlayback.admit(key, playbackWatchStarted)
		stopped := app.watchPlayback.admit(key, playbackWatchStopped)
		if started == nil || stopped == nil || !stopped.ImplicitStart {
			t.Fatalf("unexpected admissions: started=%#v stopped=%#v", started, stopped)
		}

		if !app.watchPlayback.confirmStarted(started, sess) {
			t.Fatal("confirmStarted failed")
		}
		var saved int64
		if err := app.watchPlayback.commitAdmitted(started, WatchProgress{ItemType: "Movie"}, playbackWatchEvent{
			Kind: playbackWatchStarted, Source: src, Position: validPlaybackTicks(10),
		}, sess, func() error { saved = 10; return nil }); err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Stopped", nil)
		ctx := context.WithValue(req.Context(), playbackWatchAdmissionContextKey{}, stopped)
		ctx = context.WithValue(ctx, playbackWatchLeaseContextKey{}, &playbackWatchLeaseSnapshot{
			UserID: "u1", ItemID: itemID, ServerID: "s1", DeviceID: "d1", PlaySessionID: "p1", Revision: rev,
		})
		req = req.WithContext(ctx)

		// Even while state is still active, stopAdmittedPlaybackLease permits the matched implicit Stopped generation.
		if !app.stopAdmittedPlaybackLease(req, "s1", "p1") {
			t.Fatal("stopAdmittedPlaybackLease refused matching implicit Stopped lease")
		}
		if err := app.watchPlayback.commitAdmitted(stopped, WatchProgress{ItemType: "Movie"}, playbackWatchEvent{
			Kind: playbackWatchStopped, Source: src, Position: validPlaybackTicks(950),
		}, sess, func() error { saved = 950; return nil }); err != nil {
			t.Fatal(err)
		}
		if saved != 950 {
			t.Fatalf("saved=%d want=950", saved)
		}
	})
}

func TestOptionAUserStateFallbackStopsOnAuthorizationRevoked(t *testing.T) {
	for _, revokeMode := range []string{"revoke-server-b", "disable-user"} {
		t.Run(revokeMode, func(t *testing.T) {
			enteredA := make(chan struct{})
			releaseA := make(chan struct{})
			var releaseAOnce sync.Once
			unlockA := func() { releaseAOnce.Do(func() { close(releaseA) }) }
			var secondaryHits atomic.Int32

			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName" {
					_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
					return
				}
				if r.Method == http.MethodPost && r.URL.Path == "/Users/user-a/FavoriteItems/item-a" {
					close(enteredA)
					<-releaseA
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				http.NotFound(w, r)
			}))
			defer primary.Close()
			defer unlockA()

			secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName" {
					_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-b", "User": map[string]any{"Id": "user-b"}})
					return
				}
				if r.Method == http.MethodPost && r.URL.Path == "/Users/user-b/FavoriteItems/item-b" {
					secondaryHits.Add(1)
					_ = json.NewEncoder(w).Encode(map[string]any{"ItemId": "item-b", "IsFavorite": true})
					return
				}
				http.NotFound(w, r)
			}))
			defer secondary.Close()

			withTempAppConfig(t, dualUpstreamConfig(primary.URL, secondary.URL), func(app *App, handler http.Handler) {
				adminToken := loginTokenAs(t, handler, "admin", "secret")
				clients := app.Upstream.Clients()
				serverA, serverB := clients[0].ID, clients[1].ID

				rr := doAuthJSON(t, handler, http.MethodPost, "/admin/api/users", map[string]any{
					"username":       "dual-user",
					"password":       "password123",
					"allowedServers": []string{serverA, serverB},
				}, adminToken)
				if rr.Code != http.StatusCreated {
					t.Fatalf("create user status=%d body=%s", rr.Code, rr.Body.String())
				}
				userToken := loginTokenAs(t, handler, "dual-user", "password123")
				userID := watchUserID(t, app, "dual-user")

				mergedItem := app.IDStore.GetOrCreateVirtualID("item-a", serverA)
				app.IDStore.AssociateAdditionalInstance(mergedItem, "item-b", serverB)

				done := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					done <- doAuthJSON(t, handler, http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/FavoriteItems/"+mergedItem, nil, userToken)
				}()

				select {
				case <-enteredA:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for server A request")
				}
				var updateBody map[string]any
				if revokeMode == "revoke-server-b" {
					updateBody = map[string]any{"allowedServers": []string{serverA}}
				} else {
					updateBody = map[string]any{"enabled": false}
				}
				updateRR := doAuthJSON(t, handler, http.MethodPut, "/admin/api/users/"+userID, updateBody, adminToken)
				if updateRR.Code != http.StatusOK {
					t.Fatalf("admin update status=%d body=%s", updateRR.Code, updateRR.Body.String())
				}
				unlockA()

				var got *httptest.ResponseRecorder
				select {
				case got = <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for FavoriteItems response")
				}
				if got.Code != http.StatusForbidden {
					t.Fatalf("fallback after %s status=%d want=403 body=%s", revokeMode, got.Code, got.Body.String())
				}
				if secondaryHits.Load() != 0 {
					t.Fatalf("server B received %d requests after %s, want 0", secondaryHits.Load(), revokeMode)
				}
				if row := app.WatchStore.GetProgress(userID, mergedItem); row != nil && row.IsFavorite {
					t.Fatalf("revoked request persisted local favorite: %#v", row)
				}
			})
		})
	}
}

func TestOptionAStaleFavoriteCannotOverwriteNewerLocalState(t *testing.T) {
	enteredTrue := make(chan struct{})
	releaseTrue := make(chan struct{})
	var releaseTrueOnce sync.Once
	unlockTrue := func() { releaseTrueOnce.Do(func() { close(releaseTrue) }) }

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodPost && r.URL.Path == "/Users/user-a/FavoriteItems/item-a":
			close(enteredTrue)
			<-releaseTrue
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == http.MethodDelete && r.URL.Path == "/Users/user-a/FavoriteItems/item-a":
			_ = json.NewEncoder(w).Encode(map[string]any{"ItemId": "item-a", "IsFavorite": false})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/Items/item-a"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "item-a", "Type": "Movie", "Name": "Race Movie"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	defer unlockTrue()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		info := app.Auth.ValidateToken(token)
		itemID := app.IDStore.GetOrCreateVirtualID("item-a", app.Upstream.Clients()[0].ID)

		doneTrue := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			doneTrue <- doAuthJSON(t, handler, http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/FavoriteItems/"+itemID, nil, token)
		}()

		select {
		case <-enteredTrue:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Favorite(true) upstream entry")
		}
		falseRR := doAuthJSON(t, handler, http.MethodDelete, "/Users/"+app.Auth.ProxyUserID()+"/FavoriteItems/"+itemID, nil, token)
		if falseRR.Code != http.StatusOK {
			t.Fatalf("Favorite(false) status=%d body=%s", falseRR.Code, falseRR.Body.String())
		}
		unlockTrue()

		var trueRR *httptest.ResponseRecorder
		select {
		case trueRR = <-doneTrue:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Favorite(true) response")
		}
		if trueRR.Code != http.StatusOK {
			t.Fatalf("Favorite(true) fallback status=%d body=%s", trueRR.Code, trueRR.Body.String())
		}
		var dto map[string]any
		if err := json.Unmarshal(trueRR.Body.Bytes(), &dto); err != nil {
			t.Fatal(err)
		}
		if dto["IsFavorite"] != false {
			t.Fatalf("stale Favorite(true) synthesized DTO IsFavorite=%v, want false", dto["IsFavorite"])
		}
		row := app.WatchStore.GetProgress(info.UserID, itemID)
		if row == nil || row.IsFavorite {
			t.Fatalf("stale Favorite(true) overwrote newer false: %#v", row)
		}
	})
}

func TestSessionStoppedAndUserDataNormalizeFloatTicksEndToEnd(t *testing.T) {
	var seenStoppedPos, seenStoppedRT atomic.Value
	var seenUserDataPos, seenUserDataRT atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodPost && r.URL.Path == "/Sessions/Playing/Stopped":
			var raw map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			seenStoppedPos.Store(string(raw["PositionTicks"]))
			seenStoppedRT.Store(string(raw["RunTimeTicks"]))
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/Users/user-a/Items/item-a/UserData":
			var raw map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			seenUserDataPos.Store(string(raw["PlaybackPositionTicks"]))
			seenUserDataRT.Store(string(raw["RunTimeTicks"]))
			_ = json.NewEncoder(w).Encode(map[string]any{"ItemId": "item-a", "PlaybackPositionTicks": 600})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/user-a/Items/item-a":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "item-a", "Type": "Movie", "Name": "Float Movie", "RunTimeTicks": 1000})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, phase1DPlaybackConfig(upstream.URL, 1), func(app *App, handler http.Handler) {
		token, info, itemID, _ := phase7BSeedSessionState(t, app, handler)

		// Stopped with integral float ticks 950.0 / 1000.0 -> normalized and auto-played!
		rawStopped := `{"ItemId":"` + itemID + `","PlaySessionId":"play-a","MediaSourceId":"ms-a","PositionTicks":950.0,"RunTimeTicks":1000.0}`
		req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Stopped", strings.NewReader(rawStopped))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Emby-Token", token)
		req.Header.Set("X-Emby-Device-Id", "xbox-001")
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("Stopped status=%d body=%s", rr.Code, rr.Body.String())
		}
		if got, _ := seenStoppedPos.Load().(string); got != "950" {
			t.Fatalf("Stopped forwarded PositionTicks=%q, want 950", got)
		}
		if got, _ := seenStoppedRT.Load().(string); got != "1000" {
			t.Fatalf("Stopped forwarded RunTimeTicks=%q, want 1000", got)
		}
		progress := app.WatchStore.GetProgress(info.UserID, itemID)
		if progress == nil || !progress.Played {
			t.Fatalf("Stopped with float ticks 950.0/1000.0 did not auto-mark Played: %#v", progress)
		}

		// UserData with integral float ticks 600.0 / 1000.0 -> normalized and persisted!
		rawUD := `{"Played":false,"PlaybackPositionTicks":600.0,"RunTimeTicks":1000.0}`
		reqUD := httptest.NewRequest(http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/Items/"+itemID+"/UserData", strings.NewReader(rawUD))
		reqUD.Header.Set("Content-Type", "application/json")
		reqUD.Header.Set("X-Emby-Token", token)
		rrUD := httptest.NewRecorder()
		handler.ServeHTTP(rrUD, reqUD)
		if rrUD.Code != http.StatusOK {
			t.Fatalf("UserData status=%d body=%s", rrUD.Code, rrUD.Body.String())
		}
		if got, _ := seenUserDataPos.Load().(string); got != "600" {
			t.Fatalf("UserData forwarded PlaybackPositionTicks=%q, want 600", got)
		}
		if got, _ := seenUserDataRT.Load().(string); got != "1000" {
			t.Fatalf("UserData forwarded RunTimeTicks=%q, want 1000", got)
		}
		progress = app.WatchStore.GetProgress(info.UserID, itemID)
		if progress == nil || progress.PositionTicks != 600 || progress.RuntimeTicks != 1000 {
			t.Fatalf("UserData with float ticks did not persist 600/1000: %#v", progress)
		}
	})
}

func TestUserStateErrorsAndLogsRedactUpstreamSecrets(t *testing.T) {
	const secretBody = "super-secret-upstream-token-xyz"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName" {
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(secretBody))
	}))
	parsedURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	upstreamHost := parsedURL.Host

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		regularToken := createRegularUser(t, handler)
		itemID := app.IDStore.GetOrCreateVirtualID("item-a", app.Upstream.Clients()[0].ID)

		assertNoLeakedLogs := func(entries []LogEntry, phase string) {
			t.Helper()
			for _, entry := range entries {
				if strings.Contains(entry.Message, secretBody) {
					t.Fatalf("log [%s] leaked upstream secret during %s: %s", entry.Level, phase, entry.Message)
				}
				if !strings.Contains(entry.Message, upstreamHost) {
					continue
				}
				// upstream.go logs full origin URLs only on non-user-state routes
				// (AuthenticateByName DEBUG trace and metadata GET /Users/{uid}/Items/{id}?Fields=ProviderIds).
				// All user-state mutation logs (PlayedItems/FavoriteItems/UserData) and all other logs
				// must never contain upstream host/URL at any log level.
				isNonUserStateUpstreamLog := !strings.Contains(entry.Message, "PlayedItems") &&
					!strings.Contains(entry.Message, "FavoriteItems") &&
					!strings.Contains(entry.Message, "UserData") &&
					((strings.EqualFold(entry.Level, "debug") && strings.Contains(entry.Message, "/Users/AuthenticateByName")) ||
						((strings.EqualFold(entry.Level, "debug") || strings.EqualFold(entry.Level, "error")) &&
							strings.Contains(entry.Message, "?Fields=ProviderIds")))
				if !isNonUserStateUpstreamLog {
					t.Fatalf("log [%s] leaked upstream host/URL during %s: %s", entry.Level, phase, entry.Message)
				}
			}
		}

		// Admin responses must be fixed client-safe message with HTTP 500.
		for _, tc := range []struct {
			method string
			path   string
			body   any
		}{
			{http.MethodPost, "/Users/" + app.Auth.ProxyUserID() + "/PlayedItems/" + itemID, nil},
			{http.MethodPost, "/Users/" + app.Auth.ProxyUserID() + "/FavoriteItems/" + itemID, nil},
			{http.MethodPost, "/Users/" + app.Auth.ProxyUserID() + "/Items/" + itemID + "/UserData", map[string]any{"Played": true}},
		} {
			rr := doAuthJSON(t, handler, tc.method, tc.path, tc.body, adminToken)
			if rr.Code != http.StatusInternalServerError {
				t.Fatalf("admin %s %s status=%d want=500", tc.method, tc.path, rr.Code)
			}
			text := rr.Body.String()
			if !strings.Contains(text, "Upstream user state request failed") {
				t.Fatalf("admin %s %s missing fixed safe message: %s", tc.method, tc.path, text)
			}
			if strings.Contains(text, secretBody) || strings.Contains(text, upstreamHost) {
				t.Fatalf("admin %s %s leaked upstream secret/host: %s", tc.method, tc.path, text)
			}
		}

		// Regular user HTTP 500 logs only numeric status; no log at any level may leak secret/host.
		rr := doAuthJSON(t, handler, http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/FavoriteItems/"+itemID, nil, regularToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("regular FavoriteItems 500 fallback status=%d body=%s", rr.Code, rr.Body.String())
		}
		entries := app.Logger.Entries(0)
		assertNoLeakedLogs(entries, "HTTP 500")
		foundStatus := false
		for _, entry := range entries {
			if strings.EqualFold(entry.Level, "warn") &&
				strings.Contains(entry.Message, "FavoriteItems upstream error") && strings.Contains(entry.Message, "status 500") {
				foundStatus = true
			}
		}
		if !foundStatus {
			t.Fatal("WARN log missing numeric status 500")
		}

		// Close upstream to force a transport error; no log at any level may leak secret/host/URL.
		upstream.Close()
		rr = doAuthJSON(t, handler, http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/FavoriteItems/"+itemID, nil, regularToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("regular FavoriteItems transport fallback status=%d body=%s", rr.Code, rr.Body.String())
		}
		entries = app.Logger.Entries(0)
		assertNoLeakedLogs(entries, "transport error")
		foundTransport := false
		for _, entry := range entries {
			if strings.EqualFold(entry.Level, "warn") &&
				strings.Contains(entry.Message, "FavoriteItems upstream error") && strings.Contains(entry.Message, "upstream session request failed") {
				foundTransport = true
			}
		}
		if !foundTransport {
			t.Fatal("WARN log missing classified transport error message")
		}
	})
}

func TestOptionASameServerMergedInstancesFallback(t *testing.T) {
	var a1Hits, a2Hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodPost && r.URL.Path == "/Users/user-a/PlayedItems/item-a1":
			a1Hits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == http.MethodPost && r.URL.Path == "/Users/user-a/PlayedItems/item-a2":
			a2Hits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"ItemId": "item-a2", "Played": true})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/Items/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "item-a1", "Type": "Movie", "Name": "Merged Same-Server Movie"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		info := app.Auth.ValidateToken(token)
		serverA := app.Upstream.Clients()[0].ID

		mergedItem := app.IDStore.GetOrCreateVirtualID("item-a1", serverA)
		app.IDStore.AssociateAdditionalInstance(mergedItem, "item-a2", serverA)

		rr := doAuthJSON(t, handler, http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/PlayedItems/"+mergedItem, nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("same-server merged fallback status=%d body=%s", rr.Code, rr.Body.String())
		}
		if a1Hits.Load() != 1 || a2Hits.Load() != 1 {
			t.Fatalf("expected item-a1=1 item-a2=1, got %d/%d", a1Hits.Load(), a2Hits.Load())
		}
		var payload map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if payload["ItemId"] == "item-a2" {
			t.Fatalf("same-server fallback response ItemId not rewritten: %#v", payload)
		}
		row := app.WatchStore.GetProgress(info.UserID, mergedItem)
		if row == nil || !row.Played {
			t.Fatalf("same-server merged fallback did not persist Played=true: %#v", row)
		}
	})
}

func TestOptionAPlayedAndPositionSequencing(t *testing.T) {
	t.Run("delayed PlayedItems does not clear newer UserData position", func(t *testing.T) {
		enteredPlayed := make(chan struct{})
		releasePlayed := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releasePlayed) }) }

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
				_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
			case r.Method == http.MethodPost && r.URL.Path == "/Users/user-a/PlayedItems/item-a":
				close(enteredPlayed)
				<-releasePlayed
				w.WriteHeader(http.StatusInternalServerError)
			case r.Method == http.MethodPost && r.URL.Path == "/Users/user-a/Items/item-a/UserData":
				_ = json.NewEncoder(w).Encode(map[string]any{"ItemId": "item-a", "PlaybackPositionTicks": 500})
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/Items/item-a"):
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": "item-a", "Type": "Movie", "Name": "Seq Movie", "RunTimeTicks": 1000})
			default:
				http.NotFound(w, r)
			}
		}))
		defer upstream.Close()
		defer release()

		withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			info := app.Auth.ValidateToken(token)
			itemID := app.IDStore.GetOrCreateVirtualID("item-a", app.Upstream.Clients()[0].ID)

			donePlayed := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				donePlayed <- doAuthJSON(t, handler, http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/PlayedItems/"+itemID, nil, token)
			}()

			select {
			case <-enteredPlayed:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for PlayedItems upstream entry")
			}
			udRR := doAuthJSON(t, handler, http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/Items/"+itemID+"/UserData", map[string]any{
				"PlaybackPositionTicks": 500,
				"RunTimeTicks":          1000,
			}, token)
			if udRR.Code != http.StatusOK {
				t.Fatalf("UserData status=%d body=%s", udRR.Code, udRR.Body.String())
			}
			release()

			var playedRR *httptest.ResponseRecorder
			select {
			case playedRR = <-donePlayed:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for PlayedItems response")
			}
			if playedRR.Code != http.StatusOK {
				t.Fatalf("PlayedItems fallback status=%d body=%s", playedRR.Code, playedRR.Body.String())
			}
			var dto map[string]any
			if err := json.Unmarshal(playedRR.Body.Bytes(), &dto); err != nil {
				t.Fatal(err)
			}
			if got, _ := numericInt64(dto["PlaybackPositionTicks"]); got != 500 {
				t.Fatalf("stale PlayedItems DTO PlaybackPositionTicks=%v want=500", dto["PlaybackPositionTicks"])
			}
			row := app.WatchStore.GetProgress(info.UserID, itemID)
			if row == nil || row.PositionTicks != 500 {
				t.Fatalf("delayed PlayedItems cleared newer UserData position: %#v", row)
			}
		})
	})

	t.Run("delayed UserData position does not restore after newer PlayedItems reset", func(t *testing.T) {
		enteredUD := make(chan struct{})
		releaseUD := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseUD) }) }

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
				_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok-a", "User": map[string]any{"Id": "user-a"}})
			case r.Method == http.MethodPost && r.URL.Path == "/Users/user-a/Items/item-a/UserData":
				close(enteredUD)
				<-releaseUD
				w.WriteHeader(http.StatusInternalServerError)
			case r.Method == http.MethodPost && r.URL.Path == "/Users/user-a/PlayedItems/item-a":
				_ = json.NewEncoder(w).Encode(map[string]any{"ItemId": "item-a", "Played": true})
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/Items/item-a"):
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": "item-a", "Type": "Movie", "Name": "Seq Movie", "RunTimeTicks": 1000})
			default:
				http.NotFound(w, r)
			}
		}))
		defer upstream.Close()
		defer release()

		withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			info := app.Auth.ValidateToken(token)
			itemID := app.IDStore.GetOrCreateVirtualID("item-a", app.Upstream.Clients()[0].ID)

			doneUD := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				doneUD <- doAuthJSON(t, handler, http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/Items/"+itemID+"/UserData", map[string]any{
					"PlaybackPositionTicks": 500,
					"RunTimeTicks":          1000,
				}, token)
			}()

			select {
			case <-enteredUD:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for UserData upstream entry")
			}
			playedRR := doAuthJSON(t, handler, http.MethodPost, "/Users/"+app.Auth.ProxyUserID()+"/PlayedItems/"+itemID, nil, token)
			if playedRR.Code != http.StatusOK {
				t.Fatalf("PlayedItems status=%d body=%s", playedRR.Code, playedRR.Body.String())
			}
			release()

			var udRR *httptest.ResponseRecorder
			select {
			case udRR = <-doneUD:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for UserData response")
			}
			if udRR.Code != http.StatusOK {
				t.Fatalf("UserData fallback status=%d body=%s", udRR.Code, udRR.Body.String())
			}
			var dto map[string]any
			if err := json.Unmarshal(udRR.Body.Bytes(), &dto); err != nil {
				t.Fatal(err)
			}
			if dto["Played"] != true {
				t.Fatalf("stale UserData DTO Played=%v want=true", dto["Played"])
			}
			if got, _ := numericInt64(dto["PlaybackPositionTicks"]); got != 0 {
				t.Fatalf("stale UserData DTO PlaybackPositionTicks=%v want=0", dto["PlaybackPositionTicks"])
			}
			row := app.WatchStore.GetProgress(info.UserID, itemID)
			if row == nil || !row.Played || row.PositionTicks != 0 {
				t.Fatalf("delayed UserData restored position after PlayedItems reset: %#v", row)
			}
		})
	})
}

func TestPlaybackWatchCacheEvictedMultiSourceCannotImplicitStart(t *testing.T) {
	cache := &playbackWatchCache{}
	src1 := playbackWatchSource{ServerID: "s1", OriginalItemID: "i1", MediaSourceID: "m1"}
	src2 := playbackWatchSource{ServerID: "s1", OriginalItemID: "i1", MediaSourceID: "m2"}
	sess1 := playbackWatchSession{ProxyUserID: "u1", PlaybackDeviceID: "d1", PlaySessionID: "p1", Source: src1}
	sess2 := playbackWatchSession{ProxyUserID: "u1", PlaybackDeviceID: "d1", PlaySessionID: "p1", Source: src2}
	key1 := playbackWatchCacheKey{VirtualItemID: "v1", Session: sess1}
	key2 := playbackWatchCacheKey{VirtualItemID: "v1", Session: sess2}

	// Multi-source PlaybackInfo sets SingleMediaSource: false on both entries.
	cache.remember(key1, WatchProgress{ItemType: "Movie"}, playbackRuntimeCandidate{Source: src1, Ticks: 1000, SingleMediaSource: false}, false)
	cache.remember(key2, WatchProgress{ItemType: "Movie"}, playbackRuntimeCandidate{Source: src2, Ticks: 1000, SingleMediaSource: false}, false)

	// Simulate cache eviction of one source; only m2 remains.
	cache.mu.Lock()
	delete(cache.entries, key1)
	cache.mu.Unlock()

	omitted := playbackWatchCacheKey{VirtualItemID: "v1", Session: playbackWatchSession{
		ProxyUserID: "u1", PlaybackDeviceID: "d1", PlaySessionID: "p1",
		Source: playbackWatchSource{ServerID: "s1", OriginalItemID: "i1"},
	}}
	if got := cache.admit(omitted, playbackWatchProgress); got != nil {
		t.Fatalf("evicting one source from multi-source PlaybackInfo must not turn omitted MediaSourceId into implicit start, got %#v", got)
	}
}

func TestPlaybackWatchCacheUserStateSeqEvictionAndCanonicalChange(t *testing.T) {
	cache := &playbackWatchCache{}

	s1 := cache.beginUserStateMutation("u1", "item-1")
	s2 := cache.beginUserStateMutation("u1", "item-2")
	if s2 <= s1 {
		t.Fatalf("expected strictly increasing global sequence, got s1=%d s2=%d", s1, s2)
	}

	cache.mu.Lock()
	cache.recordUserStateAspectLocked("u1", "item-1", "item-1", "played", s1)
	cache.evictUserStateSeqLocked(playbackWatchSharedKey{UserID: "u1", ItemID: "item-1"}, cache.userStateSeq[playbackWatchSharedKey{UserID: "u1", ItemID: "item-1"}])
	if cache.userStateAspectAllowedLocked("u1", "item-1", "item-1", "played", s1) {
		cache.mu.Unlock()
		t.Fatal("evicted stale sequence must be rejected when key is absent")
	}
	if !cache.userStateAspectAllowedLocked("u1", "item-1", "item-1", "played", s2) {
		cache.mu.Unlock()
		t.Fatal("newer sequence above eviction watermark must be allowed")
	}
	// Recreating the evicted entry with a newer favorite mutation must NOT
	// erase eviction watermark protection for unpopulated played/position aspects.
	cache.recordUserStateAspectLocked("u1", "item-1", "item-1", "favorite", s2)
	if cache.userStateAspectAllowedLocked("u1", "item-1", "item-1", "played", s1) {
		cache.mu.Unlock()
		t.Fatal("stale played mutation must stay rejected after favorite recreated evicted entry")
	}
	if cache.userStateAspectAllowedLocked("u1", "item-1", "item-1", "position", s1) {
		cache.mu.Unlock()
		t.Fatal("stale position mutation must stay rejected after favorite recreated evicted entry")
	}
	cache.recordUserStateAspectLocked("u1", "item-alias", "item-merged", "played", s2)
	if cache.userStateAspectAllowedLocked("u1", "item-alias", "item-alias", "played", s1) {
		cache.mu.Unlock()
		t.Fatal("stale mutation on initial canonical ID must be rejected after merged commit")
	}
	if cache.userStateAspectAllowedLocked("u1", "item-other", "item-merged", "played", s1) {
		cache.mu.Unlock()
		t.Fatal("stale mutation against new canonical ID must be rejected")
	}
	cache.mu.Unlock()

	s3 := cache.beginUserStateMutation("u1", "item-1")
	if s3 <= s2 {
		t.Fatalf("sequence counter reset after eviction: s2=%d s3=%d", s2, s3)
	}
}
