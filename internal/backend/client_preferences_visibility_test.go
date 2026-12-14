package backend

import (
	"net/http"
	"testing"
)

func TestNativeLibraryPreferencesFollowAggregatedViewVisibility(t *testing.T) {
	view := filterStubItem("library-view", "Library", "root", 0, nil)
	view["Type"] = "CollectionFolder"
	view["DisplayPreferencesId"] = "upstream-preference-key"
	stub := newFilterStub(t, []map[string]any{view})
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		token := createRegularUser(t, handler)
		user := app.Auth.ValidateToken(token)
		rr := doJSONRequest(t, handler, http.MethodGet, "/Users/"+user.UserID+"/Items", nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("list status = %d", rr.Code)
		}
		items := asItems(decodeItemsResponse(t, rr.Body.Bytes()))
		if len(items) != 1 {
			t.Fatalf("view count = %d", len(items))
		}
		target := itemText(items[0], "DisplayPreferencesId")
		if target != itemID(items[0]) {
			t.Error("preferences target did not use the view identity")
		}
		if err := app.HiddenLibraries.SetServerHidden(user.UserID, app.Upstream.Clients()[0].ID, []string{"library-view"}); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{target, "library-" + itemID(items[0])} {
			rr := doJSONRequest(t, handler, http.MethodGet, "/DisplayPreferences/"+key, nil, token)
			if rr.Code != http.StatusForbidden {
				t.Errorf("hidden library preferences status = %d", rr.Code)
			}
		}
	})
}
