package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type queryLimitTestCall struct {
	limit, start int
	season       string
}

type queryLimitTestTrace struct {
	mu    sync.Mutex
	calls map[string][]queryLimitTestCall
}

func (trace *queryLimitTestTrace) record(r *http.Request) queryLimitTestCall {
	query := r.URL.Query()
	limit, _ := parseQueryLimit(query)
	start, _ := strconv.Atoi(query.Get("StartIndex"))
	call := queryLimitTestCall{limit: limit, start: start, season: query.Get("SeasonId")}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	if trace.calls == nil {
		trace.calls = make(map[string][]queryLimitTestCall)
	}
	trace.calls[r.URL.Path] = append(trace.calls[r.URL.Path], call)
	return call
}

func (trace *queryLimitTestTrace) take(t *testing.T, path string, want ...queryLimitTestCall) {
	t.Helper()
	trace.mu.Lock()
	defer trace.mu.Unlock()
	if got := trace.calls[path]; !slices.Equal(got, want) {
		t.Fatalf("%s requests = %+v, want %+v", path, got, want)
	}
	delete(trace.calls, path)
}

func newQueryLimitTestServer(t *testing.T, handle http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Users/AuthenticateByName" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "test-token",
				"User":        map[string]any{"Id": "upstream-user"},
			})
			return
		}
		handle(w, r)
	}))
	t.Cleanup(server.Close)
	return server
}

func rejectQueryLimit(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ErrorCode": "invalid_request",
		"Message":   "The request is invalid.",
	})
}

func writeQueryLimitTestPage(w http.ResponseWriter, query url.Values, items []map[string]any) {
	page, total := filterStubPage(items, query)
	_ = json.NewEncoder(w).Encode(map[string]any{"Items": toAnySlice(page), "TotalRecordCount": total})
}

func queryLimitTestShow(suffix string, episodeCount int) (series, season map[string]any, episodes []map[string]any) {
	seriesID, seasonID := "series-"+suffix, "season-"+suffix
	series = map[string]any{
		"Id": seriesID, "Type": "Series", "Name": "The Series", "ProductionYear": 2024,
		"ProviderIds": map[string]any{"Tmdb": "418234"},
	}
	season = map[string]any{
		"Id": seasonID, "Type": "Season", "Name": "Season 1", "IndexNumber": 1,
		"SeriesId": seriesID, "ParentId": seriesID,
	}
	for n := 1; n <= episodeCount; n++ {
		id := fmt.Sprintf("episode-%s-%03d", suffix, n)
		episodes = append(episodes, map[string]any{
			"Id": id, "Type": "Episode", "Name": fmt.Sprintf("Episode %d", n),
			"SeriesId": seriesID, "SeasonId": seasonID, "ParentId": seasonID,
			"ParentIndexNumber": 1, "IndexNumber": n,
			"MediaSources": []any{task6HTTPSource("source-"+id, 72000000000)},
		})
	}
	return series, season, episodes
}

func newQueryLimitShowServer(t *testing.T, suffix string, cap, episodeCount int, trace *queryLimitTestTrace) (*httptest.Server, map[string]any) {
	t.Helper()
	series, season, episodes := queryLimitTestShow(suffix, episodeCount)
	server := newQueryLimitTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		switch r.URL.Path {
		case "/Shows/series-" + suffix + "/Seasons":
			if call := trace.record(r); call.limit > cap {
				rejectQueryLimit(w)
				return
			}
			writeQueryLimitTestPage(w, query, []map[string]any{season})
		case "/Shows/series-" + suffix + "/Episodes":
			call := trace.record(r)
			if call.limit > cap {
				rejectQueryLimit(w)
				return
			}
			if call.season != "" && call.season != season["Id"] {
				http.NotFound(w, r)
				return
			}
			writeQueryLimitTestPage(w, query, episodes)
		case "/Items", "/Users/upstream-user/Items":
			if call := trace.record(r); call.limit > cap {
				rejectQueryLimit(w)
				return
			}
			writeQueryLimitTestPage(w, query, []map[string]any{series})
		case "/Users/upstream-user/Items/series-" + suffix, "/Items/series-" + suffix:
			_ = json.NewEncoder(w).Encode(series)
		default:
			http.NotFound(w, r)
		}
	})
	return server, series
}

func TestUpstreamQueryLimitFallbackMergesSeasonAndEpisodeSources(t *testing.T) {
	var standardCalls, strictCalls queryLimitTestTrace
	standard, seriesA := newQueryLimitShowServer(t, "a", 5000, 1, &standardCalls)
	strict, seriesB := newQueryLimitShowServer(t, "b", 500, 1, &strictCalls)
	config := strings.Replace(phase1EDualPlaybackConfig(standard.URL, strict.URL), `name: "B"`, `name: "SNTP"`, 1)
	withTempAppConfig(t, config, func(app *App, handler http.Handler) {
		token := loginTokenAs(t, handler, "admin", "secret")
		candidateA := newMergeCandidate("server-a", seriesA, nil, true)
		candidateB := newMergeCandidate("server-b", seriesB, nil, true)
		seriesID, err := app.IDStore.RegisterMergeItem(candidateA, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := app.IDStore.AssociateMergePair(candidateA, candidateB, "", "", seriesID); err != nil {
			t.Fatal(err)
		}

		path := "/Shows/" + seriesID
		response := doJSONRequest(t, handler, http.MethodGet, path+"/Seasons", nil, token)
		seasons := asItems(task6HTTPJSON(t, response))
		if len(seasons) != 1 {
			t.Fatalf("got %d seasons, want one merged season", len(seasons))
		}
		seasonID := mergeWireItemID(seasons[0])
		season := app.IDStore.ResolveVirtualID(seasonID)
		if !testResolvedHasOriginalID(season, "server-a", "season-a") || !testResolvedHasOriginalID(season, "server-b", "season-b") {
			t.Fatalf("season %q lacks both upstream instances: %+v", seasonID, season)
		}
		standardCalls.take(t, "/Shows/series-a/Seasons", queryLimitTestCall{limit: 5000})
		strictCalls.take(t, "/Shows/series-b/Seasons", queryLimitTestCall{limit: 5000}, queryLimitTestCall{limit: 500})

		response = doJSONRequest(t, handler, http.MethodGet, path+"/Episodes?SeasonId="+seasonID+"&Fields=MediaSources", nil, token)
		episodes := asItems(task6HTTPJSON(t, response))
		if len(episodes) != 1 {
			t.Fatalf("got %d episodes, want one merged episode", len(episodes))
		}
		var names []string
		for _, source := range asItems(episodes[0]["MediaSources"]) {
			name, _ := source["Name"].(string)
			names = append(names, name)
		}
		for _, label := range []string{"[A]", "[SNTP]"} {
			if !slices.ContainsFunc(names, func(name string) bool { return strings.Contains(name, label) }) {
				t.Fatalf("episode sources %q missing %s", names, label)
			}
		}
		standardCalls.take(t, "/Shows/series-a/Episodes", queryLimitTestCall{limit: 5000, season: "season-a"})
		strictCalls.take(t, "/Shows/series-b/Episodes", queryLimitTestCall{limit: 500, season: "season-b"})

		response = doJSONRequest(t, handler, http.MethodGet, path+"/Seasons", nil, token)
		task6HTTPJSON(t, response)
		standardCalls.take(t, "/Shows/series-a/Seasons", queryLimitTestCall{limit: 5000})
		strictCalls.take(t, "/Shows/series-b/Seasons", queryLimitTestCall{limit: 500})
	})
}

func TestUpstreamQueryLimitFallbackPaginatesEpisodesAndSeasonCount(t *testing.T) {
	const episodeCount = 520
	var trace queryLimitTestTrace
	upstream, _ := newQueryLimitShowServer(t, "strict", 500, episodeCount, &trace)
	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		client := app.Upstream.GetClient(0)
		seriesID := app.IDStore.GetOrCreateVirtualID("series-strict", client.ID)
		path := "/Shows/" + seriesID
		response := doJSONRequest(t, handler, http.MethodGet, path+"/Seasons", nil, token)
		seasons := asItems(task6HTTPJSON(t, response))
		if len(seasons) != 1 {
			t.Fatalf("got %d seasons, want one", len(seasons))
		}
		seasonID := mergeWireItemID(seasons[0])
		data := itemUserData(t, response.Body.Bytes(), seasonID)
		if count, ok := numericInt(data["UnplayedItemCount"]); !ok || count != episodeCount {
			t.Fatalf("unplayed count = %v, want %d", data["UnplayedItemCount"], episodeCount)
		}
		trace.take(t, "/Shows/series-strict/Seasons", queryLimitTestCall{limit: 5000}, queryLimitTestCall{limit: 500})
		trace.take(t, "/Shows/series-strict/Episodes", queryLimitTestCall{limit: 500}, queryLimitTestCall{limit: 500, start: 500})

		response = doJSONRequest(t, handler, http.MethodGet, path+"/Episodes?SeasonId="+seasonID+"&Fields=MediaSources", nil, token)
		if items := asItems(task6HTTPJSON(t, response)); len(items) != episodeCount {
			t.Fatalf("got %d episodes, want %d", len(items), episodeCount)
		}
		trace.take(t, "/Shows/series-strict/Episodes",
			queryLimitTestCall{limit: 500, season: "season-strict"},
			queryLimitTestCall{limit: 500, start: 500, season: "season-strict"})
	})
}

func TestSeasonUnplayedCountSkipsIncompleteLimitFallback(t *testing.T) {
	const episodePath = "/Shows/series-incomplete/Episodes"
	for _, tc := range []struct {
		name         string
		limit        int
		ignorePaging bool
		pages        int
	}{
		{name: "omitted total at page limit", limit: 100, pages: maxCandidateFallbackPages},
		{name: "zero total on duplicate page", limit: 500, ignorePaging: true, pages: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, season, episodes := queryLimitTestShow("incomplete", 1100)
			season["UserData"] = map[string]any{"UnplayedItemCount": 99}
			var trace queryLimitTestTrace
			upstream := newQueryLimitTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				switch r.URL.Path {
				case "/Shows/series-incomplete/Seasons":
					writeQueryLimitTestPage(w, query, []map[string]any{season})
				case episodePath:
					if call := trace.record(r); call.limit > tc.limit {
						rejectQueryLimit(w)
						return
					}
					if tc.ignorePaging {
						query.Set("StartIndex", "0")
					}
					page, _ := filterStubPage(episodes, query)
					payload := map[string]any{"Items": toAnySlice(page)}
					if tc.ignorePaging {
						payload["TotalRecordCount"] = 0
					}
					_ = json.NewEncoder(w).Encode(payload)
				default:
					http.NotFound(w, r)
				}
			})
			withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
				token := createRegularUser(t, handler)
				client := app.Upstream.GetClient(0)
				seriesID := app.IDStore.GetOrCreateVirtualID("series-incomplete", client.ID)
				rr := doJSONRequest(t, handler, http.MethodGet, "/Shows/"+seriesID+"/Seasons", nil, token)
				seasons := asItems(task6HTTPJSON(t, rr))
				if len(seasons) != 1 {
					t.Fatalf("got %d seasons, want one", len(seasons))
				}
				data := itemUserData(t, rr.Body.Bytes(), mergeWireItemID(seasons[0]))
				if count, exists := data["UnplayedItemCount"]; exists {
					t.Fatalf("incomplete episode scan overlaid count %v", count)
				}
				want := []queryLimitTestCall{{limit: 5000}}
				if tc.limit < 500 {
					want = append(want, queryLimitTestCall{limit: 500})
				}
				for page := 0; page < tc.pages; page++ {
					want = append(want, queryLimitTestCall{limit: tc.limit, start: page * tc.limit})
				}
				trace.take(t, episodePath, want...)
			})
		})
	}
}

func TestUpstreamQueryLimitFallbackUserItemsAndContainer(t *testing.T) {
	const itemCount = 520
	movies := make([]map[string]any, 0, itemCount)
	for n := 0; n < itemCount; n++ {
		id := fmt.Sprintf("movie-%03d", n)
		movie := filterStubItem(id, id, "library", 2024, nil)
		movie["MediaSources"] = []any{task6HTTPSource("source-"+id, 72000000000)}
		movies = append(movies, movie)
	}
	const userPath = "/Users/upstream-user/Items"
	var trace queryLimitTestTrace
	upstream := newQueryLimitTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != userPath && r.URL.Path != "/Items" {
			http.NotFound(w, r)
			return
		}
		if call := trace.record(r); call.limit > 500 {
			rejectQueryLimit(w)
			return
		}
		writeQueryLimitTestPage(w, r.URL.Query(), movies)
	})
	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		client := app.Upstream.GetClient(0)
		proxyUser := app.Auth.ValidateToken(token)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: proxyUser}
		path := "/Users/" + proxyUser.UserID + "/Items"
		libID := app.IDStore.GetOrCreateVirtualID("library", client.ID)
		movieID := app.IDStore.GetOrCreateVirtualID("movie-519", client.ID)

		response := doJSONRequest(t, handler, http.MethodGet, path+"?ParentId="+libID+"&Filters=IsUnplayed", nil, token)
		if items := asItems(task6HTTPJSON(t, response)); len(items) != itemCount || itemTotal(t, response.Body.Bytes()) != itemCount {
			t.Fatalf("parent-scoped unplayed results = %d, want %d", len(items), itemCount)
		}
		trace.take(t, userPath, queryLimitTestCall{limit: localFilterScanLimit}, queryLimitTestCall{limit: 500}, queryLimitTestCall{limit: 500, start: 500})

		client.resetQueryLimitCapability()
		response = doJSONRequest(t, handler, http.MethodGet, path+"?SortBy=SortName&Limit=2", nil, token)
		if items := asItems(task6HTTPJSON(t, response)); len(items) != 2 {
			t.Fatalf("root sorted results = %d, want two", len(items))
		}
		trace.take(t, userPath, queryLimitTestCall{limit: 5000}, queryLimitTestCall{limit: 500})

		client.resetQueryLimitCapability()
		response = doJSONRequest(t, handler, http.MethodGet, "/Items?PersonIds=actor-1&Limit=1", nil, token)
		if items := asItems(task6HTTPJSON(t, response)); len(items) != 1 {
			t.Fatalf("person-scoped results = %d, want one", len(items))
		}
		trace.take(t, "/Items", queryLimitTestCall{limit: 5000}, queryLimitTestCall{limit: 500})

		client.resetQueryLimitCapability()
		response = doJSONRequest(t, handler, http.MethodGet, "/Items?Ids="+movieID, nil, token)
		if items := asItems(task6HTTPJSON(t, response)); len(items) != 1 || items[0]["Name"] != "movie-519" {
			t.Fatalf("batch result = %+v, want movie-519", items)
		}
		trace.take(t, "/Items", queryLimitTestCall{limit: 500})
		trace.take(t, userPath)
		if client.usesDetailOnlyBatchIDs() {
			t.Fatal("direct batch request set detail-only capability")
		}

		if err := app.WatchStore.SetFavorite(proxyUser.UserID, movieID, true); err != nil {
			t.Fatalf("seed favorite: %v", err)
		}
		favoritesPath := path + "?Filters=IsFavorite"
		response = doJSONRequest(t, handler, http.MethodGet, favoritesPath, nil, token)
		if items := asItems(task6HTTPJSON(t, response)); len(items) != 1 || items[0]["Name"] != "movie-519" {
			t.Fatalf("favorite result = %+v, want movie-519", items)
		}
		trace.take(t, "/Items", queryLimitTestCall{limit: maxBatchIDCount}, queryLimitTestCall{limit: 500})
		trace.take(t, userPath, queryLimitTestCall{limit: maxBatchIDCount})
		if cap, _ := client.queryLimitCapability(); cap != 500 || client.usesDetailOnlyBatchIDs() {
			t.Fatalf("favorite batch capabilities: limit=%d, detailOnly=%t", cap, client.usesDetailOnlyBatchIDs())
		}
		response = doJSONRequest(t, handler, http.MethodGet, favoritesPath, nil, token)
		if items := asItems(task6HTTPJSON(t, response)); len(items) != 1 || items[0]["Name"] != "movie-519" {
			t.Fatalf("cached limit favorite result = %+v, want movie-519", items)
		}
		trace.take(t, "/Items", queryLimitTestCall{limit: 500})
		trace.take(t, userPath)

		client.resetQueryLimitCapability()
		parent := &routeResolution{Client: client, ServerID: client.ID, OriginalID: "library"}
		query := url.Values{"ParentId": {"library"}, "Ids": {"movie-519"}}
		found, _, exact200, firstPageStale, err := app.fetchContainerFallbackItemsWithStatus(
			context.Background(), reqCtx, parent, query, nil, map[string]bool{"movie-519": true})
		if err != nil || !exact200 || firstPageStale || len(found) != 1 || mergeWireItemID(found[0]) != "movie-519" {
			t.Fatalf("container scan got %d matches, exact=%t, stale=%t, error=%v", len(found), exact200, firstPageStale, err)
		}
		trace.take(t, userPath, queryLimitTestCall{limit: localFilterScanLimit}, queryLimitTestCall{limit: 500}, queryLimitTestCall{limit: 500, start: 500})
	})
}

func TestUpstreamQueryLimitFallbackBatchProbesShareBudgetAndValidateIDs(t *testing.T) {
	const userPath = "/Users/upstream-user/Items"
	var trace queryLimitTestTrace
	upstream := newQueryLimitTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == userPath+"/dead" {
			trace.record(r)
			rejectQueryLimit(w)
			return
		}
		if r.URL.Path != "/Items" && r.URL.Path != userPath {
			http.NotFound(w, r)
			return
		}
		call := trace.record(r)
		id := r.URL.Query().Get("Ids")
		if call.limit > 500 || id == "dead" {
			rejectQueryLimit(w)
			return
		}
		if id == "fatal" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if r.URL.Path == "/Items" {
			id = "unrelated"
		}
		writeQueryLimitTestPage(w, nil, []map[string]any{{"Id": id}})
	})
	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}
		client := app.Upstream.GetClient(0)
		for _, tc := range []struct {
			id            string
			used          int
			wantStatus    int
			wantBudgetErr bool
			rootLimits    []queryLimitTestCall
			userLimits    []queryLimitTestCall
		}{
			{id: "valid", rootLimits: []queryLimitTestCall{{limit: 5000}, {limit: 500}}, userLimits: []queryLimitTestCall{{limit: 5000}, {limit: 500}}},
			{id: "dead", wantStatus: http.StatusBadRequest, rootLimits: []queryLimitTestCall{{limit: 5000}, {limit: 500}, {limit: 100}}, userLimits: []queryLimitTestCall{{limit: 5000}, {limit: 500}, {limit: 100}}},
			{id: "fatal", wantStatus: http.StatusInternalServerError, rootLimits: []queryLimitTestCall{{limit: 5000}, {limit: 500}}, userLimits: []queryLimitTestCall{{limit: 5000}}},
			{id: "out-of-budget", used: maxBatchItemRequests - 2, wantBudgetErr: true, rootLimits: []queryLimitTestCall{{limit: 5000}}, userLimits: []queryLimitTestCall{{limit: 5000}}},
		} {
			t.Run(tc.id, func(t *testing.T) {
				client.resetQueryLimitCapability()
				query := url.Values{"Ids": {tc.id}, "limit": {"5000"}}
				budget := &batchItemBudget{requests: tc.used}
				payload, _, exact200, detail, err := app.requestBatchItemsModeStatus(context.Background(), reqCtx, client, query, budget, false)
				capLimit, _ := client.queryLimitCapability()
				switch {
				case tc.wantBudgetErr:
					if !errors.Is(err, errBatchItemBudgetExhausted) {
						t.Fatalf("batch error = %v, want budget exhaustion", err)
					}
				case tc.wantStatus != 0:
					if !upstreamStatusIs(err, tc.wantStatus) {
						t.Fatalf("batch error = %v, want status %d", err, tc.wantStatus)
					}
				default:
					items := asItems(payload)
					if err != nil || len(items) != 1 || mergeWireItemID(items[0]) != tc.id || !exact200 || detail || capLimit != 500 {
						t.Fatalf("batch returned items=%+v exact=%t detail=%t cap=%d err=%v", items, exact200, detail, capLimit, err)
					}
				}
				trace.take(t, "/Items", tc.rootLimits...)
				trace.take(t, userPath, tc.userLimits...)
				if tc.id == "dead" {
					trace.take(t, userPath+"/dead", queryLimitTestCall{})
				}
				if (tc.wantBudgetErr || tc.wantStatus != 0) && capLimit != 0 {
					t.Fatalf("failed batch cached cap %d", capLimit)
				}
				if client.usesDetailOnlyBatchIDs() || query.Get("limit") != "5000" || query.Has("Limit") {
					t.Fatalf("failed or ignored probe marked detail-only or mutated query %v", query)
				}
			})
		}
	})
}

func TestUpstreamQueryLimitFallbackBatchProbeEndpointResponses(t *testing.T) {
	const userPath = "/Users/upstream-user/Items"
	for _, tc := range []struct {
		name   string
		detail bool
	}{
		{name: "two foreign payloads", detail: true},
		{name: "root method not allowed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var trace queryLimitTestTrace
			upstream := newQueryLimitTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/Items", userPath:
					if call := trace.record(r); call.limit > 500 {
						rejectQueryLimit(w)
						return
					}
					id := "wanted"
					if tc.detail {
						id = "unrelated"
					} else if r.URL.Path == "/Items" {
						w.WriteHeader(http.StatusMethodNotAllowed)
						return
					}
					writeQueryLimitTestPage(w, nil, []map[string]any{{"Id": id}})
				case userPath + "/wanted":
					trace.record(r)
					_ = json.NewEncoder(w).Encode(map[string]any{"Id": "wanted"})
				default:
					http.NotFound(w, r)
				}
			})
			withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
				token := createRegularUser(t, handler)
				reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}
				client := app.Upstream.GetClient(0)
				query := url.Values{"Ids": {"wanted"}, "Limit": {"5000"}}
				payload, _, exact, detail, err := app.requestBatchItemsModeStatus(context.Background(), reqCtx, client, query, &batchItemBudget{}, false)
				items := asItems(payload)
				if err != nil || detail != tc.detail || exact != !tc.detail || len(items) != 1 || mergeWireItemID(items[0]) != "wanted" {
					t.Fatalf("batch returned items=%v exact=%t detail=%t err=%v", items, exact, detail, err)
				}
				wantCap := 500
				if tc.detail {
					wantCap = 0
					trace.take(t, userPath+"/wanted", queryLimitTestCall{})
				} else {
					trace.take(t, userPath+"/wanted")
				}
				if capLimit, _ := client.queryLimitCapability(); capLimit != wantCap || client.usesDetailOnlyBatchIDs() != tc.detail {
					t.Fatalf("batch capabilities: limit=%d, detailOnly=%t", capLimit, client.usesDetailOnlyBatchIDs())
				}
				trace.take(t, "/Items", queryLimitTestCall{limit: 5000}, queryLimitTestCall{limit: 500})
				trace.take(t, userPath, queryLimitTestCall{limit: 5000}, queryLimitTestCall{limit: 500})
			})
		})
	}
}

func TestUpstreamQueryLimitFallbackRecoversColdBatchChunks(t *testing.T) {
	const itemCount = 1050
	const upstreamCap = 500
	const userPath = "/Users/upstream-user/Items"
	ids := make([]string, itemCount)
	items := make([]map[string]any, itemCount)
	for i := range ids {
		id := strconv.Itoa(10001 + i)
		ids[i] = id
		items[i] = filterStubItem(id, id, "library", 2024, nil)
	}
	type batchCall struct {
		path       string
		limit, ids int
	}
	var mu sync.Mutex
	var calls []batchCall
	upstream := newQueryLimitTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Items" && r.URL.Path != userPath {
			http.NotFound(w, r)
			return
		}
		query := r.URL.Query()
		limit, _ := parseQueryLimit(query)
		mu.Lock()
		calls = append(calls, batchCall{path: r.URL.Path, limit: limit, ids: len(splitQueryList(query.Get("Ids")))})
		mu.Unlock()
		if limit > upstreamCap {
			rejectQueryLimit(w)
			return
		}
		writeQueryLimitTestPage(w, query, items)
	})
	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		proxyUser := app.Auth.ValidateToken(token)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: proxyUser}
		client := app.Upstream.GetClient(0)
		libraryID := app.IDStore.GetOrCreateVirtualID("library", client.ID)
		for _, id := range ids {
			virtualID := app.IDStore.GetOrCreateVirtualID(id, client.ID)
			if err := app.WatchStore.SetFavorite(proxyUser.UserID, virtualID, true); err != nil {
				t.Fatalf("seed favorite %s: %v", id, err)
			}
		}
		filtersPath := "/Users/" + proxyUser.UserID + "/Items?Filters=IsFavorite"
		for _, tc := range []struct{ name, path string }{
			{name: "managed batch"},
			{name: "parent exact filter", path: filtersPath + "&ParentId=" + libraryID},
			{name: "root exact filter", path: filtersPath},
		} {
			t.Run(tc.name, func(t *testing.T) {
				client.resetQueryLimitCapability()
				var payload any
				if tc.path == "" {
					query := url.Values{"ItemIds": {strings.Join(ids, ",")}, "Limit": {strconv.Itoa(maxBatchIDCount)}}
					var err error
					payload, _, err = app.requestChunkedBatchItems(context.Background(), reqCtx, client, query, &batchItemBudget{})
					if err != nil {
						t.Fatal(err)
					}
				} else {
					response := doJSONRequest(t, handler, http.MethodGet, tc.path, nil, token)
					payload = task6HTTPJSON(t, response)
				}
				got := asItems(payload)
				if len(got) != itemCount {
					t.Fatalf("got %d items, want %d", len(got), itemCount)
				}
				names := make(map[string]bool, len(got))
				for _, item := range got {
					names[itemText(item, "Name")] = true
				}
				for _, id := range ids {
					if !names[id] {
						t.Fatalf("missing item %s", id)
					}
				}
				if capLimit, _ := client.queryLimitCapability(); capLimit != upstreamCap {
					t.Fatalf("cap = %d, want %d", capLimit, upstreamCap)
				}
				// A five-byte ID plus its escaped comma consumes eight bytes.
				const coldChunkSize = (maxBatchIDsQueryBytes + 3) / 8
				want := []batchCall{
					{path: "/Items", limit: maxBatchIDCount, ids: coldChunkSize},
					{path: userPath, limit: maxBatchIDCount, ids: coldChunkSize},
					{path: "/Items", limit: upstreamCap, ids: coldChunkSize},
					{path: "/Items", limit: upstreamCap, ids: upstreamCap},
					{path: "/Items", limit: upstreamCap, ids: itemCount - 2*upstreamCap},
				}
				mu.Lock()
				defer mu.Unlock()
				if !slices.Equal(calls, want) {
					t.Fatalf("batch requests = %+v, want %+v", calls, want)
				}
				calls = nil
			})
		}
	})
}

func TestUpstreamCandidateCollectionKeepsPagingAfterLimitDrops(t *testing.T) {
	const path = "/Shows/series/Episodes"
	const failedPagePath = "/Shows/second-series/Episodes"
	const itemCount = 720
	var trace queryLimitTestTrace
	items := make([]map[string]any, itemCount)
	for i := range items {
		items[i] = map[string]any{"Id": strconv.Itoa(i)}
	}
	upstream := newQueryLimitTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path && r.URL.Path != failedPagePath {
			http.NotFound(w, r)
			return
		}
		call := trace.record(r)
		if r.URL.Path == failedPagePath && call.start > 0 {
			http.NotFound(w, r)
			return
		}
		if call.limit > 500 || (call.start > 0 && call.limit > 100) {
			rejectQueryLimit(w)
			return
		}
		writeQueryLimitTestPage(w, r.URL.Query(), items)
	})
	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}
		client := app.Upstream.GetClient(0)
		params := url.Values{"StartIndex": {"0"}, "Limit": {"5000"}}
		payload, status, exact, stale, err := app.requestUpstreamCandidateCollection(
			context.Background(), reqCtx, client, path, params, mergedItemsScanLimit, validShowsCollection)
		if count := len(asItems(payload)); err != nil || status != http.StatusOK || !exact || stale || count != itemCount {
			t.Fatalf("collection returned %d items, status=%d exact=%t stale=%t err=%v", count, status, exact, stale, err)
		}
		trace.take(t, path,
			queryLimitTestCall{limit: 5000}, queryLimitTestCall{limit: 500},
			queryLimitTestCall{limit: 500, start: 500}, queryLimitTestCall{limit: 100, start: 500},
			queryLimitTestCall{limit: 100, start: 600}, queryLimitTestCall{limit: 100, start: 700})

		client.resetQueryLimitCapability()
		_, status, exact, stale, err = app.requestUpstreamCandidateCollection(
			context.Background(), reqCtx, client, failedPagePath, params, mergedItemsScanLimit, validShowsCollection)
		if !upstreamStatusIs(err, http.StatusNotFound) || status != http.StatusNotFound || exact || stale {
			t.Fatalf("later-page failure returned status=%d exact=%t stale=%t err=%v", status, exact, stale, err)
		}
		trace.take(t, failedPagePath, queryLimitTestCall{limit: 5000}, queryLimitTestCall{limit: 500}, queryLimitTestCall{limit: 500, start: 500})
	})
}

func TestUpstreamCandidateCollectionKeepsPagingWithZeroTotal(t *testing.T) {
	const path = "/Shows/series/Episodes"
	const itemCount = 520
	var trace queryLimitTestTrace
	_, _, items := queryLimitTestShow("zero-total", itemCount)
	upstream := newQueryLimitTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			http.NotFound(w, r)
			return
		}
		if call := trace.record(r); call.limit > 500 {
			rejectQueryLimit(w)
			return
		}
		query := r.URL.Query()
		if query.Get("EnableTotalRecordCount") != "false" {
			t.Error("request did not preserve EnableTotalRecordCount=false")
		}
		page, _ := filterStubPage(items, query)
		_ = json.NewEncoder(w).Encode(map[string]any{"Items": toAnySlice(page), "TotalRecordCount": 0})
	})
	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}
		client := app.Upstream.GetClient(0)
		for _, requested := range []int{5000, 510} {
			t.Run(strconv.Itoa(requested), func(t *testing.T) {
				client.resetQueryLimitCapability()
				params := url.Values{"Limit": {strconv.Itoa(requested)}, "EnableTotalRecordCount": {"false"}}
				payload, status, exact, stale, err := app.requestUpstreamCandidateCollection(
					context.Background(), reqCtx, client, path, params, mergedItemsScanLimit, validShowsCollection)
				if count := len(asItems(payload)); err != nil || status != http.StatusOK || !exact || stale || count != min(requested, itemCount) {
					t.Fatalf("collection got %d items, status=%d exact=%t stale=%t err=%v", count, status, exact, stale, err)
				}
				if total, ok := numericInt(payload.(map[string]any)["TotalRecordCount"]); !ok || total != 0 {
					t.Fatalf("total = %d (present=%t), want zero", total, ok)
				}
				trace.take(t, path, queryLimitTestCall{limit: requested}, queryLimitTestCall{limit: 500},
					queryLimitTestCall{limit: min(500, requested-500), start: 500})
			})
		}
	})
}

func TestUpstreamQueryLimitFallbackPreservesStaleSeriesReplacement(t *testing.T) {
	const deadPath = "/Shows/89012/Seasons"
	const liveID = "89000000-1111-2222-3333-444444444444"
	const livePath = "/Shows/" + liveID + "/Seasons"
	var trace queryLimitTestTrace
	upstream := newQueryLimitTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case deadPath:
			trace.record(r)
			rejectQueryLimit(w)
		case livePath:
			trace.record(r)
			writeQueryLimitTestPage(w, r.URL.Query(), []map[string]any{
				{"Id": "season-live", "Type": "Season", "SeriesId": liveID, "IndexNumber": 1},
			})
		default:
			http.NotFound(w, r)
		}
	})
	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginTokenAs(t, handler, "admin", "secret")
		client := app.Upstream.GetClient(0)
		seriesID := testSeedSeriesGroupDeadFirst(t, app, client.ID, "89012", liveID, "890012")
		response := doJSONRequest(t, handler, http.MethodGet, "/Shows/"+seriesID+"/Seasons", nil, token)
		if items := asItems(task6HTTPJSON(t, response)); len(items) != 1 {
			t.Fatalf("got %d seasons, want the live sibling's season", len(items))
		}
		trace.take(t, deadPath, queryLimitTestCall{limit: 5000}, queryLimitTestCall{limit: 500}, queryLimitTestCall{limit: 100})
		trace.take(t, livePath, queryLimitTestCall{limit: 5000})
		if cap, _ := client.queryLimitCapability(); cap != 0 {
			t.Fatalf("failed probes cached limit %d", cap)
		}
		resolved := app.IDStore.ResolveVirtualID(seriesID)
		if !testResolvedHasOriginalID(resolved, client.ID, liveID) || testResolvedHasOriginalID(resolved, client.ID, "89012") {
			t.Fatalf("stale series was not replaced: %+v", resolved)
		}
	})
}

func TestUpstreamQueryLimitFallbackRejectsNon400(t *testing.T) {
	var trace queryLimitTestTrace
	upstream := newQueryLimitTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		const prefix = "/Items/check-"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.NotFound(w, r)
			return
		}
		trace.record(r)
		status, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, prefix))
		w.WriteHeader(status)
	})
	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		reqCtx := &RequestContext{ProxyToken: token, ProxyUser: app.Auth.ValidateToken(token)}
		client := app.Upstream.GetClient(0)
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError} {
			path := fmt.Sprintf("/Items/check-%d", status)
			_, gotStatus, limit, err := app.requestUpstreamJSONWithLimitFallback(
				context.Background(), reqCtx, client, http.MethodGet, path, url.Values{"LIMIT": {"5000"}}, nil)
			if !upstreamStatusIs(err, status) || gotStatus != status || limit != 5000 {
				t.Fatalf("status=%d limit=%d error=%v, want original status %d and limit 5000", gotStatus, limit, err, status)
			}
			// Existing auth recovery may resend at the original limit.
			trace.mu.Lock()
			calls := slices.Clone(trace.calls[path])
			trace.mu.Unlock()
			if len(calls) == 0 || slices.ContainsFunc(calls, func(call queryLimitTestCall) bool { return call.limit != 5000 }) {
				t.Fatalf("HTTP %d limits = %+v, want original limit only", status, calls)
			}
			if cap, _ := client.queryLimitCapability(); cap != 0 {
				t.Fatalf("HTTP %d cached limit %d", status, cap)
			}
		}
	})
}

func TestUpstreamQueryLimitFallbackStopsAfterGrantRevoked(t *testing.T) {
	const userPath = "/Users/upstream-user/Items"
	for _, tc := range []struct {
		name    string
		probeOK bool
		batch   bool
	}{
		{name: "rejected JSON probe"},
		{name: "successful JSON probe", probeOK: true},
		{name: "successful batch probe", probeOK: true, batch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var trace queryLimitTestTrace
			revoke := make(chan func(), 1)
			upstream := newQueryLimitTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/Items" && r.URL.Path != userPath {
					http.NotFound(w, r)
					return
				}
				if call := trace.record(r); call.limit == 500 {
					select {
					case apply := <-revoke:
						apply()
					default:
						t.Error("unexpected second request at limit 500")
					}
					if tc.probeOK {
						writeQueryLimitTestPage(w, nil, []map[string]any{{"Id": "wanted"}})
						return
					}
				}
				rejectQueryLimit(w)
			})
			withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
				token := createRegularUser(t, handler)
				proxyUser := app.Auth.ValidateToken(token)
				reqCtx := &RequestContext{ProxyToken: token, ProxyUser: proxyUser}
				client := app.Upstream.GetClient(0)
				revoke <- func() {
					grants := []string{}
					if err := app.UserStore.Update(proxyUser.UserID, nil, nil, nil, &grants); err != nil {
						t.Error(err)
					}
				}
				params := url.Values{"lImIt": {"5000"}, "StartIndex": {"0"}, "Ids": {"wanted"}}
				wantParams := params.Encode()
				var err error
				if tc.batch {
					_, _, _, _, err = app.requestBatchItemsModeStatus(context.Background(), reqCtx, client, params, &batchItemBudget{}, false)
					trace.take(t, userPath, queryLimitTestCall{limit: 5000})
				} else {
					_, _, _, err = app.requestUpstreamJSONWithLimitFallback(context.Background(), reqCtx, client, http.MethodGet, "/Items", params, nil)
					trace.take(t, userPath)
				}
				if !errors.Is(err, errMediaAccessDenied) {
					t.Fatalf("got %v, want errMediaAccessDenied", err)
				}
				trace.take(t, "/Items", queryLimitTestCall{limit: 5000}, queryLimitTestCall{limit: 500})
				if cap, _ := client.queryLimitCapability(); cap != 0 || params.Encode() != wantParams {
					t.Fatalf("revoked retry changed cap=%d or query=%v", cap, params)
				}
			})
		})
	}
}

func TestUpstreamQueryLimitCapabilityTTLAndReconnect(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	clocked := &UpstreamClient{nowFn: func() time.Time { return now }}
	_, gen := clocked.queryLimitCapability()
	clocked.setQueryLimitCapIfGen(500, gen)
	now = now.Add(time.Minute)
	clocked.setQueryLimitCapIfGen(100, gen)
	clocked.setQueryLimitCapIfGen(500, gen)
	if cap, _ := clocked.queryLimitCapability(); cap != 100 {
		t.Fatalf("active cap = %d, want lower cap 100", cap)
	}
	now = now.Add(maxQueryLimitTTL - time.Second)
	clocked.setQueryLimitCapIfGen(100, gen)
	now = now.Add(time.Second)
	if cap, _ := clocked.queryLimitCapability(); cap != 100 {
		t.Fatalf("equal discovery did not refresh TTL, cap=%d", cap)
	}
	now = now.Add(maxQueryLimitTTL - time.Second)
	if cap, gotGen := clocked.queryLimitCapability(); cap != 0 || gotGen != gen {
		t.Fatalf("expired capability = (%d, %d), want (0, %d)", cap, gotGen, gen)
	}
	clocked.setQueryLimitCapIfGen(500, gen)
	if cap, _ := clocked.queryLimitCapability(); cap != 500 {
		t.Fatalf("new cap after expiry = %d, want 500", cap)
	}

	upstream := newQueryLimitTestServer(t, http.NotFound)
	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, _ http.Handler) {
		client := app.Upstream.GetClient(0)
		for _, reconnect := range []func() *UpstreamClient{
			func() *UpstreamClient { return app.Upstream.Reconnect(0) },
			func() *UpstreamClient { return app.Upstream.ReconnectByID(client.ID) },
		} {
			_, before := client.queryLimitCapability()
			client.setQueryLimitCapIfGen(500, before)
			if reconnect() == nil {
				t.Fatal("reconnect returned nil")
			}
			client.setQueryLimitCapIfGen(100, before)
			if cap, after := client.queryLimitCapability(); cap != 0 || after != before+1 {
				t.Fatalf("cap after reconnect and an old probe = (%d, %d), want (0, %d)", cap, after, before+1)
			}
		}
	})
}
