package backend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
)

func TestNativeItemSortBeforePaging(t *testing.T) {
	items := paginationStubLibrary(3)
	items[0]["DateCreated"] = "2024-01-01T00:00:00Z"
	items[1]["DateLastMediaAdded"] = "2024-01-01T00:00:01Z"
	items[2]["DateLastMediaAdded"] = "2024-01-01T07:00:00+08:00"
	first := newFilterStub(t, []map[string]any{items[0], items[2]})
	second := newFilterStub(t, []map[string]any{items[1]})
	withTempAppConfig(t, dualUpstreamConfig(first.server.URL, second.server.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		for _, path := range []string{"/Items", "/Users/" + app.Auth.ProxyUserID() + "/Items"} {
			rr := doJSONRequest(t, handler, http.MethodGet, path+"?SortBy=DateLastMediaAdded&SortOrder=Descending&StartIndex=1&Limit=1", nil, token)
			if rr.Code != http.StatusOK {
				t.Fatalf("%s status = %d", path, rr.Code)
			}
			names := itemNames(t, rr.Body.Bytes())
			if len(names) != 1 || names[0] != "Movie001" || itemTotal(t, rr.Body.Bytes()) != 3 {
				t.Errorf("%s page = %v, body=%s", path, names, rr.Body.String())
			}
		}
	})
}

func TestNativeItemSortForLocalFilters(t *testing.T) {
	for _, tc := range []struct {
		field     string
		low, high any
	}{
		{"DateLastContentAdded", "2024-01-01", "2025-01-01"},
		{"PremiereDate", "1800-01-01", "2500-01-01"},
		{"RunTimeTicks", json.Number("9007199254740992"), json.Number("9007199254740993")},
		{"CriticRating", json.Number("0"), json.Number("98.5")},
	} {
		t.Run(tc.field, func(t *testing.T) {
			items := []map[string]any{{"Id": "missing"}, {"Id": "low", tc.field: tc.low}, {"Id": "high", tc.field: tc.high}}
			localItemSort(items, url.Values{"sortby": {tc.field}, "sortorder": {"Descending"}}, nil)
			if itemID(items[0]) != "high" || itemID(items[1]) != "low" || itemID(items[2]) != "missing" {
				t.Fatalf("descending %s = %v", tc.field, items)
			}
		})
	}
}

// The stub upstream these tests use (newFilterStub, in user_filter_test.go) records
// every query it receives and pages its library the way a real server would, which is
// exactly what the paging contract needs to be pinned against.

// paginationStubLibrary builds a library of n movies named Movie001..MovieNNN.
func paginationStubLibrary(n int) []map[string]any {
	items := make([]map[string]any, 0, n)
	for i := 1; i <= n; i++ {
		items = append(items, filterStubItem(
			fmt.Sprintf("movie-%03d", i),
			fmt.Sprintf("Movie%03d", i),
			"lib-1",
			2000+i%20,
			filterStubUserData(false, false, 0),
		))
	}
	return items
}

// TestUserItemsPaginationDoesNotDoubleApplyStartIndex pins the paging contract of the
// merged path (no ParentId): the client's StartIndex and Limit are forwarded to the
// upstream *and* applied again to the already-paged result, so an offset past the
// upstream page size walks off the end of a page that was already cut.
func TestUserItemsPaginationDoesNotDoubleApplyStartIndex(t *testing.T) {
	const librarySize = 200
	stub := newFilterStub(t, paginationStubLibrary(librarySize))

	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		adminToken := loginToken(t, handler, "secret")
		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Users/"+app.Auth.ProxyUserID()+"/Items?StartIndex=100&Limit=50", nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
		}

		forwarded := stub.lastItemRequest(t)
		names := itemNames(t, rr.Body.Bytes())
		if len(names) != 50 {
			t.Fatalf("page holds %d items, want 50 (upstream was asked for %s): %v",
				len(names), forwarded.Encode(), names)
		}
		if names[0] != "Movie101" || names[len(names)-1] != "Movie150" {
			t.Fatalf("page = [%s..%s], want [Movie101..Movie150]", names[0], names[len(names)-1])
		}
		if total := itemTotal(t, rr.Body.Bytes()); total != librarySize {
			t.Fatalf("TotalRecordCount = %d, want %d (upstream was asked for %s)",
				total, librarySize, forwarded.Encode())
		}
		payload := decodeItemsResponse(t, rr.Body.Bytes())
		if start, _ := payload["StartIndex"].(float64); int(start) != 100 {
			t.Fatalf("StartIndex = %v, want 100", payload["StartIndex"])
		}
	})
}

// TestUserItemsPaginationReportsLibraryTotal covers the first page, where the offset
// bug hides: the merged path reports the size of the page it fetched as the library
// total, so a client is told there is no second page to ask for.
func TestUserItemsPaginationReportsLibraryTotal(t *testing.T) {
	const librarySize = 200
	stub := newFilterStub(t, paginationStubLibrary(librarySize))

	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		adminToken := loginToken(t, handler, "secret")
		rr := doJSONRequest(t, handler, http.MethodGet,
			"/Users/"+app.Auth.ProxyUserID()+"/Items?StartIndex=0&Limit=50", nil, adminToken)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
		}

		forwarded := stub.lastItemRequest(t)
		names := itemNames(t, rr.Body.Bytes())
		if len(names) != 50 {
			t.Fatalf("first page holds %d items, want 50 (upstream was asked for %s)",
				len(names), forwarded.Encode())
		}
		if total := itemTotal(t, rr.Body.Bytes()); total != librarySize {
			t.Fatalf("TotalRecordCount = %d, want %d (upstream was asked for %s)",
				total, librarySize, forwarded.Encode())
		}
	})
}
