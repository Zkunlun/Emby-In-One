package backend

import (
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

func runWithTimeout(t *testing.T, label string, timeout time.Duration, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatalf("%s timed out after %v (likely acquired an unrelated lock)", label, timeout)
	}
}

func TestUserLifecycleDeleteSkipsIDStoreAndActivityReload(t *testing.T) {
	withHomeLibraryApp(t, func(app *App, handler http.Handler, _ *atomic.Int32) {
		source := app.Upstream.Clients()[0].ID
		virtual := app.IDStore.GetOrCreateVirtualID("perf-delete-unrelated", source)
		if virtual == "" {
			t.Fatal("expected fixture mapping")
		}
		app.IDStore.mu.RLock()
		entryBefore := app.IDStore.virtualToOriginal[virtual]
		app.IDStore.mu.RUnlock()

		target, err := app.UserStore.Create("del-target", "password123", []string{source})
		if err != nil {
			t.Fatalf("create target: %v", err)
		}
		other, err := app.UserStore.Create("del-other", "password123", []string{source})
		if err != nil {
			t.Fatalf("create other: %v", err)
		}
		if err := app.HiddenLibraries.SetServerHidden(target.ID, source, []string{"lib-1"}); err != nil {
			t.Fatalf("set target hidden: %v", err)
		}
		if err := app.HiddenLibraries.SetServerHidden(other.ID, source, []string{"lib-2"}); err != nil {
			t.Fatalf("set other hidden: %v", err)
		}
		if err := app.WatchStore.RecordProgress(&WatchProgress{
			ProxyUserID:    target.ID,
			VirtualItemID:  virtual,
			OriginalItemID: "perf-delete-unrelated",
			ServerID:       source,
			PositionTicks:  1000,
			RuntimeTicks:   2000,
		}); err != nil {
			t.Fatalf("record progress: %v", err)
		}
		_, targetToken, err := app.Auth.AuthenticateUser(target, true)
		if err != nil {
			t.Fatalf("issue target token: %v", err)
		}
		_, otherToken, err := app.Auth.AuthenticateUser(other, true)
		if err != nil {
			t.Fatalf("issue other token: %v", err)
		}
		app.Identity.saveSuccessfulIdentity("id:"+source, http.Header{"X-Emby-Client": {"TargetClient"}}, true, app.Identity.captureEpoch(), target.ID)

		// Sentinel in ActivityStore disappears if reloadLocked() runs.
		const sentinelKey = "__activity_reload_sentinel__"
		sentinel := upstreamWatchActivity{lastWatchAt: 987654, lastEventKind: "verified_test"}
		app.ActivityStore.mu.Lock()
		app.ActivityStore.rows[sentinelKey] = sentinel
		// Hold both unrelated locks during deleteUserLifecycleLocked to prove it never touches them.
		app.IDStore.mu.Lock()
		runWithTimeout(t, "deleteUserLifecycleLocked while IDStore and ActivityStore locked", 5*time.Second, func() {
			app.watchLifecycleMu.Lock()
			defer app.watchLifecycleMu.Unlock()
			if err := app.deleteUserLifecycleLocked(target.ID); err != nil {
				t.Errorf("deleteUserLifecycleLocked: %v", err)
			}
		})
		app.IDStore.mu.Unlock()
		gotSentinel, sentinelKept := app.ActivityStore.rows[sentinelKey]
		app.ActivityStore.mu.Unlock()

		if !sentinelKept || gotSentinel != sentinel {
			t.Fatalf("user_delete reloaded ActivityStore: kept=%v val=%+v", sentinelKept, gotSentinel)
		}
		app.IDStore.mu.RLock()
		entryAfter := app.IDStore.virtualToOriginal[virtual]
		app.IDStore.mu.RUnlock()
		if entryAfter != entryBefore {
			t.Fatal("user_delete rebuilt unrelated IDStore")
		}
		if app.UserStore.Get(target.ID) != nil || app.UserStore.GetByUsername("del-target") != nil {
			t.Fatal("deleted user still present in UserStore")
		}
		if app.HiddenLibraries.HiddenForUser(target.ID) != nil {
			t.Fatal("deleted user still present in HiddenLibraries")
		}
		if app.WatchStore.GetProgress(target.ID, virtual) != nil {
			t.Fatal("deleted user watch progress still present")
		}
		if app.Auth.HasIssuedToken(targetToken) {
			t.Fatal("deleted user token was not revoked")
		}
		if app.UserStore.Get(other.ID) == nil || !app.Auth.HasIssuedToken(otherToken) {
			t.Fatal("unrelated user was affected by delete")
		}
		if got := app.HiddenLibraries.UserHiddenJSON(other.ID); !reflect.DeepEqual(got, map[string][]string{source: {"lib-2"}}) {
			t.Fatalf("unrelated user hidden libraries = %v, want lib-2", got)
		}
		app.Identity.mu.RLock()
		_, hasIdentity := app.Identity.lastSuccessByServer["id:"+source]
		app.Identity.mu.RUnlock()
		if hasIdentity {
			t.Fatal("deleted user identity cache entry was not removed")
		}
	})
}

func TestUserLifecycleUpdateKeepsMemorySyncedWithSQLite(t *testing.T) {
	withHomeLibraryApp(t, func(app *App, handler http.Handler, _ *atomic.Int32) {
		source := app.Upstream.Clients()[0].ID
		adminToken := loginToken(t, handler, "secret")

		user, err := app.UserStore.Create("upd-user", "password123", []string{source})
		if err != nil {
			t.Fatalf("create user: %v", err)
		}
		other, err := app.UserStore.Create("upd-other", "password123", []string{source})
		if err != nil {
			t.Fatalf("create other: %v", err)
		}
		if err := app.HiddenLibraries.SetServerHidden(other.ID, source, []string{"other-lib"}); err != nil {
			t.Fatalf("set other hidden: %v", err)
		}

		assertSyncedWithSQLite := func(step string) {
			t.Helper()
			memUser := app.UserStore.Get(user.ID)
			memHidden := app.HiddenLibraries.UserHiddenJSON(user.ID)
			memOtherHidden := app.HiddenLibraries.UserHiddenJSON(other.ID)

			checkUserStore, err := NewUserStore(app.UserStore.db, nil)
			if err != nil {
				t.Fatalf("%s: reload UserStore: %v", step, err)
			}
			dbUser := checkUserStore.Get(user.ID)
			if !reflect.DeepEqual(memUser, dbUser) {
				t.Fatalf("%s: in-memory user %+v != SQLite user %+v", step, memUser, dbUser)
			}
			checkHidden, err := NewHiddenLibraryStore(app.HiddenLibraries.db, nil)
			if err != nil {
				t.Fatalf("%s: reload HiddenLibraryStore: %v", step, err)
			}
			dbHidden := checkHidden.UserHiddenJSON(user.ID)
			if !reflect.DeepEqual(memHidden, dbHidden) {
				t.Fatalf("%s: in-memory hidden %v != SQLite hidden %v", step, memHidden, dbHidden)
			}
			if !reflect.DeepEqual(memOtherHidden, map[string][]string{source: {"other-lib"}}) {
				t.Fatalf("%s: other user hidden mutated to %v", step, memOtherHidden)
			}
		}

		// Sentinel to prove ActivityStore is never reloaded on user update.
		const sentinelKey = "__activity_update_sentinel__"
		sentinel := upstreamWatchActivity{lastWatchAt: 112233, lastEventKind: "verified_update"}
		app.ActivityStore.mu.Lock()
		app.ActivityStore.rows[sentinelKey] = sentinel
		app.ActivityStore.mu.Unlock()

		// 1. Update password, enabled, and hidden libraries.
		resp := doJSONRequest(t, handler, http.MethodPut, "/admin/api/users/"+user.ID, map[string]any{
			"password":        "newpassword456",
			"enabled":         false,
			"hiddenLibraries": map[string]any{source: []string{"lib-b", "lib-a"}},
		}, adminToken)
		if resp.Code != http.StatusOK {
			t.Fatalf("update 1 status=%d body=%s", resp.Code, resp.Body.String())
		}
		assertSyncedWithSQLite("password+enabled+hidden")

		// Re-enable and verify new password works while old fails.
		resp = doJSONRequest(t, handler, http.MethodPut, "/admin/api/users/"+user.ID, map[string]any{
			"enabled": true,
		}, adminToken)
		if resp.Code != http.StatusOK {
			t.Fatalf("re-enable status=%d body=%s", resp.Code, resp.Body.String())
		}
		if app.UserStore.Authenticate("upd-user", "password123") != nil {
			t.Fatal("old password unexpectedly succeeded")
		}
		if app.UserStore.Authenticate("upd-user", "newpassword456") == nil {
			t.Fatal("new password unexpectedly failed")
		}

		// 2. Username-only update keeps hidden libraries untouched and updates byName.
		resp = doJSONRequest(t, handler, http.MethodPut, "/admin/api/users/"+user.ID, map[string]any{
			"username": "upd-renamed",
		}, adminToken)
		if resp.Code != http.StatusOK {
			t.Fatalf("rename status=%d body=%s", resp.Code, resp.Body.String())
		}
		if app.UserStore.GetByUsername("upd-user") != nil {
			t.Fatal("old username still resolves")
		}
		if app.UserStore.GetByUsername("upd-renamed") == nil {
			t.Fatal("new username does not resolve")
		}
		assertSyncedWithSQLite("rename")

		// 3. Explicit empty hidden array clears only that server.
		resp = doJSONRequest(t, handler, http.MethodPut, "/admin/api/users/"+user.ID, map[string]any{
			"hiddenLibraries": map[string]any{source: []string{}},
		}, adminToken)
		if resp.Code != http.StatusOK {
			t.Fatalf("clear hidden status=%d body=%s", resp.Code, resp.Body.String())
		}
		assertSyncedWithSQLite("clear hidden")

		// 4. Allowed-server shrink prunes both revoked and preexisting stale hidden rows.
		if err := app.HiddenLibraries.SetServerHidden(user.ID, source, []string{"lib-keep"}); err != nil {
			t.Fatalf("restore hidden: %v", err)
		}
		if err := app.HiddenLibraries.SetServerHidden(user.ID, "stale-srv", []string{"lib-stale"}); err != nil {
			t.Fatalf("insert stale hidden: %v", err)
		}
		resp = doJSONRequest(t, handler, http.MethodPut, "/admin/api/users/"+user.ID, map[string]any{
			"allowedServers": []string{},
		}, adminToken)
		if resp.Code != http.StatusOK {
			t.Fatalf("prune allowedServers status=%d body=%s", resp.Code, resp.Body.String())
		}
		assertSyncedWithSQLite("prune allowedServers")

		// 5. Failed update (duplicate username) leaves memory unchanged.
		dupName := "upd-other"
		newPass := "should-not-apply-123"
		app.IDStore.mu.Lock()
		app.ActivityStore.mu.Lock()
		runWithTimeout(t, "updateUserLifecycleLocked while IDStore and ActivityStore locked", 5*time.Second, func() {
			app.watchLifecycleMu.Lock()
			defer app.watchLifecycleMu.Unlock()
			prehashed, err := HashPassword(newPass)
			if err != nil {
				t.Errorf("HashPassword: %v", err)
				return
			}
			if err := app.updateUserLifecycleLocked(user.ID, &dupName, &newPass, prehashed, nil, nil, nil, map[string]*[]string{
				source: {"should-not-hide"},
			}); err == nil {
				t.Errorf("expected duplicate username update to fail")
			}
		})
		app.ActivityStore.mu.Unlock()
		app.IDStore.mu.Unlock()
		assertSyncedWithSQLite("failed duplicate update")

		app.ActivityStore.mu.Lock()
		gotSentinel, sentinelKept := app.ActivityStore.rows[sentinelKey]
		app.ActivityStore.mu.Unlock()
		if !sentinelKept || gotSentinel != sentinel {
			t.Fatalf("user_update reloaded ActivityStore: kept=%v val=%+v", sentinelKept, gotSentinel)
		}
	})
}

func TestIdentityLifecycleSkipsDiskWriteForUnrelatedUser(t *testing.T) {
	dir := t.TempDir()
	persistence := NewIdentityPersistence(dir, nil)
	svc := newClientIdentityService(persistence)
	svc.configureSources([]UpstreamConfig{{ID: "srv-1", URL: "http://example.invalid", Name: "S1"}})

	svc.saveSuccessfulIdentity("id:srv-1", http.Header{"X-Emby-Client": {"OwnedClient"}}, true, svc.captureEpoch(), "user-a")

	oldTime := time.Now().Add(-30 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(persistence.path, oldTime, oldTime); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	beforeInfo, err := os.Stat(persistence.path)
	if err != nil {
		t.Fatalf("stat before: %v", err)
	}

	// Deleting unrelated user-b must not rewrite captured-headers.json.
	if err := svc.cleanupLifecycle(watchCleanupOperation{
		ID: "op-unrelated", Kind: "user_delete", Target: "user-b", Users: []string{"user-b"}, ClearUser: true,
	}); err != nil {
		t.Fatalf("cleanup unrelated: %v", err)
	}
	afterUnrelated, err := os.Stat(persistence.path)
	if err != nil {
		t.Fatalf("stat after unrelated: %v", err)
	}
	if !afterUnrelated.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatalf("captured-headers.json rewritten for unrelated user: before=%v after=%v", beforeInfo.ModTime(), afterUnrelated.ModTime())
	}

	// Deleting owner user-a must remove the entry and rewrite the file.
	if err := svc.cleanupLifecycle(watchCleanupOperation{
		ID: "op-owner", Kind: "user_delete", Target: "user-a", Users: []string{"user-a"}, ClearUser: true,
	}); err != nil {
		t.Fatalf("cleanup owner: %v", err)
	}
	snapshot, err := persistence.Load()
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if snapshot.LatestCaptured != nil || len(snapshot.LastSuccessByServer) != 0 {
		t.Fatalf("expected owner identity removed from disk, got %+v", snapshot)
	}
}

func TestUserLifecycleCrashRecovery(t *testing.T) {
	withHomeLibraryApp(t, func(app *App, handler http.Handler, _ *atomic.Int32) {
		source := app.Upstream.Clients()[0].ID
		virtual := app.IDStore.GetOrCreateVirtualID("perf-recovery-unrelated", source)
		app.IDStore.mu.RLock()
		entryBefore := app.IDStore.virtualToOriginal[virtual]
		app.IDStore.mu.RUnlock()

		db, err := app.lifecycleDB()
		if err != nil {
			t.Fatalf("lifecycleDB: %v", err)
		}

		// Case 1: pending user_delete committed in SQLite before crash.
		delUser, err := app.UserStore.Create("crash-del", "password123", []string{source})
		if err != nil {
			t.Fatalf("create delUser: %v", err)
		}
		if err := app.HiddenLibraries.SetServerHidden(delUser.ID, source, []string{"lib-1"}); err != nil {
			t.Fatalf("set delUser hidden: %v", err)
		}
		_, delToken, err := app.Auth.AuthenticateUser(delUser, true)
		if err != nil {
			t.Fatalf("issue delToken: %v", err)
		}
		delOp := watchCleanupOperation{ID: "crash-del-op", Kind: "user_delete", Target: delUser.ID, Phase: "committed", Users: []string{delUser.ID}, ClearUser: true}
		if err := db.withWriteTx(func() error {
			for _, q := range []string{
				`DELETE FROM user_hidden_libraries WHERE user_id = ?`,
				`DELETE FROM user_servers WHERE user_id = ?`,
				`DELETE FROM users WHERE id = ?`,
			} {
				if err := db.execParams(q, delUser.ID); err != nil {
					return err
				}
			}
			return writeCleanupOperation(db, delOp)
		}); err != nil {
			t.Fatalf("simulate crash user_delete: %v", err)
		}

		// Case 2: pending user_update committed in SQLite before crash.
		updUser, err := app.UserStore.Create("crash-upd", "password123", []string{source})
		if err != nil {
			t.Fatalf("create updUser: %v", err)
		}
		_, updToken, err := app.Auth.AuthenticateUser(updUser, true)
		if err != nil {
			t.Fatalf("issue updToken: %v", err)
		}
		updOp := watchCleanupOperation{ID: "crash-upd-op", Kind: "user_update", Target: updUser.ID, Phase: "committed", Users: []string{updUser.ID}, ClearUser: true}
		if err := db.withWriteTx(func() error {
			if err := db.execParams(`UPDATE users SET username = ? WHERE id = ?`, "crash-upd-after", updUser.ID); err != nil {
				return err
			}
			if err := db.execParams(`INSERT INTO user_hidden_libraries (user_id, server_id, library_id) VALUES (?, ?, ?)`, updUser.ID, source, "lib-after"); err != nil {
				return err
			}
			return writeCleanupOperation(db, updOp)
		}); err != nil {
			t.Fatalf("simulate crash user_update: %v", err)
		}

		const sentinelKey = "__activity_recovery_sentinel__"
		sentinel := upstreamWatchActivity{lastWatchAt: 556677, lastEventKind: "verified_recovery"}
		app.ActivityStore.mu.Lock()
		app.ActivityStore.rows[sentinelKey] = sentinel
		app.IDStore.mu.Lock()
		runWithTimeout(t, "recoverWatchLifecycleLocked for user ops", 5*time.Second, func() {
			app.watchLifecycleMu.Lock()
			defer app.watchLifecycleMu.Unlock()
			if err := app.recoverWatchLifecycleLocked(); err != nil {
				t.Errorf("recoverWatchLifecycleLocked: %v", err)
			}
		})
		app.IDStore.mu.Unlock()
		gotSentinel, sentinelKept := app.ActivityStore.rows[sentinelKey]
		app.ActivityStore.mu.Unlock()

		if !sentinelKept || gotSentinel != sentinel {
			t.Fatalf("user crash recovery reloaded ActivityStore: kept=%v val=%+v", sentinelKept, gotSentinel)
		}
		app.IDStore.mu.RLock()
		entryAfter := app.IDStore.virtualToOriginal[virtual]
		app.IDStore.mu.RUnlock()
		if entryAfter != entryBefore {
			t.Fatal("user crash recovery rebuilt unrelated IDStore")
		}
		if app.lifecyclePending {
			t.Fatal("lifecyclePending stayed true after recovery")
		}
		if app.UserStore.Get(delUser.ID) != nil || app.HiddenLibraries.HiddenForUser(delUser.ID) != nil {
			t.Fatal("recovered user_delete left stale in-memory state")
		}
		if app.Auth.HasIssuedToken(delToken) || app.Auth.HasIssuedToken(updToken) {
			t.Fatal("recovered user operations failed to revoke tokens")
		}
		recoveredUpd := app.UserStore.Get(updUser.ID)
		if recoveredUpd == nil || recoveredUpd.Username != "crash-upd-after" {
			t.Fatalf("recovered user_update = %+v, want username crash-upd-after", recoveredUpd)
		}
		if got := app.HiddenLibraries.UserHiddenJSON(updUser.ID); !reflect.DeepEqual(got, map[string][]string{source: {"lib-after"}}) {
			t.Fatalf("recovered hidden libraries = %v, want lib-after", got)
		}
		ops, err := app.pendingCleanupOperations()
		if err != nil {
			t.Fatalf("pendingCleanupOperations: %v", err)
		}
		if len(ops) != 0 {
			t.Fatalf("pending operations not cleared: %+v", ops)
		}
	})
}

func TestUserLifecyclePrehashedRequiredUnderLock(t *testing.T) {
	store := newTestUserStore(t)
	user, err := store.CreateWithServerLimits("prehash-user", "password123", nil, nil)
	if err != nil {
		t.Fatalf("CreateWithServerLimits: %v", err)
	}
	newPass := "newpassword456"
	store.mu.Lock()
	err = store.updateWithServerLimitsLocked(user.ID, nil, &newPass, "", nil, nil, nil, nil)
	store.mu.Unlock()
	if err == nil {
		t.Fatal("expected updateWithServerLimitsLocked to reject empty prehashed password")
	}

	// Ensure HTTP create/update still succeed end-to-end.
	withHomeLibraryApp(t, func(app *App, handler http.Handler, _ *atomic.Int32) {
		token := loginToken(t, handler, "secret")
		create := doJSONRequest(t, handler, http.MethodPost, "/admin/api/users", map[string]any{
			"username": "http-create-user", "password": "password123",
		}, token)
		if create.Code != http.StatusCreated {
			t.Fatalf("create status=%d body=%s", create.Code, create.Body.String())
		}
		var body struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(create.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if app.UserStore.Authenticate("http-create-user", "password123") == nil {
			t.Fatal("created user failed auth")
		}
		// Duplicate create fast-fails with 409.
		dup := doJSONRequest(t, handler, http.MethodPost, "/admin/api/users", map[string]any{
			"username": "http-create-user", "password": "password123",
		}, token)
		if dup.Code != http.StatusConflict {
			t.Fatalf("duplicate create status=%d, want 409", dup.Code)
		}
	})
}

func TestUserStoreAllowedServersOrderMatchesReload(t *testing.T) {
	store := newTestUserStore(t)

	assertOrderMatchesReload := func(step, userID string, want []string) {
		t.Helper()
		memUser := store.Get(userID)
		if memUser == nil {
			t.Fatalf("%s: user missing in memory", step)
		}
		reloadedStore, err := NewUserStore(store.db, nil)
		if err != nil {
			t.Fatalf("%s: reload UserStore: %v", step, err)
		}
		dbUser := reloadedStore.Get(userID)
		if dbUser == nil {
			t.Fatalf("%s: user missing after reload", step)
		}
		if !reflect.DeepEqual(memUser.AllowedServers, want) {
			t.Fatalf("%s: in-memory AllowedServers = %v, want %v", step, memUser.AllowedServers, want)
		}
		if !reflect.DeepEqual(memUser.AllowedServers, dbUser.AllowedServers) {
			t.Fatalf("%s: in-memory AllowedServers %v != reloaded AllowedServers %v", step, memUser.AllowedServers, dbUser.AllowedServers)
		}
	}

	user, err := store.Create("order-user", "password123", []string{"srv-z", "srv-m", "srv-a", "srv-m"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	wantCreated := []string{"srv-a", "srv-m", "srv-z"}
	if !reflect.DeepEqual(user.AllowedServers, wantCreated) {
		t.Fatalf("Create returned AllowedServers = %v, want %v", user.AllowedServers, wantCreated)
	}
	assertOrderMatchesReload("create", user.ID, wantCreated)

	updatedServers := []string{"srv-y", "srv-d", "srv-b", "srv-d"}
	if err := store.Update(user.ID, nil, nil, nil, &updatedServers); err != nil {
		t.Fatalf("Update: %v", err)
	}
	assertOrderMatchesReload("update", user.ID, []string{"srv-b", "srv-d", "srv-y"})
}
