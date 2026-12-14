package backend

import (
	"encoding/json"
	"errors"
	"strings"
)

const userSettingsPreferenceID = "usersettings"

var errClientPreferencesTooLarge = errors.New("client preferences exceed the request size limit")

type clientPreferencesKey struct {
	user, target, client string
}

type clientPreferencesStore struct {
	db *sqliteDB
}

func newClientPreferencesStore(db *sqliteDB) (*clientPreferencesStore, error) {
	err := db.withWriteTx(func() error {
		return db.exec(`
			CREATE TABLE IF NOT EXISTS client_preferences (
				user_id TEXT NOT NULL,
				target_id TEXT NOT NULL,
				client TEXT NOT NULL,
				payload TEXT NOT NULL,
				PRIMARY KEY (user_id, target_id, client)
			);
			CREATE INDEX IF NOT EXISTS idx_client_preferences_target ON client_preferences(target_id);
		`)
	})
	return &clientPreferencesStore{db: db}, err
}

func (s *clientPreferencesStore) load(key clientPreferencesKey) (map[string]any, error) {
	var prefs map[string]any
	err := s.db.withWriteLock(func() error {
		var err error
		prefs, err = s.loadLocked(key)
		return err
	})
	return prefs, err
}

func (s *clientPreferencesStore) loadLocked(key clientPreferencesKey) (map[string]any, error) {
	stmt, err := s.db.prepare(`SELECT payload FROM client_preferences WHERE user_id = ? AND target_id = ? AND client = ?`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(key.user, key.target, key.client); err != nil {
		return nil, err
	}
	prefs := map[string]any{}
	if found, err := stmt.step(); err != nil {
		return nil, err
	} else if found {
		if err := unmarshalJSONWithNumbers([]byte(stmt.columnText(0)), &prefs); err != nil {
			return nil, err
		}
	}
	return prefs, nil
}

func (s *clientPreferencesStore) save(key clientPreferencesKey, prefs map[string]any) error {
	return s.db.withWriteLock(func() error { return s.saveLocked(key, prefs) })
}

func (s *clientPreferencesStore) saveLocked(key clientPreferencesKey, prefs map[string]any) error {
	payload, err := json.Marshal(prefs)
	if err != nil {
		return err
	}
	if len(payload) > maxRequestBodySize {
		return errClientPreferencesTooLarge
	}
	return s.db.execParams(`
		INSERT INTO client_preferences (user_id, target_id, client, payload) VALUES (?, ?, ?, ?)
		ON CONFLICT(user_id, target_id, client) DO UPDATE SET payload = excluded.payload
	`, key.user, key.target, key.client, string(payload))
}

func (s *clientPreferencesStore) patch(key clientPreferencesKey, values map[string]any) error {
	return s.db.withWriteTx(func() error {
		prefs, err := s.loadLocked(key)
		if err != nil {
			return err
		}
		custom := preferencesCustomFields(prefs)
		for key, value := range values {
			if value == nil {
				delete(custom, key)
			} else {
				custom[key] = value
			}
		}
		prefs["CustomPrefs"] = custom
		return s.saveLocked(key, prefs)
	})
}

func preferencesCustomFields(prefs map[string]any) map[string]any {
	if custom, ok := prefs["CustomPrefs"].(map[string]any); ok && custom != nil {
		return custom
	}
	return map[string]any{}
}

// The source cleanup already holds the lifecycle gate and an SQLite write
// transaction. Only IDs which no longer resolve belong to this filter.
func (s *clientPreferencesStore) hasRowsLocked() (bool, error) {
	stmt, err := s.db.prepare(`SELECT 1 FROM client_preferences LIMIT 1`)
	if err != nil {
		return false, err
	}
	defer stmt.finalize()
	return stmt.step()
}

func (s *clientPreferencesStore) removeMediaReferencesLocked(removedIDs []string) error {
	if len(removedIDs) == 0 {
		return nil
	}
	hasRows, err := s.hasRowsLocked()
	if err != nil || !hasRows {
		return err
	}
	visibility := preferenceMediaVisibility{
		known:   make(map[string]bool, len(removedIDs)),
		blocked: make(map[string]bool, len(removedIDs)),
	}
	for _, id := range removedIDs {
		id = strings.ToLower(id)
		visibility.known[id], visibility.blocked[id] = true, true
	}
	type preferenceChange struct {
		key   clientPreferencesKey
		prefs map[string]any // nil deletes the target row
	}
	var changes []preferenceChange
	err = func() error {
		stmt, err := s.db.prepare(`SELECT user_id, target_id, client, payload FROM client_preferences`)
		if err != nil {
			return err
		}
		defer stmt.finalize()
		for {
			found, err := stmt.step()
			if err != nil || !found {
				return err
			}
			key := clientPreferencesKey{user: stmt.columnText(0), target: stmt.columnText(1), client: stmt.columnText(2)}
			if visibility.excludes(key.target, false) || visibility.hasBlockedReference(key.target) {
				changes = append(changes, preferenceChange{key: key})
				continue
			}
			payload := stmt.columnText(3)
			if !visibility.hasBlockedReference(payload) {
				continue
			}
			prefs := map[string]any{}
			if err := unmarshalJSONWithNumbers([]byte(payload), &prefs); err != nil {
				return err
			}
			visibility.filterObject(prefs)
			changes = append(changes, preferenceChange{key: key, prefs: prefs})
		}
	}()
	if err != nil {
		return err
	}
	for _, change := range changes {
		if change.prefs == nil {
			key := change.key
			if err := s.db.execParams(`DELETE FROM client_preferences WHERE user_id = ? AND target_id = ? AND client = ?`, key.user, key.target, key.client); err != nil {
				return err
			}
		} else if err := s.saveLocked(change.key, change.prefs); err != nil {
			return err
		}
	}
	return nil
}
