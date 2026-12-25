package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBatchItemsPseudo200ForeignFoldersFallsBackAndCaches(t *testing.T) {
	for _, tc := range []struct {
		name    string
		managed bool
	}{
		{name: "strict", managed: false},
		{name: "managed", managed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rootHits, userBatchHits, detailHits atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"AccessToken": "upstream-tok",
						"User":        map[string]any{"Id": "upstream-user"},
					})
				case r.URL.Path == "/Items":
					rootHits.Add(1)
					http.Error(w, "bad request", http.StatusBadRequest)
				case r.URL.Path == "/Users/upstream-user/Items":
					userBatchHits.Add(1)
					// Exact pseudo-200 failure mode: upstream ignores Ids= and
					// returns unrelated root CollectionFolder libraries.
					folders := make([]map[string]any, 0, 15)
					for i := 0; i < 15; i++ {
						folders = append(folders, map[string]any{
							"Id":   fmt.Sprintf("lib-%d", i),
							"Name": fmt.Sprintf("Library %d", i),
							"Type": "CollectionFolder",
						})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Items":            folders,
						"TotalRecordCount": len(folders),
						"StartIndex":       0,
					})
				case strings.HasPrefix(r.URL.Path, "/Users/upstream-user/Items/"):
					detailHits.Add(1)
					id := strings.TrimPrefix(r.URL.Path, "/Users/upstream-user/Items/")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Id":   id,
						"Name": "Real " + id,
						"Type": "Movie",
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()

			withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
				token := loginToken(t, handler, "secret")
				client := app.Upstream.GetClient(0)
				reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}

				q := url.Values{"Ids": {"m-1,m-2,m-3"}}
				budget1 := &batchItemBudget{}
				var (
					payload     any
					fullSources bool
					err         error
				)
				if tc.managed {
					payload, fullSources, err = app.requestBatchItemsManaged(context.Background(), reqCtx, client, q, budget1)
				} else {
					payload, fullSources, err = app.requestBatchItems(context.Background(), reqCtx, client, q, budget1)
				}
				if err != nil {
					t.Fatalf("first call error = %v", err)
				}
				if !fullSources {
					t.Fatal("expected fullSources=true from detail fallback")
				}
				items := asItems(payload)
				if len(items) != 3 {
					t.Fatalf("got %d items, want 3: %#v", len(items), payload)
				}
				for i, wantID := range []string{"m-1", "m-2", "m-3"} {
					if got := mergeWireItemID(items[i]); got != wantID {
						t.Fatalf("items[%d].Id = %q, want %q", i, got, wantID)
					}
				}
				if rootHits.Load() != 1 || userBatchHits.Load() != 1 || detailHits.Load() != 3 {
					t.Fatalf("first call hits = root:%d user:%d detail:%d, want 1/1/3", rootHits.Load(), userBatchHits.Load(), detailHits.Load())
				}
				if !client.usesDetailOnlyBatchIDs() {
					t.Fatal("expected client.usesDetailOnlyBatchIDs() to be true after pseudo-200 fallback")
				}

				// Second call must skip both /Items and /Users/{uid}/Items completely.
				rootBefore, userBefore, detailBefore := rootHits.Load(), userBatchHits.Load(), detailHits.Load()
				budget2 := &batchItemBudget{}
				if tc.managed {
					payload, fullSources, err = app.requestBatchItemsManaged(context.Background(), reqCtx, client, q, budget2)
				} else {
					payload, fullSources, err = app.requestBatchItems(context.Background(), reqCtx, client, q, budget2)
				}
				if err != nil || !fullSources || len(asItems(payload)) != 3 {
					t.Fatalf("second call failed: err=%v fullSources=%v items=%d", err, fullSources, len(asItems(payload)))
				}
				if rootHits.Load() != rootBefore || userBatchHits.Load() != userBefore {
					t.Fatalf("second call unexpectedly hit batch endpoints: root+%d user+%d", rootHits.Load()-rootBefore, userBatchHits.Load()-userBefore)
				}
				if detailHits.Load()-detailBefore != 3 {
					t.Fatalf("second call detail hits = %d, want 3", detailHits.Load()-detailBefore)
				}

				// ReconnectByID must clear the cached capability flag.
				reconnected := app.Upstream.ReconnectByID(client.ID)
				if reconnected == nil {
					t.Fatal("ReconnectByID returned nil")
				}
				if reconnected.usesDetailOnlyBatchIDs() {
					t.Fatal("expected ReconnectByID to reset usesDetailOnlyBatchIDs() to false")
				}
			})
		})
	}
}

func TestBatchItemsPseudo200OnRootAndUserEndpoints(t *testing.T) {
	var rootHits, userBatchHits, detailHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "upstream-tok",
				"User":        map[string]any{"Id": "upstream-user"},
			})
		case r.URL.Path == "/Items":
			rootHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "lib-root", "Name": "Root Lib", "Type": "CollectionFolder"},
				},
			})
		case r.URL.Path == "/Users/upstream-user/Items":
			userBatchHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "real-1", "Name": "Real 1", "Type": "Movie"},
					{"Id": "lib-mixed", "Name": "Foreign Lib", "Type": "CollectionFolder"},
				},
			})
		case r.URL.Path == "/Users/upstream-user/Items/real-1":
			detailHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "real-1", "Name": "Real 1 Detail", "Type": "Movie",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		client := app.Upstream.GetClient(0)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}

		payload, fullSources, err := app.requestBatchItems(context.Background(), reqCtx, client, url.Values{"Ids": {"real-1"}}, &batchItemBudget{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !fullSources {
			t.Fatal("expected fullSources=true")
		}
		items := asItems(payload)
		if len(items) != 1 || mergeWireItemID(items[0]) != "real-1" || itemText(items[0], "Name") != "Real 1 Detail" {
			t.Fatalf("unexpected items: %#v", items)
		}
		if rootHits.Load() != 1 || userBatchHits.Load() != 1 || detailHits.Load() != 1 {
			t.Fatalf("hits = root:%d user:%d detail:%d, want 1/1/1", rootHits.Load(), userBatchHits.Load(), detailHits.Load())
		}
		if !client.usesDetailOnlyBatchIDs() {
			t.Fatal("expected usesDetailOnlyBatchIDs() to be true")
		}
	})
}

func TestBatchItemsManagedIgnoresUnsupportedListParams(t *testing.T) {
	var seenQueries []url.Values
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "upstream-tok",
				"User":        map[string]any{"Id": "upstream-user"},
			})
		case r.URL.Path == "/Items" || r.URL.Path == "/Users/upstream-user/Items":
			http.Error(w, "batch unsupported", http.StatusMethodNotAllowed)
		case strings.HasPrefix(r.URL.Path, "/Users/upstream-user/Items/"):
			mu.Lock()
			seenQueries = append(seenQueries, cloneValues(r.URL.Query()))
			mu.Unlock()
			id := strings.TrimPrefix(r.URL.Path, "/Users/upstream-user/Items/")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Name": "Item " + id, "Type": "Movie"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		client := app.Upstream.GetClient(0)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}

		q := url.Values{
			"Ids":                 {"z-item,a-item"},
			"CollapseBoxSetItems": {"false"},
			"MediaTypes":          {"Video"},
			"Genres":              {"Sci-Fi"},
			"SortBy":              {"Random"},
			"EnableImages":        {"true"},
			"EnableUserData":      {"true"},
		}
		payload, fullSources, err := app.requestBatchItemsManaged(context.Background(), reqCtx, client, q, &batchItemBudget{})
		if err != nil {
			t.Fatalf("managed fallback failed: %v", err)
		}
		if !fullSources {
			t.Fatal("expected fullSources=true")
		}
		items := asItems(payload)
		if len(items) != 2 || mergeWireItemID(items[0]) != "z-item" || mergeWireItemID(items[1]) != "a-item" {
			t.Fatalf("expected caller order [z-item, a-item], got %#v", items)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seenQueries) != 2 {
			t.Fatalf("expected 2 detail requests, got %d", len(seenQueries))
		}
		for _, dq := range seenQueries {
			if dq.Get("EnableImages") != "true" || dq.Get("EnableUserData") != "true" {
				t.Errorf("safe detail params were dropped: %v", dq)
			}
			for _, forbidden := range []string{"CollapseBoxSetItems", "MediaTypes", "Genres", "SortBy"} {
				if dq.Has(forbidden) {
					t.Errorf("unsupported list param %s leaked to detail endpoint: %v", forbidden, dq)
				}
			}
		}
	})
}

func TestBatchItemsStrictForeign200WithSearchTermReturnsEmpty(t *testing.T) {
	var detailHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "upstream-tok",
				"User":        map[string]any{"Id": "upstream-user"},
			})
		case r.URL.Path == "/Items":
			http.Error(w, "bad request", http.StatusBadRequest)
		case r.URL.Path == "/Users/upstream-user/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "lib-foreign-1", "Name": "Movies", "Type": "CollectionFolder"},
					{"Id": "lib-foreign-2", "Name": "Shows", "Type": "CollectionFolder"},
				},
				"TotalRecordCount": 2,
				"StartIndex":       0,
			})
		case strings.HasPrefix(r.URL.Path, "/Users/upstream-user/Items/"):
			detailHits.Add(1)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		client := app.Upstream.GetClient(0)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}

		q := url.Values{"Ids": {"want-1"}, "SearchTerm": {"matrix"}}
		payload, fullSources, err := app.requestBatchItems(context.Background(), reqCtx, client, q, &batchItemBudget{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if fullSources {
			t.Fatal("expected fullSources=false when detail fallback was skipped")
		}
		if detailHits.Load() != 0 {
			t.Fatalf("expected 0 detail hits for strict SearchTerm query, got %d", detailHits.Load())
		}
		page, ok := payload.(map[string]any)
		if !ok {
			t.Fatalf("expected map payload, got %T", payload)
		}
		if len(asItems(page)) != 0 || page["TotalRecordCount"] != 0 {
			t.Fatalf("expected empty response without foreign folders, got %#v", page)
		}
	})
}

func TestBatchItemsDetailFallbackConcurrentOrderAndBudget(t *testing.T) {
	var inFlight, maxInFlight atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "upstream-tok",
				"User":        map[string]any{"Id": "upstream-user"},
			})
		case r.URL.Path == "/Items" || r.URL.Path == "/Users/upstream-user/Items":
			http.Error(w, "should be skipped when detail-only", http.StatusBadRequest)
		case strings.HasPrefix(r.URL.Path, "/Users/upstream-user/Items/"):
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			inFlight.Add(-1)
			id := strings.TrimPrefix(r.URL.Path, "/Users/upstream-user/Items/")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Name": "Name " + id, "Type": "Movie"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		client := app.Upstream.GetClient(0)
		_, gen := client.batchIDsCapability()
		client.markDetailOnlyBatchIDsIfGen(gen)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}

		wantIDs := make([]string, 12)
		for i := range wantIDs {
			wantIDs[i] = fmt.Sprintf("item-%02d", 12-i) // deliberately reversed order
		}
		budget := &batchItemBudget{}
		payload, fullSources, err := app.requestBatchItemsManaged(context.Background(), reqCtx, client, url.Values{
			"Ids": {strings.Join(wantIDs, ",")},
		}, budget)
		if err != nil {
			t.Fatalf("concurrent fallback failed: %v", err)
		}
		if !fullSources {
			t.Fatal("expected fullSources=true")
		}
		items := asItems(payload)
		if len(items) != len(wantIDs) {
			t.Fatalf("got %d items, want %d", len(items), len(wantIDs))
		}
		for i, want := range wantIDs {
			if got := mergeWireItemID(items[i]); got != want {
				t.Fatalf("items[%d].Id = %q, want %q", i, got, want)
			}
		}
		if max := maxInFlight.Load(); max < 2 || max > maxBatchDetailConcurrency {
			t.Fatalf("max in-flight = %d, want between 2 and %d", max, maxBatchDetailConcurrency)
		}
		budget.mu.Lock()
		used := budget.requests
		budget.mu.Unlock()
		if used != 12 {
			t.Fatalf("budget.requests = %d, want 12", used)
		}
	})
}

func TestBatchItemsDetailFallbackStopsOnMidFlightAuthRevocation(t *testing.T) {
	var detailCalls atomic.Int32
	var revokeOnce sync.Once
	var revokeFn func()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "upstream-tok",
				"User":        map[string]any{"Id": "upstream-user"},
			})
		case r.URL.Path == "/Items" || r.URL.Path == "/Users/upstream-user/Items":
			http.Error(w, "batch unsupported", http.StatusBadRequest)
		case strings.HasPrefix(r.URL.Path, "/Users/upstream-user/Items/"):
			detailCalls.Add(1)
			revokeOnce.Do(func() {
				if revokeFn != nil {
					revokeFn()
				}
			})
			id := strings.TrimPrefix(r.URL.Path, "/Users/upstream-user/Items/")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Name": id, "Type": "Movie"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		proxyUser := app.Auth.ValidateToken(token)
		client := app.Upstream.GetClient(0)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: proxyUser}

		revokeFn = func() {
			empty := []string{}
			_ = app.UserStore.Update(proxyUser.UserID, nil, nil, nil, &empty)
		}

		ids := make([]string, 10)
		for i := range ids {
			ids[i] = fmt.Sprintf("m-%d", i)
		}
		_, _, err := app.requestBatchItems(context.Background(), reqCtx, client, url.Values{
			"Ids": {strings.Join(ids, ",")},
		}, &batchItemBudget{})
		if !errors.Is(err, errMediaAccessDenied) {
			t.Fatalf("expected errMediaAccessDenied, got %v", err)
		}
		if calls := detailCalls.Load(); calls != 1 {
			t.Fatalf("expected detail fallback to stop immediately after revocation, got %d calls", calls)
		}
	})
}

func TestBatchItemsManagedCapsIDsToRemainingBudget(t *testing.T) {
	var detailHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "upstream-tok",
				"User":        map[string]any{"Id": "upstream-user"},
			})
		case r.URL.Path == "/Items" || r.URL.Path == "/Users/upstream-user/Items":
			http.Error(w, "batch unsupported", http.StatusBadRequest)
		case strings.HasPrefix(r.URL.Path, "/Users/upstream-user/Items/"):
			detailHits.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/Users/upstream-user/Items/")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Name": id, "Type": "Movie"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		client := app.Upstream.GetClient(0)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}

		total := maxBatchItemRequests + 10
		ids := make([]string, total)
		for i := range ids {
			ids[i] = fmt.Sprintf("prio-%02d", i)
		}
		q := url.Values{"Ids": {strings.Join(ids, ",")}}

		// Non-cached path spends 2 requests on batch endpoints, leaving maxBatchDetailRequests.
		payload, fullSources, err := app.requestBatchItemsManaged(context.Background(), reqCtx, client, q, &batchItemBudget{})
		if err != nil {
			t.Fatalf("expected graceful cap, got error: %v", err)
		}
		if !fullSources {
			t.Fatal("expected fullSources=true")
		}
		items := asItems(payload)
		if len(items) != maxBatchDetailRequests {
			t.Fatalf("got %d items, want %d", len(items), maxBatchDetailRequests)
		}
		if mergeWireItemID(items[0]) != "prio-00" || mergeWireItemID(items[len(items)-1]) != fmt.Sprintf("prio-%02d", maxBatchDetailRequests-1) {
			t.Fatalf("expected caller priority prefix, got first=%q last=%q", mergeWireItemID(items[0]), mergeWireItemID(items[len(items)-1]))
		}
		if !client.usesDetailOnlyBatchIDs() {
			t.Fatal("expected usesDetailOnlyBatchIDs()=true")
		}

		// Cached path skips batch endpoints, allowing all maxBatchItemRequests items.
		detailHits.Store(0)
		payload, fullSources, err = app.requestBatchItemsManaged(context.Background(), reqCtx, client, q, &batchItemBudget{})
		if err != nil || !fullSources {
			t.Fatalf("second managed cap failed: err=%v fullSources=%v", err, fullSources)
		}
		if got := len(asItems(payload)); got != maxBatchItemRequests {
			t.Fatalf("cached managed cap got %d items, want %d", got, maxBatchItemRequests)
		}

		// Exhausted budget must return errBatchItemBudgetExhausted with 0 hits.
		exhausted := &batchItemBudget{requests: maxBatchItemRequests}
		before := detailHits.Load()
		_, _, err = app.requestBatchItemsManaged(context.Background(), reqCtx, client, q, exhausted)
		if !errors.Is(err, errBatchItemBudgetExhausted) || detailHits.Load() != before {
			t.Fatalf("exhausted budget: err=%v hits=%d (before=%d)", err, detailHits.Load(), before)
		}
	})
}

func TestBatchItemsDetailFallbackNotPoisonedWithoutSuccess(t *testing.T) {
	var detailStatus atomic.Int32
	detailStatus.Store(http.StatusNotFound)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "upstream-tok",
				"User":        map[string]any{"Id": "upstream-user"},
			})
		case r.URL.Path == "/Items" || r.URL.Path == "/Users/upstream-user/Items":
			http.Error(w, "transient bad request", http.StatusBadRequest)
		case strings.HasPrefix(r.URL.Path, "/Users/upstream-user/Items/"):
			http.Error(w, "detail status", int(detailStatus.Load()))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		client := app.Upstream.GetClient(0)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}

		q := url.Values{"Ids": {"missing-1,missing-2"}}
		if _, _, err := app.requestBatchItems(context.Background(), reqCtx, client, q, &batchItemBudget{}); err != nil {
			t.Fatalf("all-404 should succeed empty, got %v", err)
		}
		if client.usesDetailOnlyBatchIDs() {
			t.Fatal("all-404 detail fallback must not mark client detail-only")
		}

		detailStatus.Store(http.StatusBadRequest)
		if _, _, err := app.requestBatchItems(context.Background(), reqCtx, client, q, &batchItemBudget{}); err == nil {
			t.Fatal("all-400 detail fallback should return error")
		}
		if client.usesDetailOnlyBatchIDs() {
			t.Fatal("all-400 detail fallback must not mark client detail-only")
		}
	})
}

func newPseudo200UpstreamServer(t *testing.T, realItems map[string]map[string]any, rootHits, userBatchHits, detailHits *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "upstream-tok",
				"User":        map[string]any{"Id": "upstream-user"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Items":
			rootHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"User ID is required"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/Users/upstream-user/Items":
			userBatchHits.Add(1)
			folders := make([]map[string]any, 0, 15)
			for i := 0; i < 15; i++ {
				folders = append(folders, map[string]any{
					"Id":   fmt.Sprintf("lib-%02d", i),
					"Name": fmt.Sprintf("Library %02d", i),
					"Type": "CollectionFolder",
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            folders,
				"TotalRecordCount": len(folders),
				"StartIndex":       0,
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/Users/upstream-user/Items/"):
			detailHits.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/Users/upstream-user/Items/")
			item, ok := realItems[id]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(item)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/Users/upstream-user/FavoriteItems/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"IsFavorite": true})
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestFavoriteItemsDetailFallbackEndToEnd(t *testing.T) {
	var rootHits, userBatchHits, detailHits atomic.Int32
	realItems := map[string]map[string]any{
		"mov-fav-1": {
			"Id":          "mov-fav-1",
			"Name":        "Real Favorite Movie",
			"SortName":    "Real Favorite Movie",
			"Type":        "Movie",
			"MediaType":   "Video",
			"DateCreated": "2026-01-15T10:00:00Z",
			"UserData": map[string]any{
				"IsFavorite":            false,
				"Played":                false,
				"PlaybackPositionTicks": 0,
			},
		},
	}
	upstream := newPseudo200UpstreamServer(t, realItems, &rootHits, &userBatchHits, &detailHits)
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := app.Auth.ValidateToken(token).UserID
		client := app.Upstream.GetClient(0)
		vID := app.IDStore.GetOrCreateVirtualID("mov-fav-1", client.ID)

		favRR := doJSONRequest(t, handler, http.MethodPost, "/Users/"+userID+"/FavoriteItems/"+vID, nil, token)
		if favRR.Code != http.StatusOK {
			t.Fatalf("favorite POST status = %d body=%s", favRR.Code, favRR.Body.String())
		}

		// Reset counters after favorite creation so we measure only the list queries.
		rootHits.Store(0)
		userBatchHits.Store(0)
		detailHits.Store(0)

		favURL := "/Users/" + userID + "/Items?Filters=IsFavorite&Recursive=true&CollapseBoxSetItems=false&MediaTypes=Video&SortBy=DateCreated&Fields=BasicSyncInfo,PrimaryImageAspectRatio"
		rr1 := doJSONRequest(t, handler, http.MethodGet, favURL, nil, token)
		if rr1.Code != http.StatusOK {
			t.Fatalf("favorites GET #1 status = %d body=%s", rr1.Code, rr1.Body.String())
		}
		page1 := decodeItemsResponse(t, rr1.Body.Bytes())
		items1 := asItems(page1)
		if itemTotal(t, rr1.Body.Bytes()) != 1 || len(items1) != 1 {
			t.Fatalf("favorites GET #1 expected 1 item, got total=%d len=%d body=%s", itemTotal(t, rr1.Body.Bytes()), len(items1), rr1.Body.String())
		}
		if itemID(items1[0]) != vID || itemText(items1[0], "Type") != "Movie" || itemText(items1[0], "Name") != "Real Favorite Movie" {
			t.Fatalf("favorites GET #1 returned wrong item: %#v", items1[0])
		}
		ud1, _ := items1[0]["UserData"].(map[string]any)
		if fav, _ := ud1["IsFavorite"].(bool); !fav {
			t.Fatalf("favorites GET #1 missing local IsFavorite overlay: %#v", items1[0]["UserData"])
		}
		if rootHits.Load() != 1 || userBatchHits.Load() != 1 || detailHits.Load() != 1 {
			t.Fatalf("favorites GET #1 hits = root:%d user:%d detail:%d, want 1/1/1", rootHits.Load(), userBatchHits.Load(), detailHits.Load())
		}
		if !client.usesDetailOnlyBatchIDs() {
			t.Fatal("expected client.usesDetailOnlyBatchIDs()=true after favorites fallback")
		}

		// Second query must skip batch endpoints completely via the detailOnly cache.
		rr2 := doJSONRequest(t, handler, http.MethodGet, favURL, nil, token)
		if rr2.Code != http.StatusOK {
			t.Fatalf("favorites GET #2 status = %d body=%s", rr2.Code, rr2.Body.String())
		}
		items2 := asItems(decodeItemsResponse(t, rr2.Body.Bytes()))
		if itemTotal(t, rr2.Body.Bytes()) != 1 || len(items2) != 1 || itemID(items2[0]) != vID {
			t.Fatalf("favorites GET #2 unexpected body: %s", rr2.Body.String())
		}
		if rootHits.Load() != 1 || userBatchHits.Load() != 1 || detailHits.Load() != 2 {
			t.Fatalf("favorites GET #2 hits = root:%d user:%d detail:%d, want 1/1/2", rootHits.Load(), userBatchHits.Load(), detailHits.Load())
		}
	})
}

func TestResumeItemsDetailFallbackEndToEnd(t *testing.T) {
	var rootHits, userBatchHits, detailHits atomic.Int32
	const (
		posTicks     int64 = 6000000000
		runtimeTicks int64 = 72000000000
	)
	realItems := map[string]map[string]any{
		"mov-res-1": {
			"Id":           "mov-res-1",
			"Name":         "Real Resumable Movie",
			"SortName":     "Real Resumable Movie",
			"Type":         "Movie",
			"MediaType":    "Video",
			"RunTimeTicks": runtimeTicks,
			"UserData": map[string]any{
				"IsFavorite":            false,
				"Played":                false,
				"PlaybackPositionTicks": 0,
			},
		},
	}
	upstream := newPseudo200UpstreamServer(t, realItems, &rootHits, &userBatchHits, &detailHits)
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := app.Auth.ValidateToken(token).UserID
		client := app.Upstream.GetClient(0)
		vID := app.IDStore.GetOrCreateVirtualID("mov-res-1", client.ID)

		if err := app.WatchStore.RecordProgress(&WatchProgress{
			ProxyUserID:    userID,
			VirtualItemID:  vID,
			ServerID:       client.ID,
			OriginalItemID: "mov-res-1",
			ItemType:       "Movie",
			Name:           "Real Resumable Movie",
			PositionTicks:  posTicks,
			RuntimeTicks:   runtimeTicks,
		}); err != nil {
			t.Fatalf("RecordProgress failed: %v", err)
		}

		resumeURL := "/Users/" + userID + "/Items/Resume?Recursive=true&MediaTypes=Video"
		rr1 := doJSONRequest(t, handler, http.MethodGet, resumeURL, nil, token)
		if rr1.Code != http.StatusOK {
			t.Fatalf("resume GET #1 status = %d body=%s", rr1.Code, rr1.Body.String())
		}
		page1 := decodeItemsResponse(t, rr1.Body.Bytes())
		items1 := asItems(page1)
		if itemTotal(t, rr1.Body.Bytes()) != 1 || len(items1) != 1 {
			t.Fatalf("resume GET #1 expected 1 item, got total=%d len=%d body=%s", itemTotal(t, rr1.Body.Bytes()), len(items1), rr1.Body.String())
		}
		if itemID(items1[0]) != vID || itemText(items1[0], "Type") != "Movie" || itemText(items1[0], "Name") != "Real Resumable Movie" {
			t.Fatalf("resume GET #1 returned wrong item: %#v", items1[0])
		}
		ud1, _ := items1[0]["UserData"].(map[string]any)
		if gotPos, ok := numericInt64(ud1["PlaybackPositionTicks"]); !ok || gotPos != posTicks {
			t.Fatalf("resume GET #1 missing local PlaybackPositionTicks overlay: got %#v want %d", ud1, posTicks)
		}
		if rootHits.Load() != 1 || userBatchHits.Load() != 1 || detailHits.Load() != 1 {
			t.Fatalf("resume GET #1 hits = root:%d user:%d detail:%d, want 1/1/1", rootHits.Load(), userBatchHits.Load(), detailHits.Load())
		}
		if !client.usesDetailOnlyBatchIDs() {
			t.Fatal("expected client.usesDetailOnlyBatchIDs()=true after resume fallback")
		}

		// Second resume query must skip batch endpoints via detailOnly cache.
		rr2 := doJSONRequest(t, handler, http.MethodGet, resumeURL, nil, token)
		if rr2.Code != http.StatusOK {
			t.Fatalf("resume GET #2 status = %d body=%s", rr2.Code, rr2.Body.String())
		}
		items2 := asItems(decodeItemsResponse(t, rr2.Body.Bytes()))
		if itemTotal(t, rr2.Body.Bytes()) != 1 || len(items2) != 1 || itemID(items2[0]) != vID {
			t.Fatalf("resume GET #2 unexpected body: %s", rr2.Body.String())
		}
		if rootHits.Load() != 1 || userBatchHits.Load() != 1 || detailHits.Load() != 2 {
			t.Fatalf("resume GET #2 hits = root:%d user:%d detail:%d, want 1/1/2", rootHits.Load(), userBatchHits.Load(), detailHits.Load())
		}
	})
}

func TestBatchItemsManagedRejectsUnsupportedFiltersAndEnforcesMediaTypes(t *testing.T) {
	var detailHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "upstream-tok",
				"User":        map[string]any{"Id": "upstream-user"},
			})
		case r.URL.Path == "/Items":
			http.Error(w, "bad request", http.StatusBadRequest)
		case r.URL.Path == "/Users/upstream-user/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "lib-foreign", "Name": "Root Lib", "Type": "CollectionFolder"},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/Users/upstream-user/Items/"):
			detailHits.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/Users/upstream-user/Items/")
			switch id {
			case "mov-1":
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Name": "Movie One", "Type": "Movie"})
			case "aud-1":
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Name": "Track One", "Type": "Audio", "MediaType": "Audio"})
			case "pho-1":
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Name": "Photo One", "Type": "Photo"})
			case "vid-1":
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Name": "Clip One", "Type": "Video", "MediaType": "Video"})
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		client := app.Upstream.GetClient(0)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}

		// Unsupported filters (PersonIds, Filters=Likes) must NOT bypass into detail fallback,
		// neither on cold pseudo-200 nor when detailOnly is already cached.
		for _, cached := range []bool{false, true} {
			client.resetBatchIDsCapability()
			if cached {
				_, gen := client.batchIDsCapability()
				client.markDetailOnlyBatchIDsIfGen(gen)
			}
			for _, tc := range []struct {
				name  string
				query url.Values
			}{
				{"PersonIds", url.Values{"Ids": {"mov-1"}, "PersonIds": {"person-99"}}},
				{"Filters=Likes", url.Values{"Ids": {"mov-1"}, "Filters": {"Likes"}}},
			} {
				detailHits.Store(0)
				payload, fullSources, err := app.requestBatchItemsManaged(context.Background(), reqCtx, client, tc.query, &batchItemBudget{})
				if err != nil {
					t.Fatalf("cached=%v %s unexpected error: %v", cached, tc.name, err)
				}
				if fullSources {
					t.Fatalf("cached=%v %s must not enter detail fallback", cached, tc.name)
				}
				if detailHits.Load() != 0 {
					t.Fatalf("cached=%v %s made %d detail hits, want 0", cached, tc.name, detailHits.Load())
				}
				if len(asItems(payload)) != 0 {
					t.Fatalf("cached=%v %s leaked items: %#v", cached, tc.name, payload)
				}
			}
		}

		// MediaTypes=Video must be enforced locally on detail fallback.
		client.resetBatchIDsCapability()
		detailHits.Store(0)
		payload, fullSources, err := app.requestBatchItemsManaged(context.Background(), reqCtx, client, url.Values{
			"Ids":        {"mov-1,aud-1,pho-1,vid-1"},
			"MediaTypes": {"Video"},
		}, &batchItemBudget{})
		if err != nil || !fullSources {
			t.Fatalf("MediaTypes=Video fallback failed: err=%v fullSources=%v", err, fullSources)
		}
		items := asItems(payload)
		if len(items) != 2 || mergeWireItemID(items[0]) != "mov-1" || mergeWireItemID(items[1]) != "vid-1" {
			t.Fatalf("MediaTypes=Video returned %#v, want [mov-1, vid-1]", items)
		}
		// Local predicate helper enforces MediaTypes identically.
		all := []map[string]any{
			{"Id": "mov-1", "Type": "Movie"},
			{"Id": "ep-1", "Type": "Episode"},
			{"Id": "mv-1", "Type": "MusicVideo"},
			{"Id": "tr-1", "Type": "Trailer"},
			{"Id": "aud-1", "Type": "Audio", "MediaType": "Audio"},
			{"Id": "book-1", "Type": "Book"},
			{"Id": "pho-1", "Type": "Photo"},
		}
		filtered := filterItemsByExactQueryPredicates(all, url.Values{"MediaTypes": {"Video"}})
		if len(filtered) != 4 {
			t.Fatalf("filterItemsByExactQueryPredicates(Video) got %d items, want 4: %#v", len(filtered), filtered)
		}
	})
}

func TestBatchItemsMultiChunkBudgetExhaustedPreservesChunk1Items(t *testing.T) {
	var detailHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "upstream-tok",
				"User":        map[string]any{"Id": "upstream-user"},
			})
		case r.URL.Path == "/Items" || r.URL.Path == "/Users/upstream-user/Items":
			http.Error(w, "batch unsupported", http.StatusBadRequest)
		case strings.HasPrefix(r.URL.Path, "/Users/upstream-user/Items/"):
			detailHits.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/Users/upstream-user/Items/")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":       id,
				"Name":     "Item " + id,
				"Type":     "Movie",
				"ParentId": "lib-parent",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := app.Auth.ValidateToken(token).UserID
		client := app.Upstream.GetClient(0)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}
		parentVid := app.IDStore.GetOrCreateVirtualID("lib-parent", client.ID)

		// 140 long IDs split across >=3 chunks (each >66 total IDs) so chunk 2/3
		// hits errBatchItemBudgetExhausted on a detailOnly upstream.
		origIDs := make([]string, 140)
		for i := range origIDs {
			origIDs[i] = fmt.Sprintf("very-long-multichunk-media-item-identifier-%03d", i)
			vid := app.IDStore.GetOrCreateVirtualID(origIDs[i], client.ID)
			favoriteLocally(t, handler, app, token, vid)
		}
		if got := len(chunkBatchIDs(origIDs, maxBatchIDCount, maxBatchIDsQueryBytes)); got < 2 {
			t.Fatalf("expected >=2 chunks, got %d", got)
		}

		_, gen := client.batchIDsCapability()
		client.markDetailOnlyBatchIDsIfGen(gen)

		// 1) requestChunkedBatchItems preserves chunk-1 items.
		detailHits.Store(0)
		payload, fullSources, err := app.requestChunkedBatchItems(context.Background(), reqCtx, client, url.Values{
			"Ids": {strings.Join(origIDs, ",")},
		}, &batchItemBudget{})
		if err != nil {
			t.Fatalf("requestChunkedBatchItems returned error instead of partial items: %v", err)
		}
		if !fullSources {
			t.Fatal("expected fullSources=true")
		}
		if got := len(asItems(payload)); got != maxBatchItemRequests {
			t.Fatalf("requestChunkedBatchItems got %d items, want %d", got, maxBatchItemRequests)
		}

		// 2) serveExactLocalUserFilter (root) returns 200 preserving partial items.
		rrRoot := doJSONRequest(t, handler, http.MethodGet, "/Users/"+userID+"/Items?Filters=IsFavorite", nil, token)
		if rrRoot.Code != http.StatusOK {
			t.Fatalf("root exact lookup status = %d body=%s, want 200", rrRoot.Code, rrRoot.Body.String())
		}
		if got := itemTotal(t, rrRoot.Body.Bytes()); got != maxBatchItemRequests {
			t.Fatalf("root exact lookup total = %d, want %d", got, maxBatchItemRequests)
		}

		// 3) serveExactLocalUserFilter (parent) returns 200 preserving partial items.
		rrParent := doJSONRequest(t, handler, http.MethodGet, "/Users/"+userID+"/Items?ParentId="+parentVid+"&Filters=IsFavorite", nil, token)
		if rrParent.Code != http.StatusOK {
			t.Fatalf("parent exact lookup status = %d body=%s, want 200", rrParent.Code, rrParent.Body.String())
		}
		if got := itemTotal(t, rrParent.Body.Bytes()); got != maxBatchItemRequests {
			t.Fatalf("parent exact lookup total = %d, want %d", got, maxBatchItemRequests)
		}
	})
}

func TestBatchItemsDetailEmptyOrMismatchedIDDoesNotPoisonCache(t *testing.T) {
	var detailBody atomic.Value
	detailBody.Store(`{}`)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "upstream-tok",
				"User":        map[string]any{"Id": "upstream-user"},
			})
		case r.URL.Path == "/Items" || r.URL.Path == "/Users/upstream-user/Items":
			http.Error(w, "batch unsupported", http.StatusBadRequest)
		case strings.HasPrefix(r.URL.Path, "/Users/upstream-user/Items/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(detailBody.Load().(string)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		client := app.Upstream.GetClient(0)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}

		for _, tc := range []struct {
			name string
			body string
		}{
			{"empty object", `{}`},
			{"wrong Id", `{"Id":"other-item","Name":"Wrong","Type":"Movie"}`},
		} {
			detailBody.Store(tc.body)
			payload, _, err := app.requestBatchItems(context.Background(), reqCtx, client, url.Values{"Ids": {"want-1"}}, &batchItemBudget{})
			if err != nil {
				t.Fatalf("%s unexpected error: %v", tc.name, err)
			}
			if len(asItems(payload)) != 0 {
				t.Fatalf("%s returned unexpected items: %#v", tc.name, payload)
			}
			if client.usesDetailOnlyBatchIDs() {
				t.Fatalf("%s must not set usesDetailOnlyBatchIDs()=true", tc.name)
			}
		}
	})
}

func TestBatchItemsCapabilityRequiresStep2IgnoredOrBothFallbackStatuses(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "upstream-tok",
				"User":        map[string]any{"Id": "upstream-user"},
			})
		case r.URL.Path == "/Items":
			// Step 1 pseudo-200 foreign folder.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{"Id": "foreign-lib", "Type": "CollectionFolder"}},
			})
		case r.URL.Path == "/Users/upstream-user/Items":
			// Step 2 returns 400 (NOT pseudo-200).
			http.Error(w, "bad request", http.StatusBadRequest)
		case strings.HasPrefix(r.URL.Path, "/Users/upstream-user/Items/"):
			id := strings.TrimPrefix(r.URL.Path, "/Users/upstream-user/Items/")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Name": id, "Type": "Movie"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		client := app.Upstream.GetClient(0)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}

		payload, fullSources, err := app.requestBatchItems(context.Background(), reqCtx, client, url.Values{"Ids": {"m-1"}}, &batchItemBudget{})
		if err != nil || !fullSources || len(asItems(payload)) != 1 {
			t.Fatalf("unexpected result: err=%v fullSources=%v payload=%#v", err, fullSources, payload)
		}
		if client.usesDetailOnlyBatchIDs() {
			t.Fatal("step1 pseudo-200 + step2 400 must not cache detailOnly")
		}
	})
}

func TestBatchItemsInspectAcceptsPreciseMergeGroupSiblings(t *testing.T) {
	store, err := NewIDStore(t.TempDir(), nil, "srv-1")
	if err != nil {
		t.Fatalf("NewIDStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	candA := mergeCandidate{
		ServerID: "srv-1",
		ItemID:   "sib-a",
		Identity: mergeIdentity{Type: "Movie", ProviderIDs: map[string]string{"Tmdb": "12345"}},
		Versions: []mergeVersionCandidate{{Ref: mergeVersionRef{ServerID: "srv-1", ItemID: "sib-a", MediaSourceID: "src-a"}}},
	}
	candB := mergeCandidate{
		ServerID: "srv-1",
		ItemID:   "sib-b",
		Identity: mergeIdentity{Type: "Movie", ProviderIDs: map[string]string{"Tmdb": "12345"}},
		Versions: []mergeVersionCandidate{{Ref: mergeVersionRef{ServerID: "srv-1", ItemID: "sib-b", MediaSourceID: "src-b"}}},
	}
	memberA, err := mergeMemberFromCandidate(candA, "src-a")
	if err != nil {
		t.Fatal(err)
	}
	memberB, err := mergeMemberFromCandidate(candB, "src-b")
	if err != nil {
		t.Fatal(err)
	}
	group := &mergeStoredGroup{
		VirtualID: "v-group-1",
		MediaType: "Movie",
		Policy:    mergePolicyExact,
		Members:   []mergeStoredMember{memberA, memberB},
		Proofs:    []mergeStoredProof{{Left: memberA, Right: memberB, Policy: mergePolicyExact}},
	}
	store.mu.Lock()
	if err := store.db.withWriteTx(func() error { return store.writeMergeGroupSQL(group, nil) }); err != nil {
		store.mu.Unlock()
		t.Fatal(err)
	}
	store.publishMergeGroupLocked(group, nil)
	store.mu.Unlock()

	wanted := expandSameServerAliasIDs(map[string]bool{"sib-a": true}, "srv-1", store)
	if !wanted["sib-b"] {
		t.Fatalf("expected precise merge sibling sib-b in expanded set, got %v", wanted)
	}
	payload := map[string]any{
		"Items": []any{
			map[string]any{"Id": "sib-a", "Type": "Movie"},
			map[string]any{"Id": "sib-b", "Type": "Movie"},
		},
	}
	if _, ignored := inspectBatchIDsPayload(payload, wanted); ignored {
		t.Fatal("inspectBatchIDsPayload falsely rejected precise merge-group sibling")
	}
	foreignPayload := map[string]any{
		"Items": []any{
			map[string]any{"Id": "sib-a", "Type": "Movie"},
			map[string]any{"Id": "foreign-lib", "Type": "CollectionFolder"},
		},
	}
	if _, ignored := inspectBatchIDsPayload(foreignPayload, wanted); !ignored {
		t.Fatal("inspectBatchIDsPayload failed to reject foreign item")
	}
}

func TestBatchItemsCapabilityGenerationFenceReconnectAndTTL(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "upstream-tok",
				"User":        map[string]any{"Id": "upstream-user"},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		client := app.Upstream.GetClient(0)
		var mu sync.Mutex
		now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
		client.nowFn = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}

		// Capture pre-reconnect generation, mark, then Reconnect(index) must reset.
		_, gen1 := client.batchIDsCapability()
		client.markDetailOnlyBatchIDsIfGen(gen1)
		if !client.usesDetailOnlyBatchIDs() {
			t.Fatal("expected detailOnly=true after mark with matching gen")
		}
		if reconnected := app.Upstream.Reconnect(0); reconnected == nil {
			t.Fatal("Reconnect(0) returned nil")
		}
		if client.usesDetailOnlyBatchIDs() {
			t.Fatal("expected Reconnect(0) to reset detailOnly")
		}

		// Stale pre-reconnect gen must NOT re-enable detailOnly.
		client.markDetailOnlyBatchIDsIfGen(gen1)
		if client.usesDetailOnlyBatchIDs() {
			t.Fatal("stale generation must not poison post-reconnect capability cache")
		}

		// Fresh gen marks detailOnly, and TTL expiry resets usesDetailOnlyBatchIDs().
		_, gen2 := client.batchIDsCapability()
		client.markDetailOnlyBatchIDsIfGen(gen2)
		if !client.usesDetailOnlyBatchIDs() {
			t.Fatal("expected detailOnly=true with fresh gen2")
		}
		mu.Lock()
		now = now.Add(batchIDsDetailOnlyTTL)
		mu.Unlock()
		if client.usesDetailOnlyBatchIDs() {
			t.Fatal("expected detailOnly to expire after batchIDsDetailOnlyTTL")
		}

		// ReconnectByID also fences stale gen.
		_, gen3 := client.batchIDsCapability()
		client.markDetailOnlyBatchIDsIfGen(gen3)
		app.Upstream.ReconnectByID(client.ID)
		if client.usesDetailOnlyBatchIDs() {
			t.Fatal("expected ReconnectByID to reset detailOnly")
		}
		client.markDetailOnlyBatchIDsIfGen(gen3)
		if client.usesDetailOnlyBatchIDs() {
			t.Fatal("stale gen3 must not poison capability cache after ReconnectByID")
		}
	})
}

func TestBatchItemsCachedDetailOnlyPoolStopsOnRevocationAndCancel(t *testing.T) {
	t.Run("mid_flight_auth_revocation", func(t *testing.T) {
		var detailCalls atomic.Int32
		var revokeOnce sync.Once
		var revokeFn func()
		gate := make(chan struct{})

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"AccessToken": "upstream-tok",
					"User":        map[string]any{"Id": "upstream-user"},
				})
			case r.URL.Path == "/Items" || r.URL.Path == "/Users/upstream-user/Items":
				t.Error("batch endpoint must be skipped when cached detailOnly")
				http.Error(w, "unexpected", http.StatusBadRequest)
			case strings.HasPrefix(r.URL.Path, "/Users/upstream-user/Items/"):
				detailCalls.Add(1)
				revokeOnce.Do(func() {
					if revokeFn != nil {
						revokeFn()
					}
					close(gate)
				})
				<-gate
				id := strings.TrimPrefix(r.URL.Path, "/Users/upstream-user/Items/")
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Name": id, "Type": "Movie"})
			default:
				http.NotFound(w, r)
			}
		}))
		defer upstream.Close()

		withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
			token := createRegularUser(t, handler)
			proxyUser := app.Auth.ValidateToken(token)
			client := app.Upstream.GetClient(0)
			_, gen := client.batchIDsCapability()
			client.markDetailOnlyBatchIDsIfGen(gen)
			reqCtx := &RequestContext{ProxyToken: token, ProxyUser: proxyUser}

			revokeFn = func() {
				empty := []string{}
				_ = app.UserStore.Update(proxyUser.UserID, nil, nil, nil, &empty)
			}

			ids := make([]string, 32)
			for i := range ids {
				ids[i] = fmt.Sprintf("rev-%02d", i)
			}
			_, _, err := app.requestBatchItemsManaged(context.Background(), reqCtx, client, url.Values{
				"Ids": {strings.Join(ids, ",")},
			}, &batchItemBudget{})
			if !errors.Is(err, errMediaAccessDenied) {
				t.Fatalf("expected errMediaAccessDenied, got %v", err)
			}
			if calls := detailCalls.Load(); calls > maxBatchDetailConcurrency {
				t.Fatalf("cached detailOnly pool did not stop promptly on revocation: %d calls (max %d)", calls, maxBatchDetailConcurrency)
			}
		})
	})

	t.Run("client_context_cancel", func(t *testing.T) {
		var detailCalls atomic.Int32
		entered := make(chan struct{}, maxBatchDetailConcurrency)
		release := make(chan struct{})
		var closeOnce sync.Once

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"AccessToken": "upstream-tok",
					"User":        map[string]any{"Id": "upstream-user"},
				})
			case r.URL.Path == "/Items" || r.URL.Path == "/Users/upstream-user/Items":
				t.Error("batch endpoint must be skipped when cached detailOnly")
				http.Error(w, "unexpected", http.StatusBadRequest)
			case strings.HasPrefix(r.URL.Path, "/Users/upstream-user/Items/"):
				detailCalls.Add(1)
				select {
				case entered <- struct{}{}:
				default:
				}
				<-release
				id := strings.TrimPrefix(r.URL.Path, "/Users/upstream-user/Items/")
				_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Name": id, "Type": "Movie"})
			default:
				http.NotFound(w, r)
			}
		}))
		defer func() {
			closeOnce.Do(func() { close(release) })
			upstream.Close()
		}()

		withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
			token := loginToken(t, handler, "secret")
			client := app.Upstream.GetClient(0)
			_, gen := client.batchIDsCapability()
			client.markDetailOnlyBatchIDsIfGen(gen)
			reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}

			ids := make([]string, 32)
			for i := range ids {
				ids[i] = fmt.Sprintf("can-%02d", i)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				_, _, err := app.requestBatchItemsManaged(ctx, reqCtx, client, url.Values{
					"Ids": {strings.Join(ids, ",")},
				}, &batchItemBudget{})
				done <- err
			}()

			<-entered
			cancel()
			closeOnce.Do(func() { close(release) })
			err := <-done
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
			if calls := detailCalls.Load(); calls > maxBatchDetailConcurrency {
				t.Fatalf("cached detailOnly pool did not stop promptly on cancel: %d calls (max %d)", calls, maxBatchDetailConcurrency)
			}
		})
	})
}

func TestResumeEnrichOmitsMediaSourcesField(t *testing.T) {
	var seenFields atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "upstream-tok",
				"User":        map[string]any{"Id": "upstream-user"},
			})
		case r.URL.Path == "/Items" || r.URL.Path == "/Users/upstream-user/Items":
			seenFields.Store(r.URL.Query().Get("Fields"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{
					"Id":           "mov-r1",
					"Name":         "Resume Movie",
					"Type":         "Movie",
					"MediaType":    "Video",
					"RunTimeTicks": int64(72000000000),
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := app.Auth.ValidateToken(token).UserID
		client := app.Upstream.GetClient(0)
		vID := app.IDStore.GetOrCreateVirtualID("mov-r1", client.ID)
		if err := app.WatchStore.RecordProgress(&WatchProgress{
			ProxyUserID:    userID,
			VirtualItemID:  vID,
			ServerID:       client.ID,
			OriginalItemID: "mov-r1",
			ItemType:       "Movie",
			Name:           "Resume Movie",
			PositionTicks:  6000000000,
			RuntimeTicks:   72000000000,
		}); err != nil {
			t.Fatal(err)
		}

		rr := doJSONRequest(t, handler, http.MethodGet, "/Users/"+userID+"/Items/Resume", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("resume status = %d body=%s", rr.Code, rr.Body.String())
		}
		fields, _ := seenFields.Load().(string)
		if strings.Contains(strings.ToLower(fields), "mediasources") {
			t.Fatalf("media_resume sent forbidden MediaSources in Fields: %q", fields)
		}
		if !strings.Contains(strings.ToLower(fields), "providerids") {
			t.Fatalf("media_resume missing ProviderIds in Fields: %q", fields)
		}
	})
}

func TestBatchItemsCaseInsensitiveLocalFiltersAndStrictMediaType(t *testing.T) {
	// Explicit MediaType mismatch must not be overridden by Type inference.
	if itemMatchesMediaTypes(map[string]any{"Type": "Movie", "MediaType": "Audio"}, []string{"Video"}) {
		t.Fatal("Type=Movie with explicit MediaType=Audio must not match MediaTypes=Video")
	}
	if !itemMatchesMediaTypes(map[string]any{"Type": "Movie"}, []string{"Video"}) {
		t.Fatal("Type=Movie with omitted MediaType should infer Video")
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "upstream-tok",
				"User":        map[string]any{"Id": "upstream-user"},
			})
		case r.URL.Path == "/Items" || r.URL.Path == "/Users/upstream-user/Items":
			http.Error(w, "batch unsupported", http.StatusBadRequest)
		case r.URL.Path == "/Users/upstream-user/Items/fav-a":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "fav-a", "Name": "Alpha Target", "Type": "Movie", "MediaType": "Video", "ParentId": "lib-a",
			})
		case r.URL.Path == "/Users/upstream-user/Items/fav-b":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "fav-b", "Name": "Alpha Other Lib", "Type": "Movie", "MediaType": "Video", "ParentId": "lib-b",
			})
		case r.URL.Path == "/Users/upstream-user/Items/fav-audio":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "fav-audio", "Name": "Alpha Audio Movie", "Type": "Movie", "MediaType": "Audio", "ParentId": "lib-a",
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
		libA := app.IDStore.GetOrCreateVirtualID("lib-a", serverID)
		vA := app.IDStore.GetOrCreateVirtualID("fav-a", serverID)
		vB := app.IDStore.GetOrCreateVirtualID("fav-b", serverID)
		vAudio := app.IDStore.GetOrCreateVirtualID("fav-audio", serverID)
		favoriteLocally(t, handler, app, token, vA)
		favoriteLocally(t, handler, app, token, vB)
		favoriteLocally(t, handler, app, token, vAudio)

		// Mixed-case ParentID, SEARCHTERM, and MediaTypes must all be enforced locally on detail fallback.
		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Users/"+userID+"/Items?ParentID="+libA+"&SEARCHTERM=Target&MediaTypes=Video&Filters=IsFavorite", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
		}
		if got := itemNames(t, rr.Body.Bytes()); len(got) != 1 || got[0] != "Alpha Target" {
			t.Fatalf("names = %v, want [Alpha Target]", got)
		}

		// Explicit MediaType=Audio on Type=Movie must be excluded by MediaTypes=Video.
		rrAudio := doJSONRequest(t, handler, http.MethodGet,
			"/Users/"+userID+"/Items?ParentID="+libA+"&SEARCHTERM=Alpha&MediaTypes=Video&Filters=IsFavorite", nil, token)
		if rrAudio.Code != http.StatusOK {
			t.Fatalf("audio check status = %d body=%s", rrAudio.Code, rrAudio.Body.String())
		}
		if got := itemNames(t, rrAudio.Body.Bytes()); len(got) != 1 || got[0] != "Alpha Target" {
			t.Fatalf("audio check names = %v, want [Alpha Target]", got)
		}
	})
}

func TestResumeEnrichAcceptsSameServerMergedSiblingFromBatch(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "upstream-tok",
				"User":        map[string]any{"Id": "upstream-user"},
			})
		case r.URL.Path == "/Items":
			// Upstream returns legitimate same-server merged sibling sib-b when sib-a was queried.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{
					"Id":           "sib-b",
					"Name":         "Merged Sibling Movie",
					"Type":         "Movie",
					"MediaType":    "Video",
					"RunTimeTicks": int64(72000000000),
				}},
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

		vID := app.IDStore.GetOrCreateVirtualID("sib-a", serverID)
		app.IDStore.AssociateAdditionalInstance(vID, "sib-b", serverID)
		if err := app.WatchStore.RecordProgress(&WatchProgress{
			ProxyUserID:    userID,
			VirtualItemID:  vID,
			ServerID:       serverID,
			OriginalItemID: "sib-a",
			ItemType:       "Movie",
			Name:           "Merged Sibling Movie",
			PositionTicks:  6000000000,
			RuntimeTicks:   72000000000,
		}); err != nil {
			t.Fatal(err)
		}

		rr := doJSONRequest(t, handler, http.MethodGet, "/Users/"+userID+"/Items/Resume", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("resume status = %d body=%s", rr.Code, rr.Body.String())
		}
		if got := itemNames(t, rr.Body.Bytes()); len(got) != 1 || got[0] != "Merged Sibling Movie" {
			t.Fatalf("resume names = %v, want [Merged Sibling Movie]", got)
		}
	})
}
