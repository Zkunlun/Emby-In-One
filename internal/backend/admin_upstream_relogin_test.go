package backend

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAdminUpstreamUpdateAndCreateOnlyReloginTarget(t *testing.T) {
	var loginsA atomic.Int64
	var loginsB atomic.Int64
	var loginsC atomic.Int64

	makeServer := func(counter *atomic.Int64, tok string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/Users/AuthenticateByName" {
				counter.Add(1)
				writeJSON(w, http.StatusOK, map[string]any{"AccessToken": tok, "User": map[string]any{"Id": "uid"}})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"Ok": true})
		}))
	}
	srvA := makeServer(&loginsA, "tok-a")
	defer srvA.Close()
	srvB := makeServer(&loginsB, "tok-b")
	defer srvB.Close()
	srvC := makeServer(&loginsC, "tok-c")
	defer srvC.Close()

	withTempAppConfig(t, phase1EDualPlaybackConfig(srvA.URL, srvB.URL), func(app *App, handler http.Handler) {
		admin := loginToken(t, handler, "secret")
		heldClientB := app.Upstream.ClientByID("server-b")
		if heldClientB == nil || !heldClientB.IsOnline() {
			t.Fatalf("expected server-b client online before update")
		}
		loginsA.Store(0)
		loginsB.Store(0)

		// Editing server-a must authenticate ONLY server-a once, keep server-b's
		// exact client instance un-retired, and publish server-a online immediately.
		r := doJSONRequest(t, handler, http.MethodPut, "/admin/api/upstream/server-a", map[string]any{
			"keepaliveEnabled": true,
			"keepaliveDays":    20,
		}, admin)
		if r.Code != http.StatusOK {
			t.Fatalf("update server-a failed: %d %s", r.Code, r.Body.String())
		}
		if !strings.Contains(r.Body.String(), `"online":true`) {
			t.Fatalf("expected immediate online=true in update response: %s", r.Body.String())
		}
		if loginsA.Load() != 1 {
			t.Fatalf("expected exactly 1 login on edited server-a, got %d", loginsA.Load())
		}
		if loginsB.Load() != 0 {
			t.Fatalf("editing server-a triggered %d login(s) on unrelated server-b", loginsB.Load())
		}
		if clientA := app.Upstream.ClientByID("server-a"); clientA == nil || !clientA.IsOnline() {
			t.Fatalf("expected published server-a to be online immediately")
		}
		if afterB := app.Upstream.ClientByID("server-b"); afterB != heldClientB {
			t.Fatalf("unrelated server-b client instance was replaced")
		}
		if _, err := heldClientB.RequestJSON(context.Background(), nil, app.Identity, http.MethodGet, "/System/Info/Public", nil, nil); err != nil {
			t.Fatalf("in-flight request on previously held server-b client failed: %v", err)
		}

		// Creating server-c must authenticate ONLY server-c once and keep A and B untouched.
		heldClientA := app.Upstream.ClientByID("server-a")
		loginsA.Store(0)
		loginsB.Store(0)
		createResp := doJSONRequest(t, handler, http.MethodPost, "/admin/api/upstream", map[string]any{
			"name":             "C",
			"url":              srvC.URL,
			"authType":         "password",
			"username":         "u3",
			"password":         "p3",
			"keepaliveEnabled": true,
			"keepaliveDays":    15,
		}, admin)
		if createResp.Code != http.StatusOK {
			t.Fatalf("create server-c failed: %d %s", createResp.Code, createResp.Body.String())
		}
		if !strings.Contains(createResp.Body.String(), `"online":true`) {
			t.Fatalf("expected immediate online=true in create response: %s", createResp.Body.String())
		}
		if loginsA.Load() != 0 || loginsB.Load() != 0 {
			t.Fatalf("creating server-c triggered unrelated logins: A=%d B=%d", loginsA.Load(), loginsB.Load())
		}
		if loginsC.Load() != 1 {
			t.Fatalf("expected exactly 1 login on new server-c, got %d", loginsC.Load())
		}
		if app.Upstream.ClientByID("server-a") != heldClientA || app.Upstream.ClientByID("server-b") != heldClientB {
			t.Fatalf("creating server-c replaced existing client instances")
		}

		// Validated ReplaceUpstream must NOT inherit stale auth backoff from old client.
		curA := app.Upstream.ClientByID("server-a")
		curA.recoveryMu.Lock()
		curA.authFailures = 5
		curA.nextAuthAttemptAt = curA.loginRetryNow().Add(10_000_000_000)
		curA.recoveryMu.Unlock()
		loginsA.Store(0)
		rBackoff := doJSONRequest(t, handler, http.MethodPut, "/admin/api/upstream/server-a", map[string]any{
			"keepaliveDays": 25,
		}, admin)
		if rBackoff.Code != http.StatusOK || !strings.Contains(rBackoff.Body.String(), `"online":true`) {
			t.Fatalf("update server-a with stale backoff failed: %d %s", rBackoff.Code, rBackoff.Body.String())
		}
		if retryAfter := app.Upstream.ClientByID("server-a").loginRetryAfter(); !retryAfter.IsZero() {
			t.Fatalf("validated replacement inherited stale auth backoff until %v", retryAfter)
		}

		// Deferred (validated == nil) ReplaceUpstream with matching carryKey must keep live session online.
		cfgSnap := app.ConfigStore.Snapshot()
		app.Upstream.ReplaceUpstream(cfgSnap, "server-b", nil)
		preservedB := app.Upstream.ClientByID("server-b")
		if preservedB == nil || !preservedB.IsOnline() {
			t.Fatalf("deferred ReplaceUpstream with matching carryKey dropped live session")
		}
	})
}
