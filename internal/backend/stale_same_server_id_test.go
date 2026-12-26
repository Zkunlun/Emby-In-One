package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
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

func testSeedEpisodeCandidate(serverID, itemID, seriesID, msID, tmdb string, seasonNum, epNum int) mergeCandidate {
	raw := map[string]any{
		"Id":                itemID,
		"Type":              "Episode",
		"Name":              "Ep",
		"SeriesId":          seriesID,
		"SeriesName":        "Test Series",
		"ParentIndexNumber": seasonNum,
		"IndexNumber":       epNum,
		"ProviderIds":       map[string]any{"Tmdb": tmdb},
		"RunTimeTicks":      int64(36000000000),
		"MediaSources": []any{
			map[string]any{
				"Id":           msID,
				"Name":         "1080p",
				"Container":    "mp4",
				"Protocol":     "File",
				"RunTimeTicks": int64(36000000000),
			},
		},
	}
	return newMergeCandidate(serverID, raw, nil, true)
}

func testPutMemberFirst(t *testing.T, app *App, vID, firstItemID string) {
	t.Helper()
	app.IDStore.mu.Lock()
	g := cloneMergeGroup(app.IDStore.storedMergeGroupLocked(vID))
	var first, rest []mergeStoredMember
	for _, m := range g.Members {
		if m.Ref.ItemID == firstItemID {
			first = append(first, m)
		} else {
			rest = append(rest, m)
		}
	}
	g.Members = append(first, rest...)
	if err := app.IDStore.db.withWriteTx(func() error { return app.IDStore.writeMergeGroupSQL(g, nil) }); err != nil {
		app.IDStore.mu.Unlock()
		t.Fatal(err)
	}
	app.IDStore.publishMergeGroupLocked(g, nil)
	app.IDStore.mu.Unlock()
}

func testSeedSeriesGroupDeadFirst(t *testing.T, app *App, serverID, deadID, liveID, tmdb string) string {
	t.Helper()
	oldS := staleTestSeriesCandidate(serverID, deadID, tmdb)
	newS := staleTestSeriesCandidate(serverID, liveID, tmdb)
	vID, err := app.IDStore.RegisterMergeItem(oldS, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.IDStore.AssociateMergePair(oldS, newS, "", "", vID); err != nil {
		t.Fatal(err)
	}
	testPutMemberFirst(t, app, vID, deadID)
	return vID
}

// Finding #3: HTTP 202 and malformed {} (and Detail with missing "Id") must never delete old IDs.
func TestStaleSameServerExact200AndPayloadValidation(t *testing.T) {
	const (
		deadNum  = "60001"
		liveUUID = "60000000-1111-2222-3333-444444444444"
		liveMS   = "ms-exact200"
		tmdb     = "780001"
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

	routes := []struct {
		name      string
		isSeries  bool
		status    int
		body      any
		call      func(handler http.Handler, token, userID, vID string) *httptest.ResponseRecorder
		matchLive func(r *http.Request) bool
		matchDead func(r *http.Request) bool
	}{
		{
			name:   "PlaybackInfo_202",
			status: http.StatusAccepted,
			body: map[string]any{
				"PlaySessionId": "ps-202",
				"MediaSources":  []any{map[string]any{"Id": liveMS, "Name": "1080p", "Container": "mp4", "Protocol": "File"}},
			},
			call: func(h http.Handler, tok, _, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodPost, "/Items/"+vID+"/PlaybackInfo", map[string]any{}, tok, "d1")
			},
			matchDead: func(r *http.Request) bool {
				return r.URL.Path == "/Items/"+deadNum+"/PlaybackInfo" || r.URL.Path == "/Users/u1/Items/"+deadNum
			},
			matchLive: func(r *http.Request) bool {
				return r.URL.Path == "/Items/"+liveUUID+"/PlaybackInfo" || r.URL.Path == "/Users/u1/Items/"+liveUUID
			},
		},
		{
			name:   "Detail_202",
			status: http.StatusAccepted,
			body:   map[string]any{"Id": liveUUID, "Type": "Movie", "Name": "M", "MediaSources": []any{map[string]any{"Id": liveMS}}},
			call: func(h http.Handler, tok, _, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Items/"+vID, nil, tok, "d1")
			},
			matchDead: func(r *http.Request) bool {
				return r.URL.Path == "/Items/"+deadNum || r.URL.Path == "/Users/u1/Items/"+deadNum
			},
			matchLive: func(r *http.Request) bool {
				return r.URL.Path == "/Items/"+liveUUID || r.URL.Path == "/Users/u1/Items/"+liveUUID
			},
		},
		{
			name:   "Detail_MissingId",
			status: http.StatusOK,
			body:   map[string]any{"Type": "Movie", "Name": "NoId", "MediaSources": []any{map[string]any{"Id": liveMS}}},
			call: func(h http.Handler, tok, _, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Items/"+vID, nil, tok, "d1")
			},
			matchDead: func(r *http.Request) bool {
				return r.URL.Path == "/Items/"+deadNum || r.URL.Path == "/Users/u1/Items/"+deadNum
			},
			matchLive: func(r *http.Request) bool {
				return r.URL.Path == "/Items/"+liveUUID || r.URL.Path == "/Users/u1/Items/"+liveUUID
			},
		},
		{
			name:   "Similar_202",
			status: http.StatusAccepted,
			body:   map[string]any{"Items": []any{map[string]any{"Id": "s1", "Type": "Movie"}}, "TotalRecordCount": 1},
			call: func(h http.Handler, tok, _, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Items/"+vID+"/Similar", nil, tok, "d1")
			},
			matchDead: func(r *http.Request) bool { return r.URL.Path == "/Items/"+deadNum+"/Similar" },
			matchLive: func(r *http.Request) bool { return r.URL.Path == "/Items/"+liveUUID+"/Similar" },
		},
		{
			name:   "Similar_Malformed",
			status: http.StatusOK,
			body:   map[string]any{},
			call: func(h http.Handler, tok, _, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Items/"+vID+"/Similar", nil, tok, "d1")
			},
			matchDead: func(r *http.Request) bool { return r.URL.Path == "/Items/"+deadNum+"/Similar" },
			matchLive: func(r *http.Request) bool { return r.URL.Path == "/Items/"+liveUUID+"/Similar" },
		},
		{
			name:   "ThemeMedia_202",
			status: http.StatusAccepted,
			body:   map[string]any{"ThemeVideosResult": map[string]any{"Items": []any{}, "TotalRecordCount": 0}},
			call: func(h http.Handler, tok, _, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Items/"+vID+"/ThemeMedia", nil, tok, "d1")
			},
			matchDead: func(r *http.Request) bool { return r.URL.Path == "/Items/"+deadNum+"/ThemeMedia" },
			matchLive: func(r *http.Request) bool { return r.URL.Path == "/Items/"+liveUUID+"/ThemeMedia" },
		},
		{
			name:   "ThemeMedia_Malformed",
			status: http.StatusOK,
			body:   map[string]any{},
			call: func(h http.Handler, tok, _, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Items/"+vID+"/ThemeMedia", nil, tok, "d1")
			},
			matchDead: func(r *http.Request) bool { return r.URL.Path == "/Items/"+deadNum+"/ThemeMedia" },
			matchLive: func(r *http.Request) bool { return r.URL.Path == "/Items/"+liveUUID+"/ThemeMedia" },
		},
		{
			name:   "UserItemsParentId_202",
			status: http.StatusAccepted,
			body:   map[string]any{"Items": []any{}, "TotalRecordCount": 0},
			call: func(h http.Handler, tok, uid, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Users/"+uid+"/Items?ParentId="+vID, nil, tok, "d1")
			},
			matchDead: func(r *http.Request) bool {
				return r.URL.Path == "/Users/u1/Items" && r.URL.Query().Get("ParentId") == deadNum
			},
			matchLive: func(r *http.Request) bool {
				return r.URL.Path == "/Users/u1/Items" && r.URL.Query().Get("ParentId") == liveUUID
			},
		},
		{
			name:   "UserItemsParentId_Malformed",
			status: http.StatusOK,
			body:   map[string]any{},
			call: func(h http.Handler, tok, uid, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Users/"+uid+"/Items?ParentId="+vID, nil, tok, "d1")
			},
			matchDead: func(r *http.Request) bool {
				return r.URL.Path == "/Users/u1/Items" && r.URL.Query().Get("ParentId") == deadNum
			},
			matchLive: func(r *http.Request) bool {
				return r.URL.Path == "/Users/u1/Items" && r.URL.Query().Get("ParentId") == liveUUID
			},
		},
		{
			name:   "LatestParentId_202",
			status: http.StatusAccepted,
			body:   []any{map[string]any{"Id": "lat-1", "Type": "Movie"}},
			call: func(h http.Handler, tok, uid, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Users/"+uid+"/Items/Latest?ParentId="+vID, nil, tok, "d1")
			},
			matchDead: func(r *http.Request) bool {
				return r.URL.Path == "/Users/u1/Items/Latest" && r.URL.Query().Get("ParentId") == deadNum
			},
			matchLive: func(r *http.Request) bool {
				return r.URL.Path == "/Users/u1/Items/Latest" && r.URL.Query().Get("ParentId") == liveUUID
			},
		},
		{
			name:   "LatestParentId_Malformed",
			status: http.StatusOK,
			body:   map[string]any{},
			call: func(h http.Handler, tok, uid, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Users/"+uid+"/Items/Latest?ParentId="+vID, nil, tok, "d1")
			},
			matchDead: func(r *http.Request) bool {
				return r.URL.Path == "/Users/u1/Items/Latest" && r.URL.Query().Get("ParentId") == deadNum
			},
			matchLive: func(r *http.Request) bool {
				return r.URL.Path == "/Users/u1/Items/Latest" && r.URL.Query().Get("ParentId") == liveUUID
			},
		},
		{
			name:     "Shows_202",
			isSeries: true,
			status:   http.StatusAccepted,
			body:     map[string]any{"Items": []any{}, "TotalRecordCount": 0},
			call: func(h http.Handler, tok, _, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Shows/"+vID+"/Seasons", nil, tok, "d1")
			},
			matchDead: func(r *http.Request) bool { return r.URL.Path == "/Shows/"+deadNum+"/Seasons" },
			matchLive: func(r *http.Request) bool { return r.URL.Path == "/Shows/"+liveUUID+"/Seasons" },
		},
		{
			name:     "NextUp_202",
			isSeries: true,
			status:   http.StatusAccepted,
			body: map[string]any{
				"Items":            []any{map[string]any{"Id": "ep-2", "Type": "Episode", "SeriesId": liveUUID, "ParentIndexNumber": 1, "IndexNumber": 2}},
				"TotalRecordCount": 1,
			},
			call: func(h http.Handler, tok, _, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Shows/NextUp?SeriesId="+vID, nil, tok, "d1")
			},
			matchDead: func(r *http.Request) bool {
				return r.URL.Path == "/Shows/"+deadNum+"/Episodes" || r.URL.Path == "/Users/u1/Items/"+deadNum
			},
			matchLive: func(r *http.Request) bool { return r.URL.Path == "/Shows/"+liveUUID+"/Episodes" },
		},
		{
			name:     "NextUp_Malformed",
			isSeries: true,
			status:   http.StatusOK,
			body:     map[string]any{},
			call: func(h http.Handler, tok, _, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Shows/NextUp?SeriesId="+vID, nil, tok, "d1")
			},
			matchDead: func(r *http.Request) bool {
				return r.URL.Path == "/Shows/"+deadNum+"/Episodes" || r.URL.Path == "/Users/u1/Items/"+deadNum
			},
			matchLive: func(r *http.Request) bool { return r.URL.Path == "/Shows/"+liveUUID+"/Episodes" },
		},
	}

	for _, tc := range routes {
		t.Run(tc.name, func(t *testing.T) {
			up := makeServer(t, func(w http.ResponseWriter, r *http.Request) bool {
				if tc.matchDead(r) {
					w.WriteHeader(http.StatusNotFound)
					return true
				}
				if tc.matchLive(r) {
					w.WriteHeader(tc.status)
					_ = json.NewEncoder(w).Encode(tc.body)
					return true
				}
				return false
			})
			withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
				token := createRegularUser(t, handler)
				userID := app.Auth.ValidateToken(token).UserID
				serverID := app.Upstream.Clients()[0].ID

				var vID string
				if tc.isSeries {
					vID = testSeedSeriesGroupDeadFirst(t, app, serverID, deadNum, liveUUID, tmdb)
					if strings.HasPrefix(tc.name, "NextUp") {
						epVID := app.IDStore.GetOrCreateVirtualID("ep-1", serverID)
						_ = app.WatchStore.RecordProgress(&WatchProgress{
							ProxyUserID: userID, VirtualItemID: epVID, ServerID: serverID, OriginalItemID: "ep-1",
							ItemType: "Episode", SeriesVirtualID: vID, SeriesOriginalID: deadNum,
							ParentIndexNumber: 1, IndexNumber: 1, Played: true, LastPlayed: 1700000000000,
						})
					}
				} else if strings.Contains(tc.name, "ParentId") {
					vID = app.IDStore.GetOrCreateVirtualID(deadNum, serverID)
					app.IDStore.AssociateAdditionalInstance(vID, liveUUID, serverID)
				} else {
					vID = seedDeadNumericPrimaryGroup(t, app, serverID, deadNum, liveUUID, liveMS, tmdb, false)
				}

				_ = tc.call(handler, token, userID, vID)
				resolved := app.IDStore.ResolveVirtualID(vID)
				if !testResolvedHasOriginalID(resolved, serverID, deadNum) {
					t.Fatalf("%s unexpectedly deleted stale ID %s: %+v", tc.name, deadNum, resolved)
				}
			})
		})
	}
}

// Finding #4: Ambiguous season/series failures and NextUp next-season 404 must not delete live IDs.
func TestStaleSameServerAmbiguousSeasonAndNextUpProtection(t *testing.T) {
	t.Run("OverlappingValidSeriesSeason", func(t *testing.T) {
		const (
			seriesA = "series-a-live"
			seriesB = "series-b-live"
			seasonX = "season-x-live"
			seasonY = "season-y-live"
		)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
				_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
			case r.URL.Path == "/Shows/"+seriesA+"/Episodes":
				if r.URL.Query().Get("SeasonId") == seasonX {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Items":            []any{map[string]any{"Id": "ep-ax", "Type": "Episode", "SeriesId": seriesA, "ParentIndexNumber": 1, "IndexNumber": 1}},
						"TotalRecordCount": 1,
					})
					return
				}
				w.WriteHeader(http.StatusNotFound)
			case r.URL.Path == "/Shows/"+seriesB+"/Episodes":
				switch r.URL.Query().Get("SeasonId") {
				case seasonX:
					w.WriteHeader(http.StatusNotFound)
				case seasonY:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Items":            []any{map[string]any{"Id": "ep-by", "Type": "Episode", "SeriesId": seriesB, "ParentIndexNumber": 1, "IndexNumber": 1}},
						"TotalRecordCount": 1,
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			case r.URL.Path == "/Users/u1/Items/"+seriesB:
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": seriesB, "Type": "Series"})
			case r.URL.Path == "/Users/u1/Items/"+seasonX:
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": seasonX, "Type": "Season"})
			default:
				http.NotFound(w, r)
			}
		}))
		defer up.Close()

		withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			serverID := app.Upstream.Clients()[0].ID
			seriesVID := testSeedSeriesGroupDeadFirst(t, app, serverID, seriesA, seriesB, "780010")
			seasonVID := app.IDStore.GetOrCreateVirtualID(seasonX, serverID)
			app.IDStore.AssociateAdditionalInstance(seasonVID, seasonY, serverID)

			rr := staleTestDoReq(t, handler, http.MethodGet, "/Shows/"+seriesVID+"/Episodes?SeasonId="+seasonVID, nil, token, "d")
			if rr.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			if !testResolvedHasOriginalID(app.IDStore.ResolveVirtualID(seriesVID), serverID, seriesB) {
				t.Fatalf("seriesB was deleted: %+v", app.IDStore.ResolveVirtualID(seriesVID))
			}
			if !testResolvedHasOriginalID(app.IDStore.ResolveVirtualID(seasonVID), serverID, seasonX) {
				t.Fatalf("seasonX was deleted: %+v", app.IDStore.ResolveVirtualID(seasonVID))
			}
		})
	})

	t.Run("NextUpNextSeason404PreservesSeries", func(t *testing.T) {
		const (
			seriesOld  = "series-s1-ok-s2-404"
			seriesLive = "series-live-ok"
		)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
				_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
			case r.URL.Path == "/Shows/"+seriesOld+"/Episodes":
				if r.URL.Query().Get("Season") == "1" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Items":            []any{map[string]any{"Id": "ep-1", "Type": "Episode", "SeriesId": seriesOld, "ParentIndexNumber": 1, "IndexNumber": 1}},
						"TotalRecordCount": 1,
					})
					return
				}
				w.WriteHeader(http.StatusNotFound)
			case r.URL.Path == "/Shows/"+seriesLive+"/Episodes":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items":            []any{map[string]any{"Id": "ep-2", "Type": "Episode", "SeriesId": seriesLive, "ParentIndexNumber": 1, "IndexNumber": 2}},
					"TotalRecordCount": 1,
				})
			case r.URL.Path == "/Users/u1/Items/"+seriesOld:
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": seriesOld, "Type": "Series"})
			default:
				http.NotFound(w, r)
			}
		}))
		defer up.Close()

		withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			userID := app.Auth.ValidateToken(token).UserID
			serverID := app.Upstream.Clients()[0].ID
			seriesVID := testSeedSeriesGroupDeadFirst(t, app, serverID, seriesOld, seriesLive, "780011")
			epVID := app.IDStore.GetOrCreateVirtualID("ep-1", serverID)
			_ = app.WatchStore.RecordProgress(&WatchProgress{
				ProxyUserID: userID, VirtualItemID: epVID, ServerID: serverID, OriginalItemID: "ep-1",
				ItemType: "Episode", SeriesVirtualID: seriesVID, SeriesOriginalID: seriesOld,
				ParentIndexNumber: 1, IndexNumber: 1, Played: true, LastPlayed: 1700000000000,
			})

			_ = staleTestDoReq(t, handler, http.MethodGet, "/Shows/NextUp?SeriesId="+seriesVID, nil, token, "d")
			if !testResolvedHasOriginalID(app.IDStore.ResolveVirtualID(seriesVID), serverID, seriesOld) {
				t.Fatalf("seriesOld deleted on next-season 404: %+v", app.IDStore.ResolveVirtualID(seriesVID))
			}
		})
	})

	t.Run("NextUpMissingCurrentSeasonAliveDetailPreservesSeries", func(t *testing.T) {
		const (
			seriesAlive = "series-missing-season"
			seriesLive  = "series-live-alt"
		)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
				_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
			case r.URL.Path == "/Shows/"+seriesAlive+"/Episodes":
				w.WriteHeader(http.StatusNotFound)
			case r.URL.Path == "/Users/u1/Items/"+seriesAlive:
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": seriesAlive, "Type": "Series"})
			case r.URL.Path == "/Shows/"+seriesLive+"/Episodes":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []any{
						map[string]any{"Id": "ep-1", "Type": "Episode", "SeriesId": seriesLive, "ParentIndexNumber": 1, "IndexNumber": 1},
						map[string]any{"Id": "ep-2", "Type": "Episode", "SeriesId": seriesLive, "ParentIndexNumber": 1, "IndexNumber": 2},
					},
					"TotalRecordCount": 2,
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer up.Close()

		withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			userID := app.Auth.ValidateToken(token).UserID
			serverID := app.Upstream.Clients()[0].ID
			seriesVID := testSeedSeriesGroupDeadFirst(t, app, serverID, seriesAlive, seriesLive, "780012")
			epVID := app.IDStore.GetOrCreateVirtualID("ep-1", serverID)
			_ = app.WatchStore.RecordProgress(&WatchProgress{
				ProxyUserID: userID, VirtualItemID: epVID, ServerID: serverID, OriginalItemID: "ep-1",
				ItemType: "Episode", SeriesVirtualID: seriesVID, SeriesOriginalID: seriesAlive,
				ParentIndexNumber: 1, IndexNumber: 1, Played: true, LastPlayed: 1700000000000,
			})

			rr := staleTestDoReq(t, handler, http.MethodGet, "/Shows/NextUp?SeriesId="+seriesVID, nil, token, "d")
			if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "ep-2") && !strings.Contains(rr.Body.String(), "Episode") {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			if !testResolvedHasOriginalID(app.IDStore.ResolveVirtualID(seriesVID), serverID, seriesAlive) {
				t.Fatalf("valid series missing only Season was deleted: %+v", app.IDStore.ResolveVirtualID(seriesVID))
			}
		})
	})
}

// Finding #5: Revoked server grant cannot mutate shared mappings or other users' watch rows.
func TestStaleSameServerRevokedGrantCannotMutate(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
	}))
	defer up.Close()

	withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
		tok1 := createRegularUser(t, handler)
		user1 := app.Auth.ValidateToken(tok1)
		serverID := app.Upstream.Clients()[0].ID

		vID := seedDeadNumericPrimaryGroup(t, app, serverID, "70001", "70000000-1111-2222-3333-444444444444", "ms-live", "780020", false)
		_ = app.WatchStore.RecordProgress(&WatchProgress{
			ProxyUserID: "other-user", VirtualItemID: vID, ServerID: serverID, OriginalItemID: "70001",
			ItemType: "Movie", PositionTicks: 500,
		})

		// Revoke user1's access to serverID.
		emptyServers := []string{}
		if err := app.UserStore.Update(user1.UserID, nil, nil, nil, &emptyServers); err != nil {
			t.Fatal(err)
		}
		revokedReqCtx := &RequestContext{ProxyUser: user1}
		app.replaceStaleSameServerInstances(revokedReqCtx, vID, serverID, []string{"70001"}, "70000000-1111-2222-3333-444444444444")

		if !testResolvedHasOriginalID(app.IDStore.ResolveVirtualID(vID), serverID, "70001") {
			t.Fatalf("revoked user mutated shared mapping: %+v", app.IDStore.ResolveVirtualID(vID))
		}
		if wp := app.WatchStore.GetProgress("other-user", vID); wp == nil || wp.OriginalItemID != "70001" {
			t.Fatalf("revoked user mutated other user's watch row: %+v", wp)
		}
	})
}

// Finding #6: Episode playback + parent series replacement + Progress & lease expiry keep live SeriesOriginalID.
func TestStaleSameServerCachedSeriesMetadataAndExpiry(t *testing.T) {
	const (
		deadSeries = "71001"
		liveSeries = "71000000-1111-2222-3333-444444444444"
		epOrig     = "ep-orig-6"
		epMS       = "ms-ep-6"
	)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
		case r.URL.Path == "/Users/u1/Items/"+epOrig:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": epOrig, "Type": "Episode", "Name": "Ep 1",
				"SeriesId": deadSeries, "SeriesName": "S", "ParentIndexNumber": 1, "IndexNumber": 1,
				"RunTimeTicks": int64(1000),
				"MediaSources": []any{map[string]any{"Id": epMS, "RunTimeTicks": int64(1000), "Container": "mp4", "Protocol": "File"}},
			})
		case r.URL.Path == "/Items/"+epOrig+"/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "ps-ep6",
				"MediaSources":  []any{map[string]any{"Id": epMS, "RunTimeTicks": int64(1000), "Container": "mp4", "Protocol": "File"}},
			})
		case strings.HasPrefix(r.URL.Path, "/Sessions/Playing"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		user := app.Auth.ValidateToken(token)
		serverID := app.Upstream.Clients()[0].ID

		seriesVID := testSeedSeriesGroupDeadFirst(t, app, serverID, deadSeries, liveSeries, "780030")
		epVID := app.IDStore.GetOrCreateVirtualID(epOrig, serverID)
		vMS, err := app.IDStore.GetMergeMediaSourceID(serverID, epOrig, epMS)
		if err != nil {
			t.Fatal(err)
		}

		pb := staleTestDoReq(t, handler, http.MethodPost, "/Items/"+epVID+"/PlaybackInfo?MediaSourceId="+vMS, map[string]any{}, token, "dev-6")
		if pb.Code != http.StatusOK {
			t.Fatalf("PlaybackInfo status=%d body=%s", pb.Code, pb.Body.String())
		}
		var pbData map[string]any
		_ = json.Unmarshal(pb.Body.Bytes(), &pbData)
		psID, _ := pbData["PlaySessionId"].(string)

		// Start playback so cached entry holds deadSeries.
		rrStart := staleTestDoReq(t, handler, http.MethodPost, "/Sessions/Playing", map[string]any{
			"ItemId": epVID, "MediaSourceId": vMS, "PlaySessionId": psID, "PositionTicks": 100,
		}, token, "dev-6")
		if rrStart.Code != http.StatusNoContent {
			t.Fatalf("Playing start status=%d body=%s", rrStart.Code, rrStart.Body.String())
		}

		// Replace parent series deadSeries -> liveSeries.
		reqCtx := &RequestContext{ProxyUser: user}
		app.replaceStaleSameServerInstances(reqCtx, seriesVID, serverID, []string{deadSeries}, liveSeries)

		// Progress must keep liveSeries (never restore deadSeries).
		rrProg := staleTestDoReq(t, handler, http.MethodPost, "/Sessions/Playing/Progress", map[string]any{
			"ItemId": epVID, "MediaSourceId": vMS, "PlaySessionId": psID, "PositionTicks": 950,
		}, token, "dev-6")
		if rrProg.Code != http.StatusNoContent {
			t.Fatalf("Progress status=%d body=%s", rrProg.Code, rrProg.Body.String())
		}
		if wp := app.WatchStore.GetProgress(user.UserID, epVID); wp == nil || wp.SeriesOriginalID != liveSeries {
			t.Fatalf("after Progress expected SeriesOriginalID=%s, got %+v", liveSeries, wp)
		}

		// Expire lease and settle -> must auto-complete AND keep liveSeries.
		app.PlaybackLimiter.mu.Lock()
		if st := app.PlaybackLimiter.streams[streamKey{UserID: user.UserID, ServerID: serverID}]; st != nil {
			st.LastHeartbeat = time.Now().Add(-4 * time.Minute)
		}
		app.PlaybackLimiter.mu.Unlock()
		app.settleExpiredPlaybackLeases()

		wp := app.WatchStore.GetProgress(user.UserID, epVID)
		if wp == nil || !wp.Played || wp.SeriesOriginalID != liveSeries {
			t.Fatalf("after lease expiry expected Played=true SeriesOriginalID=%s, got %+v", liveSeries, wp)
		}
	})
}

// Finding #7: Historical exact merge groups owning different sources of same (server, item)
// do not delete each other's handles.
func TestStaleSameServerHistoricalExactGroupHandlePreserved(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
	}))
	defer up.Close()

	withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
		tok := createRegularUser(t, handler)
		user := app.Auth.ValidateToken(tok)
		serverID := app.Upstream.Clients()[0].ID

		// Group 1 owns (serverID, "old-shared", "src-g1") and (serverID, "live-g1", "src-live").
		g1VID := seedDeadNumericPrimaryGroup(t, app, serverID, "old-shared", "live-g1", "src-live", "780040", true)
		hG1Only, err := app.IDStore.GetMergeMediaSourceID(serverID, "old-shared", "src-g1-only")
		if err != nil {
			t.Fatal(err)
		}
		hShared, err := app.IDStore.GetMergeMediaSourceID(serverID, "old-shared", "src-g2")
		if err != nil {
			t.Fatal(err)
		}

		// Group 2 (exact policy) owns (serverID, "old-shared", "src-g2").
		g2VID := "exact-group-2"
		g2 := &mergeStoredGroup{
			VirtualID: g2VID,
			MediaType: "Movie",
			Policy:    mergePolicyExact,
			Members: []mergeStoredMember{
				{
					Ref:      mergeVersionRef{ServerID: serverID, ItemID: "old-shared", MediaSourceID: "src-g2", SourceIndex: 0},
					Identity: mergeIdentity{Type: "Movie", Name: "Other Exact Movie"},
				},
			},
		}
		app.IDStore.mu.Lock()
		if err := app.IDStore.db.withWriteTx(func() error { return app.IDStore.writeMergeGroupSQL(g2, nil) }); err != nil {
			app.IDStore.mu.Unlock()
			t.Fatal(err)
		}
		app.IDStore.publishMergeGroupLocked(g2, nil)
		app.IDStore.mu.Unlock()

		app.replaceStaleSameServerInstances(&RequestContext{ProxyUser: user}, g1VID, serverID, []string{"old-shared"}, "live-g1")

		if app.IDStore.ResolveVirtualID(hG1Only) != nil {
			t.Fatalf("expected unowned handle %s deleted", hG1Only)
		}
		if app.IDStore.ResolveVirtualID(hShared) == nil {
			t.Fatalf("expected handle %s still owned by exact group 2 to be preserved", hShared)
		}
	})
}

// Finding #8: Cross-server priority [A-old, B, A-live] -> [A-live, B] in all group types.
func TestStaleSameServerCrossServerPriorityPreserved(t *testing.T) {
	newAuthSrv := func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
		}))
	}
	upA := newAuthSrv()
	defer upA.Close()
	upB := newAuthSrv()
	defer upB.Close()

	withTempAppConfig(t, dualUpstreamConfig(upA.URL, upB.URL), func(app *App, handler http.Handler) {
		tok := createRegularUser(t, handler)
		user := app.Auth.ValidateToken(tok)
		clients := app.Upstream.Clients()
		srvA := clients[0].ID
		srvB := clients[1].ID
		reqCtx := &RequestContext{ProxyUser: user}

		checkOrder := func(t *testing.T, name, vID, liveID, bID string) {
			t.Helper()
			app.IDStore.mu.RLock()
			var insts []AdditionalInstance
			if g := app.IDStore.storedMergeGroupLocked(vID); g != nil {
				insts = mergeGroupInstances(g)
			} else if e := app.IDStore.virtualToOriginal[vID]; e != nil {
				insts = append([]AdditionalInstance{{ServerID: e.ServerID, OriginalID: e.OriginalID}}, e.OtherInstances...)
			}
			app.IDStore.mu.RUnlock()
			want := []AdditionalInstance{{ServerID: srvA, OriginalID: liveID}, {ServerID: srvB, OriginalID: bID}}
			if len(insts) != 2 || insts[0] != want[0] || insts[1] != want[1] {
				t.Fatalf("%s order=%+v, want %+v", name, insts, want)
			}
		}

		// Work and Exact groups
		for _, policy := range []string{mergePolicyWork, mergePolicyExact} {
			vID := "prio-" + policy
			oldID, bID, liveID := "A-old-"+policy, "B-1-"+policy, "A-live-"+policy
			g := &mergeStoredGroup{
				VirtualID: vID,
				MediaType: "Movie",
				Policy:    policy,
				Members: []mergeStoredMember{
					{Ref: mergeVersionRef{ServerID: srvA, ItemID: oldID, MediaSourceID: "m1-" + policy}, Identity: mergeIdentity{Type: "Movie"}},
					{Ref: mergeVersionRef{ServerID: srvB, ItemID: bID, MediaSourceID: "m2-" + policy}, Identity: mergeIdentity{Type: "Movie"}},
					{Ref: mergeVersionRef{ServerID: srvA, ItemID: liveID, MediaSourceID: "m3-" + policy}, Identity: mergeIdentity{Type: "Movie"}},
				},
			}
			app.IDStore.mu.Lock()
			if err := app.IDStore.db.withWriteTx(func() error { return app.IDStore.writeMergeGroupSQL(g, nil) }); err != nil {
				app.IDStore.mu.Unlock()
				t.Fatal(err)
			}
			app.IDStore.publishMergeGroupLocked(g, nil)
			app.IDStore.mu.Unlock()
			app.replaceStaleSameServerInstances(reqCtx, vID, srvA, []string{oldID}, liveID)
			checkOrder(t, policy, vID, liveID, bID)
		}

		// Legacy group
		legacyVID := "prio-legacy"
		lg := &mergeStoredGroup{
			VirtualID: legacyVID,
			MediaType: "Movie",
			Policy:    mergePolicyLegacy,
			LegacyItems: []AdditionalInstance{
				{ServerID: srvA, OriginalID: "A-old-leg"},
				{ServerID: srvB, OriginalID: "B-1-leg"},
				{ServerID: srvA, OriginalID: "A-live-leg"},
			},
		}
		app.IDStore.mu.Lock()
		if err := app.IDStore.db.withWriteTx(func() error { return app.IDStore.writeMergeGroupSQL(lg, nil) }); err != nil {
			app.IDStore.mu.Unlock()
			t.Fatal(err)
		}
		app.IDStore.publishMergeGroupLocked(lg, nil)
		app.IDStore.mu.Unlock()
		app.replaceStaleSameServerInstances(reqCtx, legacyVID, srvA, []string{"A-old-leg"}, "A-live-leg")
		checkOrder(t, "legacy", legacyVID, "A-live-leg", "B-1-leg")

		// Mixed Legacy+Members group
		mixedVID := "prio-mixed"
		mg := &mergeStoredGroup{
			VirtualID: mixedVID,
			MediaType: "Movie",
			Policy:    mergePolicyWork,
			LegacyItems: []AdditionalInstance{
				{ServerID: srvA, OriginalID: "A-old-mix"},
				{ServerID: srvB, OriginalID: "B-1-mix"},
			},
			Members: []mergeStoredMember{
				{Ref: mergeVersionRef{ServerID: srvA, ItemID: "A-live-mix", MediaSourceID: "m3-mix"}, Identity: mergeIdentity{Type: "Movie"}},
			},
		}
		app.IDStore.mu.Lock()
		if err := app.IDStore.db.withWriteTx(func() error { return app.IDStore.writeMergeGroupSQL(mg, nil) }); err != nil {
			app.IDStore.mu.Unlock()
			t.Fatal(err)
		}
		app.IDStore.publishMergeGroupLocked(mg, nil)
		app.IDStore.mu.Unlock()
		app.replaceStaleSameServerInstances(reqCtx, mixedVID, srvA, []string{"A-old-mix"}, "A-live-mix")
		checkOrder(t, "mixed", mixedVID, "A-live-mix", "B-1-mix")

		// Non-merge mapping
		nmVID := app.IDStore.GetOrCreateVirtualID("A-old-nm", srvA)
		app.IDStore.AssociateAdditionalInstance(nmVID, "B-1-nm", srvB)
		app.IDStore.AssociateAdditionalInstance(nmVID, "A-live-nm", srvA)
		app.replaceStaleSameServerInstances(reqCtx, nmVID, srvA, []string{"A-old-nm"}, "A-live-nm")
		checkOrder(t, "non-merge", nmVID, "A-live-nm", "B-1-nm")
	})
}

// Finding #9: Filtered ParentId query (Filters=IsFavorite) falls back cleanly on stale parent.
func TestStaleSameServerFilteredParentIDFallback(t *testing.T) {
	const (
		deadParent = "80001"
		liveParent = "80000000-1111-2222-3333-444444444444"
		favOrig    = "fav-item-1"
	)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
		case r.URL.Path == "/Items" || r.URL.Path == "/Users/u1/Items":
			p := r.URL.Query().Get("ParentId")
			if p == deadParent {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if p == liveParent {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []any{map[string]any{
						"Id": favOrig, "Name": "Favorite Film", "Type": "Movie", "ParentId": liveParent,
					}},
					"TotalRecordCount": 1,
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == "/Users/u1/Items/"+deadParent:
			w.WriteHeader(http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := app.Auth.ValidateToken(token).UserID
		serverID := app.Upstream.Clients()[0].ID

		parentVID := app.IDStore.GetOrCreateVirtualID(deadParent, serverID)
		app.IDStore.AssociateAdditionalInstance(parentVID, liveParent, serverID)
		favVID := app.IDStore.GetOrCreateVirtualID(favOrig, serverID)
		if err := app.WatchStore.SetFavorite(userID, favVID, true); err != nil {
			t.Fatal(err)
		}

		rr := staleTestDoReq(t, handler, http.MethodGet, "/Users/"+userID+"/Items?ParentId="+parentVID+"&Filters=IsFavorite", nil, token, "d")
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Favorite Film") {
			t.Fatalf("filtered ParentId fallback status=%d body=%s", rr.Code, rr.Body.String())
		}
		got := app.IDStore.ResolveVirtualID(parentVID)
		if got == nil || got.OriginalID != liveParent || len(got.OtherInstances) != 0 {
			t.Fatalf("expected deadParent replaced by %s, got %+v", liveParent, got)
		}
	})
}

// Finding #10: Legacy playback and lease expiry succeed and auto-complete on a secondary same-server version.
func TestStaleSameServerLegacyPlaybackAndExpirySecondaryVersion(t *testing.T) {
	const (
		deadNum  = "90001"
		liveUUID = "90000000-1111-2222-3333-444444444444"
		liveMS   = "ms-legacy-sec"
		tmdb     = "780060"
	)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
		case r.URL.Path == "/Users/u1/Items/"+deadNum:
			w.WriteHeader(http.StatusInternalServerError) // Keep deadNum first.
		case r.URL.Path == "/Users/u1/Items/"+liveUUID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": liveUUID, "Type": "Movie", "Name": "Secondary Legacy",
				"ProductionYear": 2024, "ProviderIds": map[string]any{"Tmdb": tmdb},
				"RunTimeTicks": int64(1000),
				"MediaSources": []any{map[string]any{"Id": liveMS, "Container": "mp4", "Protocol": "File", "RunTimeTicks": int64(1000)}},
			})
		case r.URL.Path == "/Items/"+liveUUID+"/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "ps-leg-sec",
				"MediaSources":  []any{map[string]any{"Id": liveMS, "Container": "mp4", "Protocol": "File", "RunTimeTicks": int64(1000)}},
			})
		case strings.HasPrefix(r.URL.Path, "/Users/u1/PlayingItems/"+liveUUID):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := app.Auth.ValidateToken(token).UserID
		serverID := app.Upstream.Clients()[0].ID

		vID := seedDeadNumericPrimaryGroup(t, app, serverID, deadNum, liveUUID, liveMS, tmdb, false)
		vMS, err := app.IDStore.GetMergeMediaSourceID(serverID, liveUUID, liveMS)
		if err != nil {
			t.Fatal(err)
		}
		pb := staleTestDoReq(t, handler, http.MethodPost, "/Items/"+vID+"/PlaybackInfo?MediaSourceId="+vMS, map[string]any{}, token, "dev-leg")
		if pb.Code != http.StatusOK {
			t.Fatalf("PlaybackInfo status=%d body=%s", pb.Code, pb.Body.String())
		}
		var pbData map[string]any
		_ = json.Unmarshal(pb.Body.Bytes(), &pbData)
		psID, _ := pbData["PlaySessionId"].(string)

		q := "MediaSourceId=" + vMS + "&PlaySessionId=" + psID
		if rr := staleTestDoReq(t, handler, http.MethodPost, "/Users/"+userID+"/PlayingItems/"+vID+"?"+q+"&PositionTicks=100", nil, token, "dev-leg"); rr.Code != http.StatusNoContent {
			t.Fatalf("legacy start status=%d body=%s", rr.Code, rr.Body.String())
		}
		if rr := staleTestDoReq(t, handler, http.MethodPost, "/Users/"+userID+"/PlayingItems/"+vID+"/Progress?"+q+"&PositionTicks=950", nil, token, "dev-leg"); rr.Code != http.StatusNoContent {
			t.Fatalf("legacy progress status=%d body=%s", rr.Code, rr.Body.String())
		}
		if wp := app.WatchStore.GetProgress(userID, vID); wp == nil || wp.PositionTicks != 950 || wp.OriginalItemID != liveUUID {
			t.Fatalf("expected progress 950 on secondary %s, got %+v", liveUUID, wp)
		}

		// Lease expiry must auto-complete on secondary version.
		app.PlaybackLimiter.mu.Lock()
		if st := app.PlaybackLimiter.streams[streamKey{UserID: userID, ServerID: serverID}]; st != nil {
			st.LastHeartbeat = time.Now().Add(-4 * time.Minute)
		}
		app.PlaybackLimiter.mu.Unlock()
		app.settleExpiredPlaybackLeases()

		if wp := app.WatchStore.GetProgress(userID, vID); wp == nil || !wp.Played || wp.OriginalItemID != liveUUID {
			t.Fatalf("expected auto-completed secondary %s, got %+v", liveUUID, wp)
		}

		// Stopped on a fresh secondary session should also succeed.
		rr2 := staleTestDoReq(t, handler, http.MethodPost, "/Items/"+vID+"/PlaybackInfo?MediaSourceId="+vMS, map[string]any{}, token, "dev-leg")
		if rr2.Code != http.StatusOK {
			t.Fatalf("second PlaybackInfo status=%d", rr2.Code)
		}
		_ = json.Unmarshal(rr2.Body.Bytes(), &pbData)
		psID2, _ := pbData["PlaySessionId"].(string)
		q2 := "MediaSourceId=" + vMS + "&PlaySessionId=" + psID2
		if rr := staleTestDoReq(t, handler, http.MethodPost, "/Users/"+userID+"/PlayingItems/"+vID+"?"+q2+"&PositionTicks=100", nil, token, "dev-leg"); rr.Code != http.StatusNoContent {
			t.Fatalf("second legacy start status=%d", rr.Code)
		}
		if rr := staleTestDoReq(t, handler, http.MethodDelete, "/Users/"+userID+"/PlayingItems/"+vID+"?"+q2+"&PositionTicks=400", nil, token, "dev-leg"); rr.Code != http.StatusNoContent {
			t.Fatalf("legacy stop status=%d", rr.Code)
		}
	})
}

// Finding #13: Replacement log output must NOT contain raw upstream stale or live UUIDs.
func TestStaleSameServerLogSanitization(t *testing.T) {
	const (
		deadUUID = "dead0000-1111-2222-3333-444444444444"
		liveUUID = "live0000-5555-6666-7777-888888888888"
	)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
	}))
	defer up.Close()

	withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
		tok := createRegularUser(t, handler)
		user := app.Auth.ValidateToken(tok)
		serverID := app.Upstream.Clients()[0].ID

		vID := seedDeadNumericPrimaryGroup(t, app, serverID, deadUUID, liveUUID, "ms-log-1", "780070", false)
		app.replaceStaleSameServerInstances(&RequestContext{ProxyUser: user}, vID, serverID, []string{deadUUID}, liveUUID)

		found := false
		for _, entry := range app.Logger.Entries(100) {
			if strings.Contains(entry.Message, "Replaced 1 stale same-server ID(s)") {
				found = true
				if strings.Contains(entry.Message, deadUUID) || strings.Contains(entry.Message, liveUUID) {
					t.Fatalf("log leaked raw upstream ID: %s", entry.Message)
				}
			}
		}
		if !found {
			t.Fatalf("expected sanitized replacement log entry")
		}
	})
}

// H1: Reject malformed collection items ({"Items":[{}]}) and trailing JSON garbage.
func TestStaleSameServerPhase3H1PayloadAndJSON(t *testing.T) {
	for _, bad := range []string{`{"a":1} garbage`, `{"a":1}{"b":2}`, `[1] 2`} {
		var out any
		if err := unmarshalJSONWithNumbers([]byte(bad), &out); err == nil {
			t.Fatalf("expected error for trailing JSON garbage %q", bad)
		}
	}
	var okOut any
	if err := unmarshalJSONWithNumbers([]byte("{\"a\":1}   \n"), &okOut); err != nil {
		t.Fatalf("unexpected error for valid JSON with whitespace: %v", err)
	}
	if validThemeMediaPayload(map[string]any{
		"ThemeVideosResult": map[string]any{"Items": []any{}},
		"ThemeSongsResult":  map[string]any{"Items": []any{map[string]any{}}},
	}) {
		t.Fatal("validThemeMediaPayload accepted malformed ThemeSongsResult item")
	}
	if validThemeMediaPayload(map[string]any{}) {
		t.Fatal("validThemeMediaPayload accepted empty object")
	}

	const (
		deadNum  = "71001"
		liveUUID = "71000000-1111-2222-3333-444444444444"
		liveMS   = "ms-h1"
		tmdb     = "781001"
	)
	malformed := map[string]any{"Items": []any{map[string]any{}}, "TotalRecordCount": 1}

	routes := []struct {
		name      string
		isSeries  bool
		matchDead func(r *http.Request) bool
		matchLive func(r *http.Request) bool
		call      func(h http.Handler, tok, userID, vID string) *httptest.ResponseRecorder
	}{
		{
			name:      "Similar",
			matchDead: func(r *http.Request) bool { return r.URL.Path == "/Items/"+deadNum+"/Similar" },
			matchLive: func(r *http.Request) bool { return r.URL.Path == "/Items/"+liveUUID+"/Similar" },
			call: func(h http.Handler, tok, _, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Items/"+vID+"/Similar", nil, tok, "d")
			},
		},
		{
			name: "Latest",
			matchDead: func(r *http.Request) bool {
				return r.URL.Path == "/Users/u1/Items/Latest" && r.URL.Query().Get("ParentId") == deadNum
			},
			matchLive: func(r *http.Request) bool {
				return r.URL.Path == "/Users/u1/Items/Latest" && r.URL.Query().Get("ParentId") == liveUUID
			},
			call: func(h http.Handler, tok, userID, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Users/"+userID+"/Items/Latest?ParentId="+vID, nil, tok, "d")
			},
		},
		{
			name:      "Shows",
			isSeries:  true,
			matchDead: func(r *http.Request) bool { return r.URL.Path == "/Shows/"+deadNum+"/Seasons" },
			matchLive: func(r *http.Request) bool { return r.URL.Path == "/Shows/"+liveUUID+"/Seasons" },
			call: func(h http.Handler, tok, _, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Shows/"+vID+"/Seasons", nil, tok, "d")
			},
		},
		{
			name: "UserItems",
			matchDead: func(r *http.Request) bool {
				return r.URL.Path == "/Users/u1/Items" && r.URL.Query().Get("ParentId") == deadNum
			},
			matchLive: func(r *http.Request) bool {
				return r.URL.Path == "/Users/u1/Items" && r.URL.Query().Get("ParentId") == liveUUID
			},
			call: func(h http.Handler, tok, userID, vID string) *httptest.ResponseRecorder {
				return staleTestDoReq(t, h, http.MethodGet, "/Users/"+userID+"/Items?ParentId="+vID, nil, tok, "d")
			},
		},
	}

	for _, tc := range routes {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
					_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
				case tc.matchDead(r):
					w.WriteHeader(http.StatusNotFound)
				case tc.matchLive(r):
					_ = json.NewEncoder(w).Encode(malformed)
				default:
					http.NotFound(w, r)
				}
			}))
			defer up.Close()

			withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
				token := createRegularUser(t, handler)
				userID := app.Auth.ValidateToken(token).UserID
				serverID := app.Upstream.Clients()[0].ID
				var vID string
				if tc.isSeries {
					vID = testSeedSeriesGroupDeadFirst(t, app, serverID, deadNum, liveUUID, tmdb)
				} else if tc.name == "Similar" {
					vID = seedDeadNumericPrimaryGroup(t, app, serverID, deadNum, liveUUID, liveMS, tmdb, false)
				} else {
					vID = app.IDStore.GetOrCreateVirtualID(deadNum, serverID)
					app.IDStore.AssociateAdditionalInstance(vID, liveUUID, serverID)
				}
				_ = tc.call(handler, token, userID, vID)
				got := app.IDStore.ResolveVirtualID(vID)
				if got == nil || got.OriginalID != deadNum {
					t.Fatalf("%s must not replace dead ID on {\"Items\":[{}]}, got %+v", tc.name, got)
				}
			})
		})
	}
}

// H2: Detail returning HTTP 200 + matching Id + incompatible Type (failing observeMergeDetail) must not delete old ID.
func TestStaleSameServerPhase3H2DetailObserveFailure(t *testing.T) {
	const (
		deadNum  = "72001"
		liveUUID = "72000000-1111-2222-3333-444444444444"
		liveMS   = "ms-h2"
		tmdb     = "782001"
	)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
		case r.URL.Path == "/Items/"+deadNum || r.URL.Path == "/Users/u1/Items/"+deadNum:
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == "/Items/"+liveUUID || r.URL.Path == "/Users/u1/Items/"+liveUUID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": liveUUID, "Type": "Episode", "Name": "Wrong Type",
				"SeriesId": "wrong-series", "ParentIndexNumber": 1, "IndexNumber": 1,
				"MediaSources": []any{map[string]any{"Id": liveMS, "Container": "mp4", "Protocol": "File"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		vID := seedDeadNumericPrimaryGroup(t, app, serverID, deadNum, liveUUID, liveMS, tmdb, false)
		_ = staleTestDoReq(t, handler, http.MethodGet, "/Items/"+vID, nil, token, "d")
		got := app.IDStore.ResolveVirtualID(vID)
		if got == nil || got.OriginalID != deadNum || len(got.OtherInstances) == 0 {
			t.Fatalf("expected deadNum preserved when observeMergeDetail fails, got %+v", got)
		}
	})
}

// H3 & M2: Mixed group cross-server priority without inserting liveOriginalID into LegacyItems.
func TestStaleSameServerPhase3H3AndM2MixedGroupPriority(t *testing.T) {
	upA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
	}))
	defer upA.Close()
	upB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
	}))
	defer upB.Close()

	withTempAppConfig(t, dualUpstreamConfig(upA.URL, upB.URL), func(app *App, handler http.Handler) {
		tok := createRegularUser(t, handler)
		clients := app.Upstream.Clients()
		srvA := clients[0].ID
		srvB := clients[1].ID
		reqCtx := &RequestContext{ProxyUser: app.Auth.ValidateToken(tok)}

		saveGroup := func(g *mergeStoredGroup) {
			t.Helper()
			app.IDStore.mu.Lock()
			if err := app.IDStore.db.withWriteTx(func() error { return app.IDStore.writeMergeGroupSQL(g, nil) }); err != nil {
				app.IDStore.mu.Unlock()
				t.Fatal(err)
			}
			app.IDStore.publishMergeGroupLocked(g, nil)
			app.IDStore.mu.Unlock()
		}

		// H3: LegacyItems=[A-old, B], Members=[A-live(S1)]
		vH3 := "mixed-h3"
		gH3 := &mergeStoredGroup{
			VirtualID: vH3,
			MediaType: "Movie",
			Policy:    mergePolicyWork,
			LegacyItems: []AdditionalInstance{
				{ServerID: srvA, OriginalID: "A-old-h3"},
				{ServerID: srvB, OriginalID: "B-h3"},
			},
			Members: []mergeStoredMember{
				{Ref: mergeVersionRef{ServerID: srvA, ItemID: "A-live-h3", MediaSourceID: "ms-h3"}, Identity: mergeIdentity{Type: "Movie"}},
			},
		}
		saveGroup(gH3)
		app.replaceStaleSameServerInstances(reqCtx, vH3, srvA, []string{"A-old-h3"}, "A-live-h3")
		gotH3 := app.IDStore.ResolveMergeGroup(vH3)
		wantH3 := []AdditionalInstance{{ServerID: srvA, OriginalID: "A-live-h3"}, {ServerID: srvB, OriginalID: "B-h3"}}
		if insts := mergeGroupInstances(gotH3); len(insts) != len(wantH3) || insts[0] != wantH3[0] || insts[1] != wantH3[1] {
			t.Fatalf("H3 instances=%+v, want %+v", insts, wantH3)
		}
		if containsInstance(gotH3.LegacyItems, AdditionalInstance{ServerID: srvA, OriginalID: "A-live-h3"}) {
			t.Fatalf("H3 must not insert A-live into LegacyItems: %+v", gotH3.LegacyItems)
		}
		if !app.IDStore.MergeMemberAllowed(vH3, srvA, "A-live-h3", "ms-h3") {
			t.Fatal("H3 expected S1 A-live allowed")
		}
		if app.IDStore.MergeMemberAllowed(vH3, srvB, "A-live-h3", "ms-h3") {
			t.Fatal("H3 must reject unregistered S2 for A-live")
		}

		// M2: LegacyItems=[A-old, B, A-other], Members=[A-live(S1)]
		vM2 := "mixed-m2"
		gM2 := &mergeStoredGroup{
			VirtualID: vM2,
			MediaType: "Movie",
			Policy:    mergePolicyWork,
			LegacyItems: []AdditionalInstance{
				{ServerID: srvA, OriginalID: "A-old-m2"},
				{ServerID: srvB, OriginalID: "B-m2"},
				{ServerID: srvA, OriginalID: "A-other-m2"},
			},
			Members: []mergeStoredMember{
				{Ref: mergeVersionRef{ServerID: srvA, ItemID: "A-live-m2", MediaSourceID: "ms-m2"}, Identity: mergeIdentity{Type: "Movie"}},
			},
		}
		saveGroup(gM2)
		app.replaceStaleSameServerInstances(reqCtx, vM2, srvA, []string{"A-old-m2"}, "A-live-m2")
		gotM2 := app.IDStore.ResolveMergeGroup(vM2)
		wantM2 := []AdditionalInstance{
			{ServerID: srvA, OriginalID: "A-live-m2"},
			{ServerID: srvA, OriginalID: "A-other-m2"},
			{ServerID: srvB, OriginalID: "B-m2"},
		}
		instsM2 := mergeGroupInstances(gotM2)
		if len(instsM2) != len(wantM2) || instsM2[0] != wantM2[0] || instsM2[1] != wantM2[1] || instsM2[2] != wantM2[2] {
			t.Fatalf("M2 instances=%+v, want %+v", instsM2, wantM2)
		}
		if containsInstance(gotM2.LegacyItems, AdditionalInstance{ServerID: srvA, OriginalID: "A-live-m2"}) {
			t.Fatalf("M2 must not insert A-live into LegacyItems: %+v", gotM2.LegacyItems)
		}
		if !app.IDStore.MergeMemberAllowed(vM2, srvA, "A-live-m2", "ms-m2") {
			t.Fatal("M2 expected S1 A-live allowed")
		}
		if app.IDStore.MergeMemberAllowed(vM2, srvB, "A-live-m2", "ms-m2") {
			t.Fatal("M2 must reject unregistered S2 for A-live")
		}
	})
}

// H4: /Shows/{series}/Episodes?Season=2 requires direct confirmStaleUpstreamItemID.
func TestStaleSameServerPhase3H4ShowsEpisodesNumericSeasonConfirm(t *testing.T) {
	const (
		seriesA = "74001"
		seriesB = "74000000-1111-2222-3333-444444444444"
		tmdb    = "784001"
	)
	var detailChecks atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
		case r.URL.Path == "/Shows/"+seriesA+"/Episodes":
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == "/Shows/"+seriesB+"/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            []any{map[string]any{"Id": "ep-s2-1", "Type": "Episode", "SeriesId": seriesB, "ParentIndexNumber": 2, "IndexNumber": 1}},
				"TotalRecordCount": 1,
			})
		case r.URL.Path == "/Users/u1/Items/"+seriesA:
			detailChecks.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": seriesA, "Type": "Series", "Name": "Still Alive"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		vID := testSeedSeriesGroupDeadFirst(t, app, serverID, seriesA, seriesB, tmdb)
		rr := staleTestDoReq(t, handler, http.MethodGet, "/Shows/"+vID+"/Episodes?Season=2", nil, token, "d")
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		if detailChecks.Load() == 0 {
			t.Fatal("expected direct item detail confirmation for /Shows/{series}/Episodes?Season=2")
		}
		got := app.IDStore.ResolveVirtualID(vID)
		if got == nil || got.OriginalID != seriesA || len(got.OtherInstances) == 0 {
			t.Fatalf("valid series A must not be deleted when direct detail returns 200, got %+v", got)
		}
	})
}

// H5 & M4: Container fallback page 1 404 must not delete valid parent; container fallback still confirms stale ID; empty detail fallback continues to sibling parent.
func TestStaleSameServerPhase3H5AndM4ContainerAndEmptyDetailFallback(t *testing.T) {
	const (
		parentA = "75001"
		parentB = "75000000-1111-2222-3333-444444444444"
		favOrig = "fav-h5-1"
	)

	t.Run("H5_Page1_404_DoesNotDelete", func(t *testing.T) {
		var sawPage1 atomic.Bool
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
				_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
			case r.URL.Path == "/Items" || r.URL.Path == "/Users/u1/Items":
				p := r.URL.Query().Get("ParentId")
				ids := r.URL.Query().Get("Ids")
				if ids != "" {
					// Return item with non-matching ParentId so Recursive=true checks /Ancestors and triggers container fallback.
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Items":            []any{map[string]any{"Id": favOrig, "Name": "Fav", "Type": "Movie", "ParentId": "other-parent"}},
						"TotalRecordCount": 1,
					})
					return
				}
				if p == parentA {
					if r.URL.Query().Get("StartIndex") == "0" {
						_ = json.NewEncoder(w).Encode(map[string]any{
							"Items":            []any{map[string]any{"Id": "non-fav", "Name": "Other", "Type": "Movie", "ParentId": parentA}},
							"TotalRecordCount": 2,
						})
						return
					}
					sawPage1.Store(true)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if p == parentB {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Items":            []any{map[string]any{"Id": favOrig, "Name": "Fav B", "Type": "Movie", "ParentId": parentB}},
						"TotalRecordCount": 1,
					})
					return
				}
				w.WriteHeader(http.StatusNotFound)
			case r.URL.Path == "/Users/u1/Items/"+parentA:
				w.WriteHeader(http.StatusNotFound)
			default:
				http.NotFound(w, r)
			}
		}))
		defer up.Close()

		withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			userID := app.Auth.ValidateToken(token).UserID
			serverID := app.Upstream.Clients()[0].ID
			parentVID := app.IDStore.GetOrCreateVirtualID(parentA, serverID)
			app.IDStore.AssociateAdditionalInstance(parentVID, parentB, serverID)
			favVID := app.IDStore.GetOrCreateVirtualID(favOrig, serverID)
			if err := app.WatchStore.SetFavorite(userID, favVID, true); err != nil {
				t.Fatal(err)
			}
			rr := staleTestDoReq(t, handler, http.MethodGet, "/Users/"+userID+"/Items?ParentId="+parentVID+"&Filters=IsFavorite&Recursive=true", nil, token, "d")
			if rr.Code != http.StatusBadGateway {
				t.Fatalf("expected 502 on page 1 404 during container fallback, got status=%d body=%s", rr.Code, rr.Body.String())
			}
			if !sawPage1.Load() {
				t.Fatal("expected container fallback to request page 1 (StartIndex=1)")
			}
			got := app.IDStore.ResolveVirtualID(parentVID)
			if got == nil || got.OriginalID != parentA || len(got.OtherInstances) == 0 {
				t.Fatalf("parentA must not be deleted when container fallback fails on page 1, got %+v", got)
			}
		})
	})

	t.Run("H5_ContainerFallbackAlwaysConfirmsStale", func(t *testing.T) {
		var detailChecks atomic.Int32
		var sawFallback atomic.Bool
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
				_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
			case r.URL.Path == "/Items" || r.URL.Path == "/Users/u1/Items":
				p := r.URL.Query().Get("ParentId")
				ids := r.URL.Query().Get("Ids")
				if p == parentA {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if p == parentB {
					if ids != "" {
						_ = json.NewEncoder(w).Encode(map[string]any{
							"Items":            []any{map[string]any{"Id": favOrig, "Name": "Fav", "Type": "Movie", "ParentId": "other-parent"}},
							"TotalRecordCount": 1,
						})
						return
					}
					sawFallback.Store(true)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Items":            []any{map[string]any{"Id": favOrig, "Name": "Fav B", "Type": "Movie", "ParentId": parentB}},
						"TotalRecordCount": 1,
					})
					return
				}
				w.WriteHeader(http.StatusNotFound)
			case r.URL.Path == "/Users/u1/Items/"+parentA:
				detailChecks.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": parentA, "Type": "Folder", "Name": "Alive"})
			default:
				http.NotFound(w, r)
			}
		}))
		defer up.Close()

		withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			userID := app.Auth.ValidateToken(token).UserID
			serverID := app.Upstream.Clients()[0].ID
			parentVID := app.IDStore.GetOrCreateVirtualID(parentA, serverID)
			app.IDStore.AssociateAdditionalInstance(parentVID, parentB, serverID)
			favVID := app.IDStore.GetOrCreateVirtualID(favOrig, serverID)
			if err := app.WatchStore.SetFavorite(userID, favVID, true); err != nil {
				t.Fatal(err)
			}
			rr := staleTestDoReq(t, handler, http.MethodGet, "/Users/"+userID+"/Items?ParentId="+parentVID+"&Filters=IsFavorite&Recursive=true", nil, token, "d")
			if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Fav B") {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			if !sawFallback.Load() {
				t.Fatal("expected container fallback request on parentB")
			}
			if detailChecks.Load() == 0 {
				t.Fatal("expected confirmStaleUpstreamItemID call even when container fallback returns exact 200")
			}
			got := app.IDStore.ResolveVirtualID(parentVID)
			if got == nil || got.OriginalID != parentA || len(got.OtherInstances) == 0 {
				t.Fatalf("parentA must not be deleted when direct confirmation returns 200, got %+v", got)
			}
		})
	})

	t.Run("M4_EmptyDetailFallbackContinuesToSibling", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
				_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
			case r.URL.Path == "/Items" || r.URL.Path == "/Users/u1/Items":
				p := r.URL.Query().Get("ParentId")
				if p == parentA {
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				if p == parentB {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Items":            []any{map[string]any{"Id": favOrig, "Name": "Sibling Fav", "Type": "Movie", "ParentId": parentB}},
						"TotalRecordCount": 1,
					})
					return
				}
				w.WriteHeader(http.StatusNotFound)
			case r.URL.Path == "/Users/u1/Items/"+favOrig:
				// Return 404 on detail fallback for parentA (0 raw items).
				w.WriteHeader(http.StatusNotFound)
			default:
				http.NotFound(w, r)
			}
		}))
		defer up.Close()

		withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			userID := app.Auth.ValidateToken(token).UserID
			serverID := app.Upstream.Clients()[0].ID
			parentVID := app.IDStore.GetOrCreateVirtualID(parentA, serverID)
			app.IDStore.AssociateAdditionalInstance(parentVID, parentB, serverID)
			favVID := app.IDStore.GetOrCreateVirtualID(favOrig, serverID)
			if err := app.WatchStore.SetFavorite(userID, favVID, true); err != nil {
				t.Fatal(err)
			}
			rr := staleTestDoReq(t, handler, http.MethodGet, "/Users/"+userID+"/Items?ParentId="+parentVID+"&Filters=IsFavorite", nil, token, "d")
			if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "Sibling Fav") {
				t.Fatalf("expected M4 empty detail fallback to continue to sibling parentB, status=%d body=%s", rr.Code, rr.Body.String())
			}
		})
	})
}

// M1: NextUp empty current-season 200 + next-season 202 / {"Items":[{}]} must not delete stale series ID.
func TestStaleSameServerPhase3M1NextUpNextSeasonValidation(t *testing.T) {
	const (
		deadNum  = "76001"
		liveUUID = "76000000-1111-2222-3333-444444444444"
		tmdb     = "786001"
	)
	for _, tc := range []struct {
		name   string
		status int
		body   any
	}{
		{"NextSeason202", http.StatusAccepted, map[string]any{"Items": []any{}, "TotalRecordCount": 0}},
		{"NextSeasonMalformedItem", http.StatusOK, map[string]any{"Items": []any{map[string]any{}}, "TotalRecordCount": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
					_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
				case r.URL.Path == "/Shows/"+deadNum+"/Episodes":
					w.WriteHeader(http.StatusNotFound)
				case r.URL.Path == "/Users/u1/Items/"+deadNum:
					w.WriteHeader(http.StatusNotFound)
				case r.URL.Path == "/Shows/"+liveUUID+"/Episodes":
					if r.URL.Query().Get("Season") == "1" {
						_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}, "TotalRecordCount": 0})
						return
					}
					w.WriteHeader(tc.status)
					_ = json.NewEncoder(w).Encode(tc.body)
				default:
					http.NotFound(w, r)
				}
			}))
			defer up.Close()

			withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
				token := createRegularUser(t, handler)
				userID := app.Auth.ValidateToken(token).UserID
				serverID := app.Upstream.Clients()[0].ID
				seriesVID := testSeedSeriesGroupDeadFirst(t, app, serverID, deadNum, liveUUID, tmdb)
				epVID := app.IDStore.GetOrCreateVirtualID("ep-m1", serverID)
				if err := app.WatchStore.RecordProgress(&WatchProgress{
					ProxyUserID: userID, VirtualItemID: epVID, ServerID: serverID, OriginalItemID: "ep-m1",
					ItemType: "Episode", SeriesVirtualID: seriesVID, SeriesOriginalID: deadNum,
					SeriesName: "M1 Series", ParentIndexNumber: 1, IndexNumber: 1, Played: true, LastPlayed: 1700000000000,
				}); err != nil {
					t.Fatal(err)
				}
				_ = staleTestDoReq(t, handler, http.MethodGet, "/Shows/NextUp?SeriesId="+seriesVID, nil, token, "d")
				got := app.IDStore.ResolveVirtualID(seriesVID)
				if got == nil || got.OriginalID != deadNum {
					t.Fatalf("%s must not delete dead series ID, got %+v", tc.name, got)
				}
			})
		})
	}
}

// M5: Session-only Sessions/Playing/Progress (omitting MediaSourceId) routes ItemId to secondary original ID.
func TestStaleSameServerPhase3M5SessionOnlyProgressSecondaryVersion(t *testing.T) {
	const (
		deadNum  = "77001"
		liveUUID = "77000000-1111-2222-3333-444444444444"
		liveMS   = "ms-m5-sec"
		tmdb     = "787001"
	)
	var progressMu sync.Mutex
	var gotItemID string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
		case r.URL.Path == "/Users/u1/Items/"+deadNum:
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/Users/u1/Items/"+liveUUID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": liveUUID, "Type": "Movie", "Name": "M5 Secondary",
				"ProductionYear": 2024, "ProviderIds": map[string]any{"Tmdb": tmdb},
				"RunTimeTicks": int64(1000),
				"MediaSources": []any{map[string]any{"Id": liveMS, "Container": "mp4", "Protocol": "File", "RunTimeTicks": int64(1000)}},
			})
		case r.URL.Path == "/Items/"+liveUUID+"/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": "ps-m5-sec",
				"MediaSources":  []any{map[string]any{"Id": liveMS, "Container": "mp4", "Protocol": "File", "RunTimeTicks": int64(1000)}},
			})
		case r.URL.Path == "/Sessions/Playing/Progress":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			progressMu.Lock()
			gotItemID, _ = body["ItemId"].(string)
			progressMu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		vID := seedDeadNumericPrimaryGroup(t, app, serverID, deadNum, liveUUID, liveMS, tmdb, false)
		vMS, err := app.IDStore.GetMergeMediaSourceID(serverID, liveUUID, liveMS)
		if err != nil {
			t.Fatal(err)
		}
		pb := staleTestDoReq(t, handler, http.MethodPost, "/Items/"+vID+"/PlaybackInfo?MediaSourceId="+vMS, map[string]any{}, token, "dev-m5")
		if pb.Code != http.StatusOK {
			t.Fatalf("PlaybackInfo status=%d body=%s", pb.Code, pb.Body.String())
		}
		var pbData map[string]any
		_ = json.Unmarshal(pb.Body.Bytes(), &pbData)
		psID, _ := pbData["PlaySessionId"].(string)
		if psID == "" {
			t.Fatal("missing PlaySessionId")
		}
		rr := staleTestDoReq(t, handler, http.MethodPost, "/Sessions/Playing/Progress", map[string]any{
			"ItemId":        vID,
			"PlaySessionId": psID,
			"PositionTicks": 500,
		}, token, "dev-m5")
		if rr.Code != http.StatusNoContent {
			t.Fatalf("Progress status=%d body=%s", rr.Code, rr.Body.String())
		}
		progressMu.Lock()
		actual := gotItemID
		progressMu.Unlock()
		if actual != liveUUID {
			t.Fatalf("upstream Progress ItemId=%q, want secondary %q", actual, liveUUID)
		}
	})
}

// L1: Verify PlaybackInfo failure logs and item detail ID mismatch logs do not leak raw upstream UUIDs.
func TestStaleSameServerPhase3L1PlaybackAndDetailLogSanitization(t *testing.T) {
	const (
		deadUUID  = "l1dead00-1111-2222-3333-444444444444"
		liveUUID  = "l1live00-5555-6666-7777-888888888888"
		wrongUUID = "l1wrng00-9999-aaaa-bbbb-cccccccccccc"
	)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
		case r.URL.Path == "/Items/"+liveUUID+"/PlaybackInfo" || r.URL.Path == "/Items/"+deadUUID+"/PlaybackInfo":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("boom " + deadUUID + " " + liveUUID))
		case r.URL.Path == "/Items/"+liveUUID || r.URL.Path == "/Users/u1/Items/"+liveUUID:
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": wrongUUID, "Type": "Movie", "Name": "Mismatch"})
		case r.URL.Path == "/Items/"+deadUUID || r.URL.Path == "/Users/u1/Items/"+deadUUID:
			w.WriteHeader(http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
		tok := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		vID := seedDeadNumericPrimaryGroup(t, app, serverID, deadUUID, liveUUID, "ms-l1", "789001", false)
		_ = staleTestDoReq(t, handler, http.MethodPost, "/Items/"+vID+"/PlaybackInfo", map[string]any{}, tok, "dev-l1")
		_ = staleTestDoReq(t, handler, http.MethodGet, "/Items/"+vID, nil, tok, "dev-l1")
		sawPBItem := false
		sawPB := false
		sawMismatch := false
		for _, entry := range app.Logger.Entries(200) {
			if strings.Contains(entry.Message, "PlaybackInfo: itemId=") {
				sawPBItem = true
				if strings.Contains(entry.Message, "originalId=") ||
					strings.Contains(entry.Message, deadUUID) ||
					strings.Contains(entry.Message, liveUUID) ||
					strings.Contains(entry.Message, wrongUUID) {
					t.Fatalf("PlaybackInfo itemId log leaked raw upstream ID: %s", entry.Message)
				}
			}
			if strings.Contains(entry.Message, "PlaybackInfo: server=") && strings.Contains(entry.Message, "failed:") {
				sawPB = true
				if strings.Contains(entry.Message, "originalId=") ||
					strings.Contains(entry.Message, deadUUID) ||
					strings.Contains(entry.Message, liveUUID) ||
					strings.Contains(entry.Message, wrongUUID) ||
					strings.Contains(entry.Message, "/Items/") ||
					strings.Contains(entry.Message, "boom") {
					t.Fatalf("PlaybackInfo failure log leaked sensitive/raw upstream details: %s", entry.Message)
				}
				if !strings.Contains(entry.Message, "HTTP 500") {
					t.Fatalf("PlaybackInfo failure log expected HTTP 500 summary, got: %s", entry.Message)
				}
			}
			if strings.Contains(entry.Message, "Replaced ") || strings.Contains(entry.Message, "Failed to replace stale same-server ID(s)") {
				if strings.Contains(entry.Message, deadUUID) ||
					strings.Contains(entry.Message, liveUUID) ||
					strings.Contains(entry.Message, wrongUUID) {
					t.Fatalf("replacement log leaked raw upstream UUID: %s", entry.Message)
				}
			}
			if strings.Contains(entry.Message, "Item detail ID mismatch:") {
				sawMismatch = true
				if strings.Contains(entry.Message, "expected=") ||
					strings.Contains(entry.Message, "returned=") ||
					strings.Contains(entry.Message, deadUUID) ||
					strings.Contains(entry.Message, liveUUID) ||
					strings.Contains(entry.Message, wrongUUID) {
					t.Fatalf("Item detail ID mismatch log leaked raw upstream UUID: %s", entry.Message)
				}
			}
		}
		if !sawPBItem {
			t.Fatal("expected PlaybackInfo itemId debug log entry")
		}
		if !sawPB {
			t.Fatal("expected PlaybackInfo failure log entry")
		}
		if !sawMismatch {
			t.Fatal("expected Item detail ID mismatch log entry")
		}

		// Directly verify fixed non-HTTP classification never exposes URLs/paths/IDs.
		for _, tc := range []struct {
			name string
			err  error
			want string
		}{
			{
				name: "url_error",
				err:  &url.Error{Op: "Post", URL: "http://upstream.invalid/Items/" + deadUUID + "/PlaybackInfo", Err: errors.New("connection refused")},
				want: "upstream transport error",
			},
			{
				name: "deadline_exceeded",
				err:  context.DeadlineExceeded,
				want: "request timeout",
			},
			{
				name: "canceled",
				err:  context.Canceled,
				want: "request canceled",
			},
			{
				name: "generic_error",
				err:  errors.New("failure for " + deadUUID + " /Items/" + liveUUID),
				want: "upstream request error",
			},
		} {
			got := sanitizeUpstreamErrorForLog(tc.err)
			if got != tc.want {
				t.Fatalf("sanitizeUpstreamErrorForLog(%s)=%q, want %q", tc.name, got, tc.want)
			}
			if strings.Contains(got, deadUUID) || strings.Contains(got, liveUUID) || strings.Contains(got, "/Items/") {
				t.Fatalf("sanitizeUpstreamErrorForLog(%s) leaked sensitive path/ID: %q", tc.name, got)
			}
		}

		// End-to-end transport failure after upstream server closes.
		up.Close()
		_ = staleTestDoReq(t, handler, http.MethodPost, "/Items/"+vID+"/PlaybackInfo", map[string]any{}, tok, "dev-l1-transport")
		sawTransport := false
		for _, entry := range app.Logger.Entries(200) {
			if strings.Contains(entry.Message, "PlaybackInfo: server=") && strings.Contains(entry.Message, "failed:") {
				if strings.Contains(entry.Message, deadUUID) ||
					strings.Contains(entry.Message, liveUUID) ||
					strings.Contains(entry.Message, wrongUUID) ||
					strings.Contains(entry.Message, "/Items/") ||
					strings.Contains(entry.Message, "boom") {
					t.Fatalf("PlaybackInfo failure log leaked sensitive/raw upstream details: %s", entry.Message)
				}
				if strings.Contains(entry.Message, "upstream transport error") {
					sawTransport = true
				}
			}
		}
		if !sawTransport {
			t.Fatal("expected PlaybackInfo failure log entry with sanitized 'upstream transport error'")
		}
	})
}

// Round 2 High: Malformed or non-200 container fallback must not inherit earlier batch exact-200 evidence.
func TestStaleSameServerRound2HighContainerFallbackNoInherit(t *testing.T) {
	const (
		parentA = "86001"
		parentB = "86000000-1111-2222-3333-444444444444"
		favOrig = "fav-r2-high"
	)

	cases := []struct {
		name           string
		fallbackStatus int
		fallbackBody   string
	}{
		{
			name:           "HTTP200_MalformedItemObject",
			fallbackStatus: http.StatusOK,
			fallbackBody:   `{"Items":[{}]}`,
		},
		{
			name:           "HTTP202_ValidJSON",
			fallbackStatus: http.StatusAccepted,
			fallbackBody:   `{"Items":[{"Id":"` + favOrig + `","Name":"Fav R2","Type":"Movie","ParentId":"other-parent"}],"TotalRecordCount":1}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sawFallback atomic.Bool
			var sawAncestors atomic.Bool
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
					_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
				case r.URL.Path == "/Items/"+favOrig+"/Ancestors":
					sawAncestors.Store(true)
					w.WriteHeader(http.StatusInternalServerError)
				case r.URL.Path == "/Items" || r.URL.Path == "/Users/u1/Items":
					p := r.URL.Query().Get("ParentId")
					ids := r.URL.Query().Get("Ids")
					if p == parentA {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					if p == parentB && ids != "" {
						// Batch succeeds 200 with valid ID, but unrelated ParentId triggers /Ancestors -> container fallback.
						_ = json.NewEncoder(w).Encode(map[string]any{
							"Items":            []any{map[string]any{"Id": favOrig, "Name": "Fav R2", "Type": "Movie", "ParentId": "other-parent"}},
							"TotalRecordCount": 1,
						})
						return
					}
					if p == parentB && ids == "" {
						sawFallback.Store(true)
						w.WriteHeader(tc.fallbackStatus)
						_, _ = w.Write([]byte(tc.fallbackBody))
						return
					}
					w.WriteHeader(http.StatusNotFound)
				case r.URL.Path == "/Users/u1/Items/"+parentA:
					w.WriteHeader(http.StatusNotFound)
				default:
					http.NotFound(w, r)
				}
			}))
			defer up.Close()

			withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
				token := createRegularUser(t, handler)
				userID := app.Auth.ValidateToken(token).UserID
				serverID := app.Upstream.Clients()[0].ID
				parentVID := app.IDStore.GetOrCreateVirtualID(parentA, serverID)
				app.IDStore.AssociateAdditionalInstance(parentVID, parentB, serverID)
				favVID := app.IDStore.GetOrCreateVirtualID(favOrig, serverID)
				if err := app.WatchStore.SetFavorite(userID, favVID, true); err != nil {
					t.Fatal(err)
				}

				rr := staleTestDoReq(t, handler, http.MethodGet, "/Users/"+userID+"/Items?ParentId="+parentVID+"&Filters=IsFavorite&Recursive=true", nil, token, "d-r2-h")
				if rr.Code != http.StatusOK {
					t.Fatalf("unexpected status=%d body=%s", rr.Code, rr.Body.String())
				}
				if !sawAncestors.Load() || !sawFallback.Load() {
					t.Fatalf("expected ancestors (%v) and container fallback (%v) to run", sawAncestors.Load(), sawFallback.Load())
				}
				got := app.IDStore.ResolveVirtualID(parentVID)
				if got == nil || got.OriginalID != parentA || len(got.OtherInstances) == 0 {
					t.Fatalf("parentA must not be deleted when container fallback is not exact-200, got %+v", got)
				}
			})
		})
	}
}

// Round 2 Medium 1: Stream fallback without remembered PlaybackInfo session preserves translated PlaySessionId and secondary OriginalItemID.
func TestStaleSameServerRound2Medium1StreamFallbackPreservesSession(t *testing.T) {
	const (
		deadNum  = "87001"
		liveUUID = "87000000-1111-2222-3333-444444444444"
		liveMS   = "ms-r2-m1"
		rawPS    = "ps-r2-m1"
		tmdb     = "787011"
	)
	var mu sync.Mutex
	var gotStreamPS, gotProgressItemID, gotProgressPS string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
		case r.URL.Path == "/Users/u1/Items/"+liveUUID:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": liveUUID, "Type": "Movie", "Name": "M1 Secondary",
				"ProductionYear": 2024, "ProviderIds": map[string]any{"Tmdb": tmdb},
				"RunTimeTicks": int64(1000),
				"MediaSources": []any{map[string]any{"Id": liveMS, "Container": "mp4", "Protocol": "File", "RunTimeTicks": int64(1000)}},
			})
		case r.URL.Path == "/Videos/"+liveUUID+"/stream.mp4":
			mu.Lock()
			gotStreamPS = r.URL.Query().Get("PlaySessionId")
			mu.Unlock()
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("ok"))
		case r.URL.Path == "/Sessions/Playing/Progress":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			gotProgressItemID, _ = body["ItemId"].(string)
			gotProgressPS, _ = body["PlaySessionId"].(string)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		serverID := app.Upstream.Clients()[0].ID
		vID := seedDeadNumericPrimaryGroup(t, app, serverID, deadNum, liveUUID, liveMS, tmdb, false)
		vMS, err := app.IDStore.GetMergeMediaSourceID(serverID, liveUUID, liveMS)
		if err != nil {
			t.Fatal(err)
		}
		vPS := app.IDStore.GetOrCreateVirtualID(rawPS, serverID)

		// Stream directly without calling PlaybackInfo first (no remembered candidate session).
		streamRR := staleTestDoReq(t, handler, http.MethodGet, "/Videos/"+vID+"/stream.mp4?MediaSourceId="+vMS+"&PlaySessionId="+vPS, nil, token, "dev-r2-m1")
		if streamRR.Code != http.StatusOK {
			t.Fatalf("stream status=%d body=%s", streamRR.Code, streamRR.Body.String())
		}
		progRR := staleTestDoReq(t, handler, http.MethodPost, "/Sessions/Playing/Progress", map[string]any{
			"ItemId":        vID,
			"PlaySessionId": vPS,
			"PositionTicks": 500,
		}, token, "dev-r2-m1")
		if progRR.Code != http.StatusNoContent {
			t.Fatalf("Progress status=%d body=%s", progRR.Code, progRR.Body.String())
		}
		mu.Lock()
		streamPS, progItem, progPS := gotStreamPS, gotProgressItemID, gotProgressPS
		mu.Unlock()
		if streamPS != rawPS {
			t.Fatalf("upstream stream PlaySessionId=%q, want %q", streamPS, rawPS)
		}
		if progItem != liveUUID {
			t.Fatalf("upstream Progress ItemId=%q, want secondary %q", progItem, liveUUID)
		}
		if progPS != rawPS {
			t.Fatalf("upstream Progress PlaySessionId=%q, want %q", progPS, rawPS)
		}
	})
}

// Round 2 Medium 2: Auxiliary subtitle and attachment requests for version B must not overwrite active playing version A.
func TestStaleSameServerRound2Medium2AuxiliaryStreamPreservesActiveRoute(t *testing.T) {
	const (
		origA = "88001"
		msA   = "ms-old-num"
		origB = "88000000-1111-2222-3333-444444444444"
		msB   = "ms-r2-m2-b"
		psA   = "ps-r2-m2-a"
		tmdb  = "787022"
	)
	var mu sync.Mutex
	var gotSubPath, gotAttachPath, gotProgressItemID string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u1"}})
		case r.URL.Path == "/Users/u1/Items/"+origA:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": origA, "Type": "Movie", "Name": "Version A",
				"ProductionYear": 2024, "ProviderIds": map[string]any{"Tmdb": tmdb},
				"RunTimeTicks": int64(1000),
				"MediaSources": []any{map[string]any{"Id": msA, "Container": "mp4", "Protocol": "File", "RunTimeTicks": int64(1000)}},
			})
		case r.URL.Path == "/Users/u1/Items/"+origB:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": origB, "Type": "Movie", "Name": "Version B",
				"ProductionYear": 2024, "ProviderIds": map[string]any{"Tmdb": tmdb},
				"RunTimeTicks": int64(1000),
				"MediaSources": []any{map[string]any{"Id": msB, "Container": "mp4", "Protocol": "File", "RunTimeTicks": int64(1000)}},
			})
		case r.URL.Path == "/Items/"+origA+"/PlaybackInfo":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"PlaySessionId": psA,
				"MediaSources":  []any{map[string]any{"Id": msA, "Container": "mp4", "Protocol": "File", "RunTimeTicks": int64(1000)}},
			})
		case r.URL.Path == "/Videos/"+origB+"/"+msB+"/Subtitles/0/Stream.srt":
			mu.Lock()
			gotSubPath = r.URL.Path
			mu.Unlock()
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("1\n00:00:00,000 --> 00:00:01,000\nhi\n"))
		case r.URL.Path == "/Videos/"+origB+"/"+msB+"/Attachments/0":
			mu.Lock()
			gotAttachPath = r.URL.Path
			mu.Unlock()
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("font"))
		case r.URL.Path == "/Sessions/Playing/Progress":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			gotProgressItemID, _ = body["ItemId"].(string)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	withTempAppConfig(t, singleUpstreamConfig(up.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := app.Auth.ValidateToken(token).UserID
		owner := "token:" + token
		serverID := app.Upstream.Clients()[0].ID
		vID := seedDeadNumericPrimaryGroup(t, app, serverID, origA, origB, msB, tmdb, true)
		vMSA, err := app.IDStore.GetMergeMediaSourceID(serverID, origA, msA)
		if err != nil {
			t.Fatal(err)
		}
		vMSB, err := app.IDStore.GetMergeMediaSourceID(serverID, origB, msB)
		if err != nil {
			t.Fatal(err)
		}
		pb := staleTestDoReq(t, handler, http.MethodPost, "/Items/"+vID+"/PlaybackInfo?MediaSourceId="+vMSA, map[string]any{}, token, "dev-r2-m2")
		if pb.Code != http.StatusOK {
			t.Fatalf("PlaybackInfo A status=%d body=%s", pb.Code, pb.Body.String())
		}
		var pbData map[string]any
		_ = json.Unmarshal(pb.Body.Bytes(), &pbData)
		vPSA, _ := pbData["PlaySessionId"].(string)
		if vPSA == "" {
			t.Fatal("missing PlaySessionId for version A")
		}

		beforeRoute, ok := app.playbackRoutes.Active(owner, vID)
		if !ok || beforeRoute.ServerID != serverID || beforeRoute.OriginalItemID != origA || beforeRoute.PlaySessionID == "" {
			t.Fatalf("unexpected active route before auxiliary requests: ok=%v route=%+v", ok, beforeRoute)
		}
		beforeRev := app.PlaybackLimiter.PlaybackRevision(userID, serverID, "dev-r2-m2", vID, beforeRoute.PlaySessionID)
		if beforeRev == 0 {
			t.Fatal("expected non-zero playback lease revision before auxiliary requests")
		}

		subRR := staleTestDoReq(t, handler, http.MethodGet, "/Videos/"+vID+"/"+vMSB+"/Subtitles/0/Stream.srt", nil, token, "dev-r2-m2")
		if subRR.Code != http.StatusOK {
			t.Fatalf("subtitle B status=%d body=%s", subRR.Code, subRR.Body.String())
		}
		attRR := staleTestDoReq(t, handler, http.MethodGet, "/Videos/"+vID+"/"+vMSB+"/Attachments/0", nil, token, "dev-r2-m2")
		if attRR.Code != http.StatusOK {
			t.Fatalf("attachment B status=%d body=%s", attRR.Code, attRR.Body.String())
		}

		afterRoute, ok := app.playbackRoutes.Active(owner, vID)
		if !ok || afterRoute.ServerID != beforeRoute.ServerID ||
			afterRoute.OriginalItemID != beforeRoute.OriginalItemID ||
			afterRoute.PlaySessionID != beforeRoute.PlaySessionID ||
			afterRoute.ClientPlaySessionID != beforeRoute.ClientPlaySessionID {
			t.Fatalf("auxiliary requests corrupted active route: before=%+v after=%+v", beforeRoute, afterRoute)
		}
		afterRev := app.PlaybackLimiter.PlaybackRevision(userID, serverID, "dev-r2-m2", vID, beforeRoute.PlaySessionID)
		if afterRev != beforeRev {
			t.Fatalf("auxiliary requests changed lease revision: before=%d after=%d", beforeRev, afterRev)
		}

		progRR := staleTestDoReq(t, handler, http.MethodPost, "/Sessions/Playing/Progress", map[string]any{
			"ItemId":        vID,
			"PlaySessionId": vPSA,
			"PositionTicks": 500,
		}, token, "dev-r2-m2")
		if progRR.Code != http.StatusNoContent {
			t.Fatalf("Progress status=%d body=%s", progRR.Code, progRR.Body.String())
		}
		mu.Lock()
		subPath, attachPath, progItem := gotSubPath, gotAttachPath, gotProgressItemID
		mu.Unlock()
		if subPath != "/Videos/"+origB+"/"+msB+"/Subtitles/0/Stream.srt" {
			t.Fatalf("unexpected subtitle upstream path: %q", subPath)
		}
		if attachPath != "/Videos/"+origB+"/"+msB+"/Attachments/0" {
			t.Fatalf("unexpected attachment upstream path: %q", attachPath)
		}
		if progItem != origA {
			t.Fatalf("upstream Progress ItemId=%q, want active version A %q", progItem, origA)
		}
	})
}
