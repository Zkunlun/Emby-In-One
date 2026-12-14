package backend

import (
	"net/http"
	"testing"
)

func TestNativeHideFromResumePreservesProgress(t *testing.T) {
	stub := newFilterStub(t, paginationStubLibrary(1))
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := app.Auth.ValidateToken(token).UserID
		serverID := app.Upstream.Clients()[0].ID
		item := app.IDStore.GetOrCreateVirtualID("movie-001", serverID)
		markInProgressLocally(t, app, token, item, 12345)
		root := "/Users/" + userID + "/Items/"
		path := root + item + "/HideFromResume"
		resume := func(want int) {
			t.Helper()
			rr := doJSONRequest(t, handler, http.MethodGet, root+"Resume", nil, token)
			if rr.Code != 200 || itemTotal(t, rr.Body.Bytes()) != want {
				t.Fatalf("resume status = %d, expected %d items, body=%s", rr.Code, want, rr.Body.String())
			}
		}
		resume(1)
		if rr := doJSONRequest(t, handler, http.MethodPost, path, nil, token); rr.Code != http.StatusOK && rr.Code != http.StatusNoContent {
			t.Fatalf("hide resume status = %d", rr.Code)
		}
		resume(0)
		row := app.WatchStore.GetProgress(userID, item)
		if row == nil || row.PositionTicks != 12345 || row.Played {
			t.Fatalf("hide changed playback state: %+v", row)
		}
		if err := app.WatchStore.RecordPlaybackProgress(row, playbackWatchEvent{
			Kind: playbackWatchStopped, Source: playbackWatchSource{ServerID: serverID, OriginalItemID: "movie-001"},
		}); err != nil {
			t.Fatal(err)
		}
		resume(0)
		if err := app.WatchStore.RecordPlaybackProgress(row, playbackWatchEvent{
			Kind: playbackWatchStarted, Source: playbackWatchSource{ServerID: serverID, OriginalItemID: "movie-001"},
		}); err != nil {
			t.Fatal(err)
		}
		resume(1)
	})
}

func TestNativeResumeVisibilityMigratesPriorWatchRows(t *testing.T) {
	withTempApp(t, func(app *App, _ http.Handler) {
		db := app.IDStore.DB()
		if err := db.writeParams(`ALTER TABLE user_watch_progress DROP COLUMN hidden_from_resume`); err != nil {
			t.Fatal(err)
		}
		if err := db.writeParams(`INSERT INTO user_watch_progress (proxy_user_id,virtual_item_id,server_id,position_ticks,last_played)
			VALUES ('viewer','movie','source',2468,42)`); err != nil {
			t.Fatal(err)
		}
		store, err := NewWatchStore(db, nil)
		if err != nil {
			t.Fatal(err)
		}
		if row := store.GetProgress("viewer", "movie"); row == nil || row.HiddenFromResume || row.PositionTicks != 2468 || row.LastPlayed != 42 {
			t.Fatalf("migration altered the prior row: %+v", row)
		}
		if err := store.SetHiddenFromResume("viewer", "movie", true); err != nil {
			t.Fatal(err)
		}
		store, err = NewWatchStore(db, nil)
		if err != nil {
			t.Fatal(err)
		}
		if row := store.GetProgress("viewer", "movie"); row == nil || !row.HiddenFromResume || row.PositionTicks != 2468 {
			t.Fatalf("second open altered the migrated row: %+v", row)
		}
	})
}

func TestNativeResumeVisibilitySurvivesPreviouslyAdmittedProgress(t *testing.T) {
	store := newTestWatchStore(t)
	cache := &playbackWatchCache{}
	source := playbackWatchSource{ServerID: "source", OriginalItemID: "upstream-item", MediaSourceID: "version"}
	session := playbackWatchSession{ProxyUserID: "viewer", PlaybackDeviceID: "device", PlaySessionID: "session", Source: source}
	key := playbackWatchCacheKey{Session: session, VirtualItemID: "item"}
	metadata := WatchProgress{ProxyUserID: session.ProxyUserID, VirtualItemID: key.VirtualItemID, ServerID: source.ServerID, OriginalItemID: source.OriginalItemID, ItemType: "Movie"}
	commit := func(admission *playbackWatchAdmission, position int64) {
		t.Helper()
		if admission == nil {
			t.Fatal("playback event was not admitted")
		}
		event := playbackWatchEvent{Kind: admission.Kind, Source: source, Position: validPlaybackTicks(position)}
		if err := cache.commitAdmitted(admission, metadata, event, session, func() error {
			return store.RecordPlaybackProgress(&metadata, admission.eventForStorage(event))
		}); err != nil {
			t.Fatal(err)
		}
	}
	commit(cache.admit(key, playbackWatchStarted), 1)
	older := cache.admit(key, playbackWatchProgress)
	if err := cache.setResumeVisibility(session.ProxyUserID, key.VirtualItemID, true, func() error {
		return store.SetHiddenFromResume(session.ProxyUserID, key.VirtualItemID, true)
	}); err != nil {
		t.Fatal(err)
	}
	commit(older, 2)
	if row := store.GetProgress(session.ProxyUserID, key.VirtualItemID); row == nil || !row.HiddenFromResume || row.PositionTicks != 2 {
		t.Fatalf("older event must advance position while preserving the hide: %+v", row)
	}
	commit(cache.admit(key, playbackWatchProgress), 3)
	if row := store.GetProgress(session.ProxyUserID, key.VirtualItemID); row == nil || row.HiddenFromResume || row.PositionTicks != 3 {
		t.Fatalf("newer event must restore visibility and keep its position: %+v", row)
	}
}
