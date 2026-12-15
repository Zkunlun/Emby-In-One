package backend

import (
	"maps"
	"sync"
	"time"
)

const upstreamActivityWriteInterval = 60 * time.Second

type upstreamWatchActivity struct {
	lastWatchAt   int64
	lastEventKind string
	persistedAt   int64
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
		last_event_kind TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL DEFAULT 0)`); err != nil {
		return nil, err
	}
	if err := store.reloadLocked(); err != nil {
		return nil, err
	}
	return store, nil
}

func (s *UpstreamActivityStore) reloadLocked() error {
	stmt, err := s.db.prepare(`SELECT server_id, last_watch_at, last_event_kind, updated_at FROM upstream_watch_activity`)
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
		row := upstreamWatchActivity{stmt.columnInt64(1), stmt.columnText(2), stmt.columnInt64(3)}
		// A cleanup reload can retain unflushed activity for every surviving row.
		if live := s.rows[id]; live.lastWatchAt > row.lastWatchAt {
			row.lastWatchAt, row.lastEventKind = live.lastWatchAt, live.lastEventKind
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

func (s *UpstreamActivityStore) RecordPassiveWatch(serverID, eventKind string, nowMs int64) error {
	if serverID == "" || eventKind == "" || nowMs <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.rows[serverID]
	if nowMs < row.lastWatchAt {
		return nil
	}
	row.lastWatchAt, row.lastEventKind = nowMs, eventKind
	if row.persistedAt == 0 || nowMs-row.persistedAt >= upstreamActivityWriteInterval.Milliseconds() {
		if err := s.db.writeParams(`INSERT INTO upstream_watch_activity (server_id, last_watch_at, last_event_kind, updated_at)
			VALUES (?, ?, ?, ?) ON CONFLICT(server_id) DO UPDATE SET last_watch_at = excluded.last_watch_at,
			last_event_kind = excluded.last_event_kind, updated_at = excluded.updated_at`, serverID, nowMs, eventKind, nowMs); err != nil {
			return err
		}
		row.persistedAt = nowMs
	}
	s.rows[serverID] = row
	return nil
}

func (a *App) notePassiveUpstreamActivity(reqCtx *RequestContext, serverID, kind string) {
	if a.ActivityStore == nil || !a.ConfigStore.keepaliveSettings().Enabled {
		return
	}
	a.watchLifecycleMu.RLock()
	defer a.watchLifecycleMu.RUnlock()
	if a.lifecyclePending || !a.ConfigStore.keepaliveSettings().Enabled || !a.mediaAccessScopeLocked(reqCtx).allows(serverID) {
		return
	}
	if err := a.ActivityStore.RecordPassiveWatch(serverID, kind, time.Now().UnixMilli()); err != nil && a.Logger != nil {
		a.Logger.Warnf("Failed to record passive upstream activity: %v", err)
	}
}
