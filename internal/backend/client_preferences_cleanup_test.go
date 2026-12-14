package backend

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestNativeLibraryPreferencesFollowSourceCleanup(t *testing.T) {
	stub := newFilterStub(t, nil)
	withTempAppConfig(t, singleUpstreamConfig(stub.server.URL), func(app *App, handler http.Handler) {
		admin := loginToken(t, handler, "secret")
		source := app.Upstream.Clients()[0].ID
		target := app.IDStore.GetOrCreateVirtualID("library-view", source)
		path := "/DisplayPreferences/" + target
		rr := doJSONRequest(t, handler, http.MethodPost, path, map[string]any{"CustomPrefs": map[string]any{"Theme": "dark"}}, admin)
		if rr.Code != http.StatusNoContent {
			t.Fatalf("save view preferences status = %d", rr.Code)
		}
		rr = doJSONRequest(t, handler, http.MethodDelete, "/admin/api/upstream/"+source, nil, admin)
		if rr.Code != http.StatusOK && rr.Code != http.StatusNoContent {
			t.Fatalf("delete source status = %d", rr.Code)
		}
		rr = doJSONRequest(t, handler, http.MethodGet, path, nil, admin)
		var preferences map[string]any
		if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &preferences) != nil {
			t.Fatalf("read preferences status = %d", rr.Code)
		}
		if preferencesCustomFields(preferences)["Theme"] != nil {
			t.Error("removed library retained its stored preferences")
		}
	})
}
