package backend

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTelegramSecretRedaction(t *testing.T) {
	token := "123456789:AAH_SUPER_SECRET_TOKEN"
	if got := maskBotToken(token); strings.Contains(got, "123456789") || !strings.HasPrefix(got, "****") || !strings.HasSuffix(got, "OKEN") {
		t.Fatalf("maskBotToken leaked prefix or wrong format: %q", got)
	}
	errMsg := `Post "https://api.telegram.org/bot123456789:AAH_SUPER_SECRET_TOKEN/sendMessage": dial tcp timeout (` + token + `)`
	redacted := redactTelegramSecret(errMsg, token)
	if strings.Contains(redacted, token) || strings.Contains(redacted, "AAH_SUPER_SECRET_TOKEN") {
		t.Fatalf("redactTelegramSecret leaked secret: %q", redacted)
	}
}

func TestKeepaliveSchedulerBeijing2100BatchAndIdempotency(t *testing.T) {
	var mu sync.Mutex
	var sentTexts []string
	var sentChatIDs []string
	failNext := false
	failGroupOnly := false
	largeOK := false

	tg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ChatID string `json:"chat_id"`
			Text   string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		fail := failNext || (failGroupOnly && body.ChatID == "-100group")
		useLarge := largeOK
		mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"description":"Unauthorized /bot123:SECRET"}`))
			return
		}
		mu.Lock()
		sentChatIDs = append(sentChatIDs, body.ChatID)
		sentTexts = append(sentTexts, body.Text)
		mu.Unlock()
		if useLarge {
			writeJSON(w, 200, map[string]any{"ok": true, "result": map[string]any{"text": strings.Repeat("保号提醒", 1200)}})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	}))
	defer tg.Close()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Users/AuthenticateByName" {
			writeJSON(w, 200, map[string]any{"AccessToken": "tok", "User": map[string]any{"Id": "u"}})
			return
		}
		writeJSON(w, 200, map[string]any{})
	}))
	defer upstream.Close()

	const testToken = "123456789:AAH_TEST_SECRET_TOKEN_0001"
	withTempAppConfig(t, phase1EDualPlaybackConfig(upstream.URL, upstream.URL), func(app *App, handler http.Handler) {
		app.keepaliveScheduler.apiBase = tg.URL
		// 2026-12-21 21:00 Beijing == 2026-12-21 13:00 UTC.
		bj21 := time.Date(2026, 12, 21, 13, 0, 0, 0, time.UTC)
		app.keepaliveVerify.nowFn = func() time.Time { return bj21 }

		next := app.ConfigStore.Snapshot()
		next.Proxies = []ProxyConfig{{ID: "px-tg", Name: "TG Proxy", URL: "http://127.0.0.1:18080"}}
		next.Keepalive = KeepaliveConfig{
			Enabled:  true,
			BotToken: testToken,
			ChatIDs:  []string{"user-1", "-100group"},
			ProxyID:  "px-tg",
		}
		next.Upstream[0].Name = "SNTP"
		next.Upstream[0].KeepaliveEnabled = true
		next.Upstream[0].KeepaliveDays = 20
		next.Upstream[1].Name = "EXPIRED-SRV"
		next.Upstream[1].KeepaliveEnabled = true
		next.Upstream[1].KeepaliveDays = 10
		if err := app.commitConfigSettingsOnly(next); err != nil {
			t.Fatal(err)
		}

		next.Keepalive.ProxyID = ""
		if err := app.commitConfigSettingsOnly(next); err != nil {
			t.Fatal(err)
		}

		// Record 17 days idle for SNTP (3 remaining) and 13 days idle for EXPIRED-SRV (expired 3 days).
		_ = app.ActivityStore.RecordVerifiedWatch("server-a", "verified_progress", bj21.Add(-17*24*time.Hour).UnixMilli())
		_ = app.ActivityStore.RecordVerifiedWatch("server-b", "verified_progress", bj21.Add(-13*24*time.Hour).UnixMilli())

		// Outside 21:00-21:59 CST -> silent.
		app.runKeepaliveCheckOnce(context.Background(), bj21.Add(-time.Minute))
		app.runKeepaliveCheckOnce(context.Background(), bj21.Add(time.Hour))
		if len(sentTexts) != 0 {
			t.Fatalf("expected silence outside 21:00 window, got %d messages", len(sentTexts))
		}

		// Failure must NOT mark date as reminded.
		mu.Lock()
		failNext = true
		mu.Unlock()
		app.runKeepaliveCheckOnce(context.Background(), bj21)
		if d, _ := app.ActivityStore.LastRemindedDate(); d != "" {
			t.Fatalf("failed send must not persist last_reminded_date, got %q", d)
		}

		// Partial failure: user-1 succeeds (persisted), -100group fails -> must NOT mark date complete,
		// and retry must send ONLY to -100group.
		mu.Lock()
		failNext = false
		failGroupOnly = true
		largeOK = true
		mu.Unlock()
		app.runKeepaliveCheckOnce(context.Background(), bj21)
		if len(sentChatIDs) != 1 || sentChatIDs[0] != "user-1" {
			t.Fatalf("expected only user-1 delivered on partial round, got %+v", sentChatIDs)
		}
		if d, _ := app.ActivityStore.LastRemindedDate(); d != "" {
			t.Fatalf("partial failure must not persist last_reminded_date, got %q", d)
		}

		// Retry with large (>4KB) UTF-8 Telegram response succeeds only for pending -100group and sets last_reminded_date.
		mu.Lock()
		failGroupOnly = false
		mu.Unlock()
		app.runKeepaliveCheckOnce(context.Background(), bj21.Add(10*time.Minute))
		if len(sentChatIDs) != 2 || sentChatIDs[1] != "-100group" {
			t.Fatalf("expected retry to deliver only to -100group, got %+v", sentChatIDs)
		}
		if !strings.Contains(sentTexts[0], "SNTP：剩余 3 天到期") || !strings.Contains(sentTexts[0], "EXPIRED-SRV：已过期 3 天") {
			t.Fatalf("unexpected batched message: %s", sentTexts[0])
		}
		if d, _ := app.ActivityStore.LastRemindedDate(); d != "2026-12-21" {
			t.Fatalf("expected last_reminded_date=2026-12-21, got %q", d)
		}

		// Calling again same day at 21:45 CST -> deduplicated.
		app.runKeepaliveCheckOnce(context.Background(), bj21.Add(45*time.Minute))
		if len(sentTexts) != 2 {
			t.Fatalf("expected same-day dedup, got %d messages", len(sentTexts))
		}

		// Upstreams remain untouched (not disabled or deleted).
		if len(app.ConfigStore.Snapshot().Upstream) != 2 {
			t.Fatalf("scheduler must never delete upstreams")
		}
		// Admin settings API must never echo BotToken plaintext, blank save preserves it, clear removes it, bad token rejected.
		admin := loginToken(t, handler, "secret")
		getResp := doJSONRequest(t, handler, "GET", "/admin/api/settings", nil, admin)
		if strings.Contains(getResp.Body.String(), testToken) || !strings.Contains(getResp.Body.String(), "\"hasBotToken\":true") {
			t.Fatalf("settings leaked token or missing hasBotToken: %s", getResp.Body.String())
		}
		badTok := doJSONRequest(t, handler, "PUT", "/admin/api/settings", map[string]any{
			"keepalive": map[string]any{"botToken": "bad/token\ninjected: true"},
		}, admin)
		if badTok.Code != 400 {
			t.Fatalf("invalid bot token must be rejected with 400, got %d", badTok.Code)
		}
		// Deleting a proxy referenced by keepalive.proxyId must clear the binding cleanly (B3 fix).
		px := app.ConfigStore.Snapshot()
		px.Keepalive.ProxyID = "px-tg"
		if err := app.commitConfigSettingsOnly(px); err != nil {
			t.Fatal(err)
		}
		delPx := doJSONRequest(t, handler, "DELETE", "/admin/api/proxies/px-tg", nil, admin)
		if delPx.Code != 200 || app.ConfigStore.Snapshot().Keepalive.ProxyID != "" {
			t.Fatalf("deleting bound proxy must clear keepalive.proxyId: code=%d proxyId=%q", delPx.Code, app.ConfigStore.Snapshot().Keepalive.ProxyID)
		}
		putBlank := doJSONRequest(t, handler, "PUT", "/admin/api/settings", map[string]any{
			"keepalive": map[string]any{"enabled": true, "botToken": ""},
		}, admin)
		if putBlank.Code != 200 || app.ConfigStore.Snapshot().Keepalive.BotToken != testToken {
			t.Fatalf("blank token save did not preserve token: code=%d", putBlank.Code)
		}
		testResp := doJSONRequest(t, handler, "POST", "/admin/api/keepalive/test", map[string]any{}, admin)
		if testResp.Code != 200 || !strings.Contains(testResp.Body.String(), "\"success\":true") || strings.Contains(testResp.Body.String(), testToken) {
			t.Fatalf("keepalive test unexpected response: %d %s", testResp.Code, testResp.Body.String())
		}
		putClear := doJSONRequest(t, handler, "PUT", "/admin/api/settings", map[string]any{
			"keepalive": map[string]any{"clearBotToken": true},
		}, admin)
		if putClear.Code != 200 || app.ConfigStore.Snapshot().Keepalive.BotToken != "" {
			t.Fatalf("clearBotToken failed: %d", putClear.Code)
		}
		// B1 fix: disabling and re-enabling server-b (currently 13d idle / expired 3d) must reset baseline to healthy.
		if r := doJSONRequest(t, handler, "PUT", "/admin/api/upstream/server-b", map[string]any{"keepaliveEnabled": false}, admin); r.Code != 200 {
			t.Fatalf("disable server-b failed: %d %s", r.Code, r.Body.String())
		}
		if r := doJSONRequest(t, handler, "PUT", "/admin/api/upstream/server-b", map[string]any{"keepaliveEnabled": true, "keepaliveDays": 10}, admin); r.Code != 200 {
			t.Fatalf("re-enable server-b failed: %d %s", r.Code, r.Body.String())
		}
		if eval := evaluateKeepaliveStatus(app.ConfigStore.Snapshot().Upstream[1], app.ActivityStore.get("server-b"), bj21); eval.Status != "healthy" {
			t.Fatalf("re-enabling keepalive with stale pre-disable watch must reset baseline to healthy, got %+v", eval)
		}
	})
}
