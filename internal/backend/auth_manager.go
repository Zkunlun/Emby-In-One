package backend

// Tokens never expire — removed by explicit logout, admin password reset, or manual revocation.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type tokenInfo struct {
	UserID         string   `json:"userId"`
	Username       string   `json:"username"`
	Role           string   `json:"role"`
	AllowedServers []string `json:"allowedServers"`
	DeviceID       string   `json:"deviceId,omitempty"`
	CreatedAt      int64    `json:"createdAt"`
	AuthRevision   int64    `json:"authRevision,omitempty"`
}

func normalizeTokenAllowedServers(role string, allowedServers []string) []string {
	if role == "admin" {
		return nil
	}
	return append([]string{}, allowedServers...)
}

func (t *tokenInfo) UnmarshalJSON(data []byte) error {
	type rawTokenInfo struct {
		UserID         string          `json:"userId"`
		Username       string          `json:"username"`
		Role           string          `json:"role"`
		AllowedServers json.RawMessage `json:"allowedServers,omitempty"`
		DeviceID       string          `json:"deviceId,omitempty"`
		CreatedAt      int64           `json:"createdAt"`
		AuthRevision   int64           `json:"authRevision,omitempty"`
	}
	var raw rawTokenInfo
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	t.UserID = raw.UserID
	t.Username = raw.Username
	t.Role = raw.Role
	t.DeviceID = strings.TrimSpace(raw.DeviceID)
	t.CreatedAt = raw.CreatedAt
	t.AuthRevision = raw.AuthRevision

	if len(raw.AllowedServers) > 0 && string(raw.AllowedServers) != "null" {
		var strServers []string
		if err := json.Unmarshal(raw.AllowedServers, &strServers); err == nil {
			t.AllowedServers = strServers
		} else {
			var intServers []int
			if err := json.Unmarshal(raw.AllowedServers, &intServers); err == nil {
				t.AllowedServers = make([]string, len(intServers))
				for i, idx := range intServers {
					t.AllowedServers[i] = fmt.Sprintf("server-%d", idx)
				}
			}
		}
	}
	t.AllowedServers = normalizeTokenAllowedServers(t.Role, t.AllowedServers)
	return nil
}

type AuthManager struct {
	adminCredentialsMu sync.RWMutex // Orders admin token issuance against password changes.
	mu                 sync.RWMutex
	saveMu             sync.Mutex
	users              *UserStore
	configStore        *ConfigStore
	identity           *ClientIdentityService
	logger             *Logger
	tokenFile          string
	proxyUserID        string
	tokens             map[string]tokenInfo
}

func NewAuthManager(configStore *ConfigStore, identity *ClientIdentityService, logger *Logger, userStores ...*UserStore) (*AuthManager, error) {
	cfg := configStore.Snapshot()
	tokenFile := filepath.Join(cfg.DataDir, "tokens.json")
	if tokenFile == "" || tokenFile == "." || tokenFile == string(filepath.Separator) {
		tokenFile = filepath.Join(defaultDataDir(), "tokens.json")
	}
	// Warm the timing equalizer: leaving it to first use would make the very first
	// unknown-username login the slowest one, which is itself a signal.
	dummyPasswordHash()

	manager := &AuthManager{
		configStore: configStore,
		identity:    identity,
		logger:      logger,
		tokenFile:   tokenFile,
		tokens:      map[string]tokenInfo{},
		proxyUserID: randomHex(16),
	}
	if len(userStores) > 0 {
		manager.users = userStores[0]
	}
	if err := manager.ensureAdminPasswordHashed(); err != nil {
		return nil, err
	}
	if err := manager.load(); err != nil {
		return nil, err
	}
	if err := manager.save(); err != nil {
		return nil, err
	}
	return manager, nil
}

func (m *AuthManager) ensureAdminPasswordHashed() error {
	cfg := m.configStore.Snapshot()
	if IsHashedPassword(cfg.Admin.Password) {
		return nil
	}
	hashed, err := HashPassword(cfg.Admin.Password)
	if err != nil {
		return err
	}
	if err := m.configStore.Mutate(func(config *Config) error {
		config.Admin.Password = hashed
		return nil
	}); err != nil {
		return err
	}
	return m.configStore.Save()
}

func (m *AuthManager) load() error {
	if err := os.MkdirAll(filepath.Dir(m.tokenFile), 0o755); err != nil {
		return err
	}
	raw, err := os.ReadFile(m.tokenFile)
	if err != nil {
		if os.IsNotExist(err) {
			if m.logger != nil {
				m.logger.Infof("Token file not found, starting fresh: %s", m.tokenFile)
			}
			return nil
		}
		return err
	}
	payload := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return err
	}
	if rawProxy, ok := payload["_proxyUserId"]; ok {
		_ = json.Unmarshal(rawProxy, &m.proxyUserID)
		delete(payload, "_proxyUserId")
	}
	cfg := m.configStore.Snapshot()
	for token, rawToken := range payload {
		var info tokenInfo
		if err := json.Unmarshal(rawToken, &info); err == nil {
			if info.Role == "" && info.UserID == m.proxyUserID {
				info.Role = "admin"
			}
			info.AllowedServers = normalizeTokenAllowedServers(info.Role, info.AllowedServers)
			for i, s := range info.AllowedServers {
				var oldIdx int
				if n, _ := fmt.Sscanf(s, "server-%d", &oldIdx); n == 1 {
					if oldIdx >= 0 && oldIdx < len(cfg.Upstream) && cfg.Upstream[oldIdx].ID != "" {
						info.AllowedServers[i] = cfg.Upstream[oldIdx].ID
					}
				}
			}
			m.tokens[token] = info
		}
	}
	if m.logger != nil {
		m.logger.Infof("Loaded %d proxy token(s) from %s", len(m.tokens), m.tokenFile)
	}
	return nil
}

func (m *AuthManager) save() error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.mu.RLock()
	encoded, err := m.encodeTokensLocked()
	m.mu.RUnlock()
	if err != nil {
		return err
	}
	return WriteFileAtomic(m.tokenFile, encoded, PrivateFileMode())
}

// encodeTokensLocked requires at least a read lock on mu.
func (m *AuthManager) encodeTokensLocked() ([]byte, error) {
	payload := map[string]any{"_proxyUserId": m.proxyUserID}
	for token, info := range m.tokens {
		payload[token] = info
	}
	return json.MarshalIndent(payload, "", "  ")
}

// persistTokenMutation serializes token writers and restores the in-memory
// entries if their new state cannot be persisted.
func (m *AuthManager) persistTokenMutation(change func() (rollback func())) error {
	m.saveMu.Lock()
	m.mu.Lock()
	rollback := change()
	if rollback == nil {
		m.mu.Unlock()
		m.saveMu.Unlock()
		return nil
	}
	encoded, err := m.encodeTokensLocked()
	m.mu.Unlock()
	if err == nil {
		err = WriteFileAtomic(m.tokenFile, encoded, PrivateFileMode())
	}
	if err != nil {
		m.mu.Lock()
		rollback()
		m.mu.Unlock()
	}
	m.saveMu.Unlock()
	if err != nil && m.logger != nil {
		m.logger.Errorf("Could not persist proxy tokens: %v", err)
	}
	return err
}

func (m *AuthManager) storeToken(token string, info tokenInfo) error {
	return m.persistTokenMutation(func() func() {
		m.tokens[token] = info
		return func() { delete(m.tokens, token) }
	})
}

func optionalTokenDeviceID(deviceIDs []string) string {
	if len(deviceIDs) == 0 {
		return ""
	}
	return strings.TrimSpace(deviceIDs[0])
}

func (m *AuthManager) Authenticate(username, password string, deviceID ...string) (map[string]any, bool, error) {
	cfg := m.configStore.Snapshot()
	if username != cfg.Admin.Username {
		// Spend the same scrypt time a real check would, so the response does not confirm
		// which account name the administrator uses.
		spendVerifyTime(password)
		return nil, false, nil
	}
	if !VerifyPassword(password, cfg.Admin.Password) {
		return nil, false, nil
	}
	m.adminCredentialsMu.RLock()
	defer m.adminCredentialsMu.RUnlock()
	if m.configStore.Snapshot().Admin != cfg.Admin {
		return nil, false, nil
	}
	token := randomHex(16)
	info := tokenInfo{UserID: m.proxyUserID, Username: username, Role: "admin", DeviceID: optionalTokenDeviceID(deviceID), CreatedAt: time.Now().UnixMilli()}
	if err := m.storeToken(token, info); err != nil {
		return nil, false, err
	}
	response := map[string]any{
		"User":        m.BuildUserObject(),
		"AccessToken": token,
		"ServerId":    cfg.Server.ID,
		"SessionInfo": map[string]any{
			"UserId":                m.proxyUserID,
			"UserName":              username,
			"ServerId":              cfg.Server.ID,
			"Id":                    randomHex(16),
			"DeviceId":              "proxy",
			"DeviceName":            "Proxy Session",
			"Client":                "Emby Aggregator",
			"ApplicationVersion":    "1.0.0",
			"SupportsRemoteControl": false,
			"PlayableMediaTypes":    []string{"Audio", "Video"},
			"SupportedCommands":     []any{},
		},
	}
	return response, true, nil
}

// HasIssuedToken reports whether token is a proxy token this manager issued.
// It is a membership question, so it does not run ValidateToken's logging or
// return the token's owner.
func (m *AuthManager) HasIssuedToken(value string) bool {
	if value == "" {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.tokens[value]
	return ok
}

// UserIDForToken returns the user a proxy token belongs to, without the logging
// side effects of ValidateToken.
func (m *AuthManager) UserIDForToken(value string) (string, bool) {
	if value == "" {
		return "", false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	info, ok := m.tokens[value]
	if !ok {
		return "", false
	}
	return info.UserID, true
}

func (m *AuthManager) ValidateToken(token string) *tokenInfo {
	if token == "" {
		return nil
	}
	m.mu.RLock()
	info, ok := m.tokens[token]
	knownTokens := len(m.tokens)
	m.mu.RUnlock()
	if !ok {
		if m.logger != nil {
			m.logger.Debugf("Token rejected (not found), known tokens=%d", knownTokens)
		}
		return nil
	}
	if info.Role != "admin" && m.users != nil {
		user := m.users.Get(info.UserID)
		if user == nil || !user.Enabled || user.AuthRevision != info.AuthRevision {
			return nil
		}
	}
	infoCopy := info
	return &infoCopy
}

func (m *AuthManager) RevokeToken(token string) bool {
	revoked, _ := m.RevokeTokenDurably(token)
	return revoked
}

func (m *AuthManager) RevokeTokenDurably(token string) (bool, error) {
	if token == "" {
		return false, nil
	}
	var revoked bool
	err := m.persistTokenMutation(func() func() {
		info, ok := m.tokens[token]
		if !ok {
			return nil
		}
		revoked = true
		delete(m.tokens, token)
		return func() { m.tokens[token] = info }
	})
	if err != nil {
		return false, err
	}
	if revoked && m.identity != nil {
		m.identity.DeleteCaptured(token)
	}
	return revoked, nil
}

func (m *AuthManager) RevokeAllTokens() {
	_ = m.RevokeAllTokensDurably()
}

func (m *AuthManager) RevokeAllTokensDurably() error {
	return m.revokeMatchingTokens(func(tokenInfo) bool { return true })
}

func (m *AuthManager) revokeMatchingTokens(matches func(tokenInfo) bool) error {
	removed := make(map[string]tokenInfo)
	err := m.persistTokenMutation(func() func() {
		for token, info := range m.tokens {
			if matches(info) {
				removed[token] = info
				delete(m.tokens, token)
			}
		}
		return func() {
			for token, info := range removed {
				m.tokens[token] = info
			}
		}
	})
	if err != nil {
		return err
	}
	if m.identity != nil {
		for token := range removed {
			m.identity.DeleteCaptured(token)
		}
	}
	return nil
}

// AuthenticateUser generates a token for an already-verified user from UserStore.
func (m *AuthManager) AuthenticateUser(user *User, hasPassword bool, deviceID ...string) (map[string]any, string, error) {
	if user == nil || !user.Enabled {
		return nil, "", fmt.Errorf("user authorization is unavailable")
	}
	if m.users != nil {
		current := m.users.Get(user.ID)
		if current == nil || !current.Enabled || current.AuthRevision != user.AuthRevision {
			return nil, "", fmt.Errorf("user authorization changed")
		}
	}
	token := randomHex(16)
	info := tokenInfo{
		UserID:         user.ID,
		Username:       user.Username,
		Role:           "user",
		AllowedServers: normalizeTokenAllowedServers("user", user.AllowedServers),
		AuthRevision:   user.AuthRevision,
		DeviceID:       optionalTokenDeviceID(deviceID),
		CreatedAt:      time.Now().UnixMilli(),
	}
	if err := m.storeToken(token, info); err != nil {
		return nil, "", err
	}
	cfg := m.configStore.Snapshot()
	response := map[string]any{
		"User":        m.BuildUserObjectForUser(user, hasPassword),
		"AccessToken": token,
		"ServerId":    cfg.Server.ID,
		"SessionInfo": map[string]any{
			"UserId":                user.ID,
			"UserName":              user.Username,
			"ServerId":              cfg.Server.ID,
			"Id":                    randomHex(16),
			"DeviceId":              "proxy",
			"DeviceName":            "Proxy Session",
			"Client":                "Emby Aggregator",
			"ApplicationVersion":    "1.0.0",
			"SupportsRemoteControl": false,
			"PlayableMediaTypes":    []string{"Audio", "Video"},
			"SupportedCommands":     []any{},
		},
	}
	return response, token, nil
}

// BuildUserObjectForUser returns an Emby-compatible User object for a regular user.
func (m *AuthManager) BuildUserObjectForUser(user *User, hasPassword bool) map[string]any {
	cfg := m.configStore.Snapshot()
	return map[string]any{
		"Name":                      user.Username,
		"ServerId":                  cfg.Server.ID,
		"Id":                        user.ID,
		"HasPassword":               hasPassword,
		"HasConfiguredPassword":     hasPassword,
		"HasConfiguredEasyPassword": false,
		"EnableAutoLogin":           false,
		"Policy": map[string]any{
			"IsAdministrator":                false,
			"IsHidden":                       false,
			"IsDisabled":                     false,
			"EnableUserPreferenceAccess":     true,
			"EnableContentDownloading":       true,
			"EnableRemoteAccess":             true,
			"EnableLiveTvAccess":             true,
			"EnableLiveTvManagement":         false,
			"EnableMediaPlayback":            true,
			"EnableAudioPlaybackTranscoding": true,
			"EnableVideoPlaybackTranscoding": true,
			"EnablePlaybackRemuxing":         true,
			"EnableContentDeletion":          false,
			"EnableSyncTranscoding":          true,
			"EnableMediaConversion":          true,
			"EnableAllDevices":               true,
			"EnableAllChannels":              true,
			"EnableAllFolders":               true,
			"EnablePublicSharing":            true,
			"InvalidLoginAttemptCount":       0,
			"RemoteClientBitrateLimit":       0,
		},
		"Configuration": map[string]any{
			"PlayDefaultAudioTrack":      true,
			"DisplayMissingEpisodes":     false,
			"EnableLocalPassword":        false,
			"HidePlayedInLatest":         true,
			"RememberAudioSelections":    true,
			"RememberSubtitleSelections": true,
			"EnableNextEpisodeAutoPlay":  true,
		},
	}
}

// RevokeTokensByUserID removes all tokens belonging to a specific user.
func (m *AuthManager) RevokeTokensByUserID(userID string) {
	_ = m.RevokeTokensByUserIDDurably(userID)
}

func (m *AuthManager) RevokeTokensByUserIDDurably(userID string) error {
	return m.revokeMatchingTokens(func(info tokenInfo) bool { return info.UserID == userID })
}

func (m *AuthManager) ProxyUserID() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.proxyUserID
}

// clientFacingUserID is the user ID EIO reports back to a client for the current
// request. An authenticated proxy user sees its own ID; only public or internal
// paths with no proxy user fall back to the global admin placeholder.
func (a *App) clientFacingUserID(reqCtx *RequestContext) string {
	if reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.UserID != "" {
		return reqCtx.ProxyUser.UserID
	}
	if a.Auth == nil {
		return ""
	}
	return a.Auth.ProxyUserID()
}

func (m *AuthManager) BuildUserObject() map[string]any {
	cfg := m.configStore.Snapshot()
	return map[string]any{
		"Name":                      cfg.Admin.Username,
		"ServerId":                  cfg.Server.ID,
		"Id":                        m.ProxyUserID(),
		"HasPassword":               true,
		"HasConfiguredPassword":     true,
		"HasConfiguredEasyPassword": false,
		"EnableAutoLogin":           false,
		"Policy": map[string]any{
			"IsAdministrator":                true,
			"IsHidden":                       false,
			"IsDisabled":                     false,
			"EnableUserPreferenceAccess":     true,
			"EnableContentDownloading":       true,
			"EnableRemoteAccess":             true,
			"EnableLiveTvAccess":             true,
			"EnableLiveTvManagement":         true,
			"EnableMediaPlayback":            true,
			"EnableAudioPlaybackTranscoding": true,
			"EnableVideoPlaybackTranscoding": true,
			"EnablePlaybackRemuxing":         true,
			"EnableContentDeletion":          false,
			"EnableSyncTranscoding":          true,
			"EnableMediaConversion":          true,
			"EnableAllDevices":               true,
			"EnableAllChannels":              true,
			"EnableAllFolders":               true,
			"EnablePublicSharing":            true,
			"InvalidLoginAttemptCount":       0,
			"RemoteClientBitrateLimit":       0,
		},
		"Configuration": map[string]any{
			"PlayDefaultAudioTrack":      true,
			"DisplayMissingEpisodes":     false,
			"EnableLocalPassword":        false,
			"HidePlayedInLatest":         true,
			"RememberAudioSelections":    true,
			"RememberSubtitleSelections": true,
			"EnableNextEpisodeAutoPlay":  true,
		},
	}
}
