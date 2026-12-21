package backend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Regression target: deleting a source with many independent whole-item mappings
// should not execute per-virtual-row cleanup SQL. SQLite fixture and HTTP handler
// are completely isolated from production; this is not a real upstream delete.
func TestPhase2DeleteLargeSourceAvoidsPerItemSQL(t *testing.T) {
	withHomeLibraryApp(t, func(app *App, handler http.Handler, _ *atomic.Int32) {
		source := app.Upstream.Clients()[0].ID
		const items = 20000
		if err := app.IDStore.db.withWriteTx(func() error {
			for i := 0; i < items; i++ {
				id := fmt.Sprintf("phase2-delete-virtual-%06d", i)
				original := fmt.Sprintf("fixture-source-item-%06d", i)
				if err := app.IDStore.db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", id, original, source); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		unlock := app.lockLifecycleStores()
		err := app.reloadLifecycleStoresLocked(true)
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		token := loginToken(t, handler, "secret")
		started := time.Now()
		rr := doJSONRequest(t, handler, http.MethodDelete, "/admin/api/upstream/"+source, nil, token)
		elapsed := time.Since(started)
		if rr.Code != http.StatusOK {
			t.Fatalf("delete status=%d body=%s", rr.Code, rr.Body.String())
		}
		var count int
		stmt, err := app.IDStore.db.prepare("SELECT COUNT(*) FROM id_mappings")
		if err != nil {
			t.Fatal(err)
		}
		defer stmt.finalize()
		if row, err := stmt.step(); err != nil {
			t.Fatal(err)
		} else if row {
			count = stmt.columnInt(0)
		}
		if count != 0 {
			t.Fatalf("removed source has %d leftover mappings", count)
		}
		t.Logf("synthetic_delete_20k_elapsed=%s", elapsed)
		if limit := phase2PerfLimit(900 * time.Millisecond); elapsed > limit {
			t.Fatalf("20k single-source delete took %s, expected batched cleanup <%s", elapsed, limit)
		}
	})
}

// Regression target: deleting one source when the database also holds many
// unrelated mappings and media merge groups should avoid full DB reload and
// per-row merge-group DELETE statements.
func TestPhase2DeleteLargeSourceWithMergeGroupsAndUnrelatedData(t *testing.T) {
	withHomeLibraryApp(t, func(app *App, handler http.Handler, _ *atomic.Int32) {
		target := app.Upstream.Clients()[0].ID
		const (
			otherSource    = "other-unrelated-source"
			unrelatedItems = 5000
			targetItems    = 2000
		)
		if err := app.IDStore.db.withWriteTx(func() error {
			for i := 0; i < unrelatedItems; i++ {
				vid := fmt.Sprintf("keep-virtual-%06d", i)
				oid := fmt.Sprintf("keep-orig-%06d", i)
				snapBytes, err := json.Marshal(&mergeStoredGroup{
					VirtualID: vid,
					Policy:    mergePolicyExact,
					MediaType: "Movie",
					Members: []mergeStoredMember{{
						Ref:      mergeVersionRef{ServerID: otherSource, ItemID: oid, MediaSourceID: "ms"},
						Identity: mergeIdentity{Type: "Movie"},
					}},
				})
				if err != nil {
					return err
				}
				if err := app.IDStore.db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", vid, oid, otherSource); err != nil {
					return err
				}
				if err := app.IDStore.db.execParams("INSERT INTO media_merge_groups(virtual_id,snapshot) VALUES(?,?)", vid, string(snapBytes)); err != nil {
					return err
				}
				if err := app.IDStore.db.execParams("INSERT INTO media_merge_members(server_id,item_id,source_id,virtual_id) VALUES(?,?,?,?)", otherSource, oid, "ms", vid); err != nil {
					return err
				}
			}
			for i := 0; i < targetItems; i++ {
				vid := fmt.Sprintf("del-virtual-%06d", i)
				oid := fmt.Sprintf("del-orig-%06d", i)
				snapBytes, err := json.Marshal(&mergeStoredGroup{
					VirtualID: vid,
					Policy:    mergePolicyExact,
					MediaType: "Movie",
					Members: []mergeStoredMember{{
						Ref:      mergeVersionRef{ServerID: target, ItemID: oid, MediaSourceID: "ms"},
						Identity: mergeIdentity{Type: "Movie"},
					}},
				})
				if err != nil {
					return err
				}
				if err := app.IDStore.db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", vid, oid, target); err != nil {
					return err
				}
				if err := app.IDStore.db.execParams("INSERT INTO media_merge_groups(virtual_id,snapshot) VALUES(?,?)", vid, string(snapBytes)); err != nil {
					return err
				}
				if err := app.IDStore.db.execParams("INSERT INTO media_merge_members(server_id,item_id,source_id,virtual_id) VALUES(?,?,?,?)", target, oid, "ms", vid); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		unlock := app.lockLifecycleStores()
		err := app.reloadLifecycleStoresLocked(true)
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		token := loginToken(t, handler, "secret")
		started := time.Now()
		rr := doJSONRequest(t, handler, http.MethodDelete, "/admin/api/upstream/"+target, nil, token)
		elapsed := time.Since(started)
		if rr.Code != http.StatusOK {
			t.Fatalf("delete status=%d body=%s", rr.Code, rr.Body.String())
		}
		queryCount := func(sql string) int {
			stmt, err := app.IDStore.db.prepare(sql)
			if err != nil {
				t.Fatal(err)
			}
			defer stmt.finalize()
			row, err := stmt.step()
			if err != nil || !row {
				t.Fatalf("step %s: row=%v err=%v", sql, row, err)
			}
			return stmt.columnInt(0)
		}
		if got := queryCount("SELECT COUNT(*) FROM id_mappings"); got != unrelatedItems {
			t.Fatalf("id_mappings count=%d want %d", got, unrelatedItems)
		}
		if got := queryCount("SELECT COUNT(*) FROM media_merge_groups"); got != unrelatedItems {
			t.Fatalf("media_merge_groups count=%d want %d", got, unrelatedItems)
		}
		if got := queryCount("SELECT COUNT(*) FROM media_merge_members"); got != unrelatedItems {
			t.Fatalf("media_merge_members count=%d want %d", got, unrelatedItems)
		}
		if got := len(app.IDStore.virtualToOriginal); got != unrelatedItems {
			t.Fatalf("in-memory virtualToOriginal=%d want %d", got, unrelatedItems)
		}
		if got := len(app.IDStore.mergeState.Groups); got != unrelatedItems {
			t.Fatalf("in-memory merge groups=%d want %d", got, unrelatedItems)
		}
		t.Logf("synthetic_delete_2k_with_5k_unrelated_merge_elapsed=%s", elapsed)
		if limit := phase2PerfLimit(1500 * time.Millisecond); elapsed > limit {
			t.Fatalf("delete with merge groups took %s, expected <%s", elapsed, limit)
		}
	})
}

func phase2ThreeServerConfig(urlA, urlB, urlC string) string {
	return fmt.Sprintf(`server:
  port: 8096
  name: "Test"
  id: "svr"
admin:
  username: "admin"
  password: "secret"
playback:
  mode: "proxy"
timeouts:
  api: 30000
  global: 15000
  login: 10000
  healthCheck: 10000
  healthInterval: 60000
proxies: []
upstream:
  - id: "server-a"
    name: "A"
    url: %q
    username: "u1"
    password: "p1"
    maxConcurrent: 1
  - id: "server-b"
    name: "B"
    url: %q
    username: "u2"
    password: "p2"
    maxConcurrent: 1
  - id: "server-c"
    name: "C"
    url: %q
    username: "u3"
    password: "p3"
    maxConcurrent: 1
`, urlA, urlB, urlC)
}

func queryCountForTest(t *testing.T, db *sqliteDB, sql string, args ...any) int {
	t.Helper()
	stmt, err := db.prepare(sql)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.finalize()
	if len(args) > 0 {
		if err := stmt.bindAll(args...); err != nil {
			t.Fatal(err)
		}
	}
	row, err := stmt.step()
	if err != nil || !row {
		t.Fatalf("step %s: row=%v err=%v", sql, row, err)
	}
	return stmt.columnInt(0)
}

func queryMappingForTest(t *testing.T, db *sqliteDB, virtualID string) (originalID, serverID string, ok bool) {
	t.Helper()
	stmt, err := db.prepare("SELECT original_id, server_id FROM id_mappings WHERE virtual_id = ?")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.finalize()
	if err := stmt.bindAll(virtualID); err != nil {
		t.Fatal(err)
	}
	row, err := stmt.step()
	if err != nil {
		t.Fatal(err)
	}
	if !row {
		return "", "", false
	}
	return stmt.columnText(0), stmt.columnText(1), true
}

func queryGroupSnapshotForTest(t *testing.T, db *sqliteDB, virtualID string) string {
	t.Helper()
	stmt, err := db.prepare("SELECT snapshot FROM media_merge_groups WHERE virtual_id = ?")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.finalize()
	if err := stmt.bindAll(virtualID); err != nil {
		t.Fatal(err)
	}
	row, err := stmt.step()
	if err != nil {
		t.Fatal(err)
	}
	if !row {
		return ""
	}
	return stmt.columnText(0)
}

func decodeGroupSnapshotForTest(t *testing.T, db *sqliteDB, virtualID string) mergeStoredGroup {
	t.Helper()
	raw := queryGroupSnapshotForTest(t, db, virtualID)
	if strings.TrimSpace(raw) == "" {
		t.Fatalf("group %s snapshot is missing or empty", virtualID)
	}
	var group mergeStoredGroup
	if err := json.Unmarshal([]byte(raw), &group); err != nil {
		t.Fatalf("group %s snapshot invalid JSON: %v (raw=%s)", virtualID, err, raw)
	}
	if group.VirtualID != virtualID {
		t.Fatalf("group %s snapshot VirtualID=%q", virtualID, group.VirtualID)
	}
	return group
}

func assertGroupExcludesSources(t *testing.T, group mergeStoredGroup, banned ...string) {
	t.Helper()
	isBanned := func(server string) bool {
		for _, b := range banned {
			if server == b {
				return true
			}
		}
		return false
	}
	for _, m := range group.Members {
		if isBanned(m.Ref.ServerID) {
			t.Fatalf("group %s active Members still contains %s: %+v", group.VirtualID, m.Ref.ServerID, m)
		}
	}
	for _, item := range group.LegacyItems {
		if isBanned(item.ServerID) {
			t.Fatalf("group %s LegacyItems still contains %s: %+v", group.VirtualID, item.ServerID, item)
		}
	}
	for _, lv := range group.LegacyVersions {
		if isBanned(lv.ServerID) {
			t.Fatalf("group %s LegacyVersions still contains %s: %+v", group.VirtualID, lv.ServerID, lv)
		}
	}
}

func queryWatchRowForTest(t *testing.T, db *sqliteDB, userID, virtualID string) (serverID, origID, seriesVID, seriesOID string, runtime int64, ok bool) {
	t.Helper()
	stmt, err := db.prepare("SELECT server_id, original_item_id, series_virtual_id, series_original_id, runtime_ticks FROM user_watch_progress WHERE proxy_user_id = ? AND virtual_item_id = ?")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.finalize()
	if err := stmt.bindAll(userID, virtualID); err != nil {
		t.Fatal(err)
	}
	row, err := stmt.step()
	if err != nil {
		t.Fatal(err)
	}
	if !row {
		return "", "", "", "", 0, false
	}
	return stmt.columnText(0), stmt.columnText(1), stmt.columnText(2), stmt.columnText(3), stmt.columnInt64(4), true
}

func TestPhase2DeleteCrossServerSharedMappingsAndMergeGroups(t *testing.T) {
	stub := phase1AUpstreamStub(t)
	defer stub.Close()

	withTempAppConfig(t, phase2ThreeServerConfig(stub.URL, stub.URL, stub.URL), func(app *App, handler http.Handler) {
		db := app.IDStore.db
		const userID = "u-cross"
		insertGroup := func(group *mergeStoredGroup) error {
			data, err := json.Marshal(group)
			if err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO media_merge_groups(virtual_id,snapshot) VALUES(?,?)", group.VirtualID, string(data)); err != nil {
				return err
			}
			for _, m := range group.Members {
				if err := db.execParams("INSERT INTO media_merge_members(server_id,item_id,source_id,virtual_id) VALUES(?,?,?,?)",
					m.Ref.ServerID, m.Ref.ItemID, m.Ref.MediaSourceID, group.VirtualID); err != nil {
					return err
				}
			}
			for _, alias := range group.Aliases {
				if err := db.execParams("INSERT INTO media_merge_aliases(alias_id,virtual_id) VALUES(?,?)", alias, group.VirtualID); err != nil {
					return err
				}
			}
			instances := mergeGroupInstances(group)
			for _, id := range append([]string{group.VirtualID}, group.Aliases...) {
				if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)",
					id, instances[0].OriginalID, instances[0].ServerID); err != nil {
					return err
				}
				for _, inst := range instances[1:] {
					if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)",
						id, inst.OriginalID, inst.ServerID); err != nil {
						return err
					}
				}
			}
			return nil
		}

		if err := db.withWriteTx(func() error {
			// Standalone exclusive A.
			if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", "solo-a", "oa-solo", "server-a"); err != nil {
				return err
			}
			// Standalone promoted: A primary, B secondary, C tertiary.
			if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", "promo-stand", "oa-promo", "server-a"); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", "promo-stand", "ob-promo", "server-b"); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", "promo-stand", "oc-promo", "server-c"); err != nil {
				return err
			}
			// Standalone secondary-only: B primary, A secondary, C tertiary.
			if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", "sec-stand", "ob-sec", "server-b"); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", "sec-stand", "oa-sec", "server-a"); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", "sec-stand", "oc-sec", "server-c"); err != nil {
				return err
			}
			// Unrelated standalone B.
			if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", "solo-b", "ob-solo", "server-b"); err != nil {
				return err
			}
			// Exclusive series on A.
			if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", "series-solo-a", "oa-series-solo", "server-a"); err != nil {
				return err
			}

			// Shared merge group promoted (A primary -> B primary) with alias.
			if err := insertGroup(&mergeStoredGroup{
				VirtualID: "mg-promo",
				Policy:    mergePolicyExact,
				MediaType: "Movie",
				Aliases:   []string{"mg-promo-alias"},
				Members: []mergeStoredMember{
					{Ref: mergeVersionRef{ServerID: "server-a", ItemID: "oa-mg-promo", MediaSourceID: "msa"}, Identity: mergeIdentity{Type: "Movie"}},
					{Ref: mergeVersionRef{ServerID: "server-b", ItemID: "ob-mg-promo", MediaSourceID: "msb"}, Identity: mergeIdentity{Type: "Movie"}},
				},
			}); err != nil {
				return err
			}
			// Shared merge group secondary-only (B primary, A secondary, C tertiary) with alias.
			if err := insertGroup(&mergeStoredGroup{
				VirtualID: "mg-sec",
				Policy:    mergePolicyExact,
				MediaType: "Movie",
				Aliases:   []string{"mg-sec-alias"},
				Members: []mergeStoredMember{
					{Ref: mergeVersionRef{ServerID: "server-b", ItemID: "ob-mg-sec", MediaSourceID: "msb"}, Identity: mergeIdentity{Type: "Movie"}},
					{Ref: mergeVersionRef{ServerID: "server-a", ItemID: "oa-mg-sec", MediaSourceID: "msa"}, Identity: mergeIdentity{Type: "Movie"}},
					{Ref: mergeVersionRef{ServerID: "server-c", ItemID: "oc-mg-sec", MediaSourceID: "msc"}, Identity: mergeIdentity{Type: "Movie"}},
				},
			}); err != nil {
				return err
			}
			// Exclusive merge group on A with alias.
			if err := insertGroup(&mergeStoredGroup{
				VirtualID: "mg-solo-a",
				Policy:    mergePolicyExact,
				MediaType: "Movie",
				Aliases:   []string{"mg-solo-a-alias"},
				Members: []mergeStoredMember{
					{Ref: mergeVersionRef{ServerID: "server-a", ItemID: "oa-mg-solo", MediaSourceID: "msa"}, Identity: mergeIdentity{Type: "Movie"}},
				},
			}); err != nil {
				return err
			}
			// Shared Series merge group (A primary -> B primary).
			if err := insertGroup(&mergeStoredGroup{
				VirtualID: "mg-series-promo",
				Policy:    mergePolicyWork,
				MediaType: "Series",
				Members: []mergeStoredMember{
					{Ref: mergeVersionRef{ServerID: "server-a", ItemID: "oa-series-promo", SourceIndex: -1}, Identity: mergeIdentity{Type: "Series"}},
					{Ref: mergeVersionRef{ServerID: "server-b", ItemID: "ob-series-promo", SourceIndex: -1}, Identity: mergeIdentity{Type: "Series"}},
				},
			}); err != nil {
				return err
			}

			// Watch progress referencing deleted, promoted, secondary, and series IDs.
			watchRows := []struct {
				vid, sid, oid, itemType, svid, soid string
				runtime                             int64
			}{
				{"solo-a", "server-a", "oa-solo", "Movie", "", "", 100},
				{"promo-stand", "server-a", "oa-promo", "Movie", "", "", 200},
				{"mg-promo", "server-a", "oa-mg-promo", "Movie", "", "", 300},
				{"mg-promo-alias", "server-a", "oa-mg-promo", "Movie", "", "", 350},
				{"mg-sec", "server-a", "oa-mg-sec", "Movie", "", "", 400},
				{"solo-b", "server-b", "ob-solo", "Episode", "mg-series-promo", "oa-series-promo", 500},
				{"sec-stand", "server-b", "ob-sec", "Episode", "series-solo-a", "oa-series-solo", 600},
			}
			for _, w := range watchRows {
				if err := db.execParams(`INSERT INTO user_watch_progress
					(proxy_user_id, virtual_item_id, server_id, original_item_id, item_type, series_virtual_id, series_original_id, runtime_ticks)
					VALUES(?,?,?,?,?,?,?,?)`, userID, w.vid, w.sid, w.oid, w.itemType, w.svid, w.soid, w.runtime); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		unlock := app.lockLifecycleStores()
		err := app.reloadLifecycleStoresLocked(true)
		unlock()
		if err != nil {
			t.Fatal(err)
		}

		admin := loginToken(t, handler, "secret")
		rr := doJSONRequest(t, handler, http.MethodDelete, "/admin/api/upstream/server-a", nil, admin)
		if rr.Code != http.StatusOK {
			t.Fatalf("delete status=%d body=%s", rr.Code, rr.Body.String())
		}

		// Verify deleted server has zero leftover references in SQLite.
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM id_mappings WHERE server_id = ?", "server-a"); got != 0 {
			t.Fatalf("id_mappings server-a count=%d want 0", got)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM id_additional_instances WHERE server_id = ?", "server-a"); got != 0 {
			t.Fatalf("id_additional_instances server-a count=%d want 0", got)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM media_merge_members WHERE server_id = ?", "server-a"); got != 0 {
			t.Fatalf("media_merge_members server-a count=%d want 0", got)
		}

		// Verify standalone rows.
		if _, _, ok := queryMappingForTest(t, db, "solo-a"); ok {
			t.Fatal("solo-a still present in id_mappings")
		}
		if _, _, ok := queryMappingForTest(t, db, "series-solo-a"); ok {
			t.Fatal("series-solo-a still present in id_mappings")
		}
		if oid, sid, ok := queryMappingForTest(t, db, "promo-stand"); !ok || sid != "server-b" || oid != "ob-promo" {
			t.Fatalf("promo-stand=(%s,%s,ok=%v) want (ob-promo,server-b,true)", oid, sid, ok)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM id_additional_instances WHERE virtual_id = ? AND server_id = ?", "promo-stand", "server-c"); got != 1 {
			t.Fatalf("promo-stand secondary server-c count=%d want 1", got)
		}
		if oid, sid, ok := queryMappingForTest(t, db, "sec-stand"); !ok || sid != "server-b" || oid != "ob-sec" {
			t.Fatalf("sec-stand=(%s,%s,ok=%v) want (ob-sec,server-b,true)", oid, sid, ok)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM id_additional_instances WHERE virtual_id = ? AND server_id = ?", "sec-stand", "server-c"); got != 1 {
			t.Fatalf("sec-stand secondary server-c count=%d want 1", got)
		}

		// Verify merge groups & aliases.
		for _, id := range []string{"mg-solo-a", "mg-solo-a-alias"} {
			if _, _, ok := queryMappingForTest(t, db, id); ok {
				t.Fatalf("%s still present in id_mappings", id)
			}
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM media_merge_groups WHERE virtual_id = ?", "mg-solo-a"); got != 0 {
			t.Fatalf("mg-solo-a still present in media_merge_groups")
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM media_merge_aliases WHERE virtual_id = ?", "mg-solo-a"); got != 0 {
			t.Fatalf("mg-solo-a alias still present in media_merge_aliases")
		}

		for _, id := range []string{"mg-promo", "mg-promo-alias"} {
			if oid, sid, ok := queryMappingForTest(t, db, id); !ok || sid != "server-b" || oid != "ob-mg-promo" {
				t.Fatalf("%s=(%s,%s,ok=%v) want (ob-mg-promo,server-b,true)", id, oid, sid, ok)
			}
		}
		for _, id := range []string{"mg-sec", "mg-sec-alias"} {
			if oid, sid, ok := queryMappingForTest(t, db, id); !ok || sid != "server-b" || oid != "ob-mg-sec" {
				t.Fatalf("%s=(%s,%s,ok=%v) want (ob-mg-sec,server-b,true)", id, oid, sid, ok)
			}
			if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM id_additional_instances WHERE virtual_id = ? AND server_id = ?", id, "server-c"); got != 1 {
				t.Fatalf("%s secondary server-c count=%d want 1", id, got)
			}
		}
		for _, gid := range []string{"mg-promo", "mg-sec", "mg-series-promo"} {
			group := decodeGroupSnapshotForTest(t, db, gid)
			if len(group.Members) == 0 {
				t.Fatalf("group %s expected non-empty active Members", gid)
			}
			assertGroupExcludesSources(t, group, "server-a")
		}

		// Verify watch progress rows.
		if _, _, _, _, _, ok := queryWatchRowForTest(t, db, userID, "solo-a"); ok {
			t.Fatal("watch row for solo-a should be deleted")
		}
		if sid, oid, _, _, rt, ok := queryWatchRowForTest(t, db, userID, "promo-stand"); !ok || sid != "server-b" || oid != "ob-promo" || rt != 0 {
			t.Fatalf("watch promo-stand=(%s,%s,rt=%d,ok=%v) want (server-b,ob-promo,0,true)", sid, oid, rt, ok)
		}
		if sid, oid, _, _, rt, ok := queryWatchRowForTest(t, db, userID, "mg-promo"); !ok || sid != "server-b" || oid != "ob-mg-promo" || rt != 0 {
			t.Fatalf("watch mg-promo=(%s,%s,rt=%d,ok=%v) want (server-b,ob-mg-promo,0,true)", sid, oid, rt, ok)
		}
		if sid, oid, _, _, rt, ok := queryWatchRowForTest(t, db, userID, "mg-promo-alias"); !ok || sid != "server-b" || oid != "ob-mg-promo" || rt != 0 {
			t.Fatalf("watch mg-promo-alias=(%s,%s,rt=%d,ok=%v) want (server-b,ob-mg-promo,0,true)", sid, oid, rt, ok)
		}
		if sid, oid, _, _, rt, ok := queryWatchRowForTest(t, db, userID, "mg-sec"); !ok || sid != "server-b" || oid != "ob-mg-sec" || rt != 0 {
			t.Fatalf("watch mg-sec=(%s,%s,rt=%d,ok=%v) want (server-b,ob-mg-sec,0,true)", sid, oid, rt, ok)
		}
		if sid, _, svid, soid, _, ok := queryWatchRowForTest(t, db, userID, "solo-b"); !ok || sid != "server-b" || svid != "mg-series-promo" || soid != "ob-series-promo" {
			t.Fatalf("watch solo-b=(sid=%s,svid=%s,soid=%s,ok=%v) want (server-b,mg-series-promo,ob-series-promo,true)", sid, svid, soid, ok)
		}
		if sid, _, svid, soid, _, ok := queryWatchRowForTest(t, db, userID, "sec-stand"); !ok || sid != "server-b" || svid != "" || soid != "" {
			t.Fatalf("watch sec-stand=(sid=%s,svid=%s,soid=%s,ok=%v) want (server-b,'','',true)", sid, svid, soid, ok)
		}

		// Verify in-memory IDStore state matches DB.
		if res := app.IDStore.ResolveVirtualID("mg-promo"); res == nil || res.ServerID != "server-b" || res.OriginalID != "ob-mg-promo" {
			t.Fatalf("memory mg-promo=%+v want server-b/ob-mg-promo", res)
		}
		if res := app.IDStore.ResolveVirtualID("mg-promo-alias"); res == nil || res.ServerID != "server-b" || res.OriginalID != "ob-mg-promo" {
			t.Fatalf("memory mg-promo-alias=%+v want server-b/ob-mg-promo", res)
		}
		if res := app.IDStore.ResolveVirtualID("mg-sec"); res == nil || res.ServerID != "server-b" || len(res.OtherInstances) != 1 || res.OtherInstances[0].ServerID != "server-c" {
			t.Fatalf("memory mg-sec=%+v want server-b + [server-c]", res)
		}
		if app.IDStore.ResolveVirtualID("mg-solo-a") != nil || app.IDStore.ResolveVirtualID("mg-solo-a-alias") != nil {
			t.Fatal("memory mg-solo-a or alias still present")
		}

		// Verify empty mergeState.Items buckets are pruned on removal.
		for itemKey, bucket := range app.IDStore.mergeState.Items {
			if len(bucket) == 0 {
				t.Fatalf("empty mergeState.Items bucket left behind for %+v", itemKey)
			}
		}
		if got := len(app.IDStore.mergeState.Items[mergeItemKey{"server-a", "oa-mg-solo"}]); got != 0 {
			t.Fatalf("removed item still present in mergeState.Items")
		}
	})
}

func TestPhase2DeleteScaleSharedMergeGroups(t *testing.T) {
	stub := phase1AUpstreamStub(t)
	defer stub.Close()

	withTempAppConfig(t, phase1EDualPlaybackConfig(stub.URL, stub.URL), func(app *App, handler http.Handler) {
		db := app.IDStore.db
		const (
			sharedSecGroups   = 3000
			sharedPromoGroups = 1000
			sharedStand       = 2000
			soloAGroups       = 1000
		)
		if err := db.withWriteTx(func() error {
			for i := 0; i < sharedSecGroups; i++ {
				vid := fmt.Sprintf("mg-sec-%05d", i)
				oa, ob := fmt.Sprintf("oa-sec-%05d", i), fmt.Sprintf("ob-sec-%05d", i)
				snap, _ := json.Marshal(&mergeStoredGroup{
					VirtualID: vid, Policy: mergePolicyExact, MediaType: "Movie",
					Members: []mergeStoredMember{
						{Ref: mergeVersionRef{ServerID: "server-b", ItemID: ob, MediaSourceID: "ms"}, Identity: mergeIdentity{Type: "Movie"}},
						{Ref: mergeVersionRef{ServerID: "server-a", ItemID: oa, MediaSourceID: "ms"}, Identity: mergeIdentity{Type: "Movie"}},
					},
				})
				if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", vid, ob, "server-b"); err != nil {
					return err
				}
				if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", vid, oa, "server-a"); err != nil {
					return err
				}
				if err := db.execParams("INSERT INTO media_merge_groups(virtual_id,snapshot) VALUES(?,?)", vid, string(snap)); err != nil {
					return err
				}
				if err := db.execParams("INSERT INTO media_merge_members(server_id,item_id,source_id,virtual_id) VALUES(?,?,?,?)", "server-b", ob, "ms", vid); err != nil {
					return err
				}
				if err := db.execParams("INSERT INTO media_merge_members(server_id,item_id,source_id,virtual_id) VALUES(?,?,?,?)", "server-a", oa, "ms", vid); err != nil {
					return err
				}
			}
			for i := 0; i < sharedPromoGroups; i++ {
				vid := fmt.Sprintf("mg-promo-%05d", i)
				oa, ob := fmt.Sprintf("oa-promo-%05d", i), fmt.Sprintf("ob-promo-%05d", i)
				snap, _ := json.Marshal(&mergeStoredGroup{
					VirtualID: vid, Policy: mergePolicyExact, MediaType: "Movie",
					Members: []mergeStoredMember{
						{Ref: mergeVersionRef{ServerID: "server-a", ItemID: oa, MediaSourceID: "ms"}, Identity: mergeIdentity{Type: "Movie"}},
						{Ref: mergeVersionRef{ServerID: "server-b", ItemID: ob, MediaSourceID: "ms"}, Identity: mergeIdentity{Type: "Movie"}},
					},
				})
				if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", vid, oa, "server-a"); err != nil {
					return err
				}
				if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", vid, ob, "server-b"); err != nil {
					return err
				}
				if err := db.execParams("INSERT INTO media_merge_groups(virtual_id,snapshot) VALUES(?,?)", vid, string(snap)); err != nil {
					return err
				}
				if err := db.execParams("INSERT INTO media_merge_members(server_id,item_id,source_id,virtual_id) VALUES(?,?,?,?)", "server-a", oa, "ms", vid); err != nil {
					return err
				}
				if err := db.execParams("INSERT INTO media_merge_members(server_id,item_id,source_id,virtual_id) VALUES(?,?,?,?)", "server-b", ob, "ms", vid); err != nil {
					return err
				}
			}
			for i := 0; i < sharedStand; i++ {
				vid := fmt.Sprintf("stand-sec-%05d", i)
				oa, ob := fmt.Sprintf("oa-st-%05d", i), fmt.Sprintf("ob-st-%05d", i)
				if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", vid, ob, "server-b"); err != nil {
					return err
				}
				if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", vid, oa, "server-a"); err != nil {
					return err
				}
			}
			for i := 0; i < soloAGroups; i++ {
				vid := fmt.Sprintf("mg-solo-%05d", i)
				oa := fmt.Sprintf("oa-solo-%05d", i)
				snap, _ := json.Marshal(&mergeStoredGroup{
					VirtualID: vid, Policy: mergePolicyExact, MediaType: "Movie",
					Members: []mergeStoredMember{
						{Ref: mergeVersionRef{ServerID: "server-a", ItemID: oa, MediaSourceID: "ms"}, Identity: mergeIdentity{Type: "Movie"}},
					},
				})
				if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", vid, oa, "server-a"); err != nil {
					return err
				}
				if err := db.execParams("INSERT INTO media_merge_groups(virtual_id,snapshot) VALUES(?,?)", vid, string(snap)); err != nil {
					return err
				}
				if err := db.execParams("INSERT INTO media_merge_members(server_id,item_id,source_id,virtual_id) VALUES(?,?,?,?)", "server-a", oa, "ms", vid); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		unlock := app.lockLifecycleStores()
		err := app.reloadLifecycleStoresLocked(true)
		unlock()
		if err != nil {
			t.Fatal(err)
		}

		admin := loginToken(t, handler, "secret")
		started := time.Now()
		rr := doJSONRequest(t, handler, http.MethodDelete, "/admin/api/upstream/server-a", nil, admin)
		elapsed := time.Since(started)
		if rr.Code != http.StatusOK {
			t.Fatalf("delete status=%d body=%s", rr.Code, rr.Body.String())
		}

		wantMappings := sharedSecGroups + sharedPromoGroups + sharedStand
		wantGroups := sharedSecGroups + sharedPromoGroups
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM id_mappings"); got != wantMappings {
			t.Fatalf("id_mappings=%d want %d", got, wantMappings)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM id_mappings WHERE server_id = 'server-a'"); got != 0 {
			t.Fatalf("leftover server-a mappings=%d", got)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM id_additional_instances"); got != 0 {
			t.Fatalf("id_additional_instances=%d want 0", got)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM media_merge_groups"); got != wantGroups {
			t.Fatalf("media_merge_groups=%d want %d", got, wantGroups)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM media_merge_members"); got != wantGroups {
			t.Fatalf("media_merge_members=%d want %d", got, wantGroups)
		}
		if got := len(app.IDStore.mergeState.Groups); got != wantGroups {
			t.Fatalf("memory merge groups=%d want %d", got, wantGroups)
		}
		t.Logf("synthetic_delete_shared_4k_merge_2k_stand_1k_solo_elapsed=%s", elapsed)
		if limit := phase2PerfLimit(2 * time.Second); elapsed > limit {
			t.Fatalf("shared merge delete took %s, expected <%s", elapsed, limit)
		}
	})
}

func phase2ThreeServerConfigABD(urlA, urlB, urlD string) string {
	return fmt.Sprintf(`server:
  port: 8096
  name: "Test"
  id: "svr"
admin:
  username: "admin"
  password: "secret"
playback:
  mode: "proxy"
timeouts:
  api: 30000
  global: 15000
  login: 10000
  healthCheck: 10000
  healthInterval: 60000
proxies: []
upstream:
  - id: "server-a"
    name: "A"
    url: %q
    username: "u1"
    password: "p1"
    maxConcurrent: 1
  - id: "server-b"
    name: "B"
    url: %q
    username: "u2"
    password: "p2"
    maxConcurrent: 1
  - id: "server-d"
    name: "D"
    url: %q
    username: "u4"
    password: "p4"
    maxConcurrent: 1
`, urlA, urlB, urlD)
}

func TestPhase2DeleteStaleSourceFallbackPath(t *testing.T) {
	stub := phase1AUpstreamStub(t)
	defer stub.Close()

	withTempAppConfig(t, phase2ThreeServerConfigABD(stub.URL, stub.URL, stub.URL), func(app *App, handler http.Handler) {
		db := app.IDStore.db
		insertGroup := func(group *mergeStoredGroup) error {
			data, err := json.Marshal(group)
			if err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO media_merge_groups(virtual_id,snapshot) VALUES(?,?)", group.VirtualID, string(data)); err != nil {
				return err
			}
			for _, m := range group.Members {
				if err := db.execParams("INSERT INTO media_merge_members(server_id,item_id,source_id,virtual_id) VALUES(?,?,?,?)",
					m.Ref.ServerID, m.Ref.ItemID, m.Ref.MediaSourceID, group.VirtualID); err != nil {
					return err
				}
			}
			for _, alias := range group.Aliases {
				if err := db.execParams("INSERT INTO media_merge_aliases(alias_id,virtual_id) VALUES(?,?)", alias, group.VirtualID); err != nil {
					return err
				}
			}
			instances := mergeGroupInstances(group)
			for _, id := range append([]string{group.VirtualID}, group.Aliases...) {
				if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)",
					id, instances[0].OriginalID, instances[0].ServerID); err != nil {
					return err
				}
				for _, inst := range instances[1:] {
					if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)",
						id, inst.OriginalID, inst.ServerID); err != nil {
						return err
					}
				}
			}
			return nil
		}

		if err := db.withWriteTx(func() error {
			// Standalone with stale third source.
			if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", "stand-stale", "ob-st", "server-b"); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", "stand-stale", "oa-st", "server-a"); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", "stand-stale", "oc-stale", "stale-c"); err != nil {
				return err
			}
			// Merge group where B stays primary, D stays valid secondary, A & stale-c are removed (triggers fallback path).
			if err := insertGroup(&mergeStoredGroup{
				VirtualID: "mg-stale",
				Policy:    mergePolicyExact,
				MediaType: "Movie",
				Aliases:   []string{"mg-stale-alias"},
				Members: []mergeStoredMember{
					{Ref: mergeVersionRef{ServerID: "server-b", ItemID: "ob-mg", MediaSourceID: "msb"}, Identity: mergeIdentity{Type: "Movie"}},
					{Ref: mergeVersionRef{ServerID: "server-a", ItemID: "oa-mg", MediaSourceID: "msa"}, Identity: mergeIdentity{Type: "Movie"}},
					{Ref: mergeVersionRef{ServerID: "stale-c", ItemID: "oc-mg", MediaSourceID: "msc"}, Identity: mergeIdentity{Type: "Movie"}},
					{Ref: mergeVersionRef{ServerID: "server-d", ItemID: "od-mg", MediaSourceID: "msd"}, Identity: mergeIdentity{Type: "Movie"}},
				},
			}); err != nil {
				return err
			}
			// Merge group where stale-c was primary, A & stale-c are removed, B promoted.
			if err := insertGroup(&mergeStoredGroup{
				VirtualID: "mg-stale-promo",
				Policy:    mergePolicyExact,
				MediaType: "Movie",
				Members: []mergeStoredMember{
					{Ref: mergeVersionRef{ServerID: "stale-c", ItemID: "oc-mgp", MediaSourceID: "msc"}, Identity: mergeIdentity{Type: "Movie"}},
					{Ref: mergeVersionRef{ServerID: "server-a", ItemID: "oa-mgp", MediaSourceID: "msa"}, Identity: mergeIdentity{Type: "Movie"}},
					{Ref: mergeVersionRef{ServerID: "server-b", ItemID: "ob-mgp", MediaSourceID: "msb"}, Identity: mergeIdentity{Type: "Movie"}},
				},
			}); err != nil {
				return err
			}
			// Legacy merge group with stale-c in LegacyVersions.
			if err := insertGroup(&mergeStoredGroup{
				VirtualID: "mg-legacy-stale",
				Policy:    mergePolicyLegacy,
				MediaType: "Movie",
				LegacyItems: []AdditionalInstance{
					{OriginalID: "ob-leg", ServerID: "server-b"},
					{OriginalID: "oa-leg", ServerID: "server-a"},
				},
				LegacyVersions: []mergeLegacyVersions{
					{ServerID: "server-b", ItemID: "ob-leg", SourceIDs: []string{"sb1"}},
					{ServerID: "stale-c", ItemID: "oc-leg", SourceIDs: []string{"sc1"}},
				},
			}); err != nil {
				return err
			}

			// Watch progress rows: stale-c on canonical, alias, and standalone; valid server-d on canonical and alias.
			watchRows := []struct {
				user, vid, sid, oid string
				runtime             int64
			}{
				{"u-stale", "mg-stale", "stale-c", "oc-mg", 111},
				{"u-stale", "mg-stale-alias", "stale-c", "oc-mg", 222},
				{"u-stale", "stand-stale", "stale-c", "oc-stale", 333},
				{"u-valid-d", "mg-stale", "server-d", "od-mg", 444},
				{"u-valid-d", "mg-stale-alias", "server-d", "od-mg", 555},
			}
			for _, w := range watchRows {
				if err := db.execParams(`INSERT INTO user_watch_progress
					(proxy_user_id, virtual_item_id, server_id, original_item_id, item_type, series_virtual_id, series_original_id, runtime_ticks)
					VALUES(?,?,?,?,?,?,?,?)`, w.user, w.vid, w.sid, w.oid, "Movie", "", "", w.runtime); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		unlock := app.lockLifecycleStores()
		err := app.reloadLifecycleStoresLocked(true)
		unlock()
		if err != nil {
			t.Fatal(err)
		}

		admin := loginToken(t, handler, "secret")
		rr := doJSONRequest(t, handler, http.MethodDelete, "/admin/api/upstream/server-a", nil, admin)
		if rr.Code != http.StatusOK {
			t.Fatalf("delete status=%d body=%s", rr.Code, rr.Body.String())
		}

		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM id_mappings WHERE server_id != 'server-b'"); got != 0 {
			t.Fatalf("non-server-b id_mappings count=%d want 0", got)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM id_additional_instances WHERE server_id != 'server-d'"); got != 0 {
			t.Fatalf("unexpected id_additional_instances count=%d want 0", got)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM id_additional_instances WHERE server_id = 'server-d'"); got != 2 {
			t.Fatalf("server-d id_additional_instances count=%d want 2 (canonical + alias)", got)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM media_merge_members WHERE server_id NOT IN ('server-b','server-d')"); got != 0 {
			t.Fatalf("unexpected media_merge_members count=%d want 0", got)
		}

		mgStale := decodeGroupSnapshotForTest(t, db, "mg-stale")
		assertGroupExcludesSources(t, mgStale, "server-a", "stale-c")
		if len(mgStale.Members) != 2 {
			t.Fatalf("mg-stale active Members=%d want 2 (server-b, server-d)", len(mgStale.Members))
		}
		mgPromo := decodeGroupSnapshotForTest(t, db, "mg-stale-promo")
		assertGroupExcludesSources(t, mgPromo, "server-a", "stale-c")
		if len(mgPromo.Members) != 1 || mgPromo.Members[0].Ref.ServerID != "server-b" {
			t.Fatalf("mg-stale-promo Members=%+v want [server-b]", mgPromo.Members)
		}
		mgLegacy := decodeGroupSnapshotForTest(t, db, "mg-legacy-stale")
		assertGroupExcludesSources(t, mgLegacy, "server-a", "stale-c")
		if len(mgLegacy.LegacyItems) != 1 || mgLegacy.LegacyItems[0].ServerID != "server-b" {
			t.Fatalf("mg-legacy-stale LegacyItems=%+v want [server-b]", mgLegacy.LegacyItems)
		}
		if len(mgLegacy.LegacyVersions) != 1 || mgLegacy.LegacyVersions[0].ServerID != "server-b" {
			t.Fatalf("mg-legacy-stale LegacyVersions=%+v want [server-b]", mgLegacy.LegacyVersions)
		}

		if oid, sid, ok := queryMappingForTest(t, db, "mg-stale-promo"); !ok || sid != "server-b" || oid != "ob-mgp" {
			t.Fatalf("mg-stale-promo=(%s,%s,ok=%v) want (ob-mgp,server-b,true)", oid, sid, ok)
		}
		if res := app.IDStore.ResolveVirtualID("mg-stale-alias"); res == nil || res.ServerID != "server-b" || len(res.OtherInstances) != 1 || res.OtherInstances[0].ServerID != "server-d" {
			t.Fatalf("memory mg-stale-alias=%+v want server-b + [server-d]", res)
		}
		if res := app.IDStore.ResolveVirtualID("stand-stale"); res == nil || res.ServerID != "server-b" || len(res.OtherInstances) != 0 {
			t.Fatalf("memory stand-stale=%+v want server-b only", res)
		}

		// Verify stale-c watch rows migrated to server-b while valid server-d watch rows survived.
		if sid, oid, _, _, rt, ok := queryWatchRowForTest(t, db, "u-stale", "mg-stale"); !ok || sid != "server-b" || oid != "ob-mg" || rt != 0 {
			t.Fatalf("watch u-stale/mg-stale=(%s,%s,rt=%d,ok=%v) want (server-b,ob-mg,0,true)", sid, oid, rt, ok)
		}
		if sid, oid, _, _, rt, ok := queryWatchRowForTest(t, db, "u-stale", "mg-stale-alias"); !ok || sid != "server-b" || oid != "ob-mg" || rt != 0 {
			t.Fatalf("watch u-stale/mg-stale-alias=(%s,%s,rt=%d,ok=%v) want (server-b,ob-mg,0,true)", sid, oid, rt, ok)
		}
		if sid, oid, _, _, rt, ok := queryWatchRowForTest(t, db, "u-stale", "stand-stale"); !ok || sid != "server-b" || oid != "ob-st" || rt != 0 {
			t.Fatalf("watch u-stale/stand-stale=(%s,%s,rt=%d,ok=%v) want (server-b,ob-st,0,true)", sid, oid, rt, ok)
		}
		if sid, oid, _, _, rt, ok := queryWatchRowForTest(t, db, "u-valid-d", "mg-stale"); !ok || sid != "server-d" || oid != "od-mg" || rt != 444 {
			t.Fatalf("watch u-valid-d/mg-stale=(%s,%s,rt=%d,ok=%v) want preserved (server-d,od-mg,444,true)", sid, oid, rt, ok)
		}
		if sid, oid, _, _, rt, ok := queryWatchRowForTest(t, db, "u-valid-d", "mg-stale-alias"); !ok || sid != "server-d" || oid != "od-mg" || rt != 555 {
			t.Fatalf("watch u-valid-d/mg-stale-alias=(%s,%s,rt=%d,ok=%v) want preserved (server-d,od-mg,555,true)", sid, oid, rt, ok)
		}

		// Reload from SQLite to confirm persistence matches memory.
		unlock = app.lockLifecycleStores()
		err = app.reloadLifecycleStoresLocked(true)
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		if len(app.IDStore.mergeState.RoutingMismatch) != 0 {
			t.Fatalf("unexpected RoutingMismatch after reload: %+v", app.IDStore.mergeState.RoutingMismatch)
		}
	})
}

func TestPhase2DeleteRemoveUpstreamIsolatesSurvivors(t *testing.T) {
	var loginsA, loginsB, loginsC atomic.Int64
	makeServer := func(counter *atomic.Int64, tok string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/Users/AuthenticateByName" {
				counter.Add(1)
				writeJSON(w, http.StatusOK, map[string]any{"AccessToken": tok, "User": map[string]any{"Id": "uid-" + tok}})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"Ok": true})
		}))
	}
	srvA := makeServer(&loginsA, "tok-a")
	defer srvA.Close()
	srvB := makeServer(&loginsB, "tok-b")
	defer srvB.Close()
	srvC := makeServer(&loginsC, "tok-c")
	defer srvC.Close()

	withTempAppConfig(t, phase2ThreeServerConfig(srvA.URL, srvB.URL, srvC.URL), func(app *App, handler http.Handler) {
		clientA := app.Upstream.ClientByID("server-a")
		clientB := app.Upstream.ClientByID("server-b")
		clientC := app.Upstream.ClientByID("server-c")
		if clientA == nil || clientB == nil || clientC == nil {
			t.Fatal("expected all 3 upstream clients")
		}
		if !clientA.IsOnline() || !clientB.IsOnline() || !clientC.IsOnline() {
			t.Fatal("expected all 3 upstream clients online")
		}
		if clientA.serverIndexValue() != 0 || clientB.serverIndexValue() != 1 || clientC.serverIndexValue() != 2 {
			t.Fatalf("unexpected initial indices: A=%d B=%d C=%d",
				clientA.serverIndexValue(), clientB.serverIndexValue(), clientC.serverIndexValue())
		}
		authA := clientA.authSnapshot()
		authC := clientC.authSnapshot()
		transportA := clientA.transport
		streamTransportA := clientA.streamTransport
		transportC := clientC.transport
		streamTransportC := clientC.streamTransport
		app.Upstream.mu.RLock()
		initialHealth := app.Upstream.health
		app.Upstream.mu.RUnlock()
		loginsA.Store(0)
		loginsC.Store(0)

		admin := loginToken(t, handler, "secret")
		rr := doJSONRequest(t, handler, http.MethodDelete, "/admin/api/upstream/server-b", nil, admin)
		if rr.Code != http.StatusOK {
			t.Fatalf("delete status=%d body=%s", rr.Code, rr.Body.String())
		}

		if app.Upstream.ClientByID("server-b") != nil {
			t.Fatal("deleted server-b still in pool")
		}
		if !clientB.isRetired() || clientB.IsOnline() {
			t.Fatalf("old server-b client retired=%v online=%v, want true/false", clientB.isRetired(), clientB.IsOnline())
		}
		if gotA := app.Upstream.ClientByID("server-a"); gotA != clientA {
			t.Fatal("server-a client pointer changed on server-b delete")
		}
		if gotC := app.Upstream.ClientByID("server-c"); gotC != clientC {
			t.Fatal("server-c client pointer changed on server-b delete")
		}
		if clientA.transport != transportA || clientA.streamTransport != streamTransportA {
			t.Fatal("server-a transports changed on server-b delete")
		}
		if clientC.transport != transportC || clientC.streamTransport != streamTransportC {
			t.Fatal("server-c transports changed on server-b delete")
		}
		app.Upstream.mu.RLock()
		afterHealth := app.Upstream.health
		app.Upstream.mu.RUnlock()
		if afterHealth != initialHealth || afterHealth == nil {
			t.Fatalf("health runner changed on server-b delete: before=%p after=%p", initialHealth, afterHealth)
		}
		if !clientA.IsOnline() || !clientC.IsOnline() {
			t.Fatal("surviving client went offline on server-b delete")
		}
		if clientA.authSnapshot() != authA || clientC.authSnapshot() != authC {
			t.Fatal("surviving client auth snapshot changed on server-b delete")
		}
		if clientA.serverIndexValue() != 0 || clientC.serverIndexValue() != 1 {
			t.Fatalf("surviving indices after delete: A=%d C=%d, want 0/1",
				clientA.serverIndexValue(), clientC.serverIndexValue())
		}
		if loginsA.Load() != 0 || loginsC.Load() != 0 {
			t.Fatalf("delete triggered unrelated logins: A=%d C=%d", loginsA.Load(), loginsC.Load())
		}
	})
}

func TestPhase2DeleteSQLiteQueryPlans(t *testing.T) {
	stub := phase1AUpstreamStub(t)
	defer stub.Close()

	withTempAppConfig(t, phase1EDualPlaybackConfig(stub.URL, stub.URL), func(app *App, _ http.Handler) {
		explain := func(query string, args ...any) string {
			stmt, err := app.IDStore.db.prepare("EXPLAIN QUERY PLAN " + query)
			if err != nil {
				t.Fatalf("explain %s: %v", query, err)
			}
			defer stmt.finalize()
			if len(args) > 0 {
				if err := stmt.bindAll(args...); err != nil {
					t.Fatal(err)
				}
			}
			var lines []string
			for {
				row, err := stmt.step()
				if err != nil {
					t.Fatal(err)
				}
				if !row {
					break
				}
				lines = append(lines, stmt.columnText(3))
			}
			return strings.Join(lines, " | ")
		}

		planAdd := explain("DELETE FROM id_additional_instances WHERE server_id = ?", "server-a")
		if !strings.Contains(planAdd, "idx_additional_server") {
			t.Fatalf("expected idx_additional_server in plan, got: %s", planAdd)
		}

		planMerge := explain("DELETE FROM media_merge_members WHERE server_id = ?", "server-a")
		if !strings.Contains(planMerge, "sqlite_autoindex_media_merge_members") && !strings.Contains(planMerge, "SEARCH media_merge_members") {
			t.Fatalf("expected PK prefix search in media_merge_members plan, got: %s", planMerge)
		}

		planWatch := explain("UPDATE user_watch_progress SET series_original_id = '' WHERE virtual_item_id IN (?) OR series_virtual_id IN (?)", "v1", "v1")
		if !strings.Contains(planWatch, "idx_watch_virtual_item") || !strings.Contains(planWatch, "idx_watch_series_virtual") {
			t.Fatalf("expected both watch indexes in OR plan, got: %s", planWatch)
		}

		planStaleWatch := explain(`UPDATE user_watch_progress SET
			server_id = (SELECT m.server_id FROM id_mappings m WHERE m.virtual_id = user_watch_progress.virtual_item_id),
			original_item_id = (SELECT m.original_id FROM id_mappings m WHERE m.virtual_id = user_watch_progress.virtual_item_id),
			runtime_ticks = 0, series_original_id = ''
			WHERE virtual_item_id IN (?)
			 AND EXISTS (SELECT 1 FROM id_mappings m WHERE m.virtual_id = user_watch_progress.virtual_item_id)
			 AND NOT EXISTS (SELECT 1 FROM (
			  SELECT virtual_id, server_id, original_id FROM id_mappings
			  UNION ALL SELECT virtual_id, server_id, original_id FROM id_additional_instances
			 ) i WHERE i.virtual_id = user_watch_progress.virtual_item_id
			  AND i.server_id = user_watch_progress.server_id
			  AND i.original_id = user_watch_progress.original_item_id)`, "v1")
		if !strings.Contains(planStaleWatch, "idx_watch_virtual_item") {
			t.Fatalf("expected idx_watch_virtual_item in stale watch migration plan, got: %s", planStaleWatch)
		}
		if strings.Contains(planStaleWatch, "SCAN id_mappings") || strings.Contains(planStaleWatch, "SCAN id_additional_instances") {
			t.Fatalf("expected indexed inner routing lookups in stale watch migration plan, got: %s", planStaleWatch)
		}
	})
}

func TestPhase2DeleteMismatchedAliasRoutingSelfHeals(t *testing.T) {
	stub := phase1AUpstreamStub(t)
	defer stub.Close()

	withTempAppConfig(t, phase1EDualPlaybackConfig(stub.URL, stub.URL), func(app *App, handler http.Handler) {
		db := app.IDStore.db
		const userID = "u-mismatch"
		if err := db.withWriteTx(func() error {
			// Snapshot says primary=server-b, secondary=server-a.
			// Canonical id_mappings agrees with snapshot, while alias row still has swapped primary=server-a!
			group := &mergeStoredGroup{
				VirtualID: "mg-mismatch",
				Policy:    mergePolicyExact,
				MediaType: "Movie",
				Aliases:   []string{"mg-mismatch-alias"},
				Members: []mergeStoredMember{
					{Ref: mergeVersionRef{ServerID: "server-b", ItemID: "ob-mm", MediaSourceID: "msb"}, Identity: mergeIdentity{Type: "Movie"}},
					{Ref: mergeVersionRef{ServerID: "server-a", ItemID: "oa-mm", MediaSourceID: "msa"}, Identity: mergeIdentity{Type: "Movie"}},
				},
			}
			snap, _ := json.Marshal(group)
			if err := db.execParams("INSERT INTO media_merge_groups(virtual_id,snapshot) VALUES(?,?)", group.VirtualID, string(snap)); err != nil {
				return err
			}
			for _, m := range group.Members {
				if err := db.execParams("INSERT INTO media_merge_members(server_id,item_id,source_id,virtual_id) VALUES(?,?,?,?)",
					m.Ref.ServerID, m.Ref.ItemID, m.Ref.MediaSourceID, group.VirtualID); err != nil {
					return err
				}
			}
			if err := db.execParams("INSERT INTO media_merge_aliases(alias_id,virtual_id) VALUES(?,?)", "mg-mismatch-alias", group.VirtualID); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", "mg-mismatch", "ob-mm", "server-b"); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", "mg-mismatch", "oa-mm", "server-a"); err != nil {
				return err
			}
			// Deliberately swapped alias row: primary=server-a, secondary=server-b.
			if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", "mg-mismatch-alias", "oa-mm", "server-a"); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", "mg-mismatch-alias", "ob-mm", "server-b"); err != nil {
				return err
			}
			// Second group where id_additional_instances duplicates the primary row.
			dupGroup := &mergeStoredGroup{
				VirtualID: "mg-dup-route",
				Policy:    mergePolicyExact,
				MediaType: "Movie",
				Members: []mergeStoredMember{
					{Ref: mergeVersionRef{ServerID: "server-b", ItemID: "ob-dup", MediaSourceID: "msb"}, Identity: mergeIdentity{Type: "Movie"}},
					{Ref: mergeVersionRef{ServerID: "server-a", ItemID: "oa-dup", MediaSourceID: "msa"}, Identity: mergeIdentity{Type: "Movie"}},
				},
			}
			dupSnap, _ := json.Marshal(dupGroup)
			if err := db.execParams("INSERT INTO media_merge_groups(virtual_id,snapshot) VALUES(?,?)", dupGroup.VirtualID, string(dupSnap)); err != nil {
				return err
			}
			for _, m := range dupGroup.Members {
				if err := db.execParams("INSERT INTO media_merge_members(server_id,item_id,source_id,virtual_id) VALUES(?,?,?,?)",
					m.Ref.ServerID, m.Ref.ItemID, m.Ref.MediaSourceID, dupGroup.VirtualID); err != nil {
					return err
				}
			}
			if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", "mg-dup-route", "ob-dup", "server-b"); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", "mg-dup-route", "ob-dup", "server-b"); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", "mg-dup-route", "oa-dup", "server-a"); err != nil {
				return err
			}
			if err := db.execParams(`INSERT INTO user_watch_progress
				(proxy_user_id, virtual_item_id, server_id, original_item_id, item_type, series_virtual_id, series_original_id, runtime_ticks)
				VALUES(?,?,?,?,?,?,?,?)`, userID, "mg-mismatch-alias", "server-a", "oa-mm", "Movie", "", "", 777); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Startup/load must succeed without error and record both mismatched groups.
		unlock := app.lockLifecycleStores()
		err := app.reloadLifecycleStoresLocked(true)
		unlock()
		if err != nil {
			t.Fatalf("reload failed on historical routing mismatch: %v", err)
		}
		if !app.IDStore.mergeState.RoutingMismatch["mg-mismatch"] {
			t.Fatal("expected RoutingMismatch marked for mg-mismatch")
		}
		if !app.IDStore.mergeState.RoutingMismatch["mg-dup-route"] {
			t.Fatal("expected RoutingMismatch marked for mg-dup-route")
		}

		admin := loginToken(t, handler, "secret")
		rr := doJSONRequest(t, handler, http.MethodDelete, "/admin/api/upstream/server-a", nil, admin)
		if rr.Code != http.StatusOK {
			t.Fatalf("delete status=%d body=%s", rr.Code, rr.Body.String())
		}

		// Verify all server-a rows are removed and alias routing repaired to server-b.
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM id_mappings WHERE server_id = 'server-a'"); got != 0 {
			t.Fatalf("leftover server-a id_mappings=%d want 0", got)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM id_additional_instances"); got != 0 {
			t.Fatalf("leftover id_additional_instances=%d want 0", got)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM media_merge_members WHERE server_id = 'server-a'"); got != 0 {
			t.Fatalf("leftover server-a media_merge_members=%d want 0", got)
		}
		if oid, sid, ok := queryMappingForTest(t, db, "mg-mismatch-alias"); !ok || sid != "server-b" || oid != "ob-mm" {
			t.Fatalf("mg-mismatch-alias=(%s,%s,ok=%v) want (ob-mm,server-b,true)", oid, sid, ok)
		}
		if sid, oid, _, _, rt, ok := queryWatchRowForTest(t, db, userID, "mg-mismatch-alias"); !ok || sid != "server-b" || oid != "ob-mm" || rt != 0 {
			t.Fatalf("watch mg-mismatch-alias=(%s,%s,rt=%d,ok=%v) want (server-b,ob-mm,0,true)", sid, oid, rt, ok)
		}
		if len(app.IDStore.mergeState.RoutingMismatch) != 0 {
			t.Fatalf("expected RoutingMismatch cleared after repair, got: %+v", app.IDStore.mergeState.RoutingMismatch)
		}

		// Restart/reload must stay clean and consistent.
		unlock = app.lockLifecycleStores()
		err = app.reloadLifecycleStoresLocked(true)
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		if len(app.IDStore.mergeState.RoutingMismatch) != 0 {
			t.Fatalf("expected no RoutingMismatch after reload, got: %+v", app.IDStore.mergeState.RoutingMismatch)
		}
		if res := app.IDStore.ResolveVirtualID("mg-mismatch-alias"); res == nil || res.ServerID != "server-b" || res.OriginalID != "ob-mm" || len(res.OtherInstances) != 0 {
			t.Fatalf("reloaded mg-mismatch-alias=%+v want server-b/ob-mm only", res)
		}
	})
}

func TestPhase2DeleteRecoveryAndRollbackOnOptimizedPath(t *testing.T) {
	stub := phase1AUpstreamStub(t)
	defer stub.Close()

	withTempAppConfig(t, phase1EDualPlaybackConfig(stub.URL, stub.URL), func(app *App, _ http.Handler) {
		db := app.IDStore.db
		if err := db.withWriteTx(func() error {
			group := &mergeStoredGroup{
				VirtualID: "mg-recov",
				Policy:    mergePolicyExact,
				MediaType: "Movie",
				Aliases:   []string{"mg-recov-alias"},
				Members: []mergeStoredMember{
					{Ref: mergeVersionRef{ServerID: "server-a", ItemID: "oa-r", MediaSourceID: "msa"}, Identity: mergeIdentity{Type: "Movie"}},
					{Ref: mergeVersionRef{ServerID: "server-b", ItemID: "ob-r", MediaSourceID: "msb"}, Identity: mergeIdentity{Type: "Movie"}},
				},
			}
			snap, _ := json.Marshal(group)
			if err := db.execParams("INSERT INTO media_merge_groups(virtual_id,snapshot) VALUES(?,?)", group.VirtualID, string(snap)); err != nil {
				return err
			}
			for _, m := range group.Members {
				if err := db.execParams("INSERT INTO media_merge_members(server_id,item_id,source_id,virtual_id) VALUES(?,?,?,?)",
					m.Ref.ServerID, m.Ref.ItemID, m.Ref.MediaSourceID, group.VirtualID); err != nil {
					return err
				}
			}
			if err := db.execParams("INSERT INTO media_merge_aliases(alias_id,virtual_id) VALUES(?,?)", "mg-recov-alias", group.VirtualID); err != nil {
				return err
			}
			for _, id := range []string{"mg-recov", "mg-recov-alias"} {
				if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", id, "oa-r", "server-a"); err != nil {
					return err
				}
				if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", id, "ob-r", "server-b"); err != nil {
					return err
				}
			}
			// Second group whose snapshot contains only server-b while persisted
			// routing still contains server-a, exercising RoutingMismatch +
			// RoutingMismatchSources preservation across rollback.
			mmGroup := &mergeStoredGroup{
				VirtualID: "mg-mm-rb",
				Policy:    mergePolicyExact,
				MediaType: "Movie",
				Members: []mergeStoredMember{
					{Ref: mergeVersionRef{ServerID: "server-b", ItemID: "ob-mm-rb", MediaSourceID: "msb"}, Identity: mergeIdentity{Type: "Movie"}},
				},
			}
			mmSnap, _ := json.Marshal(mmGroup)
			if err := db.execParams("INSERT INTO media_merge_groups(virtual_id,snapshot) VALUES(?,?)", mmGroup.VirtualID, string(mmSnap)); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO media_merge_members(server_id,item_id,source_id,virtual_id) VALUES(?,?,?,?)",
				"server-b", "ob-mm-rb", "msb", mmGroup.VirtualID); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", "mg-mm-rb", "oa-mm-rb", "server-a"); err != nil {
				return err
			}
			// Inject a SQL fault triggered AFTER mg-recov's prepared-statement
			// UPDATE media_merge_groups succeeds (during its id_mappings upsert).
			return db.exec(`CREATE TRIGGER fail_id_mapping_update BEFORE UPDATE ON id_mappings
				WHEN NEW.virtual_id = 'mg-recov'
				BEGIN SELECT RAISE(ABORT, 'injected fault'); END;`)
		}); err != nil {
			t.Fatal(err)
		}

		unlock := app.lockLifecycleStores()
		err := app.reloadLifecycleStoresLocked(true)
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		if !app.IDStore.mergeState.RoutingMismatch["mg-mm-rb"] || !app.IDStore.mergeState.RoutingMismatchSources["mg-mm-rb"]["server-a"] {
			t.Fatalf("expected RoutingMismatch and RoutingMismatchSources[mg-mm-rb][server-a], got mismatch=%+v sources=%+v",
				app.IDStore.mergeState.RoutingMismatch, app.IDStore.mergeState.RoutingMismatchSources)
		}

		// Commit removal of server-a in config and record a prepared operation.
		nextCfg := app.ConfigStore.Snapshot()
		nextCfg.Upstream = nextCfg.Upstream[1:]
		app.ConfigStore.Replace(nextCfg)
		app.publishConfiguredSourcesLocked(nextCfg)
		op := watchCleanupOperation{ID: "op-prep-1", Kind: "server_delete", Target: "server-a", Phase: "prepared"}
		if err := db.withWriteTx(func() error { return writeCleanupOperation(db, op) }); err != nil {
			t.Fatal(err)
		}

		if err := app.finishCleanupLocked(op); err == nil {
			t.Fatal("expected injected SQL fault to fail finishCleanupLocked")
		}
		// In-memory state and persisted rows must remain uncorrupted after rollback.
		if res := app.IDStore.ResolveVirtualID("mg-recov"); res == nil || res.ServerID != "server-a" || len(res.OtherInstances) != 1 {
			t.Fatalf("rollback corrupted memory mg-recov=%+v", res)
		}
		if !app.IDStore.mergeState.RoutingMismatch["mg-mm-rb"] || !app.IDStore.mergeState.RoutingMismatchSources["mg-mm-rb"]["server-a"] {
			t.Fatalf("rollback dropped RoutingMismatch/RoutingMismatchSources: mismatch=%+v sources=%+v",
				app.IDStore.mergeState.RoutingMismatch, app.IDStore.mergeState.RoutingMismatchSources)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM media_merge_members WHERE server_id = 'server-a'"); got != 1 {
			t.Fatalf("rollback lost server-a media_merge_members: count=%d", got)
		}
		if oid, sid, ok := queryMappingForTest(t, db, "mg-recov"); !ok || sid != "server-a" || oid != "oa-r" {
			t.Fatalf("rollback corrupted SQLite mg-recov=(%s,%s,ok=%v)", oid, sid, ok)
		}
		rolledBack := decodeGroupSnapshotForTest(t, db, "mg-recov")
		if len(rolledBack.Members) != 2 {
			t.Fatalf("rollback corrupted SQLite mg-recov snapshot Members=%d want 2", len(rolledBack.Members))
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM pending_watch_cleanup WHERE operation_id = ?", op.ID); got != 1 {
			t.Fatalf("pending operation missing after rollback: count=%d", got)
		}

		// Clear fault and verify prepared recovery succeeds on the optimized path.
		if err := db.exec("DROP TRIGGER fail_id_mapping_update"); err != nil {
			t.Fatal(err)
		}
		if err := app.recoverWatchLifecycleLocked(); err != nil {
			t.Fatalf("prepared recovery failed: %v", err)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM pending_watch_cleanup"); got != 0 {
			t.Fatalf("pending_watch_cleanup not cleared after prepared recovery: %d", got)
		}
		if oid, sid, ok := queryMappingForTest(t, db, "mg-recov-alias"); !ok || sid != "server-b" || oid != "ob-r" {
			t.Fatalf("recovered mg-recov-alias=(%s,%s,ok=%v) want (ob-r,server-b,true)", oid, sid, ok)
		}
		if oid, sid, ok := queryMappingForTest(t, db, "mg-mm-rb"); !ok || sid != "server-b" || oid != "ob-mm-rb" {
			t.Fatalf("recovered mg-mm-rb=(%s,%s,ok=%v) want (ob-mm-rb,server-b,true)", oid, sid, ok)
		}
		if len(app.IDStore.mergeState.RoutingMismatch) != 0 || len(app.IDStore.mergeState.RoutingMismatchSources) != 0 {
			t.Fatalf("expected mismatch maps cleared after recovery, got mismatch=%+v sources=%+v",
				app.IDStore.mergeState.RoutingMismatch, app.IDStore.mergeState.RoutingMismatchSources)
		}
		if res := app.IDStore.ResolveVirtualID("mg-recov"); res == nil || res.ServerID != "server-b" || len(res.OtherInstances) != 0 {
			t.Fatalf("memory after prepared recovery mg-recov=%+v", res)
		}

		// Deliberately desync in-memory IDStore before committed recovery so the
		// test fails if committed recovery skips reloading mappings from SQLite.
		app.IDStore.mu.Lock()
		app.IDStore.virtualToOriginal["mg-recov"] = &idEntry{OriginalID: "oa-stale", ServerID: "server-a"}
		app.IDStore.virtualToOriginal["stale-pre-recovery"] = &idEntry{OriginalID: "ghost", ServerID: "server-a"}
		app.IDStore.mu.Unlock()

		opCommitted := watchCleanupOperation{ID: "op-comm-1", Kind: "server_delete", Target: "server-a", Phase: "committed"}
		if err := db.withWriteTx(func() error { return writeCleanupOperation(db, opCommitted) }); err != nil {
			t.Fatal(err)
		}
		if err := app.recoverWatchLifecycleLocked(); err != nil {
			t.Fatalf("committed recovery failed: %v", err)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM pending_watch_cleanup"); got != 0 {
			t.Fatalf("pending_watch_cleanup not cleared after committed recovery: %d", got)
		}
		if res := app.IDStore.ResolveVirtualID("mg-recov"); res == nil || res.ServerID != "server-b" || res.OriginalID != "ob-r" || len(res.OtherInstances) != 0 {
			t.Fatalf("committed recovery did not reload mg-recov from SQLite: %+v", res)
		}
		if app.IDStore.ResolveVirtualID("stale-pre-recovery") != nil {
			t.Fatal("committed recovery did not clear stale-pre-recovery from memory")
		}
	})
}

func TestPhase2DeletePersistedOnlyMismatchCanonicalAndAlias(t *testing.T) {
	stub := phase1AUpstreamStub(t)
	defer stub.Close()

	withTempAppConfig(t, phase1EDualPlaybackConfig(stub.URL, stub.URL), func(app *App, handler http.Handler) {
		db := app.IDStore.db
		const userID = "u-persisted-only"
		if err := db.withWriteTx(func() error {
			// Canonical-only persisted mismatch: snapshot contains ONLY server-b,
			// while canonical id_mappings has server-a primary + server-b secondary.
			canonGroup := &mergeStoredGroup{
				VirtualID: "mg-canon-only",
				Policy:    mergePolicyExact,
				MediaType: "Movie",
				Aliases:   []string{"mg-canon-only-alias"},
				Members: []mergeStoredMember{
					{Ref: mergeVersionRef{ServerID: "server-b", ItemID: "ob-co", MediaSourceID: "msb"}, Identity: mergeIdentity{Type: "Movie"}},
				},
			}
			canonSnap, _ := json.Marshal(canonGroup)
			if err := db.execParams("INSERT INTO media_merge_groups(virtual_id,snapshot) VALUES(?,?)", canonGroup.VirtualID, string(canonSnap)); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO media_merge_members(server_id,item_id,source_id,virtual_id) VALUES(?,?,?,?)",
				"server-b", "ob-co", "msb", canonGroup.VirtualID); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO media_merge_aliases(alias_id,virtual_id) VALUES(?,?)", "mg-canon-only-alias", canonGroup.VirtualID); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", "mg-canon-only", "oa-co", "server-a"); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", "mg-canon-only", "ob-co", "server-b"); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", "mg-canon-only-alias", "ob-co", "server-b"); err != nil {
				return err
			}

			// Alias-only persisted mismatch: snapshot contains ONLY server-b and
			// canonical id_mappings agrees with snapshot, while alias row still
			// carries server-a as an additional instance.
			aliasGroup := &mergeStoredGroup{
				VirtualID: "mg-alias-only",
				Policy:    mergePolicyExact,
				MediaType: "Movie",
				Aliases:   []string{"mg-alias-only-a"},
				Members: []mergeStoredMember{
					{Ref: mergeVersionRef{ServerID: "server-b", ItemID: "ob-ao", MediaSourceID: "msb"}, Identity: mergeIdentity{Type: "Movie"}},
				},
			}
			aliasSnap, _ := json.Marshal(aliasGroup)
			if err := db.execParams("INSERT INTO media_merge_groups(virtual_id,snapshot) VALUES(?,?)", aliasGroup.VirtualID, string(aliasSnap)); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO media_merge_members(server_id,item_id,source_id,virtual_id) VALUES(?,?,?,?)",
				"server-b", "ob-ao", "msb", aliasGroup.VirtualID); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO media_merge_aliases(alias_id,virtual_id) VALUES(?,?)", "mg-alias-only-a", aliasGroup.VirtualID); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", "mg-alias-only", "ob-ao", "server-b"); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", "mg-alias-only-a", "ob-ao", "server-b"); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", "mg-alias-only-a", "oa-ao", "server-a"); err != nil {
				return err
			}

			for _, w := range []struct{ vid, oid string }{
				{"mg-canon-only", "oa-co"},
				{"mg-alias-only-a", "oa-ao"},
			} {
				if err := db.execParams(`INSERT INTO user_watch_progress
					(proxy_user_id, virtual_item_id, server_id, original_item_id, item_type, series_virtual_id, series_original_id, runtime_ticks)
					VALUES(?,?,?,?,?,?,?,?)`, userID, w.vid, "server-a", w.oid, "Movie", "", "", 500); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		unlock := app.lockLifecycleStores()
		err := app.reloadLifecycleStoresLocked(true)
		unlock()
		if err != nil {
			t.Fatalf("reload failed: %v", err)
		}
		for _, id := range []string{"mg-canon-only", "mg-alias-only"} {
			if !app.IDStore.mergeState.RoutingMismatch[id] {
				t.Fatalf("expected RoutingMismatch[%s]=true", id)
			}
			if !app.IDStore.mergeState.RoutingMismatchSources[id]["server-a"] {
				t.Fatalf("expected RoutingMismatchSources[%s][server-a]=true, got %+v", id, app.IDStore.mergeState.RoutingMismatchSources[id])
			}
		}

		admin := loginToken(t, handler, "secret")
		rr := doJSONRequest(t, handler, http.MethodDelete, "/admin/api/upstream/server-a", nil, admin)
		if rr.Code != http.StatusOK {
			t.Fatalf("delete status=%d body=%s", rr.Code, rr.Body.String())
		}

		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM id_mappings WHERE server_id = 'server-a'"); got != 0 {
			t.Fatalf("leftover server-a id_mappings=%d want 0", got)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM id_additional_instances WHERE server_id = 'server-a'"); got != 0 {
			t.Fatalf("leftover server-a id_additional_instances=%d want 0", got)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM user_watch_progress WHERE server_id = 'server-a'"); got != 0 {
			t.Fatalf("leftover server-a user_watch_progress=%d want 0", got)
		}
		for _, tc := range []struct{ vid, oid string }{
			{"mg-canon-only", "ob-co"},
			{"mg-canon-only-alias", "ob-co"},
			{"mg-alias-only", "ob-ao"},
			{"mg-alias-only-a", "ob-ao"},
		} {
			if oid, sid, ok := queryMappingForTest(t, db, tc.vid); !ok || sid != "server-b" || oid != tc.oid {
				t.Fatalf("SQLite %s=(%s,%s,ok=%v) want (%s,server-b,true)", tc.vid, oid, sid, ok, tc.oid)
			}
			if res := app.IDStore.ResolveVirtualID(tc.vid); res == nil || res.ServerID != "server-b" || res.OriginalID != tc.oid || len(res.OtherInstances) != 0 {
				t.Fatalf("memory %s=%+v want server-b/%s only", tc.vid, res, tc.oid)
			}
		}
		for _, w := range []struct{ vid, oid string }{
			{"mg-canon-only", "ob-co"},
			{"mg-alias-only-a", "ob-ao"},
		} {
			if sid, oid, _, _, rt, ok := queryWatchRowForTest(t, db, userID, w.vid); !ok || sid != "server-b" || oid != w.oid || rt != 0 {
				t.Fatalf("watch %s=(%s,%s,rt=%d,ok=%v) want (server-b,%s,0,true)", w.vid, sid, oid, rt, ok, w.oid)
			}
		}
		if len(app.IDStore.mergeState.RoutingMismatch) != 0 || len(app.IDStore.mergeState.RoutingMismatchSources) != 0 {
			t.Fatalf("expected mismatch maps cleared, got mismatch=%+v sources=%+v",
				app.IDStore.mergeState.RoutingMismatch, app.IDStore.mergeState.RoutingMismatchSources)
		}

		// Full reload/restart check.
		unlock = app.lockLifecycleStores()
		err = app.reloadLifecycleStoresLocked(true)
		unlock()
		if err != nil {
			t.Fatalf("post-delete reload failed: %v", err)
		}
		if len(app.IDStore.mergeState.RoutingMismatch) != 0 || len(app.IDStore.mergeState.RoutingMismatchSources) != 0 {
			t.Fatalf("unexpected mismatch maps after reload, got mismatch=%+v sources=%+v",
				app.IDStore.mergeState.RoutingMismatch, app.IDStore.mergeState.RoutingMismatchSources)
		}
	})
}

func TestPhase2DeleteEmptyRemovalPlanCleansOrphans(t *testing.T) {
	stub := phase1AUpstreamStub(t)
	defer stub.Close()

	withTempAppConfig(t, phase1EDualPlaybackConfig(stub.URL, stub.URL), func(app *App, handler http.Handler) {
		db := app.IDStore.db
		const userID = "u-empty-plan"
		if err := db.withWriteTx(func() error {
			// Legacy group where deleted server-a appears ONLY in LegacyVersions
			// and stale unconfigured stale-c is the sole LegacyItems routing instance.
			group := &mergeStoredGroup{
				VirtualID: "mg-empty-plan",
				Policy:    mergePolicyLegacy,
				MediaType: "Series",
				Aliases:   []string{"mg-empty-alias"},
				LegacyItems: []AdditionalInstance{
					{OriginalID: "oc-empty", ServerID: "stale-c"},
				},
				LegacyVersions: []mergeLegacyVersions{
					{ServerID: "server-a", ItemID: "oa-empty", SourceIDs: []string{"sa1"}},
				},
			}
			snap, _ := json.Marshal(group)
			if err := db.execParams("INSERT INTO media_merge_groups(virtual_id,snapshot) VALUES(?,?)", group.VirtualID, string(snap)); err != nil {
				return err
			}
			if err := db.execParams("INSERT INTO media_merge_aliases(alias_id,virtual_id) VALUES(?,?)", "mg-empty-alias", group.VirtualID); err != nil {
				return err
			}
			for _, id := range []string{"mg-empty-plan", "mg-empty-alias"} {
				if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", id, "oc-empty", "stale-c"); err != nil {
					return err
				}
				if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)", id, "oc-empty-2", "stale-c"); err != nil {
					return err
				}
			}
			// Surviving standalone item on server-b whose watch row references the deleted group via series_virtual_id.
			if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)", "ep-keep-b", "ob-ep", "server-b"); err != nil {
				return err
			}
			for _, w := range []struct {
				vid, sid, oid, itemType, svid, soid string
			}{
				{"mg-empty-plan", "stale-c", "oc-empty", "Series", "", ""},
				{"mg-empty-alias", "stale-c", "oc-empty", "Series", "", ""},
				{"ep-keep-b", "server-b", "ob-ep", "Episode", "mg-empty-alias", "oc-empty"},
			} {
				if err := db.execParams(`INSERT INTO user_watch_progress
					(proxy_user_id, virtual_item_id, server_id, original_item_id, item_type, series_virtual_id, series_original_id, runtime_ticks)
					VALUES(?,?,?,?,?,?,?,?)`, userID, w.vid, w.sid, w.oid, w.itemType, w.svid, w.soid, 321); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		unlock := app.lockLifecycleStores()
		err := app.reloadLifecycleStoresLocked(true)
		unlock()
		if err != nil {
			t.Fatalf("reload failed: %v", err)
		}

		admin := loginToken(t, handler, "secret")
		rr := doJSONRequest(t, handler, http.MethodDelete, "/admin/api/upstream/server-a", nil, admin)
		if rr.Code != http.StatusOK {
			t.Fatalf("delete status=%d body=%s", rr.Code, rr.Body.String())
		}

		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM media_merge_groups WHERE virtual_id = 'mg-empty-plan'"); got != 0 {
			t.Fatalf("media_merge_groups leftover=%d want 0", got)
		}
		if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM media_merge_aliases WHERE virtual_id = 'mg-empty-plan'"); got != 0 {
			t.Fatalf("media_merge_aliases leftover=%d want 0", got)
		}
		for _, id := range []string{"mg-empty-plan", "mg-empty-alias"} {
			if _, _, ok := queryMappingForTest(t, db, id); ok {
				t.Fatalf("orphan id_mappings row survived for %s", id)
			}
			if got := queryCountForTest(t, db, "SELECT COUNT(*) FROM id_additional_instances WHERE virtual_id = ?", id); got != 0 {
				t.Fatalf("orphan id_additional_instances survived for %s: %d", id, got)
			}
			if _, _, _, _, _, ok := queryWatchRowForTest(t, db, userID, id); ok {
				t.Fatalf("orphan user_watch_progress row survived for %s", id)
			}
			if app.IDStore.ResolveVirtualID(id) != nil {
				t.Fatalf("memory still contains %s", id)
			}
		}
		if sid, oid, svid, soid, _, ok := queryWatchRowForTest(t, db, userID, "ep-keep-b"); !ok || sid != "server-b" || oid != "ob-ep" || svid != "" || soid != "" {
			t.Fatalf("watch ep-keep-b=(%s,%s,svid=%s,soid=%s,ok=%v) want (server-b,ob-ep,'','',true)", sid, oid, svid, soid, ok)
		}
	})
}

func TestPhase2DeleteConcurrentClientsRemoveAndSnapshot(t *testing.T) {
	stub := phase1AUpstreamStub(t)
	defer stub.Close()

	withTempAppConfig(t, phase2ThreeServerConfig(stub.URL, stub.URL, stub.URL), func(app *App, _ http.Handler) {
		pool := app.Upstream
		baseCfg := app.ConfigStore.Snapshot()
		// Add a couple extra upstreams for repeated concurrent removals.
		for i := 0; i < 4; i++ {
			id := fmt.Sprintf("server-x-%d", i)
			baseCfg.Upstream = append(baseCfg.Upstream, UpstreamConfig{
				ID: id, Name: id, URL: stub.URL, Username: "u", Password: "p", MaxConcurrent: 1,
			})
		}
		pool.Reload(baseCfg)

		done := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, 16)
		recordErr := func(err error) {
			select {
			case errCh <- err:
			default:
			}
		}

		// Concurrent Clients() readers asserting no duplicate ServerIndex in any snapshot.
		for r := 0; r < 4; r++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-done:
						return
					default:
						clients := pool.Clients()
						seen := make(map[int]string, len(clients))
						for _, c := range clients {
							if c == nil {
								continue
							}
							if prev, dup := seen[c.ServerIndex]; dup {
								recordErr(fmt.Errorf("duplicate ServerIndex %d for %s and %s", c.ServerIndex, prev, c.ID))
								return
							}
							seen[c.ServerIndex] = c.ID
						}
					}
				}
			}()
		}

		// Concurrent refreshUserIDSnapshot() and upstreamUserIDsSnapshot() callers.
		for r := 0; r < 2; r++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-done:
						return
					default:
						pool.refreshUserIDSnapshot()
						_ = pool.upstreamUserIDsSnapshot()
					}
				}
			}()
		}

		// Repeated RemoveUpstream() and Reload() mutations.
		curCfg := baseCfg
		for i := 0; i < 30; i++ {
			removeID := fmt.Sprintf("server-x-%d", i%4)
			nextCfg := curCfg
			nextCfg.Upstream = make([]UpstreamConfig, 0, len(curCfg.Upstream))
			for _, u := range curCfg.Upstream {
				if u.ID != removeID {
					nextCfg.Upstream = append(nextCfg.Upstream, u)
				}
			}
			pool.RemoveUpstream(nextCfg, removeID)
			pool.Reload(baseCfg)
			curCfg = baseCfg
		}
		close(done)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})
}

func TestPhase2DeleteLargeSnapshotCloneAndUpdate(t *testing.T) {
	stub := phase1AUpstreamStub(t)
	defer stub.Close()

	withTempAppConfig(t, phase1EDualPlaybackConfig(stub.URL, stub.URL), func(app *App, handler http.Handler) {
		proofs := make([]mergeStoredProof, 0, 220)
		for i := 0; i < 220; i++ {
			left := mergeStoredMember{
				Ref:           mergeVersionRef{ServerID: "server-a", ItemID: "oa-big", MediaSourceID: fmt.Sprintf("msa-%03d", i)},
				Runtime:       validPlaybackTicks(int64(10000 + i)),
				RuntimeOrigin: "media_source",
				Identity: mergeIdentity{
					Type:        "Episode",
					Name:        fmt.Sprintf("large-snapshot-episode-%03d-%s", i, strings.Repeat("x", 80)),
					Year:        2026,
					YearValid:   true,
					ProviderIDs: map[string]string{"Tmdb": fmt.Sprintf("tmdb-%d", i), "Imdb": fmt.Sprintf("tt%07d", i)},
				},
				Parent: &mergeSeriesEvidence{
					ServerID: "server-a",
					SeriesID: "series-a",
					Identity: mergeIdentity{
						Type:        "Series",
						Name:        "parent-series-" + strings.Repeat("p", 80),
						ProviderIDs: map[string]string{"Tvdb": fmt.Sprintf("tvdb-%d", i)},
					},
				},
				Season:  validPlaybackTicks(1),
				Episode: validPlaybackTicks(int64(i + 1)),
			}
			right := left
			right.Ref.ServerID = "server-b"
			right.Ref.ItemID = "ob-big"
			right.Identity = cloneMergeIdentity(left.Identity)
			right.Parent = &mergeSeriesEvidence{
				ServerID: "server-b",
				SeriesID: "series-b",
				Identity: cloneMergeIdentity(left.Parent.Identity),
			}
			proofs = append(proofs, mergeStoredProof{Left: left, Right: right, ParentGroupID: "pg-big", Policy: mergePolicyExact})
		}
		large := &mergeStoredGroup{
			VirtualID: "mg-large-snap",
			Policy:    mergePolicyExact,
			MediaType: "Episode",
			Aliases:   []string{"mg-large-alias"},
			Members: []mergeStoredMember{
				proofs[0].Left,
				proofs[0].Right,
			},
			Proofs:         proofs,
			LegacyItems:    []AdditionalInstance{{OriginalID: "leg-a", ServerID: "server-a"}},
			LegacyVersions: []mergeLegacyVersions{{ServerID: "server-a", ItemID: "leg-a", SourceIDs: []string{"s1", "s2"}}},
		}
		large.Policy = mergePolicyLegacy

		raw, err := json.Marshal(large)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) < 100*1024 {
			t.Fatalf("expected >=100KB snapshot, got %d bytes", len(raw))
		}

		cloned := cloneMergeGroup(large)
		// Mutate every reference field in cloned and confirm original is unchanged.
		cloned.Members[0].Identity.ProviderIDs["Tmdb"] = "mutated"
		cloned.Members[0].Parent.SeriesID = "mutated-parent"
		cloned.Members[0].Parent.Identity.ProviderIDs["Tvdb"] = "mutated-tvdb"
		cloned.Proofs[0].Right.Identity.ProviderIDs["Imdb"] = "mutated-imdb"
		cloned.Proofs[0].Right.Parent.Identity.ProviderIDs["Tvdb"] = "mutated-proof-tvdb"
		cloned.Aliases[0] = "mutated-alias"
		cloned.LegacyItems[0].OriginalID = "mutated-leg"
		cloned.LegacyVersions[0].SourceIDs[0] = "mutated-src"
		if large.Members[0].Identity.ProviderIDs["Tmdb"] == "mutated" ||
			large.Members[0].Parent.SeriesID == "mutated-parent" ||
			large.Members[0].Parent.Identity.ProviderIDs["Tvdb"] == "mutated-tvdb" ||
			large.Proofs[0].Right.Identity.ProviderIDs["Imdb"] == "mutated-imdb" ||
			large.Proofs[0].Right.Parent.Identity.ProviderIDs["Tvdb"] == "mutated-proof-tvdb" ||
			large.Aliases[0] == "mutated-alias" ||
			large.LegacyItems[0].OriginalID == "mutated-leg" ||
			large.LegacyVersions[0].SourceIDs[0] == "mutated-src" {
			t.Fatal("cloneMergeGroup aliased a mutable field with original")
		}

		db := app.IDStore.db
		if err := db.withWriteTx(func() error {
			if err := db.execParams("INSERT INTO media_merge_groups(virtual_id,snapshot) VALUES(?,?)", large.VirtualID, string(raw)); err != nil {
				return err
			}
			for _, m := range large.Members {
				if err := db.execParams("INSERT INTO media_merge_members(server_id,item_id,source_id,virtual_id) VALUES(?,?,?,?)",
					m.Ref.ServerID, m.Ref.ItemID, m.Ref.MediaSourceID, large.VirtualID); err != nil {
					return err
				}
			}
			if err := db.execParams("INSERT INTO media_merge_aliases(alias_id,virtual_id) VALUES(?,?)", "mg-large-alias", large.VirtualID); err != nil {
				return err
			}
			instances := mergeGroupInstances(large)
			for _, id := range append([]string{large.VirtualID}, large.Aliases...) {
				if err := db.execParams("INSERT INTO id_mappings(virtual_id,original_id,server_id) VALUES(?,?,?)",
					id, instances[0].OriginalID, instances[0].ServerID); err != nil {
					return err
				}
				for _, inst := range instances[1:] {
					if err := db.execParams("INSERT INTO id_additional_instances(virtual_id,original_id,server_id) VALUES(?,?,?)",
						id, inst.OriginalID, inst.ServerID); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		unlock := app.lockLifecycleStores()
		err = app.reloadLifecycleStoresLocked(true)
		unlock()
		if err != nil {
			t.Fatal(err)
		}

		admin := loginToken(t, handler, "secret")
		rr := doJSONRequest(t, handler, http.MethodDelete, "/admin/api/upstream/server-a", nil, admin)
		if rr.Code != http.StatusOK {
			t.Fatalf("delete status=%d body=%s", rr.Code, rr.Body.String())
		}
		updated := decodeGroupSnapshotForTest(t, db, "mg-large-snap")
		assertGroupExcludesSources(t, updated, "server-a")
		if len(updated.Members) != 1 || updated.Members[0].Ref.ServerID != "server-b" {
			t.Fatalf("updated large group Members=%+v want [server-b]", updated.Members)
		}
		if len(updated.Proofs) != len(proofs) {
			t.Fatalf("updated large group Proofs len=%d want %d", len(updated.Proofs), len(proofs))
		}
		unlock = app.lockLifecycleStores()
		err = app.reloadLifecycleStoresLocked(true)
		unlock()
		if err != nil {
			t.Fatal(err)
		}
	})
}
