package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestResumeRetentionUserStoreMigration(t *testing.T) {
	// Fresh DB defaults to 0 and persists across reload.
	dir := t.TempDir()
	freshPath := filepath.Join(dir, "fresh.db")
	freshDB, err := openSQLite(freshPath)
	if err != nil {
		t.Fatalf("openSQLite fresh: %v", err)
	}
	t.Cleanup(func() { _ = closeSQLite(freshDB) })
	freshStore, err := NewUserStore(freshDB, nil)
	if err != nil {
		t.Fatalf("NewUserStore fresh: %v", err)
	}
	hashed, err := HashPassword("password123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	created, err := freshStore.createWithServerLimitsPrehashedAndRetention("alice", "password123", hashed, nil, nil, 30)
	if err != nil {
		t.Fatalf("createWithServerLimitsPrehashedAndRetention: %v", err)
	}
	if created.ResumeRetentionDays != 30 {
		t.Fatalf("created.ResumeRetentionDays = %d, want 30", created.ResumeRetentionDays)
	}
	reloaded, err := NewUserStore(freshDB, nil)
	if err != nil {
		t.Fatalf("reload UserStore: %v", err)
	}
	if got := reloaded.Get(created.ID); got == nil || got.ResumeRetentionDays != 30 {
		t.Fatalf("reloaded user = %+v, want ResumeRetentionDays=30", got)
	}

	// Legacy DB without resume_retention_days migrates cleanly with default 0.
	legacyPath := filepath.Join(dir, "legacy.db")
	legacyDB, err := openSQLite(legacyPath)
	if err != nil {
		t.Fatalf("openSQLite legacy: %v", err)
	}
	t.Cleanup(func() { _ = closeSQLite(legacyDB) })
	if err := legacyDB.exec(`
		CREATE TABLE users (
			id TEXT PRIMARY KEY,
			username TEXT UNIQUE NOT NULL COLLATE NOCASE,
			password_hash TEXT NOT NULL,
			password_secret TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 1,
			created_at INTEGER NOT NULL,
			auth_revision INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE user_servers (
			user_id TEXT NOT NULL,
			server_id TEXT NOT NULL,
			PRIMARY KEY (user_id, server_id)
		);
	`); err != nil {
		t.Fatalf("create legacy schema: %v", err)
	}
	legacyCipher, err := loadOrCreatePasswordSecretCipher(dir, false)
	if err != nil {
		t.Fatalf("loadOrCreatePasswordSecretCipher: %v", err)
	}
	legacySecret, err := legacyCipher.encrypt("legacy-u1", "password123")
	if err != nil {
		t.Fatalf("encrypt legacy password: %v", err)
	}
	if err := legacyDB.writeParams(
		`INSERT INTO users (id, username, password_hash, password_secret, enabled, created_at, auth_revision) VALUES (?, ?, ?, ?, 1, ?, 0)`,
		"legacy-u1", "legacy", hashed, legacySecret, time.Now().UnixMilli(),
	); err != nil {
		t.Fatalf("insert legacy user: %v", err)
	}
	migrated, err := NewUserStore(legacyDB, nil)
	if err != nil {
		t.Fatalf("NewUserStore migrate legacy: %v", err)
	}
	gotLegacy := migrated.Get("legacy-u1")
	if gotLegacy == nil || gotLegacy.ResumeRetentionDays != 0 {
		t.Fatalf("migrated legacy user = %+v, want ResumeRetentionDays=0", gotLegacy)
	}
	days := 14
	migrated.mu.Lock()
	err = migrated.updateWithServerLimitsAndRetentionLocked("legacy-u1", nil, nil, "", nil, nil, nil, &days, nil)
	migrated.mu.Unlock()
	if err != nil {
		t.Fatalf("update migrated user retention: %v", err)
	}
	migratedReloaded, err := NewUserStore(legacyDB, nil)
	if err != nil {
		t.Fatalf("reload migrated UserStore: %v", err)
	}
	if got := migratedReloaded.Get("legacy-u1"); got == nil || got.ResumeRetentionDays != 14 {
		t.Fatalf("migrated reloaded user = %+v, want ResumeRetentionDays=14", got)
	}
}

func TestResumeRetentionAdminAPI(t *testing.T) {
	stub := newFilterStub(t, nil)
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		adminToken := loginTokenWithHeaders(t, handler, "secret", nil)

		doJSON := func(method, path, token, body string) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
			req.Header.Set("Content-Type", "application/json")
			if token != "" {
				req.Header.Set("X-Emby-Token", token)
			}
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			return rr
		}

		// Invalid bounds on POST.
		for _, bad := range []int{-1, 3651} {
			rr := doJSON(http.MethodPost, "/admin/api/users", adminToken,
				fmt.Sprintf(`{"username":"bad_%d","password":"password123","resumeRetentionDays":%d}`, bad, bad))
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("POST invalid %d: status=%d body=%s, want 400", bad, rr.Code, rr.Body.String())
			}
		}

		// Valid POST with 0, 1, 30, 3650.
		userIDs := map[int]string{}
		for _, days := range []int{0, 1, 30, 3650} {
			rr := doJSON(http.MethodPost, "/admin/api/users", adminToken,
				fmt.Sprintf(`{"username":"u_%d","password":"password123","resumeRetentionDays":%d}`, days, days))
			if rr.Code != http.StatusCreated {
				t.Fatalf("POST valid %d: status=%d body=%s, want 201", days, rr.Code, rr.Body.String())
			}
			var created map[string]any
			if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
				t.Fatalf("decode POST response: %v", err)
			}
			userIDs[days] = created["id"].(string)
		}

		// Verify GET lists resumeRetentionDays.
		rr := doJSON(http.MethodGet, "/admin/api/users", adminToken, "")
		if rr.Code != http.StatusOK {
			t.Fatalf("GET users: status=%d body=%s", rr.Code, rr.Body.String())
		}
		var listed []map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &listed); err != nil {
			t.Fatalf("decode GET users: %v", err)
		}
		found := map[string]int{}
		for _, item := range listed {
			found[item["id"].(string)] = int(item["resumeRetentionDays"].(float64))
		}
		for days, id := range userIDs {
			if found[id] != days {
				t.Fatalf("GET user %s resumeRetentionDays=%d, want %d", id, found[id], days)
			}
		}

		// Login as user u_0 and verify updating ONLY resumeRetentionDays keeps auth_revision and token valid.
		userID := userIDs[0]
		before := app.UserStore.Get(userID)
		userLoginRR := doJSON(http.MethodPost, "/Users/AuthenticateByName", "", `{"Username":"u_0","Pw":"password123"}`)
		if userLoginRR.Code != http.StatusOK {
			t.Fatalf("user login: status=%d body=%s", userLoginRR.Code, userLoginRR.Body.String())
		}
		var loginResp map[string]any
		if err := json.Unmarshal(userLoginRR.Body.Bytes(), &loginResp); err != nil {
			t.Fatalf("decode user login: %v", err)
		}
		userToken := loginResp["AccessToken"].(string)

		// Invalid bounds on PUT.
		for _, bad := range []int{-1, 3651} {
			rr = doJSON(http.MethodPut, "/admin/api/users/"+userID, adminToken,
				fmt.Sprintf(`{"resumeRetentionDays":%d}`, bad))
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("PUT invalid %d: status=%d body=%s, want 400", bad, rr.Code, rr.Body.String())
			}
		}

		// Drain channel before triggering.
		select {
		case <-app.resumeCleanupCh:
		default:
		}

		// Tighten 0 -> 30: should trigger cleanup, NOT bump auth_revision, NOT revoke token.
		rr = doJSON(http.MethodPut, "/admin/api/users/"+userID, adminToken, `{"resumeRetentionDays":30}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("PUT 0->30: status=%d body=%s", rr.Code, rr.Body.String())
		}
		select {
		case <-app.resumeCleanupCh:
		default:
			t.Fatal("expected resumeCleanupCh signal on 0 -> 30")
		}
		after := app.UserStore.Get(userID)
		if after.ResumeRetentionDays != 30 {
			t.Fatalf("after.ResumeRetentionDays=%d, want 30", after.ResumeRetentionDays)
		}
		if after.AuthRevision != before.AuthRevision {
			t.Fatalf("AuthRevision changed from %d to %d when only resumeRetentionDays updated", before.AuthRevision, after.AuthRevision)
		}
		authCheck := doJSON(http.MethodGet, "/System/Info", userToken, "")
		if authCheck.Code != http.StatusOK {
			t.Fatalf("existing user token should remain valid, got status=%d body=%s", authCheck.Code, authCheck.Body.String())
		}

		// Tighten 30 -> 7 triggers cleanup again.
		rr = doJSON(http.MethodPut, "/admin/api/users/"+userID, adminToken, `{"resumeRetentionDays":7}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("PUT 30->7: status=%d body=%s", rr.Code, rr.Body.String())
		}
		select {
		case <-app.resumeCleanupCh:
		default:
			t.Fatal("expected resumeCleanupCh signal on 30 -> 7")
		}

		// Relax 7 -> 60 should NOT trigger cleanup.
		rr = doJSON(http.MethodPut, "/admin/api/users/"+userID, adminToken, `{"resumeRetentionDays":60}`)
		if rr.Code != http.StatusOK {
			t.Fatalf("PUT 7->60: status=%d body=%s", rr.Code, rr.Body.String())
		}
		select {
		case <-app.resumeCleanupCh:
			t.Fatal("did not expect resumeCleanupCh signal on 7 -> 60")
		default:
		}
		if app.UserStore.Get(userID).AuthRevision != before.AuthRevision {
			t.Fatalf("AuthRevision changed after relax update")
		}
	})
}

func TestResumeRetentionCleanupOptionASemantics(t *testing.T) {
	ws := newTestWatchStore(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	cutoffMs := resumeRetentionCutoffMs(30, now)
	oldMs := cutoffMs - 60_000
	freshMs := cutoffMs + 60_000

	insert := func(p *WatchProgress) {
		t.Helper()
		if err := ws.RecordProgress(p); err != nil {
			t.Fatalf("RecordProgress %s/%s: %v", p.ProxyUserID, p.VirtualItemID, err)
		}
	}

	// User A (retention enabled).
	insert(&WatchProgress{ProxyUserID: "u-a", VirtualItemID: "pure-expired", ServerID: "s1", OriginalItemID: "o1", ItemType: "Movie", PositionTicks: 100, LastPlayed: oldMs, UpdatedAt: oldMs, HiddenFromResume: true})
	insert(&WatchProgress{ProxyUserID: "u-a", VirtualItemID: "played-expired", ServerID: "s1", OriginalItemID: "o2", ItemType: "Movie", PositionTicks: 200, Played: true, LastPlayed: oldMs, UpdatedAt: oldMs, HiddenFromResume: true})
	insert(&WatchProgress{ProxyUserID: "u-a", VirtualItemID: "fav-expired", ServerID: "s1", OriginalItemID: "o3", ItemType: "Movie", PositionTicks: 300, IsFavorite: true, LastPlayed: oldMs, UpdatedAt: oldMs, HiddenFromResume: true})
	insert(&WatchProgress{ProxyUserID: "u-a", VirtualItemID: "fresh", ServerID: "s1", OriginalItemID: "o4", ItemType: "Movie", PositionTicks: 400, LastPlayed: freshMs, UpdatedAt: freshMs})

	// Canonical + alias expired rows.
	if err := ws.db.writeParams(`INSERT INTO media_merge_aliases (alias_id, virtual_id) VALUES (?, ?)`, "alias-exp", "canon-exp"); err != nil {
		t.Fatalf("insert alias: %v", err)
	}
	insert(&WatchProgress{ProxyUserID: "u-a", VirtualItemID: "canon-exp", ServerID: "s1", OriginalItemID: "o5", ItemType: "Movie", PositionTicks: 500, LastPlayed: oldMs, UpdatedAt: oldMs})
	insert(&WatchProgress{ProxyUserID: "u-a", VirtualItemID: "alias-exp", ServerID: "s1", OriginalItemID: "o6", ItemType: "Movie", PositionTicks: 600, Played: true, LastPlayed: oldMs, UpdatedAt: oldMs})

	// Malformed row with last_played = 0 and expired updated_at.
	if err := ws.db.writeParams(
		`INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, item_type, position_ticks, played, is_favorite, last_played, updated_at, hidden_from_resume)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"u-a", "fallback-pure", "s1", "Movie", 700, 0, 0, 0, oldMs, 1,
	); err != nil {
		t.Fatalf("insert fallback-pure: %v", err)
	}
	if err := ws.db.writeParams(
		`INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, item_type, position_ticks, played, is_favorite, last_played, updated_at, hidden_from_resume)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"u-a", "fallback-fav", "s1", "Movie", 800, 0, 1, 0, oldMs, 1,
	); err != nil {
		t.Fatalf("insert fallback-fav: %v", err)
	}

	// User B (untouched when only u-a is cleaned).
	insert(&WatchProgress{ProxyUserID: "u-b", VirtualItemID: "pure-expired", ServerID: "s1", OriginalItemID: "o1", ItemType: "Movie", PositionTicks: 100, LastPlayed: oldMs, UpdatedAt: oldMs})

	// Pass 1 cleans primary rows (last_played > 0).
	del1, clr1, err := ws.CleanupExpiredResumeBatch("u-a", cutoffMs, nowMs, 200)
	if err != nil {
		t.Fatalf("pass 1: %v", err)
	}
	if del1 != 2 || clr1 != 3 {
		t.Fatalf("pass 1: deleted=%d cleared=%d, want 2/3", del1, clr1)
	}
	// Pass 2 hits fallback (last_played <= 0 && updated_at > 0 && updated_at < cutoffMs).
	del2, clr2, err := ws.CleanupExpiredResumeBatch("u-a", cutoffMs, nowMs, 200)
	if err != nil {
		t.Fatalf("pass 2: %v", err)
	}
	if del2 != 1 || clr2 != 1 {
		t.Fatalf("pass 2: deleted=%d cleared=%d, want 1/1", del2, clr2)
	}
	// Pass 3 finds nothing.
	del3, clr3, err := ws.CleanupExpiredResumeBatch("u-a", cutoffMs, nowMs, 200)
	if err != nil {
		t.Fatalf("pass 3: %v", err)
	}
	if del3 != 0 || clr3 != 0 {
		t.Fatalf("pass 3: deleted=%d cleared=%d, want 0/0", del3, clr3)
	}

	if got := ws.GetProgress("u-a", "pure-expired"); got != nil {
		t.Fatalf("pure-expired should be deleted, got %+v", got)
	}
	if got := ws.GetProgress("u-a", "canon-exp"); got != nil {
		t.Fatalf("canon-exp should be deleted, got %+v", got)
	}
	if got := ws.GetProgress("u-a", "fallback-pure"); got != nil {
		t.Fatalf("fallback-pure should be deleted, got %+v", got)
	}

	if got := ws.GetProgress("u-a", "played-expired"); got == nil || got.PositionTicks != 0 || got.HiddenFromResume || !got.Played || got.UpdatedAt != nowMs {
		t.Fatalf("played-expired unexpected: %+v", got)
	}
	if got := ws.GetProgress("u-a", "fav-expired"); got == nil || got.PositionTicks != 0 || got.HiddenFromResume || !got.IsFavorite || got.UpdatedAt != nowMs {
		t.Fatalf("fav-expired unexpected: %+v", got)
	}
	if got := ws.GetProgress("u-a", "alias-exp"); got == nil || got.PositionTicks != 0 || got.HiddenFromResume || !got.Played {
		t.Fatalf("alias-exp unexpected: %+v", got)
	}
	if got := ws.GetProgress("u-a", "fallback-fav"); got == nil || got.PositionTicks != 0 || got.HiddenFromResume || !got.IsFavorite {
		t.Fatalf("fallback-fav unexpected: %+v", got)
	}
	if got := ws.GetProgress("u-a", "fresh"); got == nil || got.PositionTicks != 400 {
		t.Fatalf("fresh should be untouched: %+v", got)
	}
	if got := ws.GetProgress("u-b", "pure-expired"); got == nil || got.PositionTicks != 100 {
		t.Fatalf("u-b should be untouched: %+v", got)
	}
}

func TestResumeRetentionReadTimeZeroWriteFiltering(t *testing.T) {
	withUnifiedWatchFixture(t, func(f *unifiedWatchFixture) {
		now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
		f.app.resumeNowFn = func() time.Time { return now }
		cutoffMs := resumeRetentionCutoffMs(30, now)
		oldMs := cutoffMs - 60_000
		freshMs := cutoffMs + 60_000

		// Set retention = 30 days on the fixture user.
		days := 30
		f.app.UserStore.mu.Lock()
		err := f.app.UserStore.updateWithServerLimitsAndRetentionLocked(f.info.UserID, nil, nil, "", nil, nil, nil, &days, nil)
		f.app.UserStore.mu.Unlock()
		if err != nil {
			t.Fatalf("set retention: %v", err)
		}

		// Map additional items.
		freshID := f.app.IDStore.GetOrCreateVirtualID("fresh-orig", "server-a")
		epExpUnplayed := f.app.IDStore.GetOrCreateVirtualID("ep-exp-unplayed", "server-a")
		epExpPlayed := f.app.IDStore.GetOrCreateVirtualID("ep-exp-played", "server-a")
		seriesA := f.app.IDStore.GetOrCreateVirtualID("series-a", "server-a")
		seriesB := f.app.IDStore.GetOrCreateVirtualID("series-b", "server-a")

		for _, p := range []*WatchProgress{
			{ProxyUserID: f.info.UserID, VirtualItemID: f.item, ServerID: "server-a", OriginalItemID: "item-a", ItemType: "Movie", PositionTicks: 300, RuntimeTicks: 1000, Played: true, IsFavorite: true, LastPlayed: oldMs, UpdatedAt: oldMs},
			{ProxyUserID: f.info.UserID, VirtualItemID: freshID, ServerID: "server-a", OriginalItemID: "fresh-orig", ItemType: "Movie", PositionTicks: 400, RuntimeTicks: 1000, LastPlayed: freshMs, UpdatedAt: freshMs},
			{ProxyUserID: f.info.UserID, VirtualItemID: epExpUnplayed, ServerID: "server-a", OriginalItemID: "ep-exp-unplayed", ItemType: "Episode", SeriesVirtualID: seriesA, SeriesName: "Series A", ParentIndexNumber: 1, IndexNumber: 1, PositionTicks: 200, RuntimeTicks: 1000, Played: false, LastPlayed: oldMs, UpdatedAt: oldMs},
			{ProxyUserID: f.info.UserID, VirtualItemID: epExpPlayed, ServerID: "server-a", OriginalItemID: "ep-exp-played", ItemType: "Episode", SeriesVirtualID: seriesB, SeriesName: "Series B", ParentIndexNumber: 1, IndexNumber: 1, PositionTicks: 200, RuntimeTicks: 1000, Played: true, LastPlayed: oldMs, UpdatedAt: oldMs},
		} {
			if err := f.app.WatchStore.RecordProgress(p); err != nil {
				t.Fatalf("RecordProgress %s: %v", p.VirtualItemID, err)
			}
		}

		scope := mediaAccessScope{userID: f.info.UserID, serverIDs: []string{"server-a", "server-b"}, resumeCutoffMs: cutoffMs}

		resume, err := f.app.WatchStore.GetVisibleResumeItems(scope, 20)
		if err != nil {
			t.Fatalf("GetVisibleResumeItems: %v", err)
		}
		if len(resume) != 1 || resume[0].VirtualItemID != freshID {
			t.Fatalf("GetVisibleResumeItems = %+v, want only %s", resume, freshID)
		}

		resumable, err := f.app.WatchStore.GetVisibleResumableItems(scope)
		if err != nil {
			t.Fatalf("GetVisibleResumableItems: %v", err)
		}
		if len(resumable) != 1 || resumable[0].VirtualItemID != freshID {
			t.Fatalf("GetVisibleResumableItems = %+v, want only %s", resumable, freshID)
		}

		nextUpAll, err := f.app.WatchStore.GetVisibleNextUpSeries(scope)
		if err != nil {
			t.Fatalf("GetVisibleNextUpSeries: %v", err)
		}
		if len(nextUpAll) != 1 || nextUpAll[0].SeriesVirtualID != seriesB {
			t.Fatalf("GetVisibleNextUpSeries = %+v, want only seriesB", nextUpAll)
		}
		if nextUpAll[0].PositionTicks != 0 {
			t.Fatalf("nextUp expired played episode should have PositionTicks=0, got %d", nextUpAll[0].PositionTicks)
		}

		if got, err := f.app.WatchStore.GetVisibleNextUpForSeries(scope, seriesA); err != nil || got != nil {
			t.Fatalf("seriesA expired unplayed should be hidden from NextUp, got=%+v err=%v", got, err)
		}
		if got, err := f.app.WatchStore.GetVisibleNextUpForSeries(scope, seriesB); err != nil || got == nil || got.PositionTicks != 0 || !got.Played {
			t.Fatalf("seriesB expired played should stay in NextUp with PositionTicks=0, got=%+v err=%v", got, err)
		}

		detail, err := f.app.WatchStore.GetVisibleProgress(scope, f.item)
		if err != nil || detail == nil {
			t.Fatalf("GetVisibleProgress: row=%+v err=%v", detail, err)
		}
		if detail.PositionTicks != 0 || detail.HiddenFromResume || !detail.Played || !detail.IsFavorite {
			t.Fatalf("GetVisibleProgress did not apply cutoff cleanly: %+v", detail)
		}
		ud := map[string]any{}
		applyUserDataState(ud, detail)
		if ud["PlaybackPositionTicks"] != int64(0) || ud["Played"] != true || ud["IsFavorite"] != true || ud["PlayedPercentage"] != float64(100) {
			t.Fatalf("UserData = %#v", ud)
		}

		batch, err := f.app.WatchStore.GetVisibleProgressBatch(scope, []string{f.item, freshID})
		if err != nil {
			t.Fatalf("GetVisibleProgressBatch: %v", err)
		}
		if batch[f.item].PositionTicks != 0 || !batch[f.item].Played || !batch[f.item].IsFavorite {
			t.Fatalf("batch expired row unexpected: %+v", batch[f.item])
		}
		if batch[freshID].PositionTicks != 400 {
			t.Fatalf("batch fresh row unexpected: %+v", batch[freshID])
		}

		// Zero DB writes occurred on read path.
		raw := f.app.WatchStore.GetProgress(f.info.UserID, f.item)
		if raw == nil || raw.PositionTicks != 300 {
			t.Fatalf("read path must not write DB, raw=%+v", raw)
		}

		// Also verify mediaAccessScopeLocked computes resumeCutoffMs from user.ResumeRetentionDays.
		f.app.watchLifecycleMu.RLock()
		computedScope := f.app.mediaAccessScopeLocked(&RequestContext{ProxyUser: f.info})
		f.app.watchLifecycleMu.RUnlock()
		if computedScope.resumeCutoffMs != cutoffMs {
			t.Fatalf("mediaAccessScopeLocked resumeCutoffMs=%d, want %d", computedScope.resumeCutoffMs, cutoffMs)
		}
	})
}

func TestResumeRetentionExplainQueryPlan(t *testing.T) {
	ws := newTestWatchStore(t)
	stmt, err := ws.db.prepare("EXPLAIN QUERY PLAN " + cleanupExpiredResumePrimaryQuery)
	if err != nil {
		t.Fatalf("prepare EXPLAIN QUERY PLAN: %v", err)
	}
	defer stmt.finalize()
	if err := stmt.bindAll("user-1", int64(1_700_000_000_000), 200); err != nil {
		t.Fatalf("bindAll: %v", err)
	}
	var lines []string
	for {
		hasRow, err := stmt.step()
		if err != nil {
			t.Fatalf("step: %v", err)
		}
		if !hasRow {
			break
		}
		lines = append(lines, stmt.columnText(3))
	}
	plan := strings.Join(lines, " | ")
	t.Logf("EXPLAIN QUERY PLAN: %s", plan)
	if !strings.Contains(plan, "idx_watch_user_resume") {
		t.Fatalf("expected query plan to use idx_watch_user_resume, got: %s", plan)
	}
	if strings.Contains(plan, "SCAN user_watch_progress") {
		t.Fatalf("unexpected full table scan in query plan: %s", plan)
	}
}

func TestResumeRetentionChunkedCleanup10kAndConcurrency(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "bulk.db")
	db, err := openSQLite(dbPath)
	if err != nil {
		t.Fatalf("openSQLite: %v", err)
	}
	t.Cleanup(func() { _ = closeSQLite(db) })
	_ = db.exec(`PRAGMA journal_mode = WAL`)

	users, err := NewUserStore(db, nil)
	if err != nil {
		t.Fatalf("NewUserStore: %v", err)
	}
	ws, err := NewWatchStore(db, nil)
	if err != nil {
		t.Fatalf("NewWatchStore: %v", err)
	}
	hashed, err := HashPassword("password123")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	user, err := users.createWithServerLimitsPrehashedAndRetention("bulk", "password123", hashed, nil, nil, 30)
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	// User with retention 0 must remain untouched.
	untouchedUser, err := users.createWithServerLimitsPrehashedAndRetention("keep", "password123", hashed, nil, nil, 0)
	if err != nil {
		t.Fatalf("create untouched user: %v", err)
	}

	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cutoffMs := resumeRetentionCutoffMs(30, now)
	oldBase := cutoffMs - 86_400_000

	const totalRows = 10_000
	if err := db.withWriteTx(func() error {
		stmt, prepErr := db.prepare(`INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, item_type, position_ticks, played, is_favorite, last_played, updated_at, hidden_from_resume) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if prepErr != nil {
			return prepErr
		}
		defer stmt.finalize()
		for i := 0; i < totalRows; i++ {
			played := 0
			fav := 0
			if i%5 == 0 {
				played = 1
			} else if i%5 == 1 {
				fav = 1
			}
			if err := execPreparedStmt(stmt, user.ID, fmt.Sprintf("item-%05d", i), "s1", "Movie", int64(100+i), played, fav, oldBase+int64(i), oldBase+int64(i), 0); err != nil {
				return err
			}
		}
		return execPreparedStmt(stmt, untouchedUser.ID, "keep-item", "s1", "Movie", int64(999), 0, 0, oldBase, oldBase, 0)
	}); err != nil {
		t.Fatalf("bulk insert: %v", err)
	}

	app := &App{
		UserStore:   users,
		WatchStore:  ws,
		resumeNowFn: func() time.Time { return now },
	}

	countExpired := func() int {
		t.Helper()
		stmt, err := db.prepare(`SELECT COUNT(*) FROM user_watch_progress WHERE proxy_user_id = ? AND position_ticks > 0 AND last_played > 0 AND last_played < ?`)
		if err != nil {
			t.Fatalf("prepare count: %v", err)
		}
		defer stmt.finalize()
		if err := stmt.bindAll(user.ID, cutoffMs); err != nil {
			t.Fatalf("bind count: %v", err)
		}
		hasRow, err := stmt.step()
		if err != nil || !hasRow {
			t.Fatalf("step count: %v %v", hasRow, err)
		}
		return stmt.columnInt(0)
	}

	// Single pass must cap at 10 * 200 = 2,000 rows.
	app.cleanupExpiredResumeRecords(context.Background())
	afterOne := countExpired()
	if afterOne != totalRows-2000 {
		t.Fatalf("after 1 pass remaining=%d, want %d", afterOne, totalRows-2000)
	}

	// Run remaining passes concurrently with GetProgress/RecordProgress.
	var stop atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 4)

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			_ = ws.GetProgress(user.ID, fmt.Sprintf("item-%05d", i%totalRows))
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			if err := ws.RecordProgress(&WatchProgress{
				ProxyUserID:    user.ID,
				VirtualItemID:  fmt.Sprintf("live-%d", i%50),
				ServerID:       "s1",
				OriginalItemID: "live",
				ItemType:       "Movie",
				PositionTicks:  500,
				LastPlayed:     now.UnixMilli(),
				UpdatedAt:      now.UnixMilli(),
			}); err != nil {
				errCh <- err
				return
			}
		}
	}()

	for pass := 0; pass < 4; pass++ {
		app.cleanupExpiredResumeRecords(context.Background())
	}
	stop.Store(true)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent write error: %v", err)
	}

	if remaining := countExpired(); remaining != 0 {
		t.Fatalf("expected 0 expired rows remaining, got %d", remaining)
	}

	// Verify Option A counts: 6,000 deleted (i%5 in 2,3,4), 4,000 cleared (i%5 in 0,1).
	stmt, err := db.prepare(`SELECT COUNT(*) FROM user_watch_progress WHERE proxy_user_id = ? AND virtual_item_id LIKE 'item-%'`)
	if err != nil {
		t.Fatalf("prepare remaining count: %v", err)
	}
	defer stmt.finalize()
	if err := stmt.bindAll(user.ID); err != nil {
		t.Fatalf("bind remaining count: %v", err)
	}
	if _, err := stmt.step(); err != nil {
		t.Fatalf("step remaining count: %v", err)
	}
	if kept := stmt.columnInt(0); kept != 4000 {
		t.Fatalf("kept history rows = %d, want 4000", kept)
	}
	if keptOther := ws.GetProgress(untouchedUser.ID, "keep-item"); keptOther == nil || keptOther.PositionTicks != 999 {
		t.Fatalf("untouched user row altered: %+v", keptOther)
	}
}
