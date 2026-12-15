package backend

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestWave3IDRewriteBatchRollsBackFailedInsert(t *testing.T) {
	store := task6MergeStore(t)
	if err := store.db.exec("CREATE TRIGGER reject_mapping BEFORE INSERT ON id_mappings WHEN NEW.original_id='reject' BEGIN SELECT RAISE(ABORT,'fixture'); END"); err != nil {
		t.Fatal(err)
	}

	items := []any{map[string]any{"Id": "first"}, map[string]any{"Id": "reject"}, map[string]any{"Id": "final"}}
	rewriteResponseIDs(items, "server", store, "", "")
	if got := task6SQLCount(t, store.db, "id_mappings"); got != 0 {
		t.Fatalf("partially persisted response mappings: %d", got)
	}
	for i, original := range []string{"first", "reject", "final"} {
		virtual := items[i].(map[string]any)["Id"].(string)
		if mapped := store.ResolveVirtualID(virtual); mapped == nil || mapped.OriginalID != original {
			t.Fatalf("failed batch lost in-memory mapping for %s", original)
		}
	}
}

func TestWave3MergeMediaSourceWarmReadLock(t *testing.T) {
	store := task6MergeStore(t)
	id, err := store.GetMergeMediaSourceID("server", "movie", "source")
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan string, 1)
	store.mu.RLock()
	defer store.mu.RUnlock()
	go func() {
		id, _ := store.GetMergeMediaSourceID("server", "movie", "source")
		result <- id
	}()
	select {
	case got := <-result:
		if got != id {
			t.Fatalf("warm ID=%s, want %s", got, id)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("warm qualified source lookup tried to take a write lock")
	}
}

func TestWave3WatchIndexesOnExistingDatabase(t *testing.T) {
	db, err := openSQLite(filepath.Join(t.TempDir(), "watch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer closeSQLite(db)
	if _, err := NewWatchStore(db, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.exec("DROP INDEX IF EXISTS idx_watch_user_resume; ALTER TABLE user_watch_progress DROP COLUMN hidden_from_resume"); err != nil {
		t.Fatal(err)
	}
	if err := db.exec("INSERT INTO user_watch_progress(proxy_user_id,virtual_item_id,server_id,position_ticks) VALUES('user','item','server',42)"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		store, err := NewWatchStore(db, nil)
		if err != nil {
			t.Fatal(err)
		}
		if row := store.GetProgress("user", "item"); row == nil || row.HiddenFromResume || row.PositionTicks != 42 {
			t.Fatalf("upgrade lost legacy progress: %+v", row)
		}
	}
	stmt, err := db.prepare("SELECT name, sql FROM sqlite_schema WHERE type='index' AND name IN ('idx_watch_user_resume','idx_watch_user_favorite','idx_watch_user_played','idx_watch_user_series_nextup','idx_watch_user_type_series_ep','idx_watch_virtual_item','idx_media_merge_aliases_virtual')")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.finalize()
	count := 0
	for {
		has, err := stmt.step()
		if err != nil {
			t.Fatal(err)
		}
		if !has {
			break
		}
		count++
		if stmt.columnText(0) == "idx_watch_user_resume" && !strings.HasSuffix(strings.TrimSpace(stmt.columnText(1)), "WHERE position_ticks > 0") {
			t.Fatalf("resume index lost hidden candidates: %s", stmt.columnText(1))
		}
	}
	if count != 7 {
		t.Fatalf("found %d of 7 new indexes", count)
	}
}

func TestWave3VisibleWatchBatchKeepsAliasWinner(t *testing.T) {
	ids := task6MergeStore(t)
	canonical := ids.GetOrCreateVirtualID("main", "server")
	alias := ids.GetOrCreateVirtualID("old", "server")
	store, err := NewWatchStore(ids.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ids.db.writeParams("INSERT INTO media_merge_aliases (alias_id,virtual_id) VALUES (?,?)", alias, canonical); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{canonical, alias} {
		if err := store.RecordProgress(&WatchProgress{ProxyUserID: "reader", VirtualItemID: id, ServerID: "server", UpdatedAt: int64(100 + i), PositionTicks: int64(20 + i)}); err != nil {
			t.Fatal(err)
		}
	}
	input := make([]string, 0, 435)
	for i := range 431 {
		input = append(input, fmt.Sprintf("other-%d", i))
	}
	input = append(input, "", alias, canonical, canonical)
	scope := mediaAccessScope{userID: "reader", serverIDs: []string{"server"}}
	rows, err := store.GetVisibleProgressBatch(scope, input)
	if err != nil || len(rows) != 1 || rows[canonical].PositionTicks != 21 {
		t.Fatalf("bulk watch alias winner: %+v %v", rows, err)
	}
	row, err := store.GetVisibleProgress(scope, canonical)
	if err != nil || row == nil || *row != rows[canonical] {
		t.Fatalf("point watch alias winner: %+v %v", row, err)
	}
	if row, err = store.GetVisibleProgress(scope, alias); err != nil || row != nil {
		t.Fatalf("raw alias became a separate result: %+v %v", row, err)
	}
	if err := store.RecordProgress(&WatchProgress{ProxyUserID: "reader", VirtualItemID: canonical, ServerID: "server", UpdatedAt: 101, PositionTicks: 99}); err != nil {
		t.Fatal(err)
	}
	rows, err = store.GetVisibleProgressBatch(scope, input)
	if err != nil || rows[canonical].PositionTicks != 99 {
		t.Fatalf("batch lost live canonical tie winner: %+v %v", rows, err)
	}
}

func TestWave3NextUpOverlaysAfterAllSeriesFetches(t *testing.T) {
	update := make(chan func() error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			_, _ = io.WriteString(w, "{\"AccessToken\":\"fixture-token\",\"User\":{\"Id\":\"fixture-user\"}}")
		case "/Shows/series-a/Episodes", "/Shows/series-b/Episodes":
			series := strings.Split(r.URL.Path, "/")[2]
			if series == "series-b" {
				select {
				case apply := <-update:
					if err := apply(); err != nil {
						t.Error(err)
					}
				default:
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{map[string]any{
				"Id": series + "-next", "Name": series, "Type": "Episode", "SeriesId": series,
				"SeriesName": series, "ParentIndexNumber": 1, "IndexNumber": 2,
			}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	withTempAppConfig(t, playbackLimiterConfig(srv.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		user := app.Auth.ValidateToken(token).UserID
		server := app.Upstream.Clients()[0].ID
		for i, series := range []string{"series-a", "series-b"} {
			parent := app.IDStore.GetOrCreateVirtualID(series, server)
			last := app.IDStore.GetOrCreateVirtualID(series+"-previous", server)
			if err := app.WatchStore.RecordProgress(&WatchProgress{ProxyUserID: user, VirtualItemID: last, ServerID: server,
				SeriesVirtualID: parent, SeriesName: series, ItemType: "Episode", ParentIndexNumber: 1, IndexNumber: 1, Played: true, LastPlayed: int64(100 - i)}); err != nil {
				t.Fatal(err)
			}
		}
		update <- func() error {
			id := app.IDStore.GetOrCreateVirtualID("series-a-next", server)
			group := app.IDStore.ResolveMergeMember(server, "series-a-next", "")
			if group != "" {
				id = group
			}
			return app.WatchStore.SetFavorite(user, id, true)
		}
		rr := doAuthJSON(t, handler, http.MethodGet, "/Shows/NextUp", nil, token)
		var list struct {
			Items []struct {
				Name     string
				UserData struct{ IsFavorite bool }
			}
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || rr.Code != 200 || len(list.Items) != 2 {
			t.Fatalf("NextUp: %d %s %v", rr.Code, rr.Body.String(), err)
		}
		sort.Slice(list.Items, func(i, j int) bool { return list.Items[i].Name < list.Items[j].Name })
		if list.Items[0].Name != "series-a" || !list.Items[0].UserData.IsFavorite {
			t.Fatalf("first series overlay used state from before the second upstream fetch: %+v", list.Items)
		}
	})
}

func TestWave3IDStoreBatchConcurrentAndMerged(t *testing.T) {
	store := task6MergeStore(t)
	merged, err := store.AssociateMergePair(task6MergeMovie("A", "a", 100), task6MergeMovie("B", "b", 100), task6Source("a"), task6Source("b"), "")
	if err != nil {
		t.Fatal(err)
	}
	store.configuredSources = map[string]bool{"A": true, "B": true}
	ids := []string{"a", "new-1", "", "new-1", "new-2"}
	const workers = 12
	results := make(chan map[string]string, workers)
	for range workers {
		go func() { results <- store.GetOrCreateVirtualIDsBatch("A", ids) }()
	}
	first := <-results
	for range workers - 1 {
		got := <-results
		if len(got) != 3 || got["a"] != merged || got["new-1"] == "" || got["new-2"] == "" ||
			got["new-1"] == got["new-2"] || got["new-1"] != first["new-1"] || got["new-2"] != first["new-2"] {
			t.Fatalf("concurrent batch returned %+v, first=%+v", got, first)
		}
	}
	if got := store.GetOrCreateVirtualIDsBatch("removed", []string{"new-1"}); len(got) != 0 {
		t.Fatalf("removed source obtained mappings: %v", got)
	}
	store.mu.RLock()
	store.db.writeMu.Lock()
	go func() { results <- store.GetOrCreateVirtualIDsBatch("A", ids) }()
	select {
	case warm := <-results:
		if warm["new-1"] != first["new-1"] || warm["a"] != merged {
			t.Errorf("warm mappings changed: %v", warm)
		}
	case <-time.After(500 * time.Millisecond):
		t.Error("warm batch acquired a write lock")
	}
	store.db.writeMu.Unlock()
	store.mu.RUnlock()
	if t.Failed() {
		return
	}
	for _, original := range []string{"new-1", "new-2"} {
		stmt, err := store.db.prepare("SELECT virtual_id FROM id_mappings WHERE original_id = ? AND server_id = ?")
		if err != nil {
			t.Fatal(err)
		}
		if err := stmt.bindAll(original, "A"); err != nil {
			stmt.finalize()
			t.Fatal(err)
		}
		found, err := stmt.step()
		value := stmt.columnText(0)
		second, nextErr := stmt.step()
		stmt.finalize()
		if err != nil || nextErr != nil || !found || second || value != first[original] {
			t.Fatalf("persistent mapping %s = %s (found %v, duplicate %v)", original, value, found, second)
		}
	}
}

func TestWave3WatchBatchReadsLiveRowsByPointLookup(t *testing.T) {
	ids := task6MergeStore(t)
	store, err := NewWatchStore(ids.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	main := ids.GetOrCreateVirtualID("main", "server")
	for _, pos := range []int64{12, 99} {
		if err := store.RecordProgress(&WatchProgress{ProxyUserID: "reader", VirtualItemID: main, ServerID: "server", PositionTicks: pos}); err != nil {
			t.Fatal(err)
		}
		keys := []string{"", main, main}
		for i := range 425 {
			keys = append(keys, fmt.Sprintf("missing-%d", i))
		}
		result := store.GetProgressBatch("reader", keys)
		if len(result) != 1 || result[main] == nil || result[main].PositionTicks != pos {
			t.Fatalf("raw batch did not read position %d: %+v", pos, result)
		}
	}

	scope := mediaAccessScope{userID: "reader", serverIDs: []string{"server"}}
	query, args := visibleProgressQuery(scope, []string{main})
	stmt, err := ids.db.prepare("EXPLAIN QUERY PLAN " + query)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.finalize()
	if err := stmt.bindAll(args...); err != nil {
		t.Fatal(err)
	}
	var plan []string
	for {
		found, err := stmt.step()
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			break
		}
		plan = append(plan, stmt.columnText(3))
	}
	fullPlan := strings.Join(plan, "\n")
	if !strings.Contains(fullPlan, "proxy_user_id=? AND virtual_item_id=?") ||
		!strings.Contains(fullPlan, "SEARCH media_merge_aliases USING INDEX idx_media_merge_aliases_virtual") {
		t.Fatalf("targeted watch lookup lost its B-tree seeks:\n%s", fullPlan)
	}
}
