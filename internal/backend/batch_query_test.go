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
					if tc.name == "details" {
						budget.requests = maxBatchItemRequests - 3
					}
					client := app.Upstream.GetClient(0)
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
