package backend

import (
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type uaProfileInput struct {
	Name          string `json:"name"`
	UserAgent     string `json:"userAgent"`
	Client        string `json:"client"`
	ClientVersion string `json:"clientVersion"`
	DeviceName    string `json:"deviceName"`
	DeviceID      string `json:"deviceId"`
}

type uaProfile struct {
	uaProfileInput
	ID        string `json:"id"`
	CreatedAt int64  `json:"createdAt"`
	UpdatedAt int64  `json:"updatedAt"`
}

func (p uaProfile) outboundIdentity() outboundClientIdentity {
	return outboundClientIdentity{
		UserAgent: p.UserAgent, Client: p.Client, Version: p.ClientVersion,
		DeviceName: p.DeviceName, DeviceID: p.DeviceID, accept: embyClientHeaders["Accept"],
	}
}

func validateUAProfileInput(input *uaProfileInput) error {
	for _, field := range []struct {
		name  string
		value *string
		limit int
	}{
		{"name", &input.Name, 100},
		{"userAgent", &input.UserAgent, 512},
		{"client", &input.Client, 128},
		{"clientVersion", &input.ClientVersion, 64},
		{"deviceName", &input.DeviceName, 128},
		{"deviceId", &input.DeviceID, 128},
	} {
		for _, ch := range *field.value {
			if ch < 0x20 || ch == 0x7f {
				return &httpError{message: field.name + " contains an ASCII control character"}
			}
		}
		*field.value = strings.TrimSpace(*field.value)
		if err := validateRequiredLength(field.name, *field.value, 1, field.limit); err != nil {
			return err
		}
	}
	return nil
}

var (
	errUAProfileDuplicate = errors.New("UA profile name already exists")
	errUAProfileNotFound  = errors.New("UA profile not found")
)

type UALibrary struct {
	writeMu  sync.Mutex
	db       *sqliteDB
	profiles atomic.Pointer[map[string]uaProfile]
}

func newUALibrary(db *sqliteDB) (*UALibrary, error) {
	library := &UALibrary{db: db}
	profiles := make(map[string]uaProfile)
	if db != nil {
		if err := db.writeParams(`CREATE TABLE IF NOT EXISTS ua_identity_profiles (
			id TEXT PRIMARY KEY, name TEXT NOT NULL COLLATE NOCASE UNIQUE,
			user_agent TEXT NOT NULL, client TEXT NOT NULL, client_version TEXT NOT NULL,
			device_name TEXT NOT NULL, device_id TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL)`); err != nil {
			return nil, err
		}
		stmt, err := db.prepare(`SELECT id, name, user_agent, client, client_version, device_name, device_id, created_at, updated_at
			FROM ua_identity_profiles`)
		if err != nil {
			return nil, err
		}
		defer stmt.finalize()
		for {
			row, err := stmt.step()
			if err != nil {
				return nil, err
			}
			if !row {
				break
			}
			profile := uaProfile{ID: stmt.columnText(0), CreatedAt: stmt.columnInt64(7), UpdatedAt: stmt.columnInt64(8),
				uaProfileInput: uaProfileInput{Name: stmt.columnText(1), UserAgent: stmt.columnText(2), Client: stmt.columnText(3),
					ClientVersion: stmt.columnText(4), DeviceName: stmt.columnText(5), DeviceID: stmt.columnText(6)}}
			if err := validateUAProfileInput(&profile.uaProfileInput); err != nil {
				return nil, fmt.Errorf("invalid stored UA profile: %w", err)
			}
			profiles[profile.ID] = profile
		}
	}
	library.profiles.Store(&profiles)
	return library, nil
}

func (l *UALibrary) snapshot() map[string]uaProfile {
	if l != nil {
		if profiles := l.profiles.Load(); profiles != nil {
			return *profiles
		}
	}
	return nil
}

func (l *UALibrary) lookup(id string) (uaProfile, bool) {
	profile, found := l.snapshot()[id]
	return profile, found
}

func (l *UALibrary) list() []uaProfile {
	profiles := l.snapshot()
	result := make([]uaProfile, 0, len(profiles))
	for _, profile := range profiles {
		result = append(result, profile)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})
	return result
}

// SQLite NOCASE folds ASCII only. Match it for standalone stores as well.
func foldUAProfileName(name string) string {
	return strings.Map(func(ch rune) rune {
		if ch >= 'A' && ch <= 'Z' {
			return ch + ('a' - 'A')
		}
		return ch
	}, name)
}

func (l *UALibrary) save(id string, input uaProfileInput) (uaProfile, error) {
	if err := validateUAProfileInput(&input); err != nil {
		return uaProfile{}, err
	}
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	profiles := l.snapshot()
	now := time.Now().UnixMilli()
	profile := uaProfile{uaProfileInput: input, ID: id, CreatedAt: now, UpdatedAt: now}
	if id != "" {
		old, exists := profiles[id]
		if !exists {
			return uaProfile{}, errUAProfileNotFound
		}
		profile.CreatedAt = old.CreatedAt
	} else {
		profile.ID = randomHex(16)
	}
	name := foldUAProfileName(input.Name)
	for otherID, other := range profiles {
		if otherID != profile.ID && foldUAProfileName(other.Name) == name {
			return uaProfile{}, errUAProfileDuplicate
		}
	}
	if l.db != nil {
		if err := l.db.writeParams(`INSERT INTO ua_identity_profiles
			(id, name, user_agent, client, client_version, device_name, device_id, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET name = excluded.name,
			user_agent = excluded.user_agent, client = excluded.client, client_version = excluded.client_version,
			device_name = excluded.device_name, device_id = excluded.device_id, updated_at = excluded.updated_at`,
			profile.ID, input.Name, input.UserAgent, input.Client, input.ClientVersion,
			input.DeviceName, input.DeviceID, profile.CreatedAt, profile.UpdatedAt); err != nil {
			return uaProfile{}, err
		}
	}
	next := make(map[string]uaProfile, len(profiles)+1)
	maps.Copy(next, profiles)
	next[profile.ID] = profile
	l.profiles.Store(&next)
	return profile, nil
}

func (l *UALibrary) remove(id string) error {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	profiles := l.snapshot()
	if _, exists := profiles[id]; !exists {
		return errUAProfileNotFound
	}
	if l.db != nil {
		if err := l.db.writeParams(`DELETE FROM ua_identity_profiles WHERE id = ?`, id); err != nil {
			return err
		}
	}
	next := maps.Clone(profiles)
	delete(next, id)
	l.profiles.Store(&next)
	return nil
}
