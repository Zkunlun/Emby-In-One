package backend

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testResolvedHasOriginalID(resolved *ResolvedID, serverID, origID string) bool {
	if resolved == nil {
		return false
	}
	if resolved.ServerID == serverID && resolved.OriginalID == origID {
		return true
	}
	for _, o := range resolved.OtherInstances {
		if o.ServerID == serverID && o.OriginalID == origID {
			return true
		}
	}
	return false
}

func staleTestMovieCandidate(serverID, itemID, msID, tmdb string) mergeCandidate {
	raw := map[string]any{
		"Id":             itemID,
		"Type":           "Movie",
		"Name":           "FYMS Migrated Movie",
		"ProductionYear": 2024,
		"ProviderIds":    map[string]any{"Tmdb": tmdb},
		"RunTimeTicks":   int64(72000000000),
		"MediaSources": []any{
			map[string]any{
				"Id":           msID,
				"Name":         "1080p",
				"Container":    "mp4",
				"Protocol":     "File",
				"RunTimeTicks": int64(72000000000),
			},
		},
	}
	return newMergeCandidate(serverID, raw, nil, true)
}

func staleTestPlaceholderCandidate(serverID, itemID, tmdb string) mergeCandidate {
	raw := map[string]any{
		"Id":             itemID,
		"Type":           "Movie",
		"Name":           "FYMS Migrated Movie",
		"ProductionYear": 2024,
		"ProviderIds":    map[string]any{"Tmdb": tmdb},
		"RunTimeTicks":   int64(72000000000),
	}
	return newMergeCandidate(serverID, raw, nil, false)
}

func staleTestSeriesCandidate(serverID, itemID, tmdb string) mergeCandidate {
	raw := map[string]any{
		"Id":             itemID,
		"Type":           "Series",
		"Name":           "FYMS Migrated Series",
		"ProductionYear": 2024,
		"ProviderIds":    map[string]any{"Tmdb": tmdb},
	}
	return newMergeCandidate(serverID, raw, nil, true)
}

func staleTestDoReq(t *testing.T, handler http.Handler, method, path string, body any, token, deviceID string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		buf = *bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("X-Emby-Token", token)
	if deviceID != "" {
		req.Header.Set("X-Emby-Device-Id", deviceID)
	}
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	return rr
}

// Force a persisted work-identity-v2 group where deadNum (without MediaSourceID)
// sits at index 0 ahead of liveUUID (with MediaSourceID), matching the real
// DMIT production state after upstream switched ID format.
func seedDeadNumericPrimaryGroup(t *testing.T, app *App, serverID, deadNum, liveUUID, liveMSID, tmdb string, withDeadMS bool) string {
	t.Helper()
	oldCand := staleTestPlaceholderCandidate(serverID, deadNum, tmdb)
	if withDeadMS {
		oldCand = staleTestMovieCandidate(serverID, deadNum, "ms-old-num", tmdb)
	}
	newCand := staleTestMovieCandidate(serverID, liveUUID, liveMSID, tmdb)
	vID, err := app.IDStore.RegisterMergeItem(oldCand, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.IDStore.AssociateMergePair(oldCand, newCand, "", liveMSID, vID); err != nil {
		t.Fatal(err)
	}
	// Ensure deadNum is explicitly first in group.Members to reproduce DMIT state.
	app.IDStore.mu.Lock()
	g := cloneMergeGroup(app.IDStore.storedMergeGroupLocked(vID))
	var oldMembers, newMembers []mergeStoredMember
	for _, m := range g.Members {
		if m.Ref.ItemID == deadNum {
			oldMembers = append(oldMembers, m)
		} else {
			newMembers = append(newMembers, m)
		}
	}
	g.Members = append(oldMembers, newMembers...)
	if err := app.IDStore.db.withWriteTx(func() error { return app.IDStore.writeMergeGroupSQL(g, nil) }); err != nil {
		app.IDStore.mu.Unlock()
		t.Fatal(err)
	}
	app.IDStore.publishMergeGroupLocked(g, nil)
	app.IDStore.mu.Unlock()
	return vID
}

func TestStaleSameServerPlaybackInfoReplacesAndMigratesWatchProgress(t *testing.T) {
	const (
		deadNum  = "12345"
		liveUUID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		liveMS   = "ms-fyms-uuid-1"
		tmdb     = "777001"
	)

	t.Run("without explicit MediaSourceId replaces dead primary and migrates watch progress", func(t *testing.T) {
		var oldDetailHits, newDetailHits, oldPlayHits, newPlayHits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
				_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
			case r.Method == http.MethodGet && r.URL.Path == "/Users/u1/Items/"+deadNum:
				oldDetailHits.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "Invalid item id"})
			case r.Method == http.MethodGet && r.URL.Path == "/Users/u1/Items/"+liveUUID:
				newDetailHits.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id": liveUUID, "Type": "Movie", "Name": "FYMS Migrated Movie",
					"ProductionYear": 2024, "ProviderIds": map[string]any{"Tmdb": tmdb},
					"RunTimeTicks": int64(72000000000),
					"MediaSources": []any{map[string]any{"Id": liveMS, "Name": "1080p", "Container": "mp4", "Protocol": "File", "RunTimeTicks": int64(72000000000)}},
				})
			case r.URL.Path == "/Items/"+deadNum+"/PlaybackInfo":
				oldPlayHits.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "Invalid item id"})
			case r.URL.Path == "/Items/"+liveUUID+"/PlaybackInfo":
				newPlayHits.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"PlaySessionId": "ps-live-1",
					"MediaSources":  []any{map[string]any{"Id": liveMS, "Name": "1080p", "Container": "mp4", "Protocol": "File", "RunTimeTicks": int64(72000000000)}},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer upstream.Close()

		withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			userID := app.Auth.ValidateToken(token).UserID
			serverID := app.Upstream.Clients()[0].ID

			vID := seedDeadNumericPrimaryGroup(t, app, serverID, deadNum, liveUUID, liveMS, tmdb, false)
			deadHandle, err := app.IDStore.GetMergeMediaSourceID(serverID, deadNum, "ms-old-stale")
			if err != nil {
				t.Fatal(err)
			}

			// Seed watch progress pointing to the old numeric ID.
			if err := app.WatchStore.RecordProgress(&WatchProgress{
				ProxyUserID:      userID,
				VirtualItemID:    vID,
				ServerID:         serverID,
				OriginalItemID:   deadNum,
				ItemType:         "Movie",
				Name:             "FYMS Migrated Movie",
				PositionTicks:    3600000000,
				RuntimeTicks:     72000000000,
				Played:           true,
				IsFavorite:       true,
				LastPlayed:       1700000000000,
				UpdatedAt:        1700000001000,
				HiddenFromResume: true,
			}); err != nil {
				t.Fatal(err)
			}
			// Also seed an episode row whose series_original_id points to deadNum.
			if err := app.WatchStore.RecordProgress(&WatchProgress{
				ProxyUserID:      userID,
				VirtualItemID:    "ep-child-virtual",
				ServerID:         serverID,
				OriginalItemID:   "ep-orig-1",
				ItemType:         "Episode",
				SeriesVirtualID:  vID,
				SeriesOriginalID: deadNum,
				PositionTicks:    123456,
			}); err != nil {
				t.Fatal(err)
			}

			rr := staleTestDoReq(t, handler, http.MethodPost, "/Items/"+vID+"/PlaybackInfo", map[string]any{}, token, "dev-1")
			if rr.Code != http.StatusOK {
				t.Fatalf("PlaybackInfo status=%d body=%s (oldDetail=%d newDetail=%d oldPlay=%d newPlay=%d)",
					rr.Code, rr.Body.String(), oldDetailHits.Load(), newDetailHits.Load(), oldPlayHits.Load(), newPlayHits.Load())
			}

			// In-memory group must have replaced deadNum with liveUUID.
			resolved := app.IDStore.ResolveVirtualID(vID)
			if resolved == nil || resolved.OriginalID != liveUUID || len(resolved.OtherInstances) != 0 {
				t.Fatalf("expected primary=%s with no dead sibling, got %+v", liveUUID, resolved)
			}
			if app.IDStore.ResolveVirtualID(deadHandle) != nil {
				t.Fatalf("expected stale media-source handle %s to be deleted from memory", deadHandle)
			}

			// Watch progress must keep all fields and migrate original_item_id / series_original_id.
			wp := app.WatchStore.GetProgress(userID, vID)
			if wp == nil || wp.OriginalItemID != liveUUID || wp.PositionTicks != 3600000000 || !wp.Played || !wp.IsFavorite || wp.LastPlayed != 1700000000000 || !wp.HiddenFromResume {
				t.Fatalf("watch progress not migrated cleanly: %+v", wp)
			}
			epWP := app.WatchStore.GetProgress(userID, "ep-child-virtual")
			if epWP == nil || epWP.SeriesOriginalID != liveUUID || epWP.PositionTicks != 123456 {
				t.Fatalf("episode series_original_id not migrated cleanly: %+v", epWP)
			}

			// Verify persistence across IDStore reload.
			dataDir := app.ConfigStore.Snapshot().DataDir
			reloaded, err := NewIDStore(dataDir, nil, serverID)
			if err != nil {
				t.Fatalf("reload IDStore failed: %v", err)
			}
			defer reloaded.Close()
			got := reloaded.ResolveVirtualID(vID)
			if got == nil || got.OriginalID != liveUUID || len(got.OtherInstances) != 0 {
				t.Fatalf("after reload expected primary=%s with no dead sibling, got %+v", liveUUID, got)
			}
			if reloaded.ResolveVirtualID(deadHandle) != nil {
				t.Fatalf("after reload expected stale handle %s deleted", deadHandle)
			}
		})
	})

	t.Run("with explicit MediaSourceId skips dead numeric prepare and succeeds", func(t *testing.T) {
		var oldDetailHits, oldPlayHits, newPlayHits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
				_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
			case r.Method == http.MethodGet && r.URL.Path == "/Users/u1/Items/"+deadNum:
				oldDetailHits.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "Invalid item id"})
			case r.Method == http.MethodGet && r.URL.Path == "/Users/u1/Items/"+liveUUID:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Id": liveUUID, "Type": "Movie", "Name": "FYMS Migrated Movie",
					"MediaSources": []any{map[string]any{"Id": liveMS, "Name": "1080p", "Container": "mp4", "Protocol": "File"}},
				})
			case r.URL.Path == "/Items/"+deadNum+"/PlaybackInfo":
				oldPlayHits.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "Invalid item id"})
			case r.URL.Path == "/Items/"+liveUUID+"/PlaybackInfo":
				newPlayHits.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"PlaySessionId": "ps-live-exp",
					"MediaSources":  []any{map[string]any{"Id": liveMS, "Name": "1080p", "Container": "mp4", "Protocol": "File"}},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer upstream.Close()

		withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			serverID := app.Upstream.Clients()[0].ID

			vID := seedDeadNumericPrimaryGroup(t, app, serverID, deadNum, liveUUID, liveMS, tmdb, false)
			virtualMS, err := app.IDStore.GetMergeMediaSourceID(serverID, liveUUID, liveMS)
			if err != nil {
				t.Fatal(err)
			}

			rr := staleTestDoReq(t, handler, http.MethodPost, "/Items/"+vID+"/PlaybackInfo?MediaSourceId="+virtualMS, map[string]any{}, token, "dev-1")
			if rr.Code != http.StatusOK {
				t.Fatalf("PlaybackInfo explicit MS status=%d body=%s", rr.Code, rr.Body.String())
			}
			if oldDetailHits.Load() != 0 {
				t.Fatalf("expected dead numeric detail NOT to be called when explicit live MS was given, got %d", oldDetailHits.Load())
			}
			if oldPlayHits.Load() != 0 || newPlayHits.Load() != 1 {
				t.Fatalf("expected oldPlay=0 newPlay=1, got %d/%d", oldPlayHits.Load(), newPlayHits.Load())
			}
		})
	})
}

func TestStaleSameServerNonStaleErrorsDoNotDeleteOldID(t *testing.T) {
	const (
		oldNum   = "54321"
		liveUUID = "11111111-2222-3333-4444-555555555555"
		liveMS   = "ms-live-nonstale"
		tmdb     = "777002"
	)

	cases := []struct {
		name   string
		status int
		delay  time.Duration
	}{
		{name: "http500", status: http.StatusInternalServerError},
		{name: "http401", status: http.StatusUnauthorized},
		{name: "http403", status: http.StatusForbidden},
		{name: "timeout", delay: 300 * time.Millisecond},
	}

	for _, tc := range cases {
		t.Run("PlaybackInfo/"+tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
					_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
				case r.URL.Path == "/Users/u1/Items/"+oldNum || r.URL.Path == "/Items/"+oldNum+"/PlaybackInfo":
					if tc.delay > 0 {
						select {
						case <-time.After(tc.delay):
						case <-r.Context().Done():
							return
						}
						if tc.status == 0 {
							return
						}
					}
					w.WriteHeader(tc.status)
					_ = json.NewEncoder(w).Encode(map[string]any{"message": "transient error"})
				case r.Method == http.MethodGet && r.URL.Path == "/Users/u1/Items/"+liveUUID:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Id": liveUUID, "Type": "Movie", "Name": "FYMS Migrated Movie",
						"ProductionYear": 2024, "ProviderIds": map[string]any{"Tmdb": tmdb},
						"MediaSources": []any{map[string]any{"Id": liveMS, "Name": "1080p", "Container": "mp4", "Protocol": "File"}},
					})
				case r.URL.Path == "/Items/"+liveUUID+"/PlaybackInfo":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"PlaySessionId": "ps-ns",
						"MediaSources":  []any{map[string]any{"Id": liveMS, "Name": "1080p", "Container": "mp4", "Protocol": "File"}},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()

			cfg := singleUpstreamConfig(upstream.URL)
			withTempAppConfig(t, cfg, func(app *App, handler http.Handler) {
				token := createRegularUser(t, handler)
				serverID := app.Upstream.Clients()[0].ID
				if tc.delay > 0 {
					app.Upstream.Clients()[0].timeouts.API = 80
					app.Upstream.Clients()[0].timeouts.Global = 80
				}
				vID := seedDeadNumericPrimaryGroup(t, app, serverID, oldNum, liveUUID, liveMS, tmdb, false)

				rr := staleTestDoReq(t, handler, http.MethodPost, "/Items/"+vID+"/PlaybackInfo", map[string]any{}, token, "dev-1")
				if rr.Code != http.StatusOK {
					t.Fatalf("PlaybackInfo status=%d body=%s", rr.Code, rr.Body.String())
				}
				// oldNum MUST still exist in the group because error was NOT 400/404.
				resolved := app.IDStore.ResolveVirtualID(vID)
				if !testResolvedHasOriginalID(resolved, serverID, oldNum) {
					t.Fatalf("non-stale error %s deleted oldNum %s: %+v", tc.name, oldNum, resolved)
				}
			})
		})

		t.Run("Detail/"+tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
					_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
				case r.URL.Path == "/Items/"+oldNum || r.URL.Path == "/Users/u1/Items/"+oldNum:
					if tc.delay > 0 {
						select {
						case <-time.After(tc.delay):
						case <-r.Context().Done():
							return
						}
						if tc.status == 0 {
							return
						}
					}
					w.WriteHeader(tc.status)
					_ = json.NewEncoder(w).Encode(map[string]any{"message": "transient error"})
				case r.URL.Path == "/Items/"+liveUUID || r.URL.Path == "/Users/u1/Items/"+liveUUID:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Id": liveUUID, "Type": "Movie", "Name": "FYMS Migrated Movie",
						"ProductionYear": 2024, "ProviderIds": map[string]any{"Tmdb": tmdb},
						"MediaSources": []any{map[string]any{"Id": liveMS, "Name": "1080p", "Container": "mp4", "Protocol": "File"}},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()

			withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
				token := createRegularUser(t, handler)
				serverID := app.Upstream.Clients()[0].ID
				if tc.delay > 0 {
					app.Upstream.Clients()[0].timeouts.API = 80
					app.Upstream.Clients()[0].timeouts.Global = 80
				}
				vID := seedDeadNumericPrimaryGroup(t, app, serverID, oldNum, liveUUID, liveMS, tmdb, false)

				rr := staleTestDoReq(t, handler, http.MethodGet, "/Items/"+vID, nil, token, "dev-1")
				if rr.Code != http.StatusOK {
					t.Fatalf("Detail status=%d body=%s", rr.Code, rr.Body.String())
				}
				resolved := app.IDStore.ResolveVirtualID(vID)
				if !testResolvedHasOriginalID(resolved, serverID, oldNum) {
					t.Fatalf("non-stale error %s deleted oldNum %s: %+v", tc.name, oldNum, resolved)
				}
			})
		})
	}
}

func TestStaleSameServerMergeObservedItemsPromotesNewID(t *testing.T) {
	store, err := NewIDStore(t.TempDir(), nil, "server-a", "server-b")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	oldA := staleTestMovieCandidate("server-a", "1001", "ms-a-old", "888001")
	oldB := staleTestMovieCandidate("server-b", "b-1", "ms-b-1", "888001")
	vID, err := store.AssociateMergePair(oldA, oldB, "ms-a-old", "ms-b-1", "")
	if err != nil {
		t.Fatal(err)
	}

	// Now a new UUID for server-a merges into the existing group.
	newA := staleTestMovieCandidate("server-a", "uuid-a-new", "ms-a-new", "888001")
	if _, err := store.AssociateMergePair(oldB, newA, "ms-b-1", "ms-a-new", vID); err != nil {
		t.Fatal(err)
	}

	insts := mergeGroupInstances(store.ResolveMergeGroup(vID))
	if len(insts) != 3 {
		t.Fatalf("expected 3 instances, got %+v", insts)
	}
	// New UUID for server-a must precede old numeric ID for server-a,
	// while cross-server ordering (server-a before server-b) stays unchanged.
	if insts[0] != (AdditionalInstance{ServerID: "server-a", OriginalID: "uuid-a-new"}) ||
		insts[1] != (AdditionalInstance{ServerID: "server-a", OriginalID: "1001"}) ||
		insts[2] != (AdditionalInstance{ServerID: "server-b", OriginalID: "b-1"}) {
		t.Fatalf("unexpected ordering: %+v", insts)
	}

	// Both same-server versions remain valid and addressable.
	if !store.MergeMemberAllowed(vID, "server-a", "1001", "ms-a-old") ||
		!store.MergeMemberAllowed(vID, "server-a", "uuid-a-new", "ms-a-new") {
		t.Fatalf("expected both same-server versions preserved")
	}

	// Also verify mergeGroupInstances promotes Members ahead of LegacyItems for the same server.
	legacyGroup := &mergeStoredGroup{
		VirtualID: "legacy-v1",
		MediaType: "Movie",
		Policy:    mergePolicyWork,
		LegacyItems: []AdditionalInstance{
			{ServerID: "server-b", OriginalID: "b-legacy"},
			{ServerID: "server-a", OriginalID: "old-num-legacy"},
		},
		Members: []mergeStoredMember{
			{Ref: mergeVersionRef{ServerID: "server-a", ItemID: "uuid-member-new", MediaSourceID: "ms-new"}},
		},
	}
	legacyInsts := mergeGroupInstances(legacyGroup)
	if len(legacyInsts) != 3 ||
		legacyInsts[0] != (AdditionalInstance{ServerID: "server-b", OriginalID: "b-legacy"}) ||
		legacyInsts[1] != (AdditionalInstance{ServerID: "server-a", OriginalID: "uuid-member-new"}) ||
		legacyInsts[2] != (AdditionalInstance{ServerID: "server-a", OriginalID: "old-num-legacy"}) {
		t.Fatalf("mergeGroupInstances legacy promotion failed: %+v", legacyInsts)
	}
}

func TestStaleSameServerSessionLifecycleSendsLiveUUID(t *testing.T) {
	const (
		deadNum  = "99999"
		liveUUID = "aaaaaaaa-1111-2222-3333-444444444444"
		liveMS   = "ms-live-session"
		tmdb     = "777003"
	)

	var mu sync.Mutex
	var gotIDs []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/u1/Items/"+liveUUID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": liveUUID, "Type": "Movie", "Name": "Session UUID Movie",
				"ProductionYear": 2024, "ProviderIds": map[string]any{"Tmdb": tmdb},
				"RunTimeTicks": int64(72000000000),
				"MediaSources": []any{map[string]any{"Id": liveMS, "Name": "1080p", "Container": "mp4", "Protocol": "File", "RunTimeTicks": int64(72000000000)}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/u1/Items/"+deadNum:
			w.WriteHeader(http.StatusInternalServerError) // Keep deadNum in group so we test session ID selection directly!
		case r.URL.Path == "/Items/"+liveUUID+"/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "ps-uuid-1",
				"MediaSources":  []any{map[string]any{"Id": liveMS, "Name": "1080p", "Container": "mp4", "Protocol": "File", "RunTimeTicks": int64(72000000000)}},
			})
		case strings.HasPrefix(r.URL.Path, "/Sessions/Playing"):
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			id, _ := payload["ItemId"].(string)
			mu.Lock()
			gotIDs = append(gotIDs, r.URL.Path+"="+id)
			mu.Unlock()
			if id == deadNum {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := app.Auth.ValidateToken(token).UserID
		serverID := app.Upstream.Clients()[0].ID

		vID := seedDeadNumericPrimaryGroup(t, app, serverID, deadNum, liveUUID, liveMS, tmdb, false)
		virtualMS, err := app.IDStore.GetMergeMediaSourceID(serverID, liveUUID, liveMS)
		if err != nil {
			t.Fatal(err)
		}

		// Start PlaybackInfo with explicit UUID MediaSourceId so deadNum remains in the group.
		rr := staleTestDoReq(t, handler, http.MethodPost, "/Items/"+vID+"/PlaybackInfo?MediaSourceId="+virtualMS, map[string]any{}, token, "dev-s")
		if rr.Code != http.StatusOK {
			t.Fatalf("PlaybackInfo status=%d body=%s", rr.Code, rr.Body.String())
		}
		var pb map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &pb); err != nil {
			t.Fatal(err)
		}
		playSessionID, _ := pb["PlaySessionId"].(string)

		for _, step := range []struct {
			path  string
			ticks int64
		}{
			{"/Sessions/Playing", 0},
			{"/Sessions/Playing/Progress", 6000000000},
			{"/Sessions/Playing/Stopped", 9000000000},
		} {
			resp := staleTestDoReq(t, handler, http.MethodPost, step.path, map[string]any{
				"ItemId":        vID,
				"MediaSourceId": virtualMS,
				"PlaySessionId": playSessionID,
				"PositionTicks": step.ticks,
			}, token, "dev-s")
			if resp.Code != http.StatusNoContent {
				t.Fatalf("%s status=%d body=%s", step.path, resp.Code, resp.Body.String())
			}
		}

		mu.Lock()
		defer mu.Unlock()
		want := []string{
			"/Sessions/Playing=" + liveUUID,
			"/Sessions/Playing/Progress=" + liveUUID,
			"/Sessions/Playing/Stopped=" + liveUUID,
		}
		if len(gotIDs) != len(want) {
			t.Fatalf("session upstream calls=%v, want %v", gotIDs, want)
		}
		for i := range want {
			if gotIDs[i] != want[i] {
				t.Fatalf("call[%d]=%s, want %s", i, gotIDs[i], want[i])
			}
		}

		wp := app.WatchStore.GetProgress(userID, vID)
		if wp == nil || wp.PositionTicks != 9000000000 || wp.OriginalItemID != liveUUID {
			t.Fatalf("expected persisted progress 9000000000 on %s, got %+v", liveUUID, wp)
		}
	})
}

func TestStaleSameServerMergeItemDetailWithExplicitMediaSourceID(t *testing.T) {
	const (
		deadNum  = "22222"
		liveUUID = "bbbbbbbb-1111-2222-3333-444444444444"
		liveMS   = "ms-detail-uuid"
		tmdb     = "777004"
	)
	var oldHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
		case r.URL.Path == "/Items/"+deadNum || r.URL.Path == "/Users/u1/Items/"+deadNum:
			oldHits.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "Invalid item id"})
		case r.URL.Path == "/Items/"+liveUUID || r.URL.Path == "/Users/u1/Items/"+liveUUID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": liveUUID, "Type": "Movie", "Name": "Detail UUID Movie",
				"ProductionYear": 2024, "ProviderIds": map[string]any{"Tmdb": tmdb},
				"MediaSources": []any{map[string]any{"Id": liveMS, "Name": "1080p", "Container": "mp4", "Protocol": "File"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID

		vID := seedDeadNumericPrimaryGroup(t, app, serverID, deadNum, liveUUID, liveMS, tmdb, false)
		virtualMS, err := app.IDStore.GetMergeMediaSourceID(serverID, liveUUID, liveMS)
		if err != nil {
			t.Fatal(err)
		}

		// With explicit MediaSourceId, deadNum detail must NOT be called before selectAuthorizedMediaSource.
		rr := staleTestDoReq(t, handler, http.MethodGet, "/Items/"+vID+"?MediaSourceId="+virtualMS, nil, token, "dev-d")
		if rr.Code != http.StatusOK {
			t.Fatalf("detail explicit MS status=%d body=%s", rr.Code, rr.Body.String())
		}
		if oldHits.Load() != 0 {
			t.Fatalf("expected 0 hits to dead numeric item, got %d", oldHits.Load())
		}

		// Without explicit MediaSourceId, detail hits both, ignores 400, returns 200, and replaces deadNum.
		rr2 := staleTestDoReq(t, handler, http.MethodGet, "/Items/"+vID, nil, token, "dev-d")
		if rr2.Code != http.StatusOK {
			t.Fatalf("detail status=%d body=%s", rr2.Code, rr2.Body.String())
		}
		resolved := app.IDStore.ResolveVirtualID(vID)
		if resolved == nil || resolved.OriginalID != liveUUID || len(resolved.OtherInstances) != 0 {
			t.Fatalf("expected dead numeric replaced by %s, got %+v", liveUUID, resolved)
		}
	})
}

func TestStaleSameServerSingleInstanceRouteFallbacks(t *testing.T) {
	const (
		deadNum    = "33333"
		liveUUID   = "cccccccc-1111-2222-3333-444444444444"
		liveMS     = "ms-fallback-uuid"
		deadSeason = "44444"
		liveSeason = "dddddddd-1111-2222-3333-444444444444"
		tmdb       = "777005"
	)

	makeServer := func(t *testing.T, extra func(w http.ResponseWriter, r *http.Request) bool) *httptest.Server {
		t.Helper()
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName" {
				_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
				return
			}
			if extra(w, r) {
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(s.Close)
		return s
	}

	t.Run("Similar", func(t *testing.T) {
		up := makeServer(t, func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/Items/"+deadNum+"/Similar" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"message": "Invalid item id"})
				return true
			}
			if r.URL.Path == "/Items/"+liveUUID+"/Similar" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items":            []any{map[string]any{"Id": "sim-1", "Name": "Sim Movie", "Type": "Movie"}},
					"TotalRecordCount": 1,
				})
				return true
			}
			return false
		})
		withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			serverID := app.Upstream.Clients()[0].ID
			vID := seedDeadNumericPrimaryGroup(t, app, serverID, deadNum, liveUUID, liveMS, tmdb, false)
			rr := staleTestDoReq(t, handler, http.MethodGet, "/Items/"+vID+"/Similar", nil, token, "d")
			if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Sim Movie") {
				t.Fatalf("Similar status=%d body=%s", rr.Code, rr.Body.String())
			}
			if got := app.IDStore.ResolveVirtualID(vID); got == nil || got.OriginalID != liveUUID || len(got.OtherInstances) != 0 {
				t.Fatalf("Similar did not replace stale ID: %+v", got)
			}
		})
	})

	t.Run("ThemeMedia", func(t *testing.T) {
		up := makeServer(t, func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/Items/"+deadNum+"/ThemeMedia" {
				w.WriteHeader(http.StatusNotFound)
				return true
			}
			if r.URL.Path == "/Items/"+liveUUID+"/ThemeMedia" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ThemeVideosResult":     map[string]any{"Items": []any{map[string]any{"Id": "tv-1", "Name": "Theme1", "Type": "Video"}}, "TotalRecordCount": 1},
					"ThemeSongsResult":      map[string]any{"Items": []any{}, "TotalRecordCount": 0},
					"SoundtrackSongsResult": map[string]any{"Items": []any{}, "TotalRecordCount": 0},
				})
				return true
			}
			return false
		})
		withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			serverID := app.Upstream.Clients()[0].ID
			vID := seedDeadNumericPrimaryGroup(t, app, serverID, deadNum, liveUUID, liveMS, tmdb, false)
			rr := staleTestDoReq(t, handler, http.MethodGet, "/Items/"+vID+"/ThemeMedia", nil, token, "d")
			if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Theme1") {
				t.Fatalf("ThemeMedia status=%d body=%s", rr.Code, rr.Body.String())
			}
			if got := app.IDStore.ResolveVirtualID(vID); got == nil || got.OriginalID != liveUUID || len(got.OtherInstances) != 0 {
				t.Fatalf("ThemeMedia did not replace stale ID: %+v", got)
			}
		})
	})

	t.Run("UserItemsParentId", func(t *testing.T) {
		up := makeServer(t, func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/Users/u1/Items" {
				p := r.URL.Query().Get("ParentId")
				if p == deadNum {
					w.WriteHeader(http.StatusBadRequest)
					return true
				}
				if p == liveUUID {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Items":            []any{map[string]any{"Id": "child-1", "Name": "Child Item", "Type": "Movie"}},
						"TotalRecordCount": 1,
					})
					return true
				}
			}
			return false
		})
		withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			userID := app.Auth.ValidateToken(token).UserID
			serverID := app.Upstream.Clients()[0].ID
			vID := app.IDStore.GetOrCreateVirtualID(deadNum, serverID)
			app.IDStore.AssociateAdditionalInstance(vID, liveUUID, serverID)
			rr := staleTestDoReq(t, handler, http.MethodGet, "/Users/"+userID+"/Items?ParentId="+vID, nil, token, "d")
			if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Child Item") {
				t.Fatalf("UserItems ParentId status=%d body=%s", rr.Code, rr.Body.String())
			}
			if got := app.IDStore.ResolveVirtualID(vID); got == nil || got.OriginalID != liveUUID || len(got.OtherInstances) != 0 {
				t.Fatalf("UserItems ParentId did not replace stale ID: %+v", got)
			}
		})
	})

	t.Run("UserItemsLatestParentId", func(t *testing.T) {
		up := makeServer(t, func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/Users/u1/Items/Latest" {
				p := r.URL.Query().Get("ParentId")
				if p == deadNum {
					w.WriteHeader(http.StatusNotFound)
					return true
				}
				if p == liveUUID {
					_ = json.NewEncoder(w).Encode([]any{map[string]any{"Id": "lat-1", "Name": "Latest Item", "Type": "Movie"}})
					return true
				}
			}
			return false
		})
		withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			userID := app.Auth.ValidateToken(token).UserID
			serverID := app.Upstream.Clients()[0].ID
			vID := app.IDStore.GetOrCreateVirtualID(deadNum, serverID)
			app.IDStore.AssociateAdditionalInstance(vID, liveUUID, serverID)
			rr := staleTestDoReq(t, handler, http.MethodGet, "/Users/"+userID+"/Items/Latest?ParentId="+vID, nil, token, "d")
			if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Latest Item") {
				t.Fatalf("Latest ParentId status=%d body=%s", rr.Code, rr.Body.String())
			}
			if got := app.IDStore.ResolveVirtualID(vID); got == nil || got.OriginalID != liveUUID || len(got.OtherInstances) != 0 {
				t.Fatalf("Latest ParentId did not replace stale ID: %+v", got)
			}
		})
	})

	t.Run("LocalNextUp", func(t *testing.T) {
		up := makeServer(t, func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/Shows/"+deadNum+"/Episodes" {
				w.WriteHeader(http.StatusBadRequest)
				return true
			}
			if r.URL.Path == "/Shows/"+liveUUID+"/Episodes" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []any{
						map[string]any{"Id": "ep-1", "Type": "Episode", "SeriesId": liveUUID, "Name": "Ep 1", "ParentIndexNumber": 1, "IndexNumber": 1},
						map[string]any{"Id": "ep-2", "Type": "Episode", "SeriesId": liveUUID, "Name": "Ep 2", "ParentIndexNumber": 1, "IndexNumber": 2},
					},
					"TotalRecordCount": 2,
				})
				return true
			}
			return false
		})
		withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			userID := app.Auth.ValidateToken(token).UserID
			serverID := app.Upstream.Clients()[0].ID

			oldS := staleTestSeriesCandidate(serverID, deadNum, "99100")
			newS := staleTestSeriesCandidate(serverID, liveUUID, "99100")
			seriesVID, err := app.IDStore.RegisterMergeItem(oldS, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := app.IDStore.AssociateMergePair(oldS, newS, "", "", seriesVID); err != nil {
				t.Fatal(err)
			}
			// Put deadNum first to simulate stale primary.
			app.IDStore.mu.Lock()
			g := cloneMergeGroup(app.IDStore.storedMergeGroupLocked(seriesVID))
			if len(g.Members) == 2 && g.Members[0].Ref.ItemID == liveUUID {
				g.Members[0], g.Members[1] = g.Members[1], g.Members[0]
				_ = app.IDStore.db.withWriteTx(func() error { return app.IDStore.writeMergeGroupSQL(g, nil) })
				app.IDStore.publishMergeGroupLocked(g, nil)
			}
			app.IDStore.mu.Unlock()

			epVID := app.IDStore.GetOrCreateVirtualID("ep-1", serverID)
			if err := app.WatchStore.RecordProgress(&WatchProgress{
				ProxyUserID:       userID,
				VirtualItemID:     epVID,
				ServerID:          serverID,
				OriginalItemID:    "ep-1",
				ItemType:          "Episode",
				SeriesVirtualID:   seriesVID,
				SeriesOriginalID:  deadNum,
				SeriesName:        "FYMS Migrated Series",
				ParentIndexNumber: 1,
				IndexNumber:       1,
				Played:            true,
				LastPlayed:        1700000000000,
			}); err != nil {
				t.Fatal(err)
			}

			rr := staleTestDoReq(t, handler, http.MethodGet, "/Shows/NextUp?SeriesId="+seriesVID, nil, token, "d")
			if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Ep 2") {
				t.Fatalf("NextUp SeriesId status=%d body=%s", rr.Code, rr.Body.String())
			}
			if got := app.IDStore.ResolveVirtualID(seriesVID); got == nil || got.OriginalID != liveUUID || len(got.OtherInstances) != 0 {
				t.Fatalf("NextUp did not replace stale series ID: %+v", got)
			}

			// Re-seed stale primary for all-series NextUp path.
			if _, err := app.IDStore.AssociateMergePair(oldS, newS, "", "", seriesVID); err != nil {
				t.Fatal(err)
			}
			app.IDStore.mu.Lock()
			g = cloneMergeGroup(app.IDStore.storedMergeGroupLocked(seriesVID))
			if len(g.Members) == 2 && g.Members[0].Ref.ItemID == liveUUID {
				g.Members[0], g.Members[1] = g.Members[1], g.Members[0]
				_ = app.IDStore.db.withWriteTx(func() error { return app.IDStore.writeMergeGroupSQL(g, nil) })
				app.IDStore.publishMergeGroupLocked(g, nil)
			}
			app.IDStore.mu.Unlock()
			rrAll := staleTestDoReq(t, handler, http.MethodGet, "/Shows/NextUp", nil, token, "d")
			if rrAll.Code != http.StatusOK || !strings.Contains(rrAll.Body.String(), "Ep 2") {
				t.Fatalf("NextUp all-series status=%d body=%s", rrAll.Code, rrAll.Body.String())
			}
			if got := app.IDStore.ResolveVirtualID(seriesVID); got == nil || got.OriginalID != liveUUID || len(got.OtherInstances) != 0 {
				t.Fatalf("NextUp all-series did not replace stale series ID: %+v", got)
			}
		})
	})

	t.Run("Resume", func(t *testing.T) {
		var sawUUID atomic.Bool
		up := makeServer(t, func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/Items" {
				ids := r.URL.Query().Get("Ids")
				if strings.Contains(ids, liveUUID) {
					sawUUID.Store(true)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Items": []any{map[string]any{
							"Id": liveUUID, "Name": "Resume UUID Movie", "Type": "Movie",
							"MediaType": "Video", "RunTimeTicks": int64(72000000000),
							"ProviderIds":  map[string]any{"Tmdb": tmdb},
							"MediaSources": []any{map[string]any{"Id": liveMS, "RunTimeTicks": int64(72000000000)}},
						}},
					})
					return true
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
				return true
			}
			return false
		})
		withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			userID := app.Auth.ValidateToken(token).UserID
			serverID := app.Upstream.Clients()[0].ID
			vID := seedDeadNumericPrimaryGroup(t, app, serverID, deadNum, liveUUID, liveMS, tmdb, false)
			if err := app.WatchStore.RecordProgress(&WatchProgress{
				ProxyUserID:    userID,
				VirtualItemID:  vID,
				ServerID:       serverID,
				OriginalItemID: deadNum,
				ItemType:       "Movie",
				Name:           "Resume UUID Movie",
				PositionTicks:  3000000000,
				RuntimeTicks:   72000000000,
			}); err != nil {
				t.Fatal(err)
			}
			rr := staleTestDoReq(t, handler, http.MethodGet, "/Users/"+userID+"/Items/Resume", nil, token, "d")
			if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Resume UUID Movie") {
				t.Fatalf("Resume status=%d sawUUID=%v body=%s", rr.Code, sawUUID.Load(), rr.Body.String())
			}
		})
	})

	t.Run("MergeShowsEmptyAndSeasonId", func(t *testing.T) {
		up := makeServer(t, func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == "/Shows/"+deadNum+"/Seasons" {
				w.WriteHeader(http.StatusBadRequest)
				return true
			}
			if r.URL.Path == "/Shows/"+liveUUID+"/Seasons" {
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}, "TotalRecordCount": 0})
				return true
			}
			if r.URL.Path == "/Shows/"+liveUUID+"/Episodes" {
				sid := r.URL.Query().Get("SeasonId")
				if sid == deadSeason {
					w.WriteHeader(http.StatusNotFound)
					return true
				}
				if sid == liveSeason {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Items":            []any{map[string]any{"Id": "ep-s1", "Type": "Episode", "SeriesId": liveUUID, "Name": "Season UUID Ep", "ParentIndexNumber": 1, "IndexNumber": 1}},
						"TotalRecordCount": 1,
					})
					return true
				}
			}
			return false
		})
		withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			serverID := app.Upstream.Clients()[0].ID

			oldS := staleTestSeriesCandidate(serverID, deadNum, "99200")
			newS := staleTestSeriesCandidate(serverID, liveUUID, "99200")
			seriesVID, err := app.IDStore.RegisterMergeItem(oldS, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := app.IDStore.AssociateMergePair(oldS, newS, "", "", seriesVID); err != nil {
				t.Fatal(err)
			}
			// Put deadNum first.
			app.IDStore.mu.Lock()
			g := cloneMergeGroup(app.IDStore.storedMergeGroupLocked(seriesVID))
			if len(g.Members) == 2 && g.Members[0].Ref.ItemID == liveUUID {
				g.Members[0], g.Members[1] = g.Members[1], g.Members[0]
				_ = app.IDStore.db.withWriteTx(func() error { return app.IDStore.writeMergeGroupSQL(g, nil) })
				app.IDStore.publishMergeGroupLocked(g, nil)
			}
			app.IDStore.mu.Unlock()

			// Empty season response on liveUUID + 400 on deadNum must return 200 [] (NOT 502) and replace deadNum.
			rrEmpty := staleTestDoReq(t, handler, http.MethodGet, "/Shows/"+seriesVID+"/Seasons", nil, token, "d")
			if rrEmpty.Code != http.StatusOK {
				t.Fatalf("Shows/Seasons empty status=%d body=%s", rrEmpty.Code, rrEmpty.Body.String())
			}
			if got := app.IDStore.ResolveVirtualID(seriesVID); got == nil || got.OriginalID != liveUUID || len(got.OtherInstances) != 0 {
				t.Fatalf("Shows/Seasons did not replace stale series ID: %+v", got)
			}

			// SeasonId translation with deadSeason (404) + liveSeason (200).
			seasonVID := app.IDStore.GetOrCreateVirtualID(deadSeason, serverID)
			app.IDStore.AssociateAdditionalInstance(seasonVID, liveSeason, serverID)
			rrEp := staleTestDoReq(t, handler, http.MethodGet, "/Shows/"+seriesVID+"/Episodes?SeasonId="+seasonVID, nil, token, "d")
			if rrEp.Code != http.StatusOK || !strings.Contains(rrEp.Body.String(), "Season UUID Ep") {
				t.Fatalf("Shows/Episodes SeasonId status=%d body=%s", rrEp.Code, rrEp.Body.String())
			}
		})
	})
}
