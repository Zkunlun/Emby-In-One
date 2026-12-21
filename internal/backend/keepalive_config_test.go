package backend

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestKeepaliveConfigLegacyCompatAndRoundTrip(t *testing.T) {
	legacyYAML := `
server:
  port: 8096
  name: 'Test'
  id: 'srv-1'
admin:
  username: 'admin'
  password: 'hashed-password'
playback:
  mode: 'proxy'
keepalive:
  enabled: true
  thresholdDays: 7
upstream:
  - id: 'u1'
    name: 'SNTP'
    url: 'https://sntp.example.com'
    apiKey: 'k1'
`
	cfg, err := parseConfigYAML(legacyYAML)
	if err != nil {
		t.Fatalf("legacy config should parse without error: %v", err)
	}
	if !cfg.Keepalive.Enabled {
		t.Fatalf("expected keepalive.enabled=true")
	}
	if cfg.Upstream[0].KeepaliveEnabled || cfg.Upstream[0].KeepaliveDays != 0 {
		t.Fatalf("legacy upstream should default to keepalive disabled: %+v", cfg.Upstream[0])
	}

	cfg.Keepalive.BotToken = "123456:SECRET_TOKEN_XYZ"
	cfg.Keepalive.ChatIDs = []string{"111", "-100222"}
	cfg.Keepalive.ProxyID = "px1"
	cfg.Upstream[0].KeepaliveEnabled = true
	cfg.Upstream[0].KeepaliveDays = 20

	rendered := renderConfigYAML(cfg)
	if strings.Contains(rendered, "thresholdDays") {
		t.Fatalf("rendered YAML must drop legacy thresholdDays: %s", rendered)
	}
	reparsed, err := parseConfigYAML(rendered)
	if err != nil {
		t.Fatalf("reparsed YAML error: %v", err)
	}
	if reparsed.Keepalive.BotToken != cfg.Keepalive.BotToken ||
		reparsed.Keepalive.ProxyID != "px1" ||
		len(reparsed.Keepalive.ChatIDs) != 2 ||
		reparsed.Keepalive.ChatIDs[0] != "111" ||
		reparsed.Keepalive.ChatIDs[1] != "-100222" {
		t.Fatalf("keepalive round-trip mismatch: %+v", reparsed.Keepalive)
	}
	if !reparsed.Upstream[0].KeepaliveEnabled || reparsed.Upstream[0].KeepaliveDays != 20 {
		t.Fatalf("upstream keepalive round-trip mismatch: %+v", reparsed.Upstream[0])
	}
}

func TestKeepaliveUpstreamValidation(t *testing.T) {
	base := UpstreamConfig{
		ID:               "u1",
		Name:             "SNTP",
		URL:              "https://sntp.example.com",
		APIKey:           "k1",
		PlaybackMode:     "proxy",
		SpoofClient:      "none",
		KeepaliveEnabled: true,
	}
	for _, days := range []int{0, -1, 366} {
		d := base
		d.KeepaliveDays = days
		if err := validateUpstreamDraft(d); err == nil {
			t.Errorf("expected validation error for keepaliveDays=%d", days)
		}
	}
	for _, days := range []int{1, 20, 365} {
		d := base
		d.KeepaliveDays = days
		if err := validateUpstreamDraft(d); err != nil {
			t.Errorf("unexpected validation error for keepaliveDays=%d: %v", days, err)
		}
	}
	off := base
	off.KeepaliveEnabled = false
	off.KeepaliveDays = 0
	if err := validateUpstreamDraft(off); err != nil {
		t.Errorf("disabled keepalive should allow days=0: %v", err)
	}
}

func TestEvaluateKeepaliveStatusBoundaries(t *testing.T) {
	baseTime := time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC)
	sntp := UpstreamConfig{ID: "sntp", Name: "SNTP", KeepaliveEnabled: true, KeepaliveDays: 20}
	row := upstreamWatchActivity{lastWatchAt: baseTime.UnixMilli()}

	cases := []struct {
		elapsedDays int
		wantStatus  string
		wantRemain  int
	}{
		{0, "healthy", 20},
		{16, "healthy", 4},
		{17, "warning", 3},
		{18, "warning", 2},
		{19, "warning", 1},
		{20, "today", 0},
		{21, "expired", -1},
		{25, "expired", -5},
	}
	for _, tc := range cases {
		now := baseTime.Add(time.Duration(tc.elapsedDays) * 24 * time.Hour)
		got := evaluateKeepaliveStatus(sntp, row, now)
		if got.Status != tc.wantStatus || got.RemainingDays == nil || *got.RemainingDays != tc.wantRemain {
			t.Errorf("elapsed=%d: got (%s, %v), want (%s, %d)", tc.elapsedDays, got.Status, got.RemainingDays, tc.wantStatus, tc.wantRemain)
		}
	}

	short := UpstreamConfig{ID: "short", Name: "Short", KeepaliveEnabled: true, KeepaliveDays: 2}
	for _, tc := range []struct {
		elapsedDays int
		wantStatus  string
		wantRemain  int
	}{
		{0, "warning", 2},
		{1, "warning", 1},
		{2, "today", 0},
		{3, "expired", -1},
	} {
		now := baseTime.Add(time.Duration(tc.elapsedDays) * 24 * time.Hour)
		got := evaluateKeepaliveStatus(short, row, now)
		if got.Status != tc.wantStatus || got.RemainingDays == nil || *got.RemainingDays != tc.wantRemain {
			t.Errorf("short elapsed=%d: got (%s, %v), want (%s, %d)", tc.elapsedDays, got.Status, got.RemainingDays, tc.wantStatus, tc.wantRemain)
		}
	}

	disabled := UpstreamConfig{ID: "off", Name: "Off", KeepaliveEnabled: false, KeepaliveDays: 20}
	if got := evaluateKeepaliveStatus(disabled, row, baseTime.Add(30*24*time.Hour)); got.Status != "disabled" {
		t.Fatalf("disabled upstream status = %s, want disabled", got.Status)
	}
}

func TestActivityStoreLegacyMigrationAndBaseline(t *testing.T) {
	db, err := openSQLite(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer closeSQLite(db)
	// Simulate V1.4.25 schema without baseline_at.
	if err := db.writeParams(`CREATE TABLE upstream_watch_activity (
		server_id TEXT PRIMARY KEY, last_watch_at INTEGER NOT NULL DEFAULT 0,
		last_event_kind TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	if err := db.writeParams(`INSERT INTO upstream_watch_activity VALUES ('s1', 1000, 'progress', 1000)`); err != nil {
		t.Fatal(err)
	}
	if err := db.writeParams(`INSERT INTO upstream_watch_activity VALUES ('sv', 2000, 'verified_progress', 2000)`); err != nil {
		t.Fatal(err)
	}
	store, err := newUpstreamActivityStore(db)
	if err != nil {
		t.Fatalf("migration failed: %v", err)
	}
	if got := store.get("s1"); got.lastWatchAt != 0 || got.lastEventKind != "" || got.baselineAt != 0 {
		t.Fatalf("legacy unverified row must be cleared on migration: %+v", got)
	}
	if got := store.get("sv"); got.lastWatchAt != 2000 || got.lastEventKind != "verified_progress" {
		t.Fatalf("verified row must survive migration: %+v", got)
	}
	if err := store.EnsureBaseline("s2", 5000); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureBaseline("sv", 5000); err != nil {
		t.Fatal(err)
	}
	if store.get("s2").baselineAt != 5000 || store.get("sv").baselineAt != 0 {
		t.Fatalf("baseline rule mismatch: sv=%+v s2=%+v", store.get("sv"), store.get("s2"))
	}
	if err := store.ResetBaseline("s2", 9000); err != nil {
		t.Fatal(err)
	}
	if err := store.SetLastRemindedDate("2026-12-21"); err != nil {
		t.Fatal(err)
	}
	reopened, err := newUpstreamActivityStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.get("s2").baselineAt != 9000 {
		t.Fatalf("reset baseline did not persist: %+v", reopened.get("s2"))
	}
	if d, err := reopened.LastRemindedDate(); err != nil || d != "2026-12-21" {
		t.Fatalf("last_reminded_date = %q, err=%v", d, err)
	}
}
