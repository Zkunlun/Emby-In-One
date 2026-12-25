package backend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// exactLookupStub serves a catalog where items past the 5000-item scan limit
// are only reachable when requested explicitly via Ids=.
type exactLookupStub struct {
	server *httptest.Server

	mu       sync.Mutex
	requests []url.Values
	paths    []string
}

func newExactLookupStub(t *testing.T, itemsByID map[string]map[string]any, firstPage []map[string]any) *exactLookupStub {
	t.Helper()
	stub := &exactLookupStub{}
	stub.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-a",
				"User":        map[string]any{"Id": "user-a"},
			})
		case r.Method == http.MethodGet && (r.URL.Path == "/Users/user-a/Items" || r.URL.Path == "/Items"):
			q := r.URL.Query()
			stub.mu.Lock()
			stub.requests = append(stub.requests, cloneValues(q))
			stub.paths = append(stub.paths, r.URL.Path)
			stub.mu.Unlock()

			parentID := q.Get("ParentId")
			includeTypes := splitQueryList(q.Get("IncludeItemTypes"))
			filters := strings.ToLower(q.Get("Filters"))
			var matched []map[string]any

			if idsRaw := strings.TrimSpace(q.Get("Ids")); idsRaw != "" {
				for _, id := range splitQueryList(idsRaw) {
					item, ok := itemsByID[id]
					if !ok {
						continue
					}
					if parentID != "" && itemText(item, "ParentId") != parentID {
						continue
					}
					if len(includeTypes) > 0 && !containsFilter(includeTypes, itemText(item, "Type")) {
						continue
					}
					matched = append(matched, item)
				}
			} else {
				for _, item := range firstPage {
					if parentID != "" && itemText(item, "ParentId") != parentID {
						continue
					}
					if len(includeTypes) > 0 && !containsFilter(includeTypes, itemText(item, "Type")) {
						continue
					}
					if strings.Contains(filters, "isfavorite") {
						ud, _ := item["UserData"].(map[string]any)
						if fav, _ := ud["IsFavorite"].(bool); !fav {
							continue
						}
					}
					matched = append(matched, item)
				}
			}

			total := len(matched)
			start := 0
			if v, err := strconv.Atoi(q.Get("StartIndex")); err == nil && v > 0 {
				start = v
			}
			if start > len(matched) {
				start = len(matched)
			}
			matched = matched[start:]
			if v, err := strconv.Atoi(q.Get("Limit")); err == nil && v >= 0 && v < len(matched) {
				matched = matched[:v]
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            toAnySlice(matched),
				"TotalRecordCount": total,
				"StartIndex":       start,
			})
		case strings.Contains(r.URL.Path, "/FavoriteItems/"), strings.Contains(r.URL.Path, "/UserData"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(stub.server.Close)
	return stub
}

func (s *exactLookupStub) requestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func (s *exactLookupStub) lastRequest(t *testing.T) url.Values {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.requests) == 0 {
		t.Fatal("upstream received no items request")
	}
	return s.requests[len(s.requests)-1]
}

func makeTypedFilterItem(id, name, itemType, parentID string, year int, userData map[string]any) map[string]any {
	item := filterStubItem(id, name, parentID, year, userData)
	item["Type"] = itemType
	return item
}

func TestUserItemsExactLookupBeyondScanLimit(t *testing.T) {
	itemsByID := map[string]map[string]any{
		"fav-late":       makeTypedFilterItem("fav-late", "Late Favorite Movie", "Movie", "lib-1", 2024, filterStubUserData(false, false, 0)),
		"fav-late-other": makeTypedFilterItem("fav-late-other", "Late Other Library Movie", "Movie", "lib-2", 2022, filterStubUserData(false, false, 0)),
		"played-late":    makeTypedFilterItem("played-late", "Late Played Movie", "Movie", "lib-1", 2021, filterStubUserData(false, false, 0)),
		"resume-late":    makeTypedFilterItem("resume-late", "Late Resumable Movie", "Movie", "lib-1", 2023, filterStubUserData(false, false, 0)),
		"fav-series":     makeTypedFilterItem("fav-series", "Late Favorite Series", "Series", "lib-1", 2020, filterStubUserData(false, false, 0)),
		"admin-fav":      makeTypedFilterItem("admin-fav", "Admin Favorite", "Movie", "lib-1", 2019, filterStubUserData(true, false, 0)),
	}
	// The unfiltered first page simulates the first 5000 items that do NOT contain
	// any of the regular user's favorited/played/resumable items.
	firstPage := []map[string]any{
		itemsByID["admin-fav"],
		makeTypedFilterItem("filler-1", "Filler One", "Movie", "lib-1", 2018, filterStubUserData(false, false, 0)),
	}
	stub := newExactLookupStub(t, itemsByID, firstPage)

	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		serverID := app.Upstream.Clients()[0].ID
		userToken := createRegularUser(t, handler)

		vidFavLate := app.IDStore.GetOrCreateVirtualID("fav-late", serverID)
		vidFavOther := app.IDStore.GetOrCreateVirtualID("fav-late-other", serverID)
		vidPlayedLate := app.IDStore.GetOrCreateVirtualID("played-late", serverID)
		vidResumeLate := app.IDStore.GetOrCreateVirtualID("resume-late", serverID)
		vidFavSeries := app.IDStore.GetOrCreateVirtualID("fav-series", serverID)
		lib1 := app.IDStore.GetOrCreateVirtualID("lib-1", serverID)

		// Zero local matches returns empty immediately without hitting upstream.
		rrEmpty := doJSONRequest(t, handler, http.MethodGet,
			"/Users/"+app.Auth.ProxyUserID()+"/Items?Filters=IsFavorite", nil, userToken)
		if rrEmpty.Code != http.StatusOK || itemTotal(t, rrEmpty.Body.Bytes()) != 0 {
			t.Fatalf("empty favorite filter status=%d body=%s", rrEmpty.Code, rrEmpty.Body.String())
		}
		if got := stub.requestCount(); got != 0 {
			t.Fatalf("empty favorite filter hit upstream %d times, want 0", got)
		}

		// Seed local state:
		// - fav-late: favorite + unplayed
		// - fav-late-other: favorite + played (lib-2)
		// - played-late: played only
		// - resume-late: resumable only
		// - fav-series: favorite + Series
		favoriteLocally(t, handler, app, userToken, vidFavLate)
		favoriteLocally(t, handler, app, userToken, vidFavOther)
		markPlayedLocally(t, handler, app, userToken, vidFavOther)
		markPlayedLocally(t, handler, app, userToken, vidPlayedLate)
		markInProgressLocally(t, app, userToken, vidResumeLate, 12345)
		favoriteLocally(t, handler, app, userToken, vidFavSeries)

		cases := []struct {
			name      string
			path      string
			wantNames []string
			wantTotal int
		}{
			{
				name:      "user items root IsFavorite",
				path:      "/Users/" + app.Auth.ProxyUserID() + "/Items?Filters=IsFavorite&SortBy=SortName&SortOrder=Ascending",
				wantNames: []string{"Late Favorite Movie", "Late Favorite Series", "Late Other Library Movie"},
				wantTotal: 3,
			},
			{
				name:      "items collection root IsFavorite",
				path:      "/Items?Filters=IsFavorite&SortBy=SortName&SortOrder=Ascending",
				wantNames: []string{"Late Favorite Movie", "Late Favorite Series", "Late Other Library Movie"},
				wantTotal: 3,
			},
			{
				name:      "user items ParentId IsFavorite",
				path:      "/Users/" + app.Auth.ProxyUserID() + "/Items?ParentId=" + lib1 + "&Filters=IsFavorite&SortBy=SortName&SortOrder=Ascending",
				wantNames: []string{"Late Favorite Movie", "Late Favorite Series"},
				wantTotal: 2,
			},
			{
				name:      "items collection ParentId IsFavorite",
				path:      "/Items?ParentId=" + lib1 + "&Filters=IsFavorite&SortBy=SortName&SortOrder=Ascending",
				wantNames: []string{"Late Favorite Movie", "Late Favorite Series"},
				wantTotal: 2,
			},
			{
				name:      "user items root IsPlayed",
				path:      "/Users/" + app.Auth.ProxyUserID() + "/Items?Filters=IsPlayed&SortBy=SortName&SortOrder=Ascending",
				wantNames: []string{"Late Other Library Movie", "Late Played Movie"},
				wantTotal: 2,
			},
			{
				name:      "items collection root IsResumable",
				path:      "/Items?Filters=IsResumable&SortBy=SortName&SortOrder=Ascending",
				wantNames: []string{"Late Resumable Movie"},
				wantTotal: 1,
			},
			{
				name:      "user items ParentId IsResumable",
				path:      "/Users/" + app.Auth.ProxyUserID() + "/Items?ParentId=" + lib1 + "&Filters=IsResumable",
				wantNames: []string{"Late Resumable Movie"},
				wantTotal: 1,
			},
			{
				name:      "combined IsFavorite,IsUnplayed",
				path:      "/Users/" + app.Auth.ProxyUserID() + "/Items?Filters=IsFavorite,IsUnplayed&SortBy=SortName&SortOrder=Ascending",
				wantNames: []string{"Late Favorite Movie", "Late Favorite Series"},
				wantTotal: 2,
			},
			{
				name:      "combined IsFavorite,IsPlayed",
				path:      "/Users/" + app.Auth.ProxyUserID() + "/Items?Filters=IsFavorite,IsPlayed",
				wantNames: []string{"Late Other Library Movie"},
				wantTotal: 1,
			},
			{
				name:      "IsFavorite with IncludeItemTypes SortBy and pagination",
				path:      "/Items?Filters=IsFavorite&IncludeItemTypes=Movie&SortBy=ProductionYear&SortOrder=Descending&StartIndex=1&Limit=1",
				wantNames: []string{"Late Other Library Movie"},
				wantTotal: 2,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rr := doJSONRequest(t, handler, http.MethodGet, tc.path, nil, userToken)
				if rr.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
				}
				if got := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(got, tc.wantNames) {
					t.Fatalf("names = %v, want %v", got, tc.wantNames)
				}
				if got := itemTotal(t, rr.Body.Bytes()); got != tc.wantTotal {
					t.Fatalf("TotalRecordCount = %d, want %d", got, tc.wantTotal)
				}
				forwarded := stub.lastRequest(t)
				if forwarded.Get("Ids") == "" {
					t.Fatalf("expected exact Ids lookup, got query: %v", forwarded)
				}
				if forwarded.Get("Filters") != "" {
					t.Fatalf("expected local filters stripped, got Filters=%q", forwarded.Get("Filters"))
				}
				if forwarded.Get("StartIndex") != "0" || forwarded.Get("Limit") != fmt.Sprintf("%d", maxBatchIDCount) {
					t.Fatalf("unexpected batch paging window: StartIndex=%q Limit=%q", forwarded.Get("StartIndex"), forwarded.Get("Limit"))
				}
			})
		}

		// Admin users still pass Filters=IsFavorite upstream unchanged (no Ids lookup).
		adminToken := loginTokenAs(t, handler, "admin", "secret")
		rrAdmin := doJSONRequest(t, handler, http.MethodGet,
			"/Users/"+app.Auth.ProxyUserID()+"/Items?Filters=IsFavorite", nil, adminToken)
		if rrAdmin.Code != http.StatusOK {
			t.Fatalf("admin status=%d body=%s", rrAdmin.Code, rrAdmin.Body.String())
		}
		if got := itemNames(t, rrAdmin.Body.Bytes()); !reflect.DeepEqual(got, []string{"Admin Favorite"}) {
			t.Fatalf("admin names = %v, want [Admin Favorite]", got)
		}
		adminReq := stub.lastRequest(t)
		if adminReq.Get("Filters") != "IsFavorite" || adminReq.Get("Ids") != "" {
			t.Fatalf("admin request unexpectedly rewritten: %v", adminReq)
		}
	})
}

// TestUserItemsExactLookupParentScopePreventsCrossLibraryLeak verifies B1: when an
// upstream ignores ParentId alongside Ids=..., the proxy proves container membership
// directly (non-recursive), via /Items/{id}/Ancestors (recursive), or falls back to
// a container-scoped scan without Ids=... when /Ancestors is unavailable.
func TestUserItemsExactLookupParentScopePreventsCrossLibraryLeak(t *testing.T) {
	itemsByID := map[string]map[string]any{
		"a-direct":   makeTypedFilterItem("a-direct", "A Direct", "Movie", "lib-a", 2024, filterStubUserData(false, false, 0)),
		"a-nested":   makeTypedFilterItem("a-nested", "A Nested", "Episode", "folder-a", 2023, filterStubUserData(false, false, 0)),
		"a-direct-2": makeTypedFilterItem("a-direct-2", "A Direct Two", "Movie", "lib-a", 2022, filterStubUserData(false, false, 0)),
		"b-other":    makeTypedFilterItem("b-other", "B Other", "Movie", "lib-b", 2025, filterStubUserData(false, false, 0)),
	}
	ancestorsByID := map[string][]map[string]any{
		"a-nested": {{"Id": "folder-a", "Name": "Folder A"}, {"Id": "lib-a", "Name": "Library A"}},
		"b-other":  {{"Id": "lib-b", "Name": "Library B"}},
	}

	var ancestorsStatus atomic.Int32
	ancestorsStatus.Store(http.StatusOK)
	var ancestorCalls atomic.Int32
	var mu sync.Mutex
	var recordedReqs []url.Values
	var recordedPaths []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-a",
				"User":        map[string]any{"Id": "user-a"},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/Items/") && strings.HasSuffix(r.URL.Path, "/Ancestors"):
			ancestorCalls.Add(1)
			status := int(ancestorsStatus.Load())
			if status != http.StatusOK {
				w.WriteHeader(status)
				return
			}
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/Items/"), "/Ancestors")
			_ = json.NewEncoder(w).Encode(ancestorsByID[id])
		case r.Method == http.MethodGet && (r.URL.Path == "/Users/user-a/Items" || r.URL.Path == "/Items"):
			q := r.URL.Query()
			mu.Lock()
			recordedReqs = append(recordedReqs, cloneValues(q))
			recordedPaths = append(recordedPaths, r.URL.Path)
			mu.Unlock()

			var matched []map[string]any
			if idsRaw := strings.TrimSpace(q.Get("Ids")); idsRaw != "" {
				// Deliberately IGNORE ParentId when Ids=... is present!
				for _, id := range splitQueryList(idsRaw) {
					if item, ok := itemsByID[id]; ok {
						matched = append(matched, item)
					}
				}
			} else {
				// Container-scoped scan honors ParentId and Recursive.
				parentID := q.Get("ParentId")
				recursive := strings.EqualFold(q.Get("Recursive"), "true")
				for id, item := range itemsByID {
					rawParent := itemText(item, "ParentId")
					if rawParent == parentID {
						matched = append(matched, item)
						continue
					}
					if recursive {
						for _, anc := range ancestorsByID[id] {
							if itemID(anc) == parentID {
								matched = append(matched, item)
								break
							}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            toAnySlice(matched),
				"TotalRecordCount": len(matched),
				"StartIndex":       0,
			})
		case strings.Contains(r.URL.Path, "/FavoriteItems/"), strings.Contains(r.URL.Path, "/UserData"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	resetLog := func() {
		mu.Lock()
		recordedReqs = nil
		recordedPaths = nil
		mu.Unlock()
		ancestorCalls.Store(0)
	}
	snapshotReqs := func() ([]string, []url.Values) {
		mu.Lock()
		defer mu.Unlock()
		paths := append([]string(nil), recordedPaths...)
		reqs := make([]url.Values, len(recordedReqs))
		for i, q := range recordedReqs {
			reqs[i] = cloneValues(q)
		}
		return paths, reqs
	}

	withTempAppConfig(t, singleUpstreamConfig(srv.URL), func(app *App, handler http.Handler) {
		serverID := app.Upstream.Clients()[0].ID
		userToken := createRegularUser(t, handler)
		libA := app.IDStore.GetOrCreateVirtualID("lib-a", serverID)
		for _, orig := range []string{"a-direct", "a-direct-2", "a-nested", "b-other"} {
			favoriteLocally(t, handler, app, userToken, app.IDStore.GetOrCreateVirtualID(orig, serverID))
		}

		endpoints := []struct {
			label string
			base  string
		}{
			{label: "user_items", base: "/Users/" + app.Auth.ProxyUserID() + "/Items"},
			{label: "items", base: "/Items"},
		}

		for _, ep := range endpoints {
			t.Run(ep.label+"/non_recursive", func(t *testing.T) {
				resetLog()
				ancestorsStatus.Store(http.StatusOK)
				rr := doJSONRequest(t, handler, http.MethodGet,
					ep.base+"?ParentId="+libA+"&Filters=IsFavorite&SortBy=SortName&SortOrder=Ascending&StartIndex=1&Limit=1",
					nil, userToken)
				if rr.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
				}
				if got := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(got, []string{"A Direct Two"}) {
					t.Fatalf("names = %v, want [A Direct Two]", got)
				}
				if got := itemTotal(t, rr.Body.Bytes()); got != 2 {
					t.Fatalf("TotalRecordCount = %d, want 2", got)
				}
				if got := ancestorCalls.Load(); got != 0 {
					t.Fatalf("non-recursive made %d /Ancestors calls, want 0", got)
				}
				_, reqs := snapshotReqs()
				if len(reqs) != 1 || reqs[0].Get("Ids") == "" {
					t.Fatalf("expected 1 exact Ids request, got %v", reqs)
				}
				fields := strings.ToLower(reqs[0].Get("Fields"))
				if !strings.Contains(fields, "parentid") || !strings.Contains(fields, "providerids") {
					t.Fatalf("Fields = %q, want ParentId and ProviderIds", reqs[0].Get("Fields"))
				}
			})

			t.Run(ep.label+"/recursive_ancestors_ok", func(t *testing.T) {
				resetLog()
				ancestorsStatus.Store(http.StatusOK)
				rr := doJSONRequest(t, handler, http.MethodGet,
					ep.base+"?ParentId="+libA+"&Recursive=true&Filters=IsFavorite&SortBy=SortName&SortOrder=Ascending&StartIndex=1&Limit=2",
					nil, userToken)
				if rr.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
				}
				if got := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(got, []string{"A Direct Two", "A Nested"}) {
					t.Fatalf("names = %v, want [A Direct Two A Nested]", got)
				}
				if got := itemTotal(t, rr.Body.Bytes()); got != 3 {
					t.Fatalf("TotalRecordCount = %d, want 3", got)
				}
				if got := ancestorCalls.Load(); got != 2 {
					t.Fatalf("recursive /Ancestors calls = %d, want 2 (a-nested, b-other)", got)
				}
			})

			t.Run(ep.label+"/recursive_ancestors_404_fallback", func(t *testing.T) {
				resetLog()
				ancestorsStatus.Store(http.StatusNotFound)
				rr := doJSONRequest(t, handler, http.MethodGet,
					ep.base+"?ParentId="+libA+"&Recursive=true&Filters=IsFavorite&SortBy=SortName&SortOrder=Ascending&StartIndex=0&Limit=2",
					nil, userToken)
				if rr.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
				}
				if got := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(got, []string{"A Direct", "A Direct Two"}) {
					t.Fatalf("names = %v, want [A Direct A Direct Two]", got)
				}
				if got := itemTotal(t, rr.Body.Bytes()); got != 3 {
					t.Fatalf("TotalRecordCount = %d, want 3", got)
				}
				paths, reqs := snapshotReqs()
				if len(reqs) < 2 {
					t.Fatalf("expected exact lookup + fallback scan, got %d requests (%v)", len(reqs), paths)
				}
				last := reqs[len(reqs)-1]
				if last.Get("Ids") != "" || last.Get("ParentId") != "lib-a" || last.Get("Filters") != "" {
					t.Fatalf("fallback scan query unexpected: %v", last)
				}
			})
		}
	})
}

// TestUserItemsExactLookupSecondaryFiltersAndMergeFields verifies I4: exact lookup
// applies requestMergeFields (ProviderIds, strips MediaSources), requests needed
// metadata fields, and locally enforces IncludeItemTypes, ExcludeItemTypes,
// SearchTerm, Genres, and Years even when upstream ignores them with Ids=...
func TestUserItemsExactLookupSecondaryFiltersAndMergeFields(t *testing.T) {
	item1 := makeTypedFilterItem("m-1", "Star Runner", "Movie", "lib-1", 2022, filterStubUserData(false, false, 0))
	item1["OriginalTitle"] = "Hoshi Runner"
	item1["Genres"] = []string{"Sci-Fi", "Action"}
	item2 := makeTypedFilterItem("m-2", "Quiet Harbor", "Movie", "lib-1", 2020, filterStubUserData(false, false, 0))
	item2["Genres"] = []string{"Drama"}
	item3 := makeTypedFilterItem("s-1", "Galaxy Quest", "Series", "lib-1", 2022, filterStubUserData(false, false, 0))
	item3["SeriesName"] = "Galaxy Quest"
	item3["Genres"] = []string{"Sci-Fi", "Comedy"}

	itemsByID := map[string]map[string]any{
		"m-1": item1,
		"m-2": item2,
		"s-1": item3,
	}

	var mu sync.Mutex
	var lastReq url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-a",
				"User":        map[string]any{"Id": "user-a"},
			})
		case r.Method == http.MethodGet && (r.URL.Path == "/Users/user-a/Items" || r.URL.Path == "/Items"):
			q := r.URL.Query()
			mu.Lock()
			lastReq = cloneValues(q)
			mu.Unlock()
			// Deliberately ignore IncludeItemTypes, ExcludeItemTypes, SearchTerm, Genres, Years!
			var matched []map[string]any
			for _, id := range splitQueryList(q.Get("Ids")) {
				if item, ok := itemsByID[id]; ok {
					matched = append(matched, item)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            toAnySlice(matched),
				"TotalRecordCount": len(matched),
				"StartIndex":       0,
			})
		case strings.Contains(r.URL.Path, "/FavoriteItems/"), strings.Contains(r.URL.Path, "/UserData"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	withTempAppConfig(t, singleUpstreamConfig(srv.URL), func(app *App, handler http.Handler) {
		serverID := app.Upstream.Clients()[0].ID
		userToken := createRegularUser(t, handler)
		for _, orig := range []string{"m-1", "m-2", "s-1"} {
			favoriteLocally(t, handler, app, userToken, app.IDStore.GetOrCreateVirtualID(orig, serverID))
		}

		cases := []struct {
			name       string
			query      string
			wantNames  []string
			wantFields []string
		}{
			{
				name:       "IncludeItemTypes",
				query:      "Filters=IsFavorite&IncludeItemTypes=Movie&Fields=MediaSources&SortBy=SortName&SortOrder=Ascending",
				wantNames:  []string{"Quiet Harbor", "Star Runner"},
				wantFields: []string{"providerids"},
			},
			{
				name:       "ExcludeItemTypes",
				query:      "Filters=IsFavorite&ExcludeItemTypes=Movie&SortBy=SortName&SortOrder=Ascending",
				wantNames:  []string{"Galaxy Quest"},
				wantFields: []string{"providerids"},
			},
			{
				name:       "SearchTerm_matches_OriginalTitle",
				query:      "Filters=IsFavorite&SearchTerm=hoshi",
				wantNames:  []string{"Star Runner"},
				wantFields: []string{"originaltitle", "seriesname", "providerids"},
			},
			{
				name:       "Genres_case_insensitive",
				query:      "Filters=IsFavorite&Genres=sci-fi&SortBy=SortName&SortOrder=Ascending",
				wantNames:  []string{"Galaxy Quest", "Star Runner"},
				wantFields: []string{"genres", "providerids"},
			},
			{
				name:       "Years_integer_match",
				query:      "Filters=IsFavorite&Years=2022&SortBy=SortName&SortOrder=Ascending",
				wantNames:  []string{"Galaxy Quest", "Star Runner"},
				wantFields: []string{"productionyear", "providerids"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rr := doJSONRequest(t, handler, http.MethodGet,
					"/Users/"+app.Auth.ProxyUserID()+"/Items?"+tc.query, nil, userToken)
				if rr.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
				}
				if got := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(got, tc.wantNames) {
					t.Fatalf("names = %v, want %v", got, tc.wantNames)
				}
				if got := itemTotal(t, rr.Body.Bytes()); got != len(tc.wantNames) {
					t.Fatalf("TotalRecordCount = %d, want %d", got, len(tc.wantNames))
				}
				mu.Lock()
				fields := strings.ToLower(lastReq.Get("Fields"))
				mu.Unlock()
				if strings.Contains(fields, "mediasources") {
					t.Fatalf("requestMergeFields did not strip MediaSources: %q", fields)
				}
				for _, want := range tc.wantFields {
					if !strings.Contains(fields, want) {
						t.Fatalf("Fields = %q, want %q", fields, want)
					}
				}
			})
		}
	})
}

// TestUserItemsExactLookupMergedItemFallback verifies I4: when a favorite item exists
// on both online servers A and B, and server A fails (or omits the item), root-level
// exact lookup retries the missing item on server B.
func TestUserItemsExactLookupMergedItemFallback(t *testing.T) {
	var serverAMode atomic.Int32 // 0 = 500 error, 1 = 200 empty
	var serverAHits, serverBHits atomic.Int32

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-a",
				"User":        map[string]any{"Id": "user-a"},
			})
		case r.Method == http.MethodGet && (r.URL.Path == "/Items" || r.URL.Path == "/Users/user-a/Items"):
			serverAHits.Add(1)
			if serverAMode.Load() == 0 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            []any{},
				"TotalRecordCount": 0,
				"StartIndex":       0,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srvA.Close)

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-b",
				"User":        map[string]any{"Id": "user-b"},
			})
		case r.Method == http.MethodGet && (r.URL.Path == "/Items" || r.URL.Path == "/Users/user-b/Items"):
			serverBHits.Add(1)
			item := makeTypedFilterItem("shared-b", "Shared Movie From B", "Movie", "lib-b", 2024, filterStubUserData(false, false, 0))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            []any{item},
				"TotalRecordCount": 1,
				"StartIndex":       0,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srvB.Close)

	twoCfg := fmt.Sprintf(`server:
  port: 8096
  name: "Test"
  id: "svr"
admin:
  username: "admin"
  password: "secret"
playback:
  mode: "proxy"
timeouts:
  api: 5000
  global: 5000
  login: 5000
  healthCheck: 5000
  healthInterval: 60000
proxies: []
upstream:
  - name: "A"
    url: %q
    username: "u1"
    password: "p1"
  - name: "B"
    url: %q
    username: "u2"
    password: "p2"`, srvA.URL, srvB.URL)

	withTempAppConfig(t, twoCfg, func(app *App, handler http.Handler) {
		clients := app.Upstream.Clients()
		serverAID, serverBID := clients[0].ID, clients[1].ID
		userToken := createRegularUser(t, handler)
		vid := app.IDStore.GetOrCreateVirtualID("shared-a", serverAID)
		app.IDStore.AssociateAdditionalInstance(vid, "shared-b", serverBID)
		favoriteLocally(t, handler, app, userToken, vid)

		for _, tc := range []struct {
			name string
			mode int32
		}{
			{name: "server_A_500_falls_back_to_B", mode: 0},
			{name: "server_A_missing_item_falls_back_to_B", mode: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				serverAMode.Store(tc.mode)
				serverAHits.Store(0)
				serverBHits.Store(0)
				rr := doJSONRequest(t, handler, http.MethodGet,
					"/Users/"+app.Auth.ProxyUserID()+"/Items?Filters=IsFavorite", nil, userToken)
				if rr.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
				}
				if got := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(got, []string{"Shared Movie From B"}) {
					t.Fatalf("names = %v, want [Shared Movie From B]", got)
				}
				if serverAHits.Load() == 0 || serverBHits.Load() == 0 {
					t.Fatalf("expected A then B hits, got A=%d B=%d", serverAHits.Load(), serverBHits.Load())
				}
			})
		}
	})
}

func TestChunkBatchIDsBoundedByCountAndEncodedBytes(t *testing.T) {
	if got := chunkBatchIDs(nil, 10, 100); got != nil {
		t.Fatalf("empty input = %v, want nil", got)
	}
	// Count limit.
	ids := []string{"a", "b", "c", "d", "e"}
	if got := chunkBatchIDs(ids, 2, 1024); !reflect.DeepEqual(got, [][]string{{"a", "b"}, {"c", "d"}, {"e"}}) {
		t.Fatalf("count chunks = %v", got)
	}
	// Encoded bytes limit accounting for "%2C" (3 bytes) between IDs.
	// "aa" (2) + "%2C" (3) + "bb" (2) = 7 <= 7; adding "cc" (2+3) = 12 > 7.
	if got := chunkBatchIDs([]string{"aa", "bb", "cc"}, 100, 7); !reflect.DeepEqual(got, [][]string{{"aa", "bb"}, {"cc"}}) {
		t.Fatalf("byte chunks = %v, want [[aa bb] [cc]]", got)
	}
	// Single ID longer than maxEncodedBytes stays in its own 1-element chunk.
	if got := chunkBatchIDs([]string{"very-long-id", "ok"}, 100, 4); !reflect.DeepEqual(got, [][]string{{"very-long-id"}, {"ok"}}) {
		t.Fatalf("oversized single id chunks = %v", got)
	}
}

// TestUserItemsExplicitBatchParentIdWithLocalFilter verifies B1-a: explicit
// ParentId + Ids + Filters=IsFavorite requests on both /Users/{uid}/Items and
// /Items enforce parent scoping even when upstream ignores ParentId with Ids=.
func TestUserItemsExplicitBatchParentIdWithLocalFilter(t *testing.T) {
	itemsByID := map[string]map[string]any{
		"a-direct": makeTypedFilterItem("a-direct", "A Direct", "Movie", "lib-a", 2024, filterStubUserData(false, false, 0)),
		"a-nested": makeTypedFilterItem("a-nested", "A Nested", "Episode", "folder-a", 2023, filterStubUserData(false, false, 0)),
		"b-other":  makeTypedFilterItem("b-other", "B Other", "Movie", "lib-b", 2025, filterStubUserData(false, false, 0)),
	}
	ancestorsByID := map[string][]map[string]any{
		"a-nested": {{"Id": "folder-a", "Name": "Folder A"}, {"Id": "lib-a", "Name": "Library A"}},
		"b-other":  {{"Id": "lib-b", "Name": "Library B"}},
	}

	var ancestorsStatus atomic.Int32
	ancestorsStatus.Store(http.StatusOK)
	var mu sync.Mutex
	var lastBatchFields string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-a",
				"User":        map[string]any{"Id": "user-a"},
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/Items/") && strings.HasSuffix(r.URL.Path, "/Ancestors"):
			status := int(ancestorsStatus.Load())
			if status != http.StatusOK {
				w.WriteHeader(status)
				return
			}
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/Items/"), "/Ancestors")
			_ = json.NewEncoder(w).Encode(ancestorsByID[id])
		case r.Method == http.MethodGet && (r.URL.Path == "/Users/user-a/Items" || r.URL.Path == "/Items"):
			q := r.URL.Query()
			var matched []map[string]any
			if idsRaw := strings.TrimSpace(q.Get("Ids")); idsRaw != "" {
				mu.Lock()
				lastBatchFields = q.Get("Fields")
				mu.Unlock()
				// Deliberately ignore ParentId when Ids= is set.
				for _, id := range splitQueryList(idsRaw) {
					if item, ok := itemsByID[id]; ok {
						matched = append(matched, item)
					}
				}
			} else {
				parentID := q.Get("ParentId")
				recursive := strings.EqualFold(q.Get("Recursive"), "true")
				for id, item := range itemsByID {
					if itemText(item, "ParentId") == parentID {
						matched = append(matched, item)
						continue
					}
					if recursive {
						for _, anc := range ancestorsByID[id] {
							if itemID(anc) == parentID {
								matched = append(matched, item)
								break
							}
						}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            toAnySlice(matched),
				"TotalRecordCount": len(matched),
				"StartIndex":       0,
			})
		case strings.Contains(r.URL.Path, "/FavoriteItems/"), strings.Contains(r.URL.Path, "/UserData"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	withTempAppConfig(t, singleUpstreamConfig(srv.URL), func(app *App, handler http.Handler) {
		serverID := app.Upstream.Clients()[0].ID
		userToken := createRegularUser(t, handler)
		libA := app.IDStore.GetOrCreateVirtualID("lib-a", serverID)
		vidDirect := app.IDStore.GetOrCreateVirtualID("a-direct", serverID)
		vidNested := app.IDStore.GetOrCreateVirtualID("a-nested", serverID)
		vidOther := app.IDStore.GetOrCreateVirtualID("b-other", serverID)
		for _, vid := range []string{vidDirect, vidNested, vidOther} {
			favoriteLocally(t, handler, app, userToken, vid)
		}
		idsParam := strings.Join([]string{vidDirect, vidNested, vidOther}, ",")

		for _, ep := range []struct {
			label string
			base  string
		}{
			{label: "user_items", base: "/Users/" + app.Auth.ProxyUserID() + "/Items"},
			{label: "items", base: "/Items"},
		} {
			t.Run(ep.label+"/non_recursive", func(t *testing.T) {
				ancestorsStatus.Store(http.StatusOK)
				rr := doJSONRequest(t, handler, http.MethodGet,
					ep.base+"?ParentId="+libA+"&Ids="+idsParam+"&Filters=IsFavorite", nil, userToken)
				if rr.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
				}
				if got := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(got, []string{"A Direct"}) {
					t.Fatalf("names = %v, want [A Direct]", got)
				}
				mu.Lock()
				fields := strings.ToLower(lastBatchFields)
				mu.Unlock()
				if !strings.Contains(fields, "parentid") {
					t.Fatalf("Fields = %q, want ParentId requested", fields)
				}
			})

			t.Run(ep.label+"/recursive_ancestors_ok", func(t *testing.T) {
				ancestorsStatus.Store(http.StatusOK)
				rr := doJSONRequest(t, handler, http.MethodGet,
					ep.base+"?ParentId="+libA+"&Recursive=true&Ids="+idsParam+"&Filters=IsFavorite&SortBy=SortName&SortOrder=Ascending", nil, userToken)
				if rr.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
				}
				if got := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(got, []string{"A Direct", "A Nested"}) {
					t.Fatalf("names = %v, want [A Direct A Nested]", got)
				}
			})

			t.Run(ep.label+"/recursive_ancestors_404_fallback", func(t *testing.T) {
				ancestorsStatus.Store(http.StatusNotFound)
				rr := doJSONRequest(t, handler, http.MethodGet,
					ep.base+"?ParentId="+libA+"&Recursive=true&Ids="+idsParam+"&Filters=IsFavorite&SortBy=SortName&SortOrder=Ascending", nil, userToken)
				if rr.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
				}
				if got := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(got, []string{"A Direct", "A Nested"}) {
					t.Fatalf("names = %v, want [A Direct A Nested]", got)
				}
			})
		}
	})
}

// TestUserItemsExactLookupSameServerMergedSiblings verifies B1-b: when a merged
// favorite has sibling A in Library A and sibling B in Library B on the same
// server, browsing Library B with Filters=IsFavorite finds sibling B.
func TestUserItemsExactLookupSameServerMergedSiblings(t *testing.T) {
	itemsByID := map[string]map[string]any{
		"sib-a": makeTypedFilterItem("sib-a", "Shared Movie", "Movie", "lib-a", 2024, filterStubUserData(false, false, 0)),
		"sib-b": makeTypedFilterItem("sib-b", "Shared Movie", "Movie", "lib-b", 2024, filterStubUserData(false, false, 0)),
	}
	stub := newExactLookupStub(t, itemsByID, nil)

	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		serverID := app.Upstream.Clients()[0].ID
		userToken := createRegularUser(t, handler)
		libB := app.IDStore.GetOrCreateVirtualID("lib-b", serverID)

		vid := app.IDStore.GetOrCreateVirtualID("sib-a", serverID)
		app.IDStore.AssociateAdditionalInstance(vid, "sib-b", serverID)
		favoriteLocally(t, handler, app, userToken, vid)

		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Users/"+app.Auth.ProxyUserID()+"/Items?ParentId="+libB+"&Filters=IsFavorite", nil, userToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		if got := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(got, []string{"Shared Movie"}) {
			t.Fatalf("names = %v, want [Shared Movie]", got)
		}
		if got := itemTotal(t, rr.Body.Bytes()); got != 1 {
			t.Fatalf("TotalRecordCount = %d, want 1", got)
		}

		// Combined selector: explicit Ids + ParentId + Filters=IsFavorite must
		// also expand same-server merged siblings rather than only the first ID.
		rrBatch := doJSONRequest(t, handler, http.MethodGet,
			"/Users/"+app.Auth.ProxyUserID()+"/Items?ParentId="+libB+"&Ids="+vid+"&Filters=IsFavorite", nil, userToken)
		if rrBatch.Code != http.StatusOK {
			t.Fatalf("explicit batch status=%d body=%s", rrBatch.Code, rrBatch.Body.String())
		}
		if got := itemNames(t, rrBatch.Body.Bytes()); !reflect.DeepEqual(got, []string{"Shared Movie"}) {
			t.Fatalf("explicit batch names = %v, want [Shared Movie]", got)
		}
		if got := itemTotal(t, rrBatch.Body.Bytes()); got != 1 {
			t.Fatalf("explicit batch TotalRecordCount = %d, want 1", got)
		}
	})
}

// TestUserItemsExactLookupSecondaryFilterFallback verifies I4-ext: when server A
// returns an item without matching Genres (because A ignored Genres= with Ids=),
// root-level exact lookup leaves the target pending and falls back to server B.
func TestUserItemsExactLookupSecondaryFilterFallback(t *testing.T) {
	var serverAHits, serverBHits atomic.Int32

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-a",
				"User":        map[string]any{"Id": "user-a"},
			})
		case r.Method == http.MethodGet && (r.URL.Path == "/Items" || r.URL.Path == "/Users/user-a/Items"):
			serverAHits.Add(1)
			item := makeTypedFilterItem("shared-a", "Shared Movie", "Movie", "lib-a", 2024, filterStubUserData(false, false, 0))
			item["Genres"] = []string{"Drama"}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            []any{item},
				"TotalRecordCount": 1,
				"StartIndex":       0,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srvA.Close)

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-b",
				"User":        map[string]any{"Id": "user-b"},
			})
		case r.Method == http.MethodGet && (r.URL.Path == "/Items" || r.URL.Path == "/Users/user-b/Items"):
			serverBHits.Add(1)
			item := makeTypedFilterItem("shared-b", "Shared Movie Sci-Fi", "Movie", "lib-b", 2024, filterStubUserData(false, false, 0))
			item["Genres"] = []string{"Sci-Fi"}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            []any{item},
				"TotalRecordCount": 1,
				"StartIndex":       0,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srvB.Close)

	twoCfg := fmt.Sprintf(`server:
  port: 8096
  name: "Test"
  id: "svr"
admin:
  username: "admin"
  password: "secret"
playback:
  mode: "proxy"
timeouts:
  api: 5000
  global: 5000
  login: 5000
  healthCheck: 5000
  healthInterval: 60000
proxies: []
upstream:
  - name: "A"
    url: %q
    username: "u1"
    password: "p1"
  - name: "B"
    url: %q
    username: "u2"
    password: "p2"`, srvA.URL, srvB.URL)

	withTempAppConfig(t, twoCfg, func(app *App, handler http.Handler) {
		clients := app.Upstream.Clients()
		serverAID, serverBID := clients[0].ID, clients[1].ID
		userToken := createRegularUser(t, handler)
		vid := app.IDStore.GetOrCreateVirtualID("shared-a", serverAID)
		app.IDStore.AssociateAdditionalInstance(vid, "shared-b", serverBID)
		favoriteLocally(t, handler, app, userToken, vid)

		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Users/"+app.Auth.ProxyUserID()+"/Items?Filters=IsFavorite&Genres=Sci-Fi", nil, userToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		if got := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(got, []string{"Shared Movie Sci-Fi"}) {
			t.Fatalf("names = %v, want [Shared Movie Sci-Fi]", got)
		}
		if serverAHits.Load() == 0 || serverBHits.Load() == 0 {
			t.Fatalf("expected A then B hits, got A=%d B=%d", serverAHits.Load(), serverBHits.Load())
		}
	})
}

// TestUserItemsExplicitBatchEnforcesSecondaryPredicates verifies that explicit
// Ids + local user-state filters enforce Genres/Years/SearchTerm/IncludeItemTypes
// locally on both parent-scoped and root collection endpoints even when upstream
// ignores secondary filters alongside Ids.
func TestUserItemsExplicitBatchEnforcesSecondaryPredicates(t *testing.T) {
	m1 := makeTypedFilterItem("m-1", "Alpha Sci-Fi", "Movie", "lib-a", 2024, filterStubUserData(false, false, 0))
	m1["Genres"] = []string{"Sci-Fi"}
	m2 := makeTypedFilterItem("m-2", "Beta Drama", "Movie", "lib-a", 2020, filterStubUserData(false, false, 0))
	m2["Genres"] = []string{"Drama"}
	s1 := makeTypedFilterItem("s-1", "Alpha Sci-Fi Series", "Series", "lib-a", 2024, filterStubUserData(false, false, 0))
	s1["Genres"] = []string{"Sci-Fi"}

	itemsByID := map[string]map[string]any{"m-1": m1, "m-2": m2, "s-1": s1}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-a",
				"User":        map[string]any{"Id": "user-a"},
			})
		case r.Method == http.MethodGet && (r.URL.Path == "/Items" || r.URL.Path == "/Users/user-a/Items"):
			// Intentionally ignore Genres, Years, SearchTerm, IncludeItemTypes when Ids= is set.
			var out []any
			for _, id := range splitQueryList(r.URL.Query().Get("Ids")) {
				if item, ok := itemsByID[id]; ok {
					out = append(out, item)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            out,
				"TotalRecordCount": len(out),
				"StartIndex":       0,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	withTempAppConfig(t, singleUpstreamConfig(srv.URL), func(app *App, handler http.Handler) {
		serverID := app.Upstream.Clients()[0].ID
		userToken := createRegularUser(t, handler)
		libA := app.IDStore.GetOrCreateVirtualID("lib-a", serverID)
		v1 := app.IDStore.GetOrCreateVirtualID("m-1", serverID)
		v2 := app.IDStore.GetOrCreateVirtualID("m-2", serverID)
		vs := app.IDStore.GetOrCreateVirtualID("s-1", serverID)
		favoriteLocally(t, handler, app, userToken, v1)
		favoriteLocally(t, handler, app, userToken, v2)
		favoriteLocally(t, handler, app, userToken, vs)
		ids := strings.Join([]string{v1, v2, vs}, ",")

		endpoints := []struct {
			name string
			url  string
		}{
			{"root_items", "/Items?Ids=" + ids + "&Filters=IsFavorite&IncludeItemTypes=Movie&Genres=Sci-Fi&Years=2024&SearchTerm=Alpha"},
			{"root_user_items", "/Users/" + app.Auth.ProxyUserID() + "/Items?Ids=" + ids + "&Filters=IsFavorite&IncludeItemTypes=Movie&Genres=Sci-Fi&Years=2024&SearchTerm=Alpha"},
			{"parent_user_items", "/Users/" + app.Auth.ProxyUserID() + "/Items?ParentId=" + libA + "&Ids=" + ids + "&Filters=IsFavorite&IncludeItemTypes=Movie&Genres=Sci-Fi&Years=2024&SearchTerm=Alpha"},
			{"parent_items", "/Items?ParentId=" + libA + "&Ids=" + ids + "&Filters=IsFavorite&IncludeItemTypes=Movie&Genres=Sci-Fi&Years=2024&SearchTerm=Alpha"},
		}
		for _, ep := range endpoints {
			t.Run(ep.name, func(t *testing.T) {
				rr := doJSONRequest(t, handler, http.MethodGet, ep.url, nil, userToken)
				if rr.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
				}
				if got := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(got, []string{"Alpha Sci-Fi"}) {
					t.Fatalf("names = %v, want [Alpha Sci-Fi]", got)
				}
				if got := itemTotal(t, rr.Body.Bytes()); got != 1 {
					t.Fatalf("TotalRecordCount = %d, want 1", got)
				}
			})
		}
	})
}

// TestUserItemsParentScopedExactLookupFiltersSiblingsBeforeMerge verifies that
// when two same-server merged siblings live in the same container and only the
// secondary sibling matches Genres/SearchTerm, parent-scoped lookup keeps the
// matching sibling rather than discarding it during pre-filter merge/dedup.
func TestUserItemsParentScopedExactLookupFiltersSiblingsBeforeMerge(t *testing.T) {
	sibA := makeTypedFilterItem("sib-a", "Cut Drama", "Movie", "lib-a", 2024, filterStubUserData(false, false, 0))
	sibA["Genres"] = []string{"Drama"}
	sibB := makeTypedFilterItem("sib-b", "Cut Sci-Fi", "Movie", "lib-a", 2024, filterStubUserData(false, false, 0))
	sibB["Genres"] = []string{"Sci-Fi"}

	itemsByID := map[string]map[string]any{"sib-a": sibA, "sib-b": sibB}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-a",
				"User":        map[string]any{"Id": "user-a"},
			})
		case r.Method == http.MethodGet && (r.URL.Path == "/Items" || r.URL.Path == "/Users/user-a/Items"):
			// Return sib-a before sib-b and ignore Genres/SearchTerm.
			var out []any
			for _, id := range splitQueryList(r.URL.Query().Get("Ids")) {
				if item, ok := itemsByID[id]; ok {
					out = append(out, item)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            out,
				"TotalRecordCount": len(out),
				"StartIndex":       0,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	withTempAppConfig(t, singleUpstreamConfig(srv.URL), func(app *App, handler http.Handler) {
		serverID := app.Upstream.Clients()[0].ID
		userToken := createRegularUser(t, handler)
		libA := app.IDStore.GetOrCreateVirtualID("lib-a", serverID)
		vid := app.IDStore.GetOrCreateVirtualID("sib-a", serverID)
		app.IDStore.AssociateAdditionalInstance(vid, "sib-b", serverID)
		favoriteLocally(t, handler, app, userToken, vid)

		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Users/"+app.Auth.ProxyUserID()+"/Items?ParentId="+libA+"&Filters=IsFavorite&Genres=Sci-Fi&SearchTerm=Sci-Fi", nil, userToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		if got := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(got, []string{"Cut Sci-Fi"}) {
			t.Fatalf("names = %v, want [Cut Sci-Fi]", got)
		}
		if got := itemTotal(t, rr.Body.Bytes()); got != 1 {
			t.Fatalf("TotalRecordCount = %d, want 1", got)
		}
	})
}

// TestUserItemsRecursiveParentFallbackPaginatesBeyond5000 verifies that when
// /Ancestors is unavailable (404) on a recursive parent-scoped query, container
// fallback paginates past localFilterScanLimit (5000) and still returns a
// favorite positioned beyond index 5000 for both implicit and explicit-Ids paths.
func TestUserItemsRecursiveParentFallbackPaginatesBeyond5000(t *testing.T) {
	const totalContainerItems = 5005
	const deepFavIndex = 5002
	deepFavID := fmt.Sprintf("item-%04d", deepFavIndex)
	deepFavItem := makeTypedFilterItem(deepFavID, "Deep Favorite Movie", "Movie", "nested-folder", 2024, filterStubUserData(false, false, 0))

	var fallbackPages atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-a",
				"User":        map[string]any{"Id": "user-a"},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Ancestors"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && (r.URL.Path == "/Items" || r.URL.Path == "/Users/user-a/Items"):
			if ids := splitQueryList(r.URL.Query().Get("Ids")); len(ids) > 0 {
				var out []any
				for _, id := range ids {
					if id == deepFavID {
						out = append(out, deepFavItem)
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items":            out,
					"TotalRecordCount": len(out),
					"StartIndex":       0,
				})
				return
			}
			fallbackPages.Add(1)
			start, _ := strconv.Atoi(r.URL.Query().Get("StartIndex"))
			limit, _ := strconv.Atoi(r.URL.Query().Get("Limit"))
			if limit <= 0 || limit > localFilterScanLimit {
				limit = localFilterScanLimit
			}
			end := start + limit
			if end > totalContainerItems {
				end = totalContainerItems
			}
			out := make([]any, 0, max(0, end-start))
			for i := start; i < end; i++ {
				if i == deepFavIndex {
					out = append(out, deepFavItem)
					continue
				}
				id := fmt.Sprintf("item-%04d", i)
				out = append(out, map[string]any{
					"Id":       id,
					"Name":     "Filler " + id,
					"Type":     "Movie",
					"ParentId": "nested-folder",
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            out,
				"TotalRecordCount": totalContainerItems,
				"StartIndex":       start,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	withTempAppConfig(t, singleUpstreamConfig(srv.URL), func(app *App, handler http.Handler) {
		serverID := app.Upstream.Clients()[0].ID
		userToken := createRegularUser(t, handler)
		libA := app.IDStore.GetOrCreateVirtualID("lib-a", serverID)
		deepVid := app.IDStore.GetOrCreateVirtualID(deepFavID, serverID)
		favoriteLocally(t, handler, app, userToken, deepVid)

		t.Run("implicit_exact_lookup", func(t *testing.T) {
			fallbackPages.Store(0)
			rr := doJSONRequest(t, handler, http.MethodGet,
				"/Users/"+app.Auth.ProxyUserID()+"/Items?ParentId="+libA+"&Recursive=true&Filters=IsFavorite", nil, userToken)
			if rr.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			if got := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(got, []string{"Deep Favorite Movie"}) {
				t.Fatalf("names = %v, want [Deep Favorite Movie]", got)
			}
			if fallbackPages.Load() < 2 {
				t.Fatalf("expected multi-page fallback (>=2 pages), got %d", fallbackPages.Load())
			}
		})

		t.Run("explicit_batch_ids", func(t *testing.T) {
			fallbackPages.Store(0)
			rr := doJSONRequest(t, handler, http.MethodGet,
				"/Users/"+app.Auth.ProxyUserID()+"/Items?ParentId="+libA+"&Recursive=true&Ids="+deepVid+"&Filters=IsFavorite", nil, userToken)
			if rr.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			if got := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(got, []string{"Deep Favorite Movie"}) {
				t.Fatalf("names = %v, want [Deep Favorite Movie]", got)
			}
			if fallbackPages.Load() < 2 {
				t.Fatalf("expected multi-page fallback (>=2 pages), got %d", fallbackPages.Load())
			}
		})
	})
}

// TestUserItemsRecursiveFallbackPreservesFilterFieldsAndShortPages verifies:
//  1. Implicit recursive fallback requests secondary-filter fields (e.g. Genres)
//     so upstreams that only include Genres when requested in Fields still match.
//  2. Fallback pagination continues across short pages when TotalRecordCount is
//     omitted/zero instead of terminating on the first short page.
func TestUserItemsRecursiveFallbackPreservesFilterFieldsAndShortPages(t *testing.T) {
	const totalItems = 120
	const pageCap = 40
	const targetIndex = 95
	targetID := fmt.Sprintf("short-%03d", targetIndex)

	var fallbackPages atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-a",
				"User":        map[string]any{"Id": "user-a"},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/Ancestors"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && (r.URL.Path == "/Items" || r.URL.Path == "/Users/user-a/Items"):
			includeGenres := strings.Contains(strings.ToLower(r.URL.Query().Get("Fields")), "genres")
			if ids := splitQueryList(r.URL.Query().Get("Ids")); len(ids) > 0 {
				var out []any
				for _, id := range ids {
					if id == targetID {
						item := makeTypedFilterItem(targetID, "Target Sci-Fi", "Movie", "nested-folder", 2024, filterStubUserData(false, false, 0))
						if includeGenres {
							item["Genres"] = []string{"Sci-Fi"}
						}
						out = append(out, item)
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": out, "TotalRecordCount": len(out)})
				return
			}
			fallbackPages.Add(1)
			start, _ := strconv.Atoi(r.URL.Query().Get("StartIndex"))
			end := start + pageCap
			if end > totalItems {
				end = totalItems
			}
			out := make([]any, 0, max(0, end-start))
			for i := start; i < end; i++ {
				if i == targetIndex {
					item := makeTypedFilterItem(targetID, "Target Sci-Fi", "Movie", "nested-folder", 2024, filterStubUserData(false, false, 0))
					if includeGenres {
						item["Genres"] = []string{"Sci-Fi"}
					}
					out = append(out, item)
					continue
				}
				id := fmt.Sprintf("short-%03d", i)
				out = append(out, map[string]any{"Id": id, "Name": "Filler " + id, "Type": "Movie", "ParentId": "nested-folder"})
			}
			// Omit TotalRecordCount (zero) while returning a short page (<5000).
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": out, "StartIndex": start})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	withTempAppConfig(t, singleUpstreamConfig(srv.URL), func(app *App, handler http.Handler) {
		serverID := app.Upstream.Clients()[0].ID
		userToken := createRegularUser(t, handler)
		libA := app.IDStore.GetOrCreateVirtualID("lib-a", serverID)
		targetVid := app.IDStore.GetOrCreateVirtualID(targetID, serverID)
		favoriteLocally(t, handler, app, userToken, targetVid)

		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Users/"+app.Auth.ProxyUserID()+"/Items?ParentId="+libA+"&Recursive=true&Filters=IsFavorite&Genres=Sci-Fi", nil, userToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		if got := itemNames(t, rr.Body.Bytes()); !reflect.DeepEqual(got, []string{"Target Sci-Fi"}) {
			t.Fatalf("names = %v, want [Target Sci-Fi]", got)
		}
		if fallbackPages.Load() < 3 {
			t.Fatalf("expected >=3 short pages before reaching index 95, got %d", fallbackPages.Load())
		}
	})
}

// TestTranslateAllBatchIDsForServerAllowsExpandedSiblingsBeyond2000 verifies
// that 2,000 client-requested virtual IDs expanding to >2,000 same-server
// sibling IDs are accepted and chunked rather than dropping the entire server.
func TestTranslateAllBatchIDsForServerAllowsExpandedSiblingsBeyond2000(t *testing.T) {
	const serverID = "srv-1"
	store, err := NewIDStore(t.TempDir(), nil, serverID)
	if err != nil {
		t.Fatalf("NewIDStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	scope := mediaAccessScope{
		userID:    "u-1",
		serverIDs: []string{serverID},
		allowed:   map[string]struct{}{serverID: {}},
	}

	vids := make([]string, maxBatchIDCount)
	for i := 0; i < maxBatchIDCount; i++ {
		vids[i] = store.GetOrCreateVirtualID(fmt.Sprintf("orig-%04d", i), serverID)
	}
	// Add one same-server merged sibling so total expanded IDs = 2001.
	store.AssociateAdditionalInstance(vids[0], "orig-0000-sib", serverID)

	query := url.Values{"Ids": []string{strings.Join(vids, ",")}}
	translated, ok := translateAllBatchIDsForServer(query, serverID, scope, store)
	if !ok {
		t.Fatal("translateAllBatchIDsForServer rejected 2000 input IDs expanding to 2001 siblings")
	}
	gotIDs := splitQueryList(translated.Get("Ids"))
	if len(gotIDs) != maxBatchIDCount+1 {
		t.Fatalf("expanded ID count = %d, want %d", len(gotIDs), maxBatchIDCount+1)
	}
	chunks := chunkBatchIDs(gotIDs, maxBatchIDCount, maxBatchIDsQueryBytes)
	if len(chunks) < 2 {
		t.Fatalf("expected expanded IDs to split into >=2 chunks, got %d", len(chunks))
	}

	// Client input exceeding 2,000 virtual IDs must still be rejected.
	tooMany := append(append([]string(nil), vids...), store.GetOrCreateVirtualID("orig-extra", serverID))
	if _, ok := translateAllBatchIDsForServer(url.Values{"Ids": []string{strings.Join(tooMany, ",")}}, serverID, scope, store); ok {
		t.Fatal("expected >2000 client-input virtual IDs to be rejected")
	}
}

// TestRequestChunkedBatchItemsPreservesPersonIdsAcrossChunks verifies that
// chunking large Ids lists only splits Ids/ItemIds and preserves PersonIds
// verbatim on every chunk without mixing person IDs into media Ids.
func TestRequestChunkedBatchItemsPreservesPersonIdsAcrossChunks(t *testing.T) {
	const wantedPerson = "person-42"
	var mu sync.Mutex
	var chunkPersonIDs []string
	var chunkItemCounts []int
	var mixedPersonIntoIDs bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-a",
				"User":        map[string]any{"Id": "user-a"},
			})
		case r.Method == http.MethodGet && (r.URL.Path == "/Items" || r.URL.Path == "/Users/user-a/Items"):
			q := r.URL.Query()
			person := q.Get("PersonIds")
			ids := splitQueryList(q.Get("Ids"))
			mu.Lock()
			chunkPersonIDs = append(chunkPersonIDs, person)
			chunkItemCounts = append(chunkItemCounts, len(ids))
			for _, id := range ids {
				if id == wantedPerson {
					mixedPersonIntoIDs = true
				}
			}
			mu.Unlock()
			var out []any
			if person == wantedPerson {
				for _, id := range ids {
					if strings.HasSuffix(id, "-000") || strings.HasSuffix(id, "-199") {
						out = append(out, makeTypedFilterItem(id, "Match "+id, "Movie", "lib-a", 2024, filterStubUserData(false, false, 0)))
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items":            out,
				"TotalRecordCount": len(out),
				"StartIndex":       0,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	withTempAppConfig(t, singleUpstreamConfig(srv.URL), func(app *App, handler http.Handler) {
		serverID := app.Upstream.Clients()[0].ID
		userToken := createRegularUser(t, handler)
		personVid := app.IDStore.GetOrCreateVirtualID(wantedPerson, serverID)

		// 200 long item IDs exceed maxBatchIDsQueryBytes (4096) so requestChunkedBatchItems
		// must split across >=2 chunks while keeping PersonIds on every chunk.
		vids := make([]string, 200)
		for i := range vids {
			orig := fmt.Sprintf("very-long-original-media-item-identifier-%03d", i)
			vids[i] = app.IDStore.GetOrCreateVirtualID(orig, serverID)
		}
		favoriteLocally(t, handler, app, userToken, vids[0])
		favoriteLocally(t, handler, app, userToken, vids[199])

		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Users/"+app.Auth.ProxyUserID()+"/Items?Ids="+strings.Join(vids, ",")+"&PersonIds="+personVid+"&Filters=IsFavorite&SortBy=SortName&SortOrder=Ascending", nil, userToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		gotNames := itemNames(t, rr.Body.Bytes())
		wantNames := []string{
			"Match very-long-original-media-item-identifier-000",
			"Match very-long-original-media-item-identifier-199",
		}
		if !reflect.DeepEqual(gotNames, wantNames) {
			t.Fatalf("names = %v, want %v", gotNames, wantNames)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(chunkPersonIDs) < 2 {
			t.Fatalf("expected >=2 chunks, got %d (counts=%v)", len(chunkPersonIDs), chunkItemCounts)
		}
		if mixedPersonIntoIDs {
			t.Fatal("PersonIds value was mixed into chunked Ids list")
		}
		for i, p := range chunkPersonIDs {
			if p != wantedPerson {
				t.Fatalf("chunk %d PersonIds = %q, want %q", i, p, wantedPerson)
			}
		}
	})
}
