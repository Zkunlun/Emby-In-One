package backend

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestNativeClientPreferencesScopeAndPartial(t *testing.T) {
	first := newFilterStub(t, nil)
	second := newFilterStub(t, nil)
	withTempAppConfig(t, dualUpstreamConfig(first.server.URL, second.server.URL), func(app *App, handler http.Handler) {
		admin := loginToken(t, handler, "secret")
		clients := app.Upstream.Clients()
		user := func(name string) (string, string) {
			rr := doJSONRequest(t, handler, http.MethodPost, "/admin/api/users", map[string]any{
				"username": name, "password": "fixture123", "allowedServers": []string{clients[0].ID},
			}, admin)
			if rr.Code != http.StatusCreated {
				t.Fatalf("create fixture account: %d", rr.Code)
			}
			token := loginTokenAs(t, handler, name, "fixture123")
			return token, app.Auth.ValidateToken(token).UserID
		}
		token, userID := user("one")
		other, otherID := user("two")
		visible := app.IDStore.GetOrCreateVirtualID("visible", clients[0].ID)
		hidden := app.IDStore.GetOrCreateVirtualID("hidden", clients[0].ID)
		forbidden := app.IDStore.GetOrCreateVirtualID("forbidden", clients[1].ID)
		if err := app.HiddenLibraries.SetServerHidden(userID, clients[0].ID, []string{"hidden"}); err != nil {
			t.Fatal(err)
		}

		prefs := "/emby/DisplayPreferences/usersettings"
		if rr := doJSONRequest(t, handler, http.MethodPost, prefs+"?client=web", map[string]any{
			"CustomPrefs": map[string]any{"Theme": "dark", "OrderedViews": visible + "," + hidden + "," + forbidden, "view-" + hidden: "grid"},
		}, token); rr.Code != http.StatusNoContent {
			t.Fatalf("save preferences status = %d", rr.Code)
		}
		if rr := doJSONRequest(t, handler, http.MethodPost, prefs+"/Partial?client=web", map[string]any{"Language": "en"}, token); rr.Code != http.StatusNoContent {
			t.Fatalf("patch preferences status = %d", rr.Code)
		}
		get := func(url, token string) map[string]any {
			rr := doJSONRequest(t, handler, http.MethodGet, url, nil, token)
			var body map[string]any
			if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &body) != nil {
				t.Fatalf("read %s: %d", url, rr.Code)
			}
			custom, _ := body["CustomPrefs"].(map[string]any)
			return custom
		}
		custom := get(prefs+"?client=web", token)
		if custom["Theme"] != "dark" || custom["Language"] != "en" || custom["OrderedViews"] != visible || custom["view-"+hidden] != nil {
			t.Error("partial settings did not preserve visible preferences and remove blocked library references")
		}
		for _, isolated := range []map[string]any{
			get(prefs+"?client=tv", token), get(prefs+"?client=web", other), get("/DisplayPreferences/another?client=web", token),
		} {
			if isolated["Theme"] != nil {
				t.Error("preferences crossed a user, client, or target boundary")
			}
		}
		if rr := doJSONRequest(t, handler, http.MethodGet, prefs+"?UserId="+otherID, nil, token); rr.Code != http.StatusForbidden {
			t.Errorf("cross-user preferences status = %d", rr.Code)
		}
		if rr := doJSONRequest(t, handler, http.MethodGet, "/DisplayPreferences/"+hidden, nil, token); rr.Code != http.StatusForbidden {
			t.Errorf("hidden preference target status = %d", rr.Code)
		}

		native := "/emby/usersettings/" + userID
		if rr := doJSONRequest(t, handler, http.MethodPost, native+"?client=tv",
			[]map[string]string{{"Name": "Theme", "Value": "light"}, {"Name": "Language", "Value": "en"}}, token); rr.Code != http.StatusOK {
			t.Fatalf("native user settings save = %d", rr.Code)
		}
		if rr := doJSONRequest(t, handler, http.MethodPost, native+"/partial?client=tv",
			map[string]any{"Theme": nil, "Language": "fr"}, token); rr.Code != http.StatusOK {
			t.Fatalf("native user settings patch = %d", rr.Code)
		}
		rr := doJSONRequest(t, handler, http.MethodGet, native+"?client=tv", nil, token)
		var nativeSettings map[string]any
		if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &nativeSettings) != nil ||
			nativeSettings["Language"] != "fr" || len(nativeSettings) != 1 {
			t.Fatalf("native dictionary response = %d %s", rr.Code, rr.Body.String())
		}

		db, err := openSQLite(app.IDStore.DB().path)
		if err != nil {
			t.Fatal(err)
		}
		defer closeSQLite(db)
		reopened, err := newClientPreferencesStore(db)
		if err != nil {
			t.Fatal(err)
		}
		key := clientPreferencesKey{user: userID, target: "usersettings", client: "web"}
		saved, err := reopened.load(key)
		if err != nil || preferencesCustomFields(saved)["Theme"] != "dark" {
			t.Fatalf("reopened preferences did not read the saved setting: %v", err)
		}
		rr = doJSONRequest(t, handler, http.MethodDelete, "/admin/api/users/"+userID, nil, admin)
		if rr.Code != http.StatusOK && rr.Code != http.StatusNoContent {
			t.Fatalf("delete fixture account = %d", rr.Code)
		}
		saved, err = reopened.load(key)
		if err != nil || len(saved) != 0 {
			t.Fatalf("deleted user retained preferences: %v", err)
		}
	})
}
