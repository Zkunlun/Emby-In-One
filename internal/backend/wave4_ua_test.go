package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWave44ResidentProfileValidatesReferencesAndReauthenticates(t *testing.T) {
	logins := make(chan http.Header, 16)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Users/AuthenticateByName" {
			logins <- r.Header.Clone()
			writeJSON(w, 200, map[string]any{"AccessToken": "fixture-token", "User": map[string]any{"Id": "fixture-user"}})
			return
		}
		writeJSON(w, 200, map[string]any{"Version": "4.8", "MovieCount": 1, "SeriesCount": 1, "EpisodeCount": 1})
	}))
	defer upstream.Close()
	withTempApp(t, func(app *App, handler http.Handler) {
		admin := loginToken(t, handler, "secret")
		const path = "/admin/api/ua-library"
		profile := map[string]any{"name": "Living Room", "userAgent": "Resident/1", "client": "Resident", "clientVersion": "1", "deviceName": "Living Room", "deviceId": "resident-id"}
		for _, invalid := range []string{"Resident\r\nBad: header", "Resident\x00", "Resident\t", "Resident\x7f", " "} {
			profile["userAgent"] = invalid
			if r := doJSONRequest(t, handler, "POST", path, profile, admin); r.Code != 400 {
				t.Errorf("invalid profile accepted: %d %s", r.Code, r.Body.String())
			}
		}
		profile["userAgent"] = "Resident/1"
		r := doJSONRequest(t, handler, "POST", path, profile, admin)
		var created struct{ ID string }
		if r.Code != 201 || json.Unmarshal(r.Body.Bytes(), &created) != nil || created.ID == "" {
			t.Fatalf("create profile: %d %s", r.Code, r.Body.String())
		}
		profile["name"] = "living room"
		if r = doJSONRequest(t, handler, "POST", path, profile, admin); r.Code != 409 {
			t.Errorf("duplicate profile: %d %s", r.Code, r.Body.String())
		}
		draft := map[string]any{"name": "Resident Source", "url": upstream.URL, "username": "user", "password": "pass", "spoofClient": "resident", "residentProfileId": "missing"}
		if r = doJSONRequest(t, handler, "POST", "/admin/api/upstream", draft, admin); r.Code != 400 {
			t.Errorf("unknown profile binding: %d %s", r.Code, r.Body.String())
		}
		draft["residentProfileId"] = created.ID
		if r = doJSONRequest(t, handler, "POST", "/admin/api/upstream", draft, admin); r.Code != 200 {
			t.Fatalf("bind resident profile: %d %s", r.Code, r.Body.String())
		}
		source := app.ConfigStore.Snapshot().Upstream[0]
		countsTestEventually(t, func() bool { return app.Upstream.ClientByID(source.ID).IsOnline() })
		oldClient := app.Upstream.ClientByID(source.ID)
		oldSignature := countsDataSignature(oldClient, "fixture-user", "", [32]byte{})
		select {
		case headers := <-logins:
			if headers.Get("User-Agent") != "Resident/1" || headers.Get("X-Emby-Device-Id") != "resident-id" {
				t.Errorf("validation login did not use resident identity")
			}
		default:
			t.Error("missing validation login")
		}
		r = doJSONRequest(t, handler, "GET", path, nil, admin)
		if r.Code != 200 || r.Header().Get("Cache-Control") != "no-store" || !strings.Contains(r.Body.String(), source.ID) {
			t.Errorf("profile usage missing: %d %s", r.Code, r.Body.String())
		}
		r = doJSONRequest(t, handler, "DELETE", path+"/"+created.ID, nil, admin)
		if r.Code != 409 || !strings.Contains(r.Body.String(), "UA_PROFILE_IN_USE") {
			t.Errorf("delete in use profile: %d %s", r.Code, r.Body.String())
		}
		profile["userAgent"] = "Resident/2"
		if r = doJSONRequest(t, handler, "PUT", path+"/"+created.ID, profile, admin); r.Code != 200 {
			t.Fatalf("update in-use profile: %d %s", r.Code, r.Body.String())
		}
		newClient := app.Upstream.ClientByID(source.ID)
		if oldClient == newClient || oldSignature == countsDataSignature(newClient, "fixture-user", "", [32]byte{}) {
			t.Error("in-use identity update did not replace the client and invalidate counts")
		}
		countsTestEventually(t, func() bool {
			for {
				select {
				case headers := <-logins:
					if headers.Get("User-Agent") == "Resident/2" {
						return true
					}
				default:
					return false
				}
			}
		})
		_, headers := newClient.resolveIdentityHeaders(&RequestContext{Headers: realClientConflictHeaders()}, app.Identity, nil)
		if headers.Get("User-Agent") != "Resident/2" || strings.Contains(headers.Get("X-Emby-Authorization"), "OTHER-") {
			t.Error("resident request used real client headers")
		}
		reopened, err := newUALibrary(app.IDStore.DB())
		if err != nil {
			t.Fatal(err)
		}
		if profile, found := reopened.lookup(created.ID); !found || profile.UserAgent != "Resident/2" {
			t.Error("updated profile did not survive reloading the SQLite store")
		}
		snapshot := app.ConfigStore.Snapshot()
		loaded, err := parseConfigYAML(renderConfigYAML(&snapshot))
		if err != nil || loaded.Upstream[0].ResidentProfileID != created.ID {
			t.Fatalf("resident profile binding did not round trip through YAML: %v", err)
		}
	})
}

func TestWave44ResidentMissingProfileUsesBuiltInIdentity(t *testing.T) {
	library, err := newUALibrary(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &UpstreamClient{Config: UpstreamConfig{SpoofClient: "resident", ResidentProfileID: "missing"}, uaLibrary: library}
	identity, configured := client.configuredOutboundIdentity()
	if !configured || identity.UserAgent != embyClientHeaders["User-Agent"] || identity.DeviceID != embyClientHeaders["X-Emby-Device-Id"] {
		t.Fatalf("missing profile did not use the built-in identity: %+v", identity)
	}
	headers := identity.applyHeaders(realClientConflictHeaders())
	if headers.Get("X-Emby-Authorization") != "" || headers.Get("Authorization") != "" || headers.Get("X-Emby-Client") != embyClientHeaders["X-Emby-Client"] {
		t.Error("resident fallback retained real client identity")
	}
}
