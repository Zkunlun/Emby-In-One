package backend

import (
	"encoding/json"
	"fmt"
	"net/http"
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
		if elapsed > 900*time.Millisecond {
			t.Fatalf("20k single-source delete took %s, expected batched cleanup <900ms", elapsed)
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
		t.Logf("synthetic_delete_10k_with_30k_unrelated_merge_elapsed=%s", elapsed)
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("delete with merge groups took %s, expected <1500ms", elapsed)
		}
	})
}
