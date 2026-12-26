package backend

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	minResumeRetentionDays = 0
	maxResumeRetentionDays = 3650
)

type User struct {
	ID                  string
	Username            string
	PasswordHash        string `json:"-"` // scrypt hash used for authentication
	PasswordSecret      string `json:"-"` // AES-GCM encrypted recoverable password
	Enabled             bool
	AllowedServers      []string
	CreatedAt           int64 // Unix milliseconds
	AuthRevision        int64 `json:"-"` // Durable authorization generation; old users start at zero.
	ResumeRetentionDays int
}

type UserStore struct {
	db      *sqliteDB
	secrets *passwordSecretCipher
	mu      sync.RWMutex
	users   map[string]*User // key: User.ID
	byName  map[string]*User // key: lowercase(Username)
	logger  *Logger
}

// ServerGrantLimits maps an upstream server ID to the maximum number of regular
// users that may hold an explicit grant. A missing entry or a value <= 0 means
// unlimited. Callers are responsible for validating that requested server IDs
// exist in the current configuration.
type ServerGrantLimits map[string]int

func NewUserStore(db *sqliteDB, logger *Logger) (*UserStore, error) {
	if db == nil {
		return nil, fmt.Errorf("user_store: SQLite database handle is nil")
	}
	if err := db.exec(`
		PRAGMA foreign_keys = ON;
		CREATE TABLE IF NOT EXISTS users (
			id TEXT PRIMARY KEY,
			username TEXT UNIQUE NOT NULL COLLATE NOCASE,
			password_hash TEXT NOT NULL,
			password_secret TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 1,
			created_at INTEGER NOT NULL,
			auth_revision INTEGER NOT NULL DEFAULT 0,
			resume_retention_days INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE IF NOT EXISTS user_servers (
			user_id TEXT NOT NULL,
			server_id TEXT NOT NULL,
			PRIMARY KEY (user_id, server_id),
			FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
		);
	`); err != nil {
		return nil, fmt.Errorf("user_store: create tables: %w", err)
	}
	hasRevision, err := tableHasColumn(db, "users", "auth_revision")
	if err != nil {
		return nil, err
	}
	if !hasRevision {
		if err := db.writeParams(`ALTER TABLE users ADD COLUMN auth_revision INTEGER NOT NULL DEFAULT 0`); err != nil {
			return nil, err
		}
	}
	hasResumeRetention, err := tableHasColumn(db, "users", "resume_retention_days")
	if err != nil {
		return nil, err
	}
	if !hasResumeRetention {
		if err := db.writeParams(`ALTER TABLE users ADD COLUMN resume_retention_days INTEGER NOT NULL DEFAULT 0`); err != nil {
			return nil, err
		}
	}
	hasEncryptedSecrets, err := userPasswordSecretsExist(db)
	if err != nil {
		return nil, fmt.Errorf("user_store: inspect password secrets: %w", err)
	}
	secrets, err := loadOrCreatePasswordSecretCipher(filepath.Dir(db.path), hasEncryptedSecrets)
	if err != nil {
		return nil, fmt.Errorf("user_store: initialize password secrets: %w", err)
	}
	store := &UserStore{
		db:      db,
		secrets: secrets,
		users:   make(map[string]*User),
		byName:  make(map[string]*User),
		logger:  logger,
	}
	if err := store.loadAll(); err != nil {
		return nil, fmt.Errorf("user_store: load: %w", err)
	}
	if logger != nil {
		logger.Infof("UserStore initialized: %d user(s) loaded", len(store.users))
	}
	return store, nil
}

func (s *UserStore) loadAll() error {
	s.users = make(map[string]*User)
	s.byName = make(map[string]*User)

	stmt, err := s.db.prepare(`SELECT id, username, password_hash, password_secret, enabled, created_at, auth_revision, resume_retention_days FROM users`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	for {
		hasRow, err := stmt.step()
		if err != nil {
			return err
		}
		if !hasRow {
			break
		}
		user := &User{
			ID:                  stmt.columnText(0),
			Username:            stmt.columnText(1),
			PasswordHash:        stmt.columnText(2),
			PasswordSecret:      stmt.columnText(3),
			Enabled:             stmt.columnInt(4) != 0,
			AllowedServers:      []string{},
			CreatedAt:           stmt.columnInt64(5),
			AuthRevision:        stmt.columnInt64(6),
			ResumeRetentionDays: stmt.columnInt(7),
		}
		if _, err := s.passwordPlaintext(user); err != nil {
			return fmt.Errorf("user %s password secret: %w", user.ID, err)
		}
		s.users[user.ID] = user
		s.byName[strings.ToLower(user.Username)] = user
	}

	stmtServers, err := s.db.prepare(`SELECT user_id, server_id FROM user_servers ORDER BY server_id`)
	if err != nil {
		return err
	}
	defer stmtServers.finalize()
	for {
		hasRow, err := stmtServers.step()
		if err != nil {
			return err
		}
		if !hasRow {
			break
		}
		userID := stmtServers.columnText(0)
		serverID := stmtServers.columnText(1)
		if user, ok := s.users[userID]; ok {
			user.AllowedServers = append(user.AllowedServers, serverID)
		}
	}
	return nil
}

func (s *UserStore) Create(username, password string, allowedServers []string) (*User, error) {
	return s.CreateWithServerLimits(username, password, allowedServers, nil)
}

// CreateWithServerLimits creates a user and all of its explicit upstream grants
// atomically with respect to authorization capacity. Password hashing runs
// outside the store lock after a fast read-locked precheck; the store write lock
// then re-validates uniqueness and capacity alongside the SQLite transaction, so
// concurrent creators cannot both observe the same final free slot and
// over-allocate it.
func (s *UserStore) CreateWithServerLimits(username, password string, allowedServers []string, limits ServerGrantLimits) (*User, error) {
	allowedServers = uniqueServerIDs(allowedServers)
	if err := s.precheckCreate(username, allowedServers, limits); err != nil {
		return nil, err
	}
	hashed, err := HashPassword(password)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}
	return s.createWithServerLimitsPrehashed(username, password, hashed, allowedServers, limits)
}

func (s *UserStore) precheckCreate(username string, allowedServers []string, limits ServerGrantLimits) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if _, exists := s.byName[strings.ToLower(username)]; exists {
		return fmt.Errorf("username already exists")
	}
	return s.validateCreateCapacityLocked(allowedServers, limits)
}

func validateResumeRetentionDays(days int) error {
	if days < minResumeRetentionDays || days > maxResumeRetentionDays {
		return fmt.Errorf("继续播放保留天数必须为 %d–%d 的整数（0 表示不限）", minResumeRetentionDays, maxResumeRetentionDays)
	}
	return nil
}

func (s *UserStore) createWithServerLimitsPrehashed(username, password, hashed string, allowedServers []string, limits ServerGrantLimits) (*User, error) {
	return s.createWithServerLimitsPrehashedAndRetention(username, password, hashed, allowedServers, limits, 0)
}

func (s *UserStore) createWithServerLimitsPrehashedAndRetention(username, password, hashed string, allowedServers []string, limits ServerGrantLimits, resumeRetentionDays int) (*User, error) {
	if err := validateResumeRetentionDays(resumeRetentionDays); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	allowedServers = uniqueServerIDs(allowedServers)

	if _, exists := s.byName[strings.ToLower(username)]; exists {
		return nil, fmt.Errorf("username already exists")
	}
	if err := s.validateCreateCapacityLocked(allowedServers, limits); err != nil {
		return nil, err
	}
	if hashed == "" {
		return nil, fmt.Errorf("hash password: missing precomputed hash")
	}

	id := randomHex(16)
	secret, err := s.secrets.encrypt(id, password)
	if err != nil {
		return nil, fmt.Errorf("encrypt password: %w", err)
	}
	now := time.Now().UnixMilli()

	if err := s.db.withWriteTx(func() error {
		if err := s.db.execParams(
			`INSERT INTO users (id, username, password_hash, password_secret, enabled, created_at, resume_retention_days) VALUES (?, ?, ?, ?, 1, ?, ?)`,
			id, username, hashed, secret, now, resumeRetentionDays,
		); err != nil {
			return err
		}
		return s.replaceAllowedServersParams(id, allowedServers)
	}); err != nil {
		return nil, err
	}

	user := &User{
		ID:                  id,
		Username:            username,
		PasswordHash:        hashed,
		PasswordSecret:      secret,
		Enabled:             true,
		AllowedServers:      append([]string{}, allowedServers...),
		CreatedAt:           now,
		ResumeRetentionDays: resumeRetentionDays,
	}
	s.users[id] = user
	s.byName[strings.ToLower(username)] = user
	return user, nil
}

// validateCreateCapacityLocked checks every distinct requested grant against the
// current in-memory assignment count. The caller must hold s.mu for reading
// (fast-fail precheck) or writing (authoritative check held until commit).
func (s *UserStore) validateCreateCapacityLocked(allowedServers []string, limits ServerGrantLimits) error {
	seen := make(map[string]struct{}, len(allowedServers))
	for _, serverID := range allowedServers {
		if serverID == "" {
			continue
		}
		if _, duplicate := seen[serverID]; duplicate {
			continue
		}
		seen[serverID] = struct{}{}

		limit, limited := limits[serverID]
		if !limited || limit <= 0 {
			continue
		}
		assigned := s.countUsersForServerLocked(serverID)
		if assigned >= limit {
			return newUpstreamCapacityFullError(serverID, limit, assigned)
		}
	}
	return nil
}

func (s *UserStore) Authenticate(username, password string) *User {
	s.mu.RLock()
	defer s.mu.RUnlock()

	user, ok := s.byName[strings.ToLower(username)]
	if !ok || !user.Enabled {
		// Same reason as AuthManager.Authenticate: an unknown or disabled account must not
		// answer faster than a wrong password.
		spendVerifyTime(password)
		return nil
	}
	if !VerifyPassword(password, user.PasswordHash) {
		return nil
	}
	// Return a copy
	return s.copyUser(user)
}

// ContainsUserID reports whether value is a locally registered proxy user ID.
// Membership stays inside the store rather than copying List() to every caller.
func (s *UserStore) ContainsUserID(value string) bool {
	if value == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.users[value]
	return ok
}

func (s *UserStore) Get(id string) *User {
	s.mu.RLock()
	defer s.mu.RUnlock()
	user, ok := s.users[id]
	if !ok {
		return nil
	}
	return s.copyUser(user)
}

func (s *UserStore) GetByUsername(username string) *User {
	s.mu.RLock()
	defer s.mu.RUnlock()
	user, ok := s.byName[strings.ToLower(username)]
	if !ok {
		return nil
	}
	return s.copyUser(user)
}

func (s *UserStore) List() []*User {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]*User, 0, len(s.users))
	for _, user := range s.users {
		result = append(result, s.copyUser(user))
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].CreatedAt < result[j].CreatedAt
	})
	return result
}

// countUsersForServerLocked returns how many regular proxy users are explicitly
// assigned to serverID. The caller must hold s.mu for either reading or writing.
// Enabled state is intentionally ignored: a disabled user still owns its grant.
func (s *UserStore) countUsersForServerLocked(serverID string) int {
	if serverID == "" {
		return 0
	}
	count := 0
	for _, user := range s.users {
		for _, assignedServerID := range user.AllowedServers {
			if assignedServerID == serverID {
				count++
				break
			}
		}
	}
	return count
}

// CountUsersForServer returns the number of regular proxy users explicitly
// assigned to serverID. Disabled users are included because authorization slots
// are released only when the grant or the user itself is removed.
func (s *UserStore) CountUsersForServer(serverID string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.countUsersForServerLocked(serverID)
}

// AssignedUserCounts returns a snapshot of explicit regular-user assignments by
// server ID. Servers with no assigned users are omitted from the result.
func (s *UserStore) AssignedUserCounts() map[string]int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	counts := make(map[string]int)
	for _, user := range s.users {
		seen := make(map[string]struct{}, len(user.AllowedServers))
		for _, serverID := range user.AllowedServers {
			if serverID == "" {
				continue
			}
			if _, duplicate := seen[serverID]; duplicate {
				continue
			}
			seen[serverID] = struct{}{}
			counts[serverID]++
		}
	}
	return counts
}

func (s *UserStore) Update(id string, username *string, password *string, enabled *bool, allowedServers *[]string) error {
	return s.UpdateWithServerLimits(id, username, password, enabled, allowedServers, nil)
}

// UpdateWithServerLimits updates a user and any explicit upstream grant changes
// atomically with respect to authorization capacity. Only newly added grants are
// capacity-checked; grants the user already owns do not consume another slot.
// When password is non-nil, hashing runs outside the store write lock.
func (s *UserStore) UpdateWithServerLimits(id string, username *string, password *string, enabled *bool, allowedServers *[]string, limits ServerGrantLimits) error {
	prehashed := ""
	if password != nil {
		if err := s.precheckUpdate(id, username, allowedServers, limits); err != nil {
			return err
		}
		value, err := HashPassword(*password)
		if err != nil {
			return fmt.Errorf("hash password: %w", err)
		}
		prehashed = value
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateWithServerLimitsLocked(id, username, password, prehashed, enabled, allowedServers, limits, nil)
}

func (s *UserStore) precheckUpdate(id string, username *string, allowedServers *[]string, limits ServerGrantLimits) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	user, ok := s.users[id]
	if !ok {
		return fmt.Errorf("user not found: %s", id)
	}
	if username != nil && strings.ToLower(*username) != strings.ToLower(user.Username) {
		if _, exists := s.byName[strings.ToLower(*username)]; exists {
			return fmt.Errorf("username already exists")
		}
	}
	if allowedServers != nil {
		normalizedAllowed := uniqueServerIDs(*allowedServers)
		addedServers, _ := diffServerIDs(user.AllowedServers, normalizedAllowed)
		if err := s.validateAddedServerCapacityLocked(addedServers, limits); err != nil {
			return err
		}
	}
	return nil
}

func diffServerIDs(current, next []string) (added []string, removed []string) {
	oldAllowed := uniqueServerIDs(current)
	oldSet := make(map[string]struct{}, len(oldAllowed))
	for _, serverID := range oldAllowed {
		oldSet[serverID] = struct{}{}
	}
	newSet := make(map[string]struct{}, len(next))
	for _, serverID := range next {
		newSet[serverID] = struct{}{}
		if _, alreadyOwned := oldSet[serverID]; !alreadyOwned {
			added = append(added, serverID)
		}
	}
	for _, serverID := range oldAllowed {
		if _, kept := newSet[serverID]; !kept {
			removed = append(removed, serverID)
		}
	}
	return added, removed
}

func (s *UserStore) validateAddedServerCapacityLocked(addedServers []string, limits ServerGrantLimits) error {
	for _, serverID := range addedServers {
		limit, limited := limits[serverID]
		if !limited || limit <= 0 {
			continue
		}
		assigned := s.countUsersForServerLocked(serverID)
		if assigned >= limit {
			return newUpstreamCapacityFullError(serverID, limit, assigned)
		}
	}
	return nil
}

// after runs SQL only inside this transaction, with participating stores locked.
// When password is non-nil, prehashed must contain the precomputed scrypt hash so
// hashing never runs while store or lifecycle locks are held.
func (s *UserStore) updateWithServerLimitsLocked(id string, username *string, password *string, prehashed string, enabled *bool, allowedServers *[]string, limits ServerGrantLimits, after func() error) error {
	return s.updateWithServerLimitsAndRetentionLocked(id, username, password, prehashed, enabled, allowedServers, limits, nil, after)
}

func (s *UserStore) updateWithServerLimitsAndRetentionLocked(id string, username *string, password *string, prehashed string, enabled *bool, allowedServers *[]string, limits ServerGrantLimits, resumeRetentionDays *int, after func() error) error {
	if resumeRetentionDays != nil {
		if err := validateResumeRetentionDays(*resumeRetentionDays); err != nil {
			return err
		}
	}

	user, ok := s.users[id]
	if !ok {
		return fmt.Errorf("user not found: %s", id)
	}

	if username != nil && strings.ToLower(*username) != strings.ToLower(user.Username) {
		if _, exists := s.byName[strings.ToLower(*username)]; exists {
			return fmt.Errorf("username already exists")
		}
	}

	var normalizedAllowed []string
	var addedServers []string
	var removedServers []string
	if allowedServers != nil {
		normalizedAllowed = uniqueServerIDs(*allowedServers)
		addedServers, removedServers = diffServerIDs(user.AllowedServers, normalizedAllowed)
		if err := s.validateAddedServerCapacityLocked(addedServers, limits); err != nil {
			return err
		}
	}

	// Repeated grant/enabled fields do not create a new authorization generation.
	authorizationChanged := password != nil || (enabled != nil && *enabled != user.Enabled) ||
		len(addedServers) > 0 || len(removedServers) > 0

	hashed := ""
	secret := ""
	if password != nil {
		if prehashed == "" {
			return fmt.Errorf("hash password: missing precomputed hash")
		}
		valueSecret, err := s.secrets.encrypt(id, *password)
		if err != nil {
			return fmt.Errorf("encrypt password: %w", err)
		}
		hashed = prehashed
		secret = valueSecret
	}

	if err := s.db.withWriteTx(func() error {
		if username != nil {
			if err := s.db.execParams(`UPDATE users SET username = ? WHERE id = ?`, *username, id); err != nil {
				return err
			}
		}
		if password != nil {
			if err := s.db.execParams(`UPDATE users SET password_hash = ?, password_secret = ? WHERE id = ?`, hashed, secret, id); err != nil {
				return err
			}
		}
		if enabled != nil {
			if err := s.db.execParams(`UPDATE users SET enabled = ? WHERE id = ?`, boolToInt(*enabled), id); err != nil {
				return err
			}
		}
		if resumeRetentionDays != nil {
			if err := s.db.execParams(`UPDATE users SET resume_retention_days = ? WHERE id = ?`, *resumeRetentionDays, id); err != nil {
				return err
			}
		}
		if allowedServers != nil {
			for _, serverID := range removedServers {
				if err := s.db.execParams(`DELETE FROM user_servers WHERE user_id = ? AND server_id = ?`, id, serverID); err != nil {
					return err
				}
			}
			for _, serverID := range addedServers {
				if err := s.db.execParams(`INSERT INTO user_servers (user_id, server_id) VALUES (?, ?)`, id, serverID); err != nil {
					return err
				}
			}
		}
		if authorizationChanged {
			if err := s.db.execParams(`UPDATE users SET auth_revision = auth_revision + 1 WHERE id = ?`, id); err != nil {
				return err
			}
		}
		if after != nil {
			return after()
		}
		return nil
	}); err != nil {
		return err
	}
	if authorizationChanged {
		user.AuthRevision++
	}

	// Applied only after the transaction committed, so a failed write cannot leave the
	// in-memory user ahead of the database.
	if username != nil {
		delete(s.byName, strings.ToLower(user.Username))
		user.Username = *username
		s.byName[strings.ToLower(user.Username)] = user
	}
	if password != nil {
		user.PasswordHash = hashed
		user.PasswordSecret = secret
	}
	if enabled != nil {
		user.Enabled = *enabled
	}
	if resumeRetentionDays != nil {
		user.ResumeRetentionDays = *resumeRetentionDays
	}
	if allowedServers != nil {
		user.AllowedServers = append([]string{}, normalizedAllowed...)
	}

	return nil
}

func uniqueServerIDs(serverIDs []string) []string {
	if len(serverIDs) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(serverIDs))
	unique := make([]string, 0, len(serverIDs))
	for _, serverID := range serverIDs {
		if serverID == "" {
			continue
		}
		if _, duplicate := seen[serverID]; duplicate {
			continue
		}
		seen[serverID] = struct{}{}
		unique = append(unique, serverID)
	}
	sort.Strings(unique)
	return unique
}

func (s *UserStore) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	user, ok := s.users[id]
	if !ok {
		return fmt.Errorf("user not found: %s", id)
	}

	// foreign_keys is already on for this connection (set when the store was created); a
	// PRAGMA issued inside a transaction would be silently ignored anyway.
	if err := s.db.withWriteTx(func() error {
		if err := s.db.execParams(`DELETE FROM user_servers WHERE user_id = ?`, id); err != nil {
			return err
		}
		return s.db.execParams(`DELETE FROM users WHERE id = ?`, id)
	}); err != nil {
		return err
	}

	delete(s.byName, strings.ToLower(user.Username))
	delete(s.users, id)
	return nil
}

// RemoveServerGrants removes all access grants for the deleted upstream server
// and returns the users whose authorization changed. The database delete and
// in-memory update are serialized under the store write lock so callers can
// revoke exactly the tokens affected by this authorization change.
func (s *UserStore) RemoveServerGrants(serverID string) ([]string, error) {
	if serverID == "" {
		return []string{}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.db != nil {
		if err := s.db.withWriteTx(func() error {
			if err := s.db.execParams(`UPDATE users SET auth_revision = auth_revision + 1 WHERE id IN (SELECT user_id FROM user_servers WHERE server_id = ?)`, serverID); err != nil {
				return err
			}
			return s.db.execParams(`DELETE FROM user_servers WHERE server_id = ?`, serverID)
		}); err != nil {
			return nil, err
		}
	}

	affectedUserIDs := make([]string, 0)
	for _, user := range s.users {
		kept := make([]string, 0, len(user.AllowedServers))
		removed := false
		for _, id := range user.AllowedServers {
			if id == serverID {
				removed = true
				continue
			}
			kept = append(kept, id)
		}
		if removed {
			affectedUserIDs = append(affectedUserIDs, user.ID)
			user.AuthRevision++
		}
		user.AllowedServers = kept
	}
	sort.Strings(affectedUserIDs)
	return affectedUserIDs, nil
}

// replaceAllowedServersParams replaces a user's stored server list using the caller's
// transaction or write lock. The caller holds the store lock.
func (s *UserStore) replaceAllowedServersParams(id string, servers []string) error {
	if err := s.db.execParams(`DELETE FROM user_servers WHERE user_id = ?`, id); err != nil {
		return err
	}
	for _, serverID := range servers {
		if err := s.db.execParams(
			`INSERT INTO user_servers (user_id, server_id) VALUES (?, ?)`,
			id, serverID,
		); err != nil {
			return err
		}
	}
	return nil
}

func (s *UserStore) passwordPlaintext(user *User) (string, error) {
	if user == nil {
		return "", fmt.Errorf("user_store: nil user")
	}
	if s.secrets == nil {
		return "", fmt.Errorf("user_store: password secret cipher unavailable")
	}
	return s.secrets.decrypt(user.ID, user.PasswordSecret)
}

func (s *UserStore) hasPassword(user *User) (bool, error) {
	password, err := s.passwordPlaintext(user)
	if err != nil {
		return false, err
	}
	return password != "", nil
}

func userPasswordSecretsExist(db *sqliteDB) (bool, error) {
	stmt, err := db.prepare(`SELECT COUNT(*) FROM users WHERE password_secret <> ''`)
	if err != nil {
		return false, err
	}
	defer stmt.finalize()
	hasRow, err := stmt.step()
	if err != nil {
		return false, err
	}
	if !hasRow {
		return false, fmt.Errorf("password secret count query returned no row")
	}
	return stmt.columnInt(0) > 0, nil
}

func (s *UserStore) copyUser(user *User) *User {
	return &User{
		ID:                  user.ID,
		Username:            user.Username,
		PasswordHash:        user.PasswordHash,
		PasswordSecret:      user.PasswordSecret,
		Enabled:             user.Enabled,
		AllowedServers:      append([]string{}, user.AllowedServers...),
		CreatedAt:           user.CreatedAt,
		AuthRevision:        user.AuthRevision,
		ResumeRetentionDays: user.ResumeRetentionDays,
	}
}
