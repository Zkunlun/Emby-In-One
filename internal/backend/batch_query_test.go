package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func TestBatchItemsFallbackOnlyAfterBadRequest(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second int
		want          int32
	}{
		{"details", 400, 400, 3},
		{"user batch", 400, 200, 2},
		{"unauthorized", 401, 400, 1},
		{"forbidden", 403, 400, 1},
		{"rate limited", 400, 429, 2},
		{"server unavailable", 503, 400, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/Users/AuthenticateByName":
					fmt.Fprint(w, `{"AccessToken":"upstream","User":{"Id":"upstream-user"}}`)
				case "/Items":
					calls.Add(1)
					if r.URL.Query().Get("Ids") != "original" || r.URL.Query().Get("UserId") != "upstream-user" {
						t.Error("root batch did not use the mapped item and user")
					}
					w.WriteHeader(tc.first)
				case "/Users/upstream-user/Items":
					calls.Add(1)
					if r.URL.Query().Get("Ids") != "original" || r.URL.Query().Has("UserId") {
						t.Error("user batch did not use the path user and mapped item")
					}
					w.WriteHeader(tc.second)
					if tc.second == 200 {
						fmt.Fprint(w, `{"Items":[{"Id":"original","Name":"Item","Type":"Folder"}]}`)
					}
				case "/Users/upstream-user/Items/original":
					calls.Add(1)
					fmt.Fprint(w, `{"Id":"original","Name":"Item","Type":"Folder"}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer upstream.Close()
			withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
				id := app.IDStore.GetOrCreateVirtualID("original", app.Upstream.Clients()[0].ID)
				token := loginToken(t, handler, "secret")
				rr := doJSONRequest(t, handler, http.MethodGet, "/Items?Ids="+id, nil, token)
				if got := calls.Load(); got != tc.want {
					t.Errorf("upstream requests = %d, want %d", got, tc.want)
				}
				if tc.want == 3 || tc.second == 200 {
					items := asItems(decodeItemsResponse(t, rr.Body.Bytes()))
					if len(items) != 1 || itemID(items[0]) != id {
						t.Fatalf("missing projected item: %s", rr.Body.String())
					}
				} else if rr.Code != http.StatusBadGateway {
					t.Fatalf("all actual requests failed: status = %d, want 502", rr.Code)
				}
				if tc.name == "rate limited" || tc.name == "details" {
					budget := &batchItemBudget{}
					client := app.Upstream.GetClient(0)
					if tc.name == "details" {
						// Reset the cached detail-only flag to test uncached 3-request budget exhaustion.
						client.resetBatchIDsCapability()
						budget.requests = maxBatchItemRequests - 3
					}
					requestContext := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}
					q := url.Values{"Ids": {"original"}}
					_, _, err := app.requestBatchItems(context.Background(), requestContext, client, q, budget)
					if tc.name == "details" && err != nil || tc.name == "rate limited" && !upstreamStatusIs(err, http.StatusTooManyRequests) {
						t.Fatalf("unexpected first batch outcome: %v", err)
					}
					before := calls.Load()
					_, _, err = app.requestBatchItems(context.Background(), requestContext, client, q, budget)
					if err != errBatchItemBudgetExhausted || calls.Load() != before {
						t.Fatal("second metadata stage sent requests after the budget closed")
					}
				}
			})
		})
	}
}

func TestItemsBatchQueryTranslatesDedupedMovieIDsAcrossServers(t *testing.T) {
	var primaryIDs atomic.Value
	var secondaryIDs atomic.Value

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Items":
			primaryIDs.Store(r.URL.Query().Get("Ids"))
			items := []map[string]any{}
			if ids := r.URL.Query().Get("Ids"); ids == "movie-a" || ids == "movie-a,movie-extra" {
				items = append(items, map[string]any{
					"Id":             "movie-a",
					"Type":           "Movie",
					"Name":           "Movie A",
					"ProductionYear": 2024,
				})
			}
			if r.URL.Query().Get("Ids") == "movie-a,movie-extra" {
				if r.URL.Query().Get("StartIndex") != "0" || r.URL.Query().Get("Limit") == "1" || r.URL.Query().Has("startindex") {
					t.Error("upstream received client pagination instead of the bounded candidate query")
				}
				items = append(items, map[string]any{"Id": "movie-extra", "Type": "Folder", "Name": "Extra"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": items, "TotalRecordCount": len(items), "StartIndex": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer primary.Close()

	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-b", "User": map[string]any{"Id": "user-b"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Items":
			secondaryIDs.Store(r.URL.Query().Get("Ids"))
			items := []map[string]any{}
			if r.URL.Query().Get("Ids") == "movie-b" {
				items = append(items, map[string]any{
					"Id":             "movie-b",
					"Type":           "Movie",
					"Name":           "Movie A",
					"ProductionYear": 2024,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": items, "TotalRecordCount": len(items), "StartIndex": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer secondary.Close()

	config := fmt.Sprintf("server:\n  port: 8096\n  name: \"Test Server\"\n  id: \"server-1\"\n\nadmin:\n  username: \"admin\"\n  password: \"secret\"\n\nplayback:\n  mode: \"proxy\"\n\ntimeouts:\n  api: 30000\n  global: 15000\n  login: 10000\n  healthCheck: 10000\n  healthInterval: 60000\n\nproxies: []\nupstream:\n  - name: \"A\"\n    url: %q\n    username: \"u1\"\n    password: \"p1\"\n  - name: \"B\"\n    url: %q\n    username: \"u2\"\n    password: \"p2\"\n", primary.URL, secondary.URL)

	withTempAppConfig(t, config, func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualMovie := app.IDStore.GetOrCreateVirtualID("movie-a", app.Upstream.Clients()[0].ID)
		app.IDStore.AssociateAdditionalInstance(virtualMovie, "movie-b", app.Upstream.Clients()[1].ID)

		rr := doJSONRequest(t, handler, http.MethodGet, "/Items?Ids="+virtualMovie, nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("items batch status = %d, body=%s", rr.Code, rr.Body.String())
		}

		var payload map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal items batch: %v", err)
		}

		items, _ := payload["Items"].([]any)
		if len(items) != 1 {
			t.Fatalf("items batch count = %d, want 1 payload=%#v", len(items), payload)
		}
		item := items[0].(map[string]any)
		if item["Id"] == "movie-a" || item["Id"] == "movie-b" || item["Id"] == "" {
			t.Fatalf("expected rewritten movie id, got %#v", item)
		}
		if got, _ := primaryIDs.Load().(string); got != "movie-a" {
			t.Fatalf("primary Ids query = %q, want movie-a", got)
		}
		if got, _ := secondaryIDs.Load().(string); got != "movie-b" {
			t.Fatalf("secondary Ids query = %q, want movie-b", got)
		}
		extra := app.IDStore.GetOrCreateVirtualID("movie-extra", app.Upstream.Clients()[0].ID)
		rr = doJSONRequest(t, handler, http.MethodGet, "/Items?Ids="+virtualMovie+","+extra+"&startindex=1&limit=1", nil, token)
		page := decodeItemsResponse(t, rr.Body.Bytes())
		items = toAnySlice(asItems(page))
		if rr.Code != http.StatusOK || itemTotal(t, rr.Body.Bytes()) != 2 || len(items) != 1 || page["StartIndex"] != float64(1) {
			t.Fatalf("merged ID page = %d %s", rr.Code, rr.Body.String())
		}
		rr = doJSONRequest(t, handler, http.MethodGet, "/Items?Ids=missing", nil, token)
		if rr.Code != http.StatusOK || itemTotal(t, rr.Body.Bytes()) != 0 {
			t.Fatalf("successful empty ID query = %d %s", rr.Code, rr.Body.String())
		}
	})
}

func TestPersonsQueryTranslatesCommaSeparatedVirtualIDs(t *testing.T) {
	var upstreamIDs atomic.Value
	var upstreamUserID atomic.Value

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-a", "User": map[string]any{"Id": "user-a"}})
		case r.Method == http.MethodGet && r.URL.Path == "/Persons":
			upstreamIDs.Store(r.URL.Query().Get("Ids"))
			upstreamUserID.Store(r.URL.Query().Get("UserId"))
			items := []map[string]any{}
			if r.URL.Query().Get("Ids") == "person-a,person-b" {
				items = append(items,
					map[string]any{"Id": "person-a", "Name": "Actor A", "Type": "Person"},
					map[string]any{"Id": "person-b", "Name": "Actor B", "Type": "Person"},
				)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": items, "TotalRecordCount": len(items), "StartIndex": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	config := fmt.Sprintf("server:\n  port: 8096\n  name: \"Test Server\"\n  id: \"server-1\"\n\nadmin:\n  username: \"admin\"\n  password: \"secret\"\n\nplayback:\n  mode: \"proxy\"\n\ntimeouts:\n  api: 30000\n  global: 15000\n  login: 10000\n  healthCheck: 10000\n  healthInterval: 60000\n\nproxies: []\nupstream:\n  - name: \"A\"\n    url: %q\n    username: \"u1\"\n    password: \"p1\"\n", upstream.URL)

	withTempAppConfig(t, config, func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualPersonA := app.IDStore.GetOrCreateVirtualID("person-a", app.Upstream.Clients()[0].ID)
		virtualPersonB := app.IDStore.GetOrCreateVirtualID("person-b", app.Upstream.Clients()[0].ID)

		rr := doJSONRequest(t, handler, http.MethodGet, "/Persons?Ids="+virtualPersonA+","+virtualPersonB, nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("persons status = %d, body=%s", rr.Code, rr.Body.String())
		}

		var payload map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &payload); err != nil {
			t.Fatalf("unmarshal persons: %v", err)
		}

		items, _ := payload["Items"].([]any)
		if len(items) != 2 {
			t.Fatalf("persons count = %d, want 2 payload=%#v", len(items), payload)
		}
		for _, raw := range items {
			item := raw.(map[string]any)
			if item["Id"] == "person-a" || item["Id"] == "person-b" || item["Id"] == "" {
				t.Fatalf("expected rewritten person id, got %#v", item)
			}
		}
		if got, _ := upstreamIDs.Load().(string); got != "person-a,person-b" {
			t.Fatalf("persons Ids query = %q, want person-a,person-b", got)
		}
		if got, _ := upstreamUserID.Load().(string); got != "user-a" {
			t.Fatalf("persons UserId query = %q, want user-a", got)
		}
	})
}

func TestTranslateBatchIDQuery_RejectsOversized(t *testing.T) {
	store, _ := NewIDStore("", nil)
	defer store.Close()

	values := url.Values{}
	ids := make([]string, maxBatchIDCount+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("id-%d", i)
	}
	values.Set("Ids", strings.Join(ids, ","))
	_, ok := translateBatchIDQueryForServer(values, "srv-0", store)
	if ok {
		t.Error("expected oversized batch to be rejected")
	}
}

func TestTranslateBatchIDQuery_AcceptsWithinLimit(t *testing.T) {
	store, _ := NewIDStore("", nil)
	defer store.Close()

	values := url.Values{}
	ids := make([]string, 10)
	for i := range ids {
		ids[i] = fmt.Sprintf("id-%d", i)
	}
	values.Set("Ids", strings.Join(ids, ","))
	_, ok := translateBatchIDQueryForServer(values, "srv-0", store)
	if !ok {
		t.Error("expected batch within limit to be accepted")
	}
}

func TestBatchQueryWithParentIDDeduplicatesBeforePaging(t *testing.T) {
	var sawBatchQuery atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		items := []map[string]any{
			{"Id": "item-1a", "Type": "Movie", "Name": "Merged Movie", "ProductionYear": 2024},
			{"Id": "item-1b", "Type": "Movie", "Name": "Merged Movie", "ProductionYear": 2024},
			{"Id": "item-2", "Type": "Movie", "Name": "Second Movie", "ProductionYear": 2023},
		}
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-a", "User": map[string]any{"Id": "user-a"}})
		case "/Items", "/Users/user-a/Items":
			if r.URL.Query().Has("IncludeItemTypes") {
				sawBatchQuery.Store(true)
				if r.URL.Query().Get("ParentId") != "lib-1" || r.URL.Query().Get("StartIndex") != "0" || r.URL.Query().Get("Limit") == "1" {
					t.Errorf("upstream parent batch received unexpected query: %v", r.URL.Query())
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": items, "TotalRecordCount": len(items), "StartIndex": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		srvID := app.Upstream.Clients()[0].ID
		parent := app.IDStore.GetOrCreateVirtualID("lib-1", srvID)
		v1 := app.IDStore.GetOrCreateVirtualID("item-1a", srvID)
		app.IDStore.AssociateAdditionalInstance(v1, "item-1b", srvID)
		v2 := app.IDStore.GetOrCreateVirtualID("item-2", srvID)

		rr := doJSONRequest(t, handler, http.MethodGet, "/Users/me/Items?ParentId="+parent+"&Ids="+v1+","+v2+"&IncludeItemTypes=Movie&StartIndex=1&Limit=1", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("parent batch status = %d body=%s", rr.Code, rr.Body.String())
		}
		if !sawBatchQuery.Load() {
			t.Fatal("expected upstream batch query with ParentId")
		}
		page := decodeItemsResponse(t, rr.Body.Bytes())
		items := asItems(page)
		if itemTotal(t, rr.Body.Bytes()) != 2 || len(items) != 1 || page["StartIndex"] != float64(1) || items[0]["Id"] != v2 {
			t.Fatalf("unexpected deduped parent page: %s", rr.Body.String())
		}
	})
}

func TestBatchQueryDropsHiddenLibraryViews(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-a", "User": map[string]any{"Id": "user-a"}})
		case "/Items", "/Users/user-a/Items":
			items := []map[string]any{
				{"Id": "lib-hidden", "Type": "UserView", "Name": "Hidden Library"},
				{"Id": "mov-visible", "Type": "Movie", "Name": "Visible Movie"},
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": items, "TotalRecordCount": len(items), "StartIndex": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		userID := app.Auth.ValidateToken(token).UserID
		srvID := app.Upstream.Clients()[0].ID
		folder := app.IDStore.GetOrCreateVirtualID("folder-root", srvID)
		hidden := app.IDStore.GetOrCreateVirtualID("lib-hidden", srvID)
		visible := app.IDStore.GetOrCreateVirtualID("mov-visible", srvID)
		if err := app.HiddenLibraries.SetServerHidden(userID, srvID, []string{"lib-hidden"}); err != nil {
			t.Fatal(err)
		}

		for _, endpoint := range []string{
			"/Items?Ids=" + hidden + "," + visible,
			"/Users/me/Items?ParentId=" + folder + "&Ids=" + hidden + "," + visible,
		} {
			rr := doJSONRequest(t, handler, http.MethodGet, endpoint, nil, token)
			if rr.Code != http.StatusOK {
				t.Fatalf("%s status = %d body=%s", endpoint, rr.Code, rr.Body.String())
			}
			items := asItems(decodeItemsResponse(t, rr.Body.Bytes()))
			if itemTotal(t, rr.Body.Bytes()) != 1 || len(items) != 1 || items[0]["Id"] != visible {
				t.Fatalf("%s leaked hidden library view: %s", endpoint, rr.Body.String())
			}
		}
	})
}

func TestBatchQueryStopsDetailFallbackOnClientCancel(t *testing.T) {
	var detailCalls atomic.Int32
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-a", "User": map[string]any{"Id": "user-a"}})
		case r.URL.Path == "/Items" || r.URL.Path == "/Users/user-a/Items":
			http.Error(w, "batch unsupported", http.StatusBadRequest)
		case strings.HasPrefix(r.URL.Path, "/Users/user-a/Items/"):
			if detailCalls.Add(1) == 1 {
				close(firstEntered)
				<-releaseFirst
			}
			id := strings.TrimPrefix(r.URL.Path, "/Users/user-a/Items/")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Type": "Movie", "Name": id})
		default:
			http.NotFound(w, r)
		}
	}))
	defer func() {
		select {
		case <-releaseFirst:
		default:
			close(releaseFirst)
		}
		upstream.Close()
	}()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		srvID := app.Upstream.Clients()[0].ID
		id1 := app.IDStore.GetOrCreateVirtualID("m-1", srvID)
		id2 := app.IDStore.GetOrCreateVirtualID("m-2", srvID)
		id3 := app.IDStore.GetOrCreateVirtualID("m-3", srvID)

		ctx, cancel := context.WithCancel(context.Background())
		req := httptest.NewRequest(http.MethodGet, "/Items?Ids="+id1+","+id2+","+id3, nil).WithContext(ctx)
		req.Header.Set("X-Emby-Token", token)
		rr := httptest.NewRecorder()

		done := make(chan struct{})
		go func() {
			defer close(done)
			handler.ServeHTTP(rr, req)
		}()

		<-firstEntered
		cancel()
		close(releaseFirst)
		<-done

		if calls := detailCalls.Load(); calls != 1 {
			t.Fatalf("expected detail fallback to stop after cancel, got %d detail calls", calls)
		}
	})
}

func TestBatchQueryDetailFallbackFailsWhenAllRequestsReturn400(t *testing.T) {
	var detailStatus atomic.Int32
	detailStatus.Store(http.StatusBadRequest)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "token-a", "User": map[string]any{"Id": "user-a"}})
		case r.URL.Path == "/Items" || r.URL.Path == "/Users/user-a/Items":
			http.Error(w, "batch unsupported", http.StatusBadRequest)
		case strings.HasPrefix(r.URL.Path, "/Users/user-a/Items/"):
			http.Error(w, "detail rejected", int(detailStatus.Load()))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		srvID := app.Upstream.Clients()[0].ID
		id1 := app.IDStore.GetOrCreateVirtualID("bad-1", srvID)
		id2 := app.IDStore.GetOrCreateVirtualID("bad-2", srvID)

		rr := doJSONRequest(t, handler, http.MethodGet, "/Items?Ids="+id1+","+id2, nil, token)
		if rr.Code != http.StatusBadGateway {
			t.Fatalf("all-400 detail fallback status = %d body=%s, want 502", rr.Code, rr.Body.String())
		}

		detailStatus.Store(http.StatusNotFound)
		rr = doJSONRequest(t, handler, http.MethodGet, "/Items?Ids="+id1+","+id2, nil, token)
		if rr.Code != http.StatusOK || itemTotal(t, rr.Body.Bytes()) != 0 {
			t.Fatalf("all-404 detail fallback status = %d body=%s, want 200 empty", rr.Code, rr.Body.String())
		}
	})
}
