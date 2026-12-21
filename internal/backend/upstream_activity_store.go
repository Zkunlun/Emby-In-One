package backend

import (
	"maps"
	"strings"
	"sync"
	"time"
)

const keepaliveDayDuration = 24 * time.Hour

type upstreamWatchActivity struct {
	lastWatchAt   int64
	lastEventKind string
	persistedAt   int64
	baselineAt    int64
}

type UpstreamActivityStore struct {
	mu   sync.Mutex
	db   *sqliteDB
	rows map[string]upstreamWatchActivity
}

func newUpstreamActivityStore(db *sqliteDB) (*UpstreamActivityStore, error) {
	store := &UpstreamActivityStore{db: db}
	if err := db.writeParams(`CREATE TABLE IF NOT EXISTS upstream_watch_activity (
		server_id TEXT PRIMARY KEY, last_watch_at INTEGER NOT NULL DEFAULT 0,
		last_event_kind TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL DEFAULT 0,
		baseline_at INTEGER NOT NULL DEFAULT 0)`); err != nil {
		return nil, err
	}
	if err := ensureActivityBaselineColumn(db); err != nil {
		return nil, err
	}
	// Legacy V1.4.25 rows recorded unverified stream/redirect/playing events; clear
	// them so strict UserData verification governs keepalive status after upgrade.
	if err := db.writeParams(`UPDATE upstream_watch_activity
		SET last_watch_at = 0, last_event_kind = ''
		WHERE last_event_kind != '' AND last_event_kind NOT LIKE 'verified_%'`); err != nil {
		return nil, err
	}
	if err := db.writeParams(`CREATE TABLE IF NOT EXISTS keepalive_reminder_state (
		key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		return nil, err
	}
	if err := store.reloadLocked(); err != nil {
		return nil, err
	}
	return store, nil
}

func ensureActivityBaselineColumn(db *sqliteDB) error {
	stmt, err := db.prepare(`PRAGMA table_info(upstream_watch_activity)`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	for {
		next, err := stmt.step()
		if err != nil {
			return err
		}
		if !next {
			break
		}
		if stmt.columnText(1) == "baseline_at" {
			return nil
		}
	}
	return db.writeParams(`ALTER TABLE upstream_watch_activity ADD COLUMN baseline_at INTEGER NOT NULL DEFAULT 0`)
}

func (s *UpstreamActivityStore) reloadLocked() error {
	stmt, err := s.db.prepare(`SELECT server_id, last_watch_at, last_event_kind, updated_at, baseline_at FROM upstream_watch_activity`)
	if err != nil {
		return err
	}
	defer stmt.finalize()
	rows := make(map[string]upstreamWatchActivity)
	for {
		next, err := stmt.step()
		if err != nil {
			return err
		}
		if !next {
			break
		}
		id := stmt.columnText(0)
		row := upstreamWatchActivity{
			lastWatchAt:   stmt.columnInt64(1),
			lastEventKind: stmt.columnText(2),
			persistedAt:   stmt.columnInt64(3),
			baselineAt:    stmt.columnInt64(4),
		}
		rows[id] = row
	}
	s.rows = rows
	return nil
}

func (s *UpstreamActivityStore) snapshot() map[string]upstreamWatchActivity {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.rows)
}

func (s *UpstreamActivityStore) get(serverID string) upstreamWatchActivity {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rows[serverID]
}

// RecordVerifiedWatch persists a keepalive watch timestamp confirmed directly
// against the upstream's UserData response.
func (s *UpstreamActivityStore) RecordVerifiedWatch(serverID, eventKind string, nowMs int64) error {
	if serverID == "" || eventKind == "" || nowMs <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[serverID]
	if nowMs < row.lastWatchAt {
		return nil
	}
	row.lastWatchAt = nowMs
	row.lastEventKind = eventKind
	row.persistedAt = nowMs
	if err := s.db.writeParams(`INSERT INTO upstream_watch_activity (server_id, last_watch_at, last_event_kind, updated_at, baseline_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT(server_id) DO UPDATE SET last_watch_at = excluded.last_watch_at,
		last_event_kind = excluded.last_event_kind, updated_at = excluded.updated_at`,
		serverID, row.lastWatchAt, row.lastEventKind, nowMs, row.baselineAt); err != nil {
		return err
	}
	s.rows[serverID] = row
	return nil
}

// EnsureBaseline sets baseline_at to nowMs if the server has neither a verified
// watch record nor an existing baseline.
func (s *UpstreamActivityStore) EnsureBaseline(serverID string, nowMs int64) error {
	if serverID == "" || nowMs <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[serverID]
	if row.lastWatchAt > 0 || row.baselineAt > 0 {
		return nil
	}
	row.baselineAt = nowMs
	row.persistedAt = nowMs
	if err := s.db.writeParams(`INSERT INTO upstream_watch_activity (server_id, last_watch_at, last_event_kind, updated_at, baseline_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT(server_id) DO UPDATE SET baseline_at = excluded.baseline_at,
		updated_at = excluded.updated_at`,
		serverID, row.lastWatchAt, row.lastEventKind, nowMs, row.baselineAt); err != nil {
		return err
	}
	s.rows[serverID] = row
	return nil
}

// ResetBaseline advances baseline_at to nowMs (used on manual keepalive reset
// or when re-enabling keepalive after it was turned off with no newer watch).
func (s *UpstreamActivityStore) ResetBaseline(serverID string, nowMs int64) error {
	if serverID == "" || nowMs <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[serverID]
	if nowMs > row.baselineAt {
		row.baselineAt = nowMs
	}
	row.persistedAt = nowMs
	if err := s.db.writeParams(`INSERT INTO upstream_watch_activity (server_id, last_watch_at, last_event_kind, updated_at, baseline_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT(server_id) DO UPDATE SET baseline_at = excluded.baseline_at,
		updated_at = excluded.updated_at`,
		serverID, row.lastWatchAt, row.lastEventKind, nowMs, row.baselineAt); err != nil {
		return err
	}
	s.rows[serverID] = row
	return nil
}

func (s *UpstreamActivityStore) LastRemindedDate() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stmt, err := s.db.prepare(`SELECT value FROM keepalive_reminder_state WHERE key = 'last_reminded_date'`)
	if err != nil {
		return "", err
	}
	defer stmt.finalize()
	ok, err := stmt.step()
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	return stmt.columnText(0), nil
}

func (s *UpstreamActivityStore) SetLastRemindedDate(date string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.db.writeParams(`DELETE FROM keepalive_reminder_state WHERE key LIKE 'delivered:%' AND key NOT LIKE ?`, "delivered:"+date+":%"); err != nil {
		return err
	}
	return s.db.writeParams(`INSERT INTO keepalive_reminder_state (key, value) VALUES ('last_reminded_date', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, date)
}

func (s *UpstreamActivityStore) DeliveredChatIDs(date string) (map[string]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prefix := "delivered:" + date + ":"
	stmt, err := s.db.prepare(`SELECT key FROM keepalive_reminder_state WHERE key LIKE 'delivered:%'`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	out := make(map[string]bool)
	for {
		next, err := stmt.step()
		if err != nil {
			return nil, err
		}
		if !next {
			break
		}
		key := stmt.columnText(0)
		if id, ok := strings.CutPrefix(key, prefix); ok && id != "" {
			out[id] = true
		}
	}
	return out, nil
}

func (s *UpstreamActivityStore) MarkChatDelivered(date, chatID string) error {
	if date == "" || chatID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.writeParams(`INSERT INTO keepalive_reminder_state (key, value) VALUES (?, '1')
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, "delivered:"+date+":"+chatID)
}

type keepaliveEvaluation struct {
	Status        string
	IdleDays      *int
	RemainingDays *int
	EffectiveAt   *time.Time
}

func evaluateKeepaliveStatus(source UpstreamConfig, row upstreamWatchActivity, now time.Time) keepaliveEvaluation {
	if !source.KeepaliveEnabled || source.KeepaliveDays < keepaliveMinDays {
		return keepaliveEvaluation{Status: "disabled"}
	}
	effectiveMs := max(row.lastWatchAt, row.baselineAt)
	if effectiveMs <= 0 {
		return keepaliveEvaluation{Status: "unknown"}
	}
	effective := time.UnixMilli(effectiveMs).UTC()
	idleDays := max(0, int(now.Sub(effective)/keepaliveDayDuration))
	remaining := source.KeepaliveDays - idleDays
	status := "healthy"
	switch {
	case remaining < 0:
		status = "expired"
	case remaining == 0:
		status = "today"
	case remaining <= keepaliveWarnDays:
		status = "warning"
	}
	return keepaliveEvaluation{
		Status:        status,
		IdleDays:      &idleDays,
		RemainingDays: &remaining,
		EffectiveAt:   &effective,
	}
}
