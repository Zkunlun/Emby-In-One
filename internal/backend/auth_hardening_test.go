package backend

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

var hashedPasswordPattern = regexp.MustCompile(`(?i)^[0-9a-f]{32}:[0-9a-f]{128}$`)

func TestStartupHashesPlaintextPasswordBeforeFirstLogin(t *testing.T) {
	config := strings.Replace(parityConfigWithUpstreams(""), `password: "secret"`, `password: "plain-password"`, 1)
	dir := prepareTempWorkspace(t, config, nil)
	chdirForTest(t, dir)
	_, _ = newTestApp(t)

	raw, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	if err != nil {
		t.Fatalf("read config after startup: %v", err)
	}
	parsed, err := parseConfigYAML(string(raw))
	if err != nil {
		t.Fatalf("parse config after startup: %v", err)
	}
	if parsed.Admin.Password == "plain-password" {
		t.Fatalf("admin password remained plaintext after startup")
	}
	if !hashedPasswordPattern.MatchString(parsed.Admin.Password) {
		t.Fatalf("admin password = %q, want hashed salt:digest format", parsed.Admin.Password)
	}
}

func TestColonContainingPlaintextPasswordStillAuthenticates(t *testing.T) {
	config := strings.Replace(parityConfigWithUpstreams(""), `password: "secret"`, `password: "colon:plain"`, 1)
	withTempAppPrepared(t, config, nil, func(app *App, handler http.Handler, dir string) {
		token := loginToken(t, handler, "colon:plain")
		if token == "" {
			t.Fatalf("expected colon plaintext password login to succeed")
		}
	})
}

func TestTokenFileWrittenWith0600OnUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file mode assertion is not reliable on Windows")
	}
	withTempAppPrepared(t, parityConfigWithUpstreams(""), nil, func(app *App, handler http.Handler, dir string) {
		_ = loginToken(t, handler, "secret")
		info, err := os.Stat(filepath.Join(dir, "data", "tokens.json"))
		if err != nil {
			t.Fatalf("stat tokens.json: %v", err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("tokens.json mode = %#o, want 0600", got)
		}
	})
}

func TestConfigSaveUsesAtomicReplace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("atomic replacement identity assertion is not reliable on Windows")
	}
	dir := prepareTempWorkspace(t, parityConfigWithUpstreams(""), nil)
	chdirForTest(t, dir)
	_, handler := newTestApp(t)
	configPath := filepath.Join(dir, "config.yaml")

	beforeInfo, err := os.Stat(configPath)
	if err != nil {
		t.Fatalf("stat before save: %v", err)
	}

	token := loginToken(t, handler, "secret")
	rr := doJSONRequest(t, handler, "PUT", "/admin/api/settings", map[string]any{"serverName": "Atomic Name"}, token)
	if rr.Code != 200 {
		t.Fatalf("settings update status = %d, body=%s", rr.Code, rr.Body.String())
	}

	afterInfo, err := os.Stat(configPath)
	if err != nil {
		t.Fatalf("stat after save: %v", err)
	}
	if os.SameFile(beforeInfo, afterInfo) {
		t.Fatalf("config file identity did not change; expected atomic replace")
	}

	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config after save: %v", err)
	}
	// yamlStr renders scalars single-quoted; this test never ran on Windows
	// (skipped above), so the stale double-quote expectation only surfaced
	// on the first Linux CI run.
	if !strings.Contains(string(raw), `name: 'Atomic Name'`) {
		t.Fatalf("updated config missing server name: %s", string(raw))
	}
}

func TestAuthPersistenceFailureRollsBack(t *testing.T) {
	withTempAppPrepared(t, parityConfigWithUpstreams(""), nil, func(app *App, handler http.Handler, dir string) {
		token := phase6LLoginToken(t, handler, "admin", "secret", "fixture-device")
		user, err := app.UserStore.Create("fixture-user", "fixture-password", nil)
		if err != nil {
			t.Fatal(err)
		}
		userToken := phase6LLoginToken(t, handler, user.Username, "fixture-password", "fixture-user-device")
		persistedPath := app.Auth.tokenFile
		before, err := os.ReadFile(persistedPath)
		if err != nil {
			t.Fatal(err)
		}
		// A nonempty directory cannot be replaced by an atomic file write.
		app.Auth.tokenFile = filepath.Join(dir, "data")
		defer func() { app.Auth.tokenFile = persistedPath }()
		oldPassword := app.ConfigStore.Snapshot().Admin.Password
		tests := []struct {
			name string
			run  func(t *testing.T)
		}{
			{"logout", func(t *testing.T) {
				rr := doJSONRequest(t, handler, http.MethodPost, "/admin/api/logout", nil, token)
				if rr.Code != http.StatusInternalServerError {
					t.Errorf("logout status = %d, want 500", rr.Code)
				}
			}},
			{"password change", func(t *testing.T) {
				rr := doJSONRequest(t, handler, http.MethodPut, "/admin/api/settings", map[string]any{"adminPassword": "fixture-new-password", "currentPassword": "secret"}, token)
				if rr.Code != http.StatusInternalServerError {
					t.Errorf("settings status = %d, want 500", rr.Code)
				}
				raw, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
				if err != nil {
					t.Fatal(err)
				}
				cfg, err := parseConfigYAML(string(raw))
				if err != nil || cfg.Admin.Password != oldPassword || app.ConfigStore.Snapshot().Admin.Password != oldPassword {
					t.Error("password change left config modified after token write failure")
				}
			}},
			{"user revocation", func(t *testing.T) {
				if err := app.Auth.revokeUsersDurably([]string{user.ID}); err == nil {
					t.Error("user revocation did not report write failure")
				}
			}},
			{"admin login", func(t *testing.T) {
				if _, ok, err := app.Auth.Authenticate("admin", "secret"); ok || err == nil {
					t.Error("admin login did not report write failure")
				}
			}},
			{"regular user login", func(t *testing.T) {
				if _, _, err := app.Auth.AuthenticateUser(user, true); err == nil {
					t.Error("regular user login did not report write failure")
				}
			}},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				tc.run(t)
				after, err := os.ReadFile(persistedPath)
				if err != nil || !bytes.Equal(after, before) {
					t.Error("persisted token file changed after failed write")
				}
				app.Auth.mu.RLock()
				count := len(app.Auth.tokens)
				app.Auth.mu.RUnlock()
				if count != 2 || app.Auth.ValidateToken(token) == nil || app.Auth.ValidateToken(userToken) == nil {
					t.Error("in-memory token set changed after failed write")
				}
				if app.Identity.GetCaptured(token).Get("X-Emby-Device-Id") != "fixture-device" ||
					app.Identity.GetCaptured(userToken).Get("X-Emby-Device-Id") != "fixture-user-device" {
					t.Error("captured identity lost after failed write")
				}
			})
		}
	})
}

func TestAdminPasswordConfigFailureKeepsTokensRevoked(t *testing.T) {
	withTempAppPrepared(t, parityConfigWithUpstreams(""), nil, func(app *App, handler http.Handler, dir string) {
		token := phase6LLoginToken(t, handler, "admin", "secret", "fixture-device")
		cfg := app.ConfigStore.Snapshot()
		broken := cfg
		broken.Path = filepath.Join(dir, "data")
		app.ConfigStore.Replace(broken)
		defer app.ConfigStore.Replace(cfg)

		rr := doJSONRequest(t, handler, http.MethodPut, "/admin/api/settings", map[string]any{
			"adminPassword": "fixture-new-password", "currentPassword": "secret",
		}, token)
		if rr.Code != http.StatusInternalServerError || app.ConfigStore.Snapshot().Admin != cfg.Admin {
			t.Fatalf("failed config write returned %d or changed admin credentials", rr.Code)
		}
		if app.Auth.ValidateToken(token) != nil {
			t.Fatal("config write failure restored a durably revoked token")
		}
		reloaded, err := NewAuthManager(app.ConfigStore, nil, nil)
		if err != nil || reloaded.ValidateToken(token) != nil {
			t.Fatal("revoked token survived on disk")
		}
	})
}
