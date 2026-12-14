package backend

import (
	"encoding/json"
	"net/http"
	"strings"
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

func TestNativePreferenceCleanupRemovesOnlyDeletedMediaReferences(t *testing.T) {
	withTempApp(t, func(app *App, _ http.Handler) {
		removed, remaining := strings.Repeat("a", 32), strings.Repeat("b", 32)
		key := clientPreferencesKey{user: "viewer", target: userSettingsPreferenceID, client: "fixture"}
		composite := clientPreferencesKey{user: key.user, target: "view-" + removed, client: key.client}
		store := app.clientPreferences
		if err := store.save(key, map[string]any{"CustomPrefs": map[string]any{
			"OrderedViews": []any{removed, remaining},
			"Nested":       map[string]any{"view-" + removed: "gone", "view-" + remaining: "kept"},
			"Theme":        "dark",
		}}); err != nil {
			t.Fatal(err)
		}
		if err := store.save(composite, map[string]any{"SortBy": "Name"}); err != nil {
			t.Fatal(err)
		}
		if err := store.db.withWriteTx(func() error { return store.removeMediaReferencesLocked([]string{removed}) }); err != nil {
			t.Fatal(err)
		}
		prefs, err := store.load(key)
		if err != nil {
			t.Fatal(err)
		}
		custom := preferencesCustomFields(prefs)
		views, _ := custom["OrderedViews"].([]any)
		nested, _ := custom["Nested"].(map[string]any)
		if len(views) != 1 || views[0] != remaining || len(nested) != 1 || nested["view-"+remaining] != "kept" || custom["Theme"] != "dark" {
			t.Fatalf("cleanup altered unrelated preferences or retained a deleted view: %+v", custom)
		}
		if prefs, err := store.load(composite); err != nil || len(prefs) != 0 {
			t.Fatalf("cleanup retained the composite target: %+v, %v", prefs, err)
		}
	})
}
