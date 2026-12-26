package backend

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// WatchProgress stores per-proxy-user watch state for a single item.
type WatchProgress struct {
	ProxyUserID       string
	VirtualItemID     string
	ServerID          string
	OriginalItemID    string
	ItemType          string // "Movie", "Episode", etc.
	SeriesVirtualID   string // virtual ID of parent series (episodes only)
	SeriesOriginalID  string // upstream original ID of parent series
	SeriesName        string
	ParentIndexNumber int // season number
	IndexNumber       int // episode number
	Name              string
	ProductionYear    int
	ProviderTmdb      string
	PositionTicks     int64
	RuntimeTicks      int64
	Played            bool
	IsFavorite        bool
	LastPlayed        int64 // Unix milliseconds; true playback time only
	UpdatedAt         int64 // Unix milliseconds; any local user-state mutation
	HiddenFromResume  bool
}

// WatchStore manages per-user watch history in SQLite.
type WatchStore struct {
	db     *sqliteDB
	mu     sync.Mutex
	logger *Logger
}

// NewWatchStore initializes the watch_progress table on the shared DB.
func NewWatchStore(db *sqliteDB, logger *Logger) (*WatchStore, error) {
	if db == nil {
		return nil, fmt.Errorf("database is nil")
	}
	// Phase 3 intentionally does not migrate legacy per-user watch state. If an
	// older table survives an upgrade (including the server_index migration path),
	// discard it and recreate the approved schema rather than mixing old semantics
	// with the new LastPlayed/UpdatedAt contract.
	hasUpdatedAt, err := tableHasColumn(db, "user_watch_progress", "updated_at")
	if err != nil {
		return nil, fmt.Errorf("watch store schema probe: %w", err)
	}
	if !hasUpdatedAt {
		if err := db.exec(`DROP TABLE IF EXISTS user_watch_progress;`); err != nil {
			return nil, fmt.Errorf("watch store reset legacy schema: %w", err)
		}
	}
	if err := db.exec(`
		CREATE TABLE IF NOT EXISTS user_watch_progress (
			proxy_user_id TEXT NOT NULL,
			virtual_item_id TEXT NOT NULL,
			server_id TEXT NOT NULL,
			original_item_id TEXT NOT NULL DEFAULT '',
			item_type TEXT NOT NULL DEFAULT '',
			series_virtual_id TEXT NOT NULL DEFAULT '',
			series_original_id TEXT NOT NULL DEFAULT '',
			series_name TEXT NOT NULL DEFAULT '',
			parent_index_number INTEGER NOT NULL DEFAULT 0,
			index_number INTEGER NOT NULL DEFAULT 0,
			name TEXT NOT NULL DEFAULT '',
			production_year INTEGER NOT NULL DEFAULT 0,
			provider_tmdb TEXT NOT NULL DEFAULT '',
			position_ticks INTEGER NOT NULL DEFAULT 0,
			runtime_ticks INTEGER NOT NULL DEFAULT 0,
			played INTEGER NOT NULL DEFAULT 0,
			is_favorite INTEGER NOT NULL DEFAULT 0,
			last_played INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL DEFAULT 0,
			hidden_from_resume INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (proxy_user_id, virtual_item_id)
		);
		CREATE INDEX IF NOT EXISTS idx_watch_user ON user_watch_progress(proxy_user_id);
		CREATE INDEX IF NOT EXISTS idx_watch_user_series ON user_watch_progress(proxy_user_id, series_name);
		CREATE TABLE IF NOT EXISTS media_merge_aliases (alias_id TEXT PRIMARY KEY, virtual_id TEXT NOT NULL);
	`); err != nil {
		return nil, fmt.Errorf("watch store schema: %w", err)
	}
	hasHiddenFromResume, err := tableHasColumn(db, "user_watch_progress", "hidden_from_resume")
	if err != nil {
		return nil, fmt.Errorf("watch store resume schema probe: %w", err)
	}
	if !hasHiddenFromResume {
		if err := db.writeParams(`ALTER TABLE user_watch_progress ADD COLUMN hidden_from_resume INTEGER NOT NULL DEFAULT 0`); err != nil {
			return nil, fmt.Errorf("watch store resume schema: %w", err)
		}
	}

	if err := db.withWriteLock(func() error {
		return db.exec(`
			CREATE INDEX IF NOT EXISTS idx_watch_user_resume ON user_watch_progress(proxy_user_id, last_played DESC, hidden_from_resume) WHERE position_ticks > 0;
			CREATE INDEX IF NOT EXISTS idx_watch_user_favorite ON user_watch_progress(proxy_user_id, is_favorite, updated_at DESC);
			CREATE INDEX IF NOT EXISTS idx_watch_user_played ON user_watch_progress(proxy_user_id, played, last_played DESC);
			CREATE INDEX IF NOT EXISTS idx_watch_user_series_nextup ON user_watch_progress(proxy_user_id, series_virtual_id, item_type, parent_index_number DESC, index_number DESC);
			CREATE INDEX IF NOT EXISTS idx_watch_user_type_series_ep ON user_watch_progress(proxy_user_id, item_type, series_name, parent_index_number DESC, index_number DESC);
			CREATE INDEX IF NOT EXISTS idx_watch_virtual_item ON user_watch_progress(virtual_item_id);
			CREATE INDEX IF NOT EXISTS idx_watch_series_virtual ON user_watch_progress(series_virtual_id);
			CREATE INDEX IF NOT EXISTS idx_media_merge_aliases_virtual ON media_merge_aliases(virtual_id);
		`)
	}); err != nil {
		return nil, fmt.Errorf("watch store indexes: %w", err)
	}

	// Opening the store must not infer Played from historical positions. Only
	// qualified playback events and explicit user mutations change that state.

	return &WatchStore{db: db, logger: logger}, nil
}

// RecordProgress upserts watch progress for a user+item. Metadata fields are
// only updated when non-empty (allows progressive enrichment).
func (ws *WatchStore) RecordProgress(p *WatchProgress) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	now := time.Now().UnixMilli()
	lastPlayed := p.LastPlayed
	if lastPlayed <= 0 {
		lastPlayed = now
	}
	updatedAt := p.UpdatedAt
	if updatedAt <= 0 {
		updatedAt = now
	}
	return ws.db.writeParams(`
		INSERT INTO user_watch_progress (
			proxy_user_id, virtual_item_id, server_id, original_item_id,
			item_type, series_virtual_id, series_original_id, series_name,
			parent_index_number, index_number, name, production_year, provider_tmdb,
			position_ticks, runtime_ticks, played, is_favorite, last_played, updated_at, hidden_from_resume
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(proxy_user_id, virtual_item_id) DO UPDATE SET
			position_ticks = excluded.position_ticks,
			runtime_ticks = CASE WHEN excluded.runtime_ticks > 0 THEN excluded.runtime_ticks ELSE runtime_ticks END,
			played = excluded.played,
			is_favorite = CASE WHEN excluded.is_favorite = 1 THEN 1 ELSE is_favorite END,
			last_played = excluded.last_played,
			updated_at = excluded.updated_at,
			hidden_from_resume = excluded.hidden_from_resume,
			server_id = CASE WHEN excluded.server_id != '' THEN excluded.server_id ELSE server_id END,
			original_item_id = CASE WHEN excluded.original_item_id != '' THEN excluded.original_item_id ELSE original_item_id END,
			item_type = CASE WHEN excluded.item_type != '' THEN excluded.item_type ELSE item_type END,
			series_virtual_id = CASE WHEN excluded.series_virtual_id != '' THEN excluded.series_virtual_id ELSE series_virtual_id END,
			series_original_id = CASE WHEN excluded.series_original_id != '' THEN excluded.series_original_id ELSE series_original_id END,
			series_name = CASE WHEN excluded.series_name != '' THEN excluded.series_name ELSE series_name END,
			parent_index_number = CASE WHEN excluded.parent_index_number > 0 THEN excluded.parent_index_number ELSE parent_index_number END,
			index_number = CASE WHEN excluded.index_number > 0 THEN excluded.index_number ELSE index_number END,
			name = CASE WHEN excluded.name != '' THEN excluded.name ELSE name END,
			production_year = CASE WHEN excluded.production_year > 0 THEN excluded.production_year ELSE production_year END,
			provider_tmdb = CASE WHEN excluded.provider_tmdb != '' THEN excluded.provider_tmdb ELSE provider_tmdb END
	`,
		p.ProxyUserID, p.VirtualItemID, p.ServerID, p.OriginalItemID,
		p.ItemType, p.SeriesVirtualID, p.SeriesOriginalID, p.SeriesName,
		p.ParentIndexNumber, p.IndexNumber, p.Name, p.ProductionYear, p.ProviderTmdb,
		p.PositionTicks, p.RuntimeTicks, boolToInt(p.Played), boolToInt(p.IsFavorite), lastPlayed, updatedAt, boolToInt(p.HiddenFromResume),
	)
}

// UpsertMetadata ensures a user+item record has routable media metadata without
// changing playback/favorite state or manufacturing a playback timestamp.
func (ws *WatchStore) UpsertMetadata(p *WatchProgress) error {
	if p == nil || p.ProxyUserID == "" || p.VirtualItemID == "" {
		return fmt.Errorf("watch metadata: missing user or item id")
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	now := time.Now().UnixMilli()
	return ws.db.writeParams(`
		INSERT INTO user_watch_progress (
			proxy_user_id, virtual_item_id, server_id, original_item_id,
			item_type, series_virtual_id, series_original_id, series_name,
			parent_index_number, index_number, name, production_year, provider_tmdb,
			runtime_ticks, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(proxy_user_id, virtual_item_id) DO UPDATE SET
			server_id = CASE WHEN excluded.server_id != '' THEN excluded.server_id ELSE server_id END,
			original_item_id = CASE WHEN excluded.original_item_id != '' THEN excluded.original_item_id ELSE original_item_id END,
			item_type = CASE WHEN excluded.item_type != '' THEN excluded.item_type ELSE item_type END,
			series_virtual_id = CASE WHEN excluded.series_virtual_id != '' THEN excluded.series_virtual_id ELSE series_virtual_id END,
			series_original_id = CASE WHEN excluded.series_original_id != '' THEN excluded.series_original_id ELSE series_original_id END,
			series_name = CASE WHEN excluded.series_name != '' THEN excluded.series_name ELSE series_name END,
			parent_index_number = CASE WHEN excluded.parent_index_number > 0 THEN excluded.parent_index_number ELSE parent_index_number END,
			index_number = CASE WHEN excluded.index_number > 0 THEN excluded.index_number ELSE index_number END,
			name = CASE WHEN excluded.name != '' THEN excluded.name ELSE name END,
			production_year = CASE WHEN excluded.production_year > 0 THEN excluded.production_year ELSE production_year END,
			provider_tmdb = CASE WHEN excluded.provider_tmdb != '' THEN excluded.provider_tmdb ELSE provider_tmdb END,
			runtime_ticks = CASE WHEN excluded.runtime_ticks > 0 THEN excluded.runtime_ticks ELSE runtime_ticks END,
			updated_at = CASE WHEN updated_at > 0 THEN updated_at ELSE excluded.updated_at END
	`, p.ProxyUserID, p.VirtualItemID, p.ServerID, p.OriginalItemID,
		p.ItemType, p.SeriesVirtualID, p.SeriesOriginalID, p.SeriesName,
		p.ParentIndexNumber, p.IndexNumber, p.Name, p.ProductionYear, p.ProviderTmdb,
		p.RuntimeTicks, now)
}

// UpdatePosition updates playback position and records a true playback timestamp.
func (ws *WatchStore) UpdatePosition(proxyUserID, virtualItemID string, positionTicks, runtimeTicks int64) error {
	return ws.UpdatePositionAt(proxyUserID, virtualItemID, positionTicks, runtimeTicks, 0)
}

func (ws *WatchStore) UpdatePositionAt(proxyUserID, virtualItemID string, positionTicks, runtimeTicks, playedAt int64) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	now := time.Now().UnixMilli()
	if playedAt <= 0 {
		playedAt = now
	}
	return ws.db.writeParams(`
		UPDATE user_watch_progress SET
			position_ticks = ?,
			runtime_ticks = CASE WHEN ? > 0 THEN ? ELSE runtime_ticks END,
			hidden_from_resume = CASE WHEN ? > 0 AND ? != position_ticks THEN 0 ELSE hidden_from_resume END,
			last_played = ?,
			updated_at = ?
		WHERE proxy_user_id = ? AND virtual_item_id = ?
	`, positionTicks, runtimeTicks, runtimeTicks, positionTicks, positionTicks, playedAt, now, proxyUserID, virtualItemID)
}

// MarkPlayed sets the played status for a user+item. Marking played records a
// playback time; marking unplayed preserves playback history and resets resume state.
func (ws *WatchStore) MarkPlayed(proxyUserID, virtualItemID string, played bool) error {
	return ws.MarkPlayedAt(proxyUserID, virtualItemID, played, 0)
}

func (ws *WatchStore) MarkPlayedAt(proxyUserID, virtualItemID string, played bool, playedAt int64) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	now := time.Now().UnixMilli()
	if played && playedAt <= 0 {
		playedAt = now
	}
	return ws.db.writeParams(`
		INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, position_ticks, played, last_played, updated_at)
		VALUES (?, ?, '', 0, ?, ?, ?)
		ON CONFLICT(proxy_user_id, virtual_item_id) DO UPDATE SET
			position_ticks = 0,
			played = excluded.played,
			last_played = CASE WHEN excluded.played = 1 THEN excluded.last_played ELSE last_played END,
			updated_at = excluded.updated_at
	`, proxyUserID, virtualItemID, boolToInt(played), playedAt, now)
}

// SetFavorite changes only favorite state and updated_at. It must never create a
// synthetic LastPlayedDate for an item the user has never played.
func (ws *WatchStore) SetFavorite(proxyUserID, virtualItemID string, favorite bool) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	now := time.Now().UnixMilli()
	return ws.db.writeParams(`
		INSERT INTO user_watch_progress (proxy_user_id, virtual_item_id, server_id, is_favorite, updated_at)
		VALUES (?, ?, '', ?, ?)
		ON CONFLICT(proxy_user_id, virtual_item_id) DO UPDATE SET
			is_favorite = excluded.is_favorite,
			updated_at = excluded.updated_at
	`, proxyUserID, virtualItemID, boolToInt(favorite), now)
}

// SetHiddenFromResume preserves the actual item/episode position and last-played
// timestamp. Updating aliases also preserves the deterministic merged row winner.
func (ws *WatchStore) SetHiddenFromResume(userID, itemID string, hide bool) error {
	_, err := ws.SetHiddenFromResumeAffected(userID, itemID, hide)
	return err
}

// SetHiddenFromResumeAffected updates hidden_from_resume for an item (and its
// descendant episodes when itemID is a series) and returns every affected row's
// virtual_item_id inside the same write transaction.
func (ws *WatchStore) SetHiddenFromResumeAffected(userID, itemID string, hide bool) ([]string, error) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	var affected []string
	err := ws.db.withWriteTx(func() error {
		stmt, err := ws.db.prepare(`
			WITH targets(id) AS (
				SELECT ? UNION ALL SELECT alias_id FROM media_merge_aliases WHERE virtual_id = ?
			)
			SELECT virtual_item_id FROM user_watch_progress
			WHERE proxy_user_id = ? AND (virtual_item_id IN targets OR series_virtual_id IN targets)
		`)
		if err != nil {
			return err
		}
		if err := stmt.bindAll(itemID, itemID, userID); err != nil {
			stmt.finalize()
			return err
		}
		for {
			found, err := stmt.step()
			if err != nil {
				stmt.finalize()
				return err
			}
			if !found {
				break
			}
			if id := stmt.columnText(0); id != "" {
				affected = append(affected, id)
			}
		}
		stmt.finalize()
		return ws.db.execParams(`
			WITH targets(id) AS (
				SELECT ? UNION ALL SELECT alias_id FROM media_merge_aliases WHERE virtual_id = ?
			)
			UPDATE user_watch_progress SET hidden_from_resume = ?
			WHERE proxy_user_id = ? AND (virtual_item_id IN targets OR series_virtual_id IN targets)
		`, itemID, itemID, boolToInt(hide), userID)
	})
	if err != nil {
		return nil, err
	}
	return affected, nil
}

// GetResumeItems returns items with a saved position, including previously played
// titles being rewatched. Played is historical and independent of resume state.
func (ws *WatchStore) GetResumeItems(proxyUserID string, limit int) ([]WatchProgress, error) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	if limit <= 0 {
		limit = 20
	}
	stmt, err := ws.db.prepare(`
		SELECT virtual_item_id, server_id, original_item_id, item_type,
			series_virtual_id, series_original_id, series_name,
			parent_index_number, index_number, name, production_year, provider_tmdb,
			position_ticks, runtime_ticks, played, is_favorite, last_played, updated_at, hidden_from_resume
		FROM (
			SELECT *, ROW_NUMBER() OVER (
				PARTITION BY CASE
					WHEN item_type = 'Episode' AND series_virtual_id != '' THEN series_virtual_id
					WHEN item_type = 'Episode' AND series_name != '' THEN series_name
					ELSE virtual_item_id
				END
				ORDER BY last_played DESC
			) AS rn
			FROM user_watch_progress
			WHERE proxy_user_id = ? AND position_ticks > 0
		)
		WHERE rn = 1 AND hidden_from_resume = 0
		ORDER BY last_played DESC
		LIMIT ?
	`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(proxyUserID, limit); err != nil {
		return nil, err
	}
	return scanWatchRows(proxyUserID, stmt)
}

// GetFavoriteItems returns all favorited items for a user.
func (ws *WatchStore) GetFavoriteItems(proxyUserID string) ([]WatchProgress, error) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	stmt, err := ws.db.prepare(`
		SELECT virtual_item_id, server_id, original_item_id, item_type,
			series_virtual_id, series_original_id, series_name,
			parent_index_number, index_number, name, production_year, provider_tmdb,
			position_ticks, runtime_ticks, played, is_favorite, last_played, updated_at, hidden_from_resume
		FROM user_watch_progress
		WHERE proxy_user_id = ? AND is_favorite = 1
		ORDER BY updated_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(proxyUserID); err != nil {
		return nil, err
	}
	return scanWatchRows(proxyUserID, stmt)
}

// GetPlayedItems returns every item the user has marked as played.
func (ws *WatchStore) GetPlayedItems(proxyUserID string) ([]WatchProgress, error) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	stmt, err := ws.db.prepare(`
		SELECT virtual_item_id, server_id, original_item_id, item_type,
			series_virtual_id, series_original_id, series_name,
			parent_index_number, index_number, name, production_year, provider_tmdb,
			position_ticks, runtime_ticks, played, is_favorite, last_played, updated_at, hidden_from_resume
		FROM user_watch_progress
		WHERE proxy_user_id = ? AND played = 1
		ORDER BY last_played DESC
	`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(proxyUserID); err != nil {
		return nil, err
	}
	return scanWatchRows(proxyUserID, stmt)
}

// GetResumableItems returns the items the user is part-way through. It is the same
// predicate as GetResumeItems without the one-episode-per-series fold, because a
// list filter has to see every matching item to page and count them.
func (ws *WatchStore) GetResumableItems(proxyUserID string) ([]WatchProgress, error) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	stmt, err := ws.db.prepare(`
		SELECT virtual_item_id, server_id, original_item_id, item_type,
			series_virtual_id, series_original_id, series_name,
			parent_index_number, index_number, name, production_year, provider_tmdb,
			position_ticks, runtime_ticks, played, is_favorite, last_played, updated_at, hidden_from_resume
		FROM user_watch_progress
		WHERE proxy_user_id = ? AND position_ticks > 0 AND hidden_from_resume = 0
		ORDER BY last_played DESC
	`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(proxyUserID); err != nil {
		return nil, err
	}
	return scanWatchRows(proxyUserID, stmt)
}

// GetProgress returns the watch progress for a specific user+item, or nil if not found.
func (ws *WatchStore) GetProgress(proxyUserID, virtualItemID string) *WatchProgress {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	stmt, err := ws.db.prepare(`
		SELECT virtual_item_id, server_id, original_item_id, item_type,
			series_virtual_id, series_original_id, series_name,
			parent_index_number, index_number, name, production_year, provider_tmdb,
			position_ticks, runtime_ticks, played, is_favorite, last_played, updated_at, hidden_from_resume
		FROM user_watch_progress
		WHERE proxy_user_id = ? AND virtual_item_id = ?
	`)
	if err != nil {
		return nil
	}
	defer stmt.finalize()
	if err := stmt.bindAll(proxyUserID, virtualItemID); err != nil {
		return nil
	}
	rows, _ := scanWatchRows(proxyUserID, stmt)
	if len(rows) == 0 {
		return nil
	}
	return &rows[0]
}

const watchProgressBatchChunkSize = 200

func distinctWatchProgressIDs(virtualItemIDs []string) []string {
	ids := make([]string, 0, len(virtualItemIDs))
	seen := make(map[string]struct{}, len(virtualItemIDs))
	for _, id := range virtualItemIDs {
		if _, duplicate := seen[id]; duplicate || id == "" {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids
}

// GetProgressBatch reads the current local state with one store/connection lock.
func (ws *WatchStore) GetProgressBatch(proxyUserID string, virtualItemIDs []string) map[string]*WatchProgress {
	result := make(map[string]*WatchProgress)
	if proxyUserID == "" || len(virtualItemIDs) == 0 {
		return result
	}
	ids := distinctWatchProgressIDs(virtualItemIDs)
	ws.mu.Lock()
	defer ws.mu.Unlock()
	_ = ws.db.withWriteLock(func() error {
		for chunk := range slices.Chunk(ids, watchProgressBatchChunkSize) {
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			query := "SELECT " + visibleWatchColumns +
				" FROM user_watch_progress WHERE proxy_user_id = ? AND virtual_item_id IN (" + placeholders + ")"
			args := make([]any, 1, len(chunk)+1)
			args[0] = proxyUserID
			for _, id := range chunk {
				args = append(args, id)
			}
			rows, err := scanWatchProgressQuery(ws.db, proxyUserID, query, args)
			if err != nil {
				continue
			}
			for i := range rows {
				result[rows[i].VirtualItemID] = &rows[i]
			}
		}
		return nil
	})
	return result
}

// GetNextUpSeries returns one row per series the user has played episodes of,
// with the most-recently-played episode per series.
func (ws *WatchStore) GetNextUpSeries(proxyUserID string) ([]WatchProgress, error) {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	stmt, err := ws.db.prepare(`
		SELECT virtual_item_id, server_id, original_item_id, item_type,
			series_virtual_id, series_original_id, series_name,
			parent_index_number, index_number, name, production_year, provider_tmdb,
			position_ticks, runtime_ticks, played, is_favorite, last_played, updated_at, hidden_from_resume
		FROM user_watch_progress
		WHERE proxy_user_id = ? AND item_type = 'Episode' AND series_name != ''
			AND (played = 1 OR position_ticks > 0)
		ORDER BY series_name, parent_index_number DESC, index_number DESC
	`)
	if err != nil {
		return nil, err
	}
	defer stmt.finalize()
	if err := stmt.bindAll(proxyUserID); err != nil {
		return nil, err
	}
	all, err := scanWatchRows(proxyUserID, stmt)
	if err != nil {
		return nil, err
	}
	// Deduplicate: keep only the highest-numbered episode per series. The series identity
	// is the virtual ID, not the display name — two different series can share a name, and
	// folding them together would hide one of them from Continue Watching.
	seen := map[string]bool{}
	result := make([]WatchProgress, 0)
	for _, row := range all {
		key := row.SeriesVirtualID
		if key == "" {
			key = row.SeriesName
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, row)
	}
	sort.SliceStable(result, func(i, j int) bool { return result[i].LastPlayed > result[j].LastPlayed })
	return result, nil
}

// GetNextUpForSeries returns the highest-numbered episode the user has watched
// (played or in-progress) for a specific series, identified by virtual series ID.
func (ws *WatchStore) GetNextUpForSeries(proxyUserID, seriesVirtualID string) *WatchProgress {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	stmt, err := ws.db.prepare(`
		SELECT virtual_item_id, server_id, original_item_id, item_type,
			series_virtual_id, series_original_id, series_name,
			parent_index_number, index_number, name, production_year, provider_tmdb,
			position_ticks, runtime_ticks, played, is_favorite, last_played, updated_at, hidden_from_resume
		FROM user_watch_progress
		WHERE proxy_user_id = ? AND series_virtual_id = ? AND item_type = 'Episode'
			AND (played = 1 OR position_ticks > 0)
		ORDER BY parent_index_number DESC, index_number DESC
		LIMIT 1
	`)
	if err != nil {
		return nil
	}
	defer stmt.finalize()
	if err := stmt.bindAll(proxyUserID, seriesVirtualID); err != nil {
		return nil
	}
	rows, _ := scanWatchRows(proxyUserID, stmt)
	if len(rows) == 0 {
		return nil
	}
	return &rows[0]
}

// DeleteUser removes all watch data for a proxy user.
func (ws *WatchStore) DeleteUser(proxyUserID string) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.db.writeParams(`DELETE FROM user_watch_progress WHERE proxy_user_id = ?`, proxyUserID)
}

// DeleteVirtualItems removes state only for media identities that no longer have
// any upstream instance. Server deletion must not erase a surviving virtual item.
func (ws *WatchStore) DeleteVirtualItems(virtualItemIDs []string) error {
	if len(virtualItemIDs) == 0 {
		return nil
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	const chunkSize = 400
	for start := 0; start < len(virtualItemIDs); start += chunkSize {
		end := start + chunkSize
		if end > len(virtualItemIDs) {
			end = len(virtualItemIDs)
		}
		ids := virtualItemIDs[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
		args := make([]any, 0, len(ids))
		for _, id := range ids {
			args = append(args, id)
		}
		if err := ws.db.writeParams(`DELETE FROM user_watch_progress WHERE virtual_item_id IN (`+placeholders+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

const (
	cleanupExpiredResumePrimaryQuery = `
		SELECT rowid, virtual_item_id, played, is_favorite, updated_at
		FROM user_watch_progress
		WHERE proxy_user_id = ? AND position_ticks > 0 AND last_played > 0 AND last_played < ?
		ORDER BY last_played ASC
		LIMIT ?`

	cleanupExpiredResumeFallbackQuery = `
		SELECT rowid, virtual_item_id, played, is_favorite, updated_at
		FROM user_watch_progress
		WHERE proxy_user_id = ? AND position_ticks > 0 AND last_played <= 0 AND updated_at < ?
		LIMIT ?`

	cleanupAliasToCanonQuery = `SELECT virtual_id FROM media_merge_aliases WHERE alias_id = ? LIMIT 1`

	cleanupCanonAliasesQuery = `SELECT alias_id FROM media_merge_aliases WHERE virtual_id = ?`

	cleanupPeerByPKQuery = `SELECT 1 FROM user_watch_progress WHERE proxy_user_id = ? AND virtual_item_id = ? AND updated_at <= ? LIMIT 1`
)

// CleanupExpiredResumeBatch deletes pure expired resume rows (unless they
// shadow or tie a peer in the same canonical merge group) and clears
// position_ticks/hidden_from_resume on expired rows that carry played or
// favorite history or shadow peers, in a single bounded transaction without
// modifying updated_at.
func (ws *WatchStore) CleanupExpiredResumeBatch(proxyUserID string, cutoffMs, nowMs int64, limit int) (deleted int, cleared int, err error) {
	_ = nowMs
	return ws.cleanupExpiredResumeBatchMode(proxyUserID, cutoffMs, limit, false)
}

// CleanupExpiredResumeFallbackBatch cleans only malformed expired resume rows
// with last_played <= 0 and updated_at < cutoffMs so high-volume primary sweeps
// cannot starve fallback rows.
func (ws *WatchStore) CleanupExpiredResumeFallbackBatch(proxyUserID string, cutoffMs int64, limit int) (deleted int, cleared int, err error) {
	return ws.cleanupExpiredResumeBatchMode(proxyUserID, cutoffMs, limit, true)
}

func (ws *WatchStore) cleanupExpiredResumeBatchMode(proxyUserID string, cutoffMs int64, limit int, fallbackOnly bool) (deleted int, cleared int, err error) {
	if ws == nil || ws.db == nil {
		return 0, 0, fmt.Errorf("watch store: database unavailable")
	}
	if proxyUserID == "" || cutoffMs <= 0 {
		return 0, 0, nil
	}
	if limit <= 0 {
		limit = 200
	}

	ws.mu.Lock()
	defer ws.mu.Unlock()

	var batchDeleted, batchCleared int
	err = ws.db.withWriteTx(func() error {
		aliasToCanonStmt, prepErr := ws.db.prepare(cleanupAliasToCanonQuery)
		if prepErr != nil {
			return prepErr
		}
		defer aliasToCanonStmt.finalize()

		canonAliasesStmt, prepErr := ws.db.prepare(cleanupCanonAliasesQuery)
		if prepErr != nil {
			return prepErr
		}
		defer canonAliasesStmt.finalize()

		peerByPKStmt, prepErr := ws.db.prepare(cleanupPeerByPKQuery)
		if prepErr != nil {
			return prepErr
		}
		defer peerByPKStmt.finalize()

		peerExists := func(id string, updatedAt int64) (bool, error) {
			if err := peerByPKStmt.reset(); err != nil {
				return false, err
			}
			if err := peerByPKStmt.bindAll(proxyUserID, id, updatedAt); err != nil {
				return false, err
			}
			return peerByPKStmt.step()
		}

		hasShadowedPeer := func(virtualItemID string, updatedAt int64) (bool, error) {
			if err := aliasToCanonStmt.reset(); err != nil {
				return false, err
			}
			if err := aliasToCanonStmt.bindAll(virtualItemID); err != nil {
				return false, err
			}
			canon := virtualItemID
			if hasCanon, err := aliasToCanonStmt.step(); err != nil {
				return false, err
			} else if hasCanon {
				canon = aliasToCanonStmt.columnText(0)
			}
			if canon != virtualItemID {
				if exists, err := peerExists(canon, updatedAt); err != nil || exists {
					return exists, err
				}
			}
			if err := canonAliasesStmt.reset(); err != nil {
				return false, err
			}
			if err := canonAliasesStmt.bindAll(canon); err != nil {
				return false, err
			}
			var aliasIDs []string
			for {
				hasRow, err := canonAliasesStmt.step()
				if err != nil {
					return false, err
				}
				if !hasRow {
					break
				}
				if aliasID := canonAliasesStmt.columnText(0); aliasID != "" && aliasID != virtualItemID {
					aliasIDs = append(aliasIDs, aliasID)
				}
			}
			for _, aliasID := range aliasIDs {
				if exists, err := peerExists(aliasID, updatedAt); err != nil || exists {
					return exists, err
				}
			}
			return false, nil
		}

		var deleteIDs, clearIDs []int64
		collect := func(query string, args ...any) (int, error) {
			stmt, prepErr := ws.db.prepare(query)
			if prepErr != nil {
				return 0, prepErr
			}
			defer stmt.finalize()
			if bindErr := stmt.bindAll(args...); bindErr != nil {
				return 0, bindErr
			}
			total := 0
			for {
				hasRow, stepErr := stmt.step()
				if stepErr != nil {
					return 0, stepErr
				}
				if !hasRow {
					break
				}
				rowID := stmt.columnInt64(0)
				virtualItemID := stmt.columnText(1)
				played := stmt.columnInt(2) != 0
				isFavorite := stmt.columnInt(3) != 0
				updatedAt := stmt.columnInt64(4)
				total++
				if !played && !isFavorite {
					shadows, peerErr := hasShadowedPeer(virtualItemID, updatedAt)
					if peerErr != nil {
						return 0, peerErr
					}
					if shadows {
						clearIDs = append(clearIDs, rowID)
					} else {
						deleteIDs = append(deleteIDs, rowID)
					}
				} else {
					clearIDs = append(clearIDs, rowID)
				}
			}
			return total, nil
		}

		if fallbackOnly {
			if _, selErr := collect(cleanupExpiredResumeFallbackQuery, proxyUserID, cutoffMs, limit); selErr != nil {
				return selErr
			}
		} else {
			total, selErr := collect(cleanupExpiredResumePrimaryQuery, proxyUserID, cutoffMs, limit)
			if selErr != nil {
				return selErr
			}
			if total < limit {
				if _, selErr = collect(cleanupExpiredResumeFallbackQuery, proxyUserID, cutoffMs, limit-total); selErr != nil {
					return selErr
				}
			}
		}

		for chunk := range slices.Chunk(deleteIDs, watchProgressBatchChunkSize) {
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			args := make([]any, 0, len(chunk))
			for _, id := range chunk {
				args = append(args, id)
			}
			if execErr := ws.db.execParams(`DELETE FROM user_watch_progress WHERE rowid IN (`+placeholders+`)`, args...); execErr != nil {
				return execErr
			}
		}
		for chunk := range slices.Chunk(clearIDs, watchProgressBatchChunkSize) {
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			args := make([]any, 0, len(chunk))
			for _, id := range chunk {
				args = append(args, id)
			}
			if execErr := ws.db.execParams(`UPDATE user_watch_progress SET position_ticks = 0, hidden_from_resume = 0 WHERE rowid IN (`+placeholders+`)`, args...); execErr != nil {
				return execErr
			}
		}
		batchDeleted = len(deleteIDs)
		batchCleared = len(clearIDs)
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return batchDeleted, batchCleared, nil
}

// CheckpointWALPassive runs a non-blocking passive WAL checkpoint.
func (ws *WatchStore) CheckpointWALPassive() error {
	if ws == nil || ws.db == nil {
		return nil
	}
	return ws.db.withWriteLock(func() error {
		return ws.db.exec(`PRAGMA wal_checkpoint(PASSIVE)`)
	})
}

// DeleteServerData is retained for compatibility with callers outside the upstream
// deletion flow. New server deletion code must use DeleteVirtualItems with the
// orphan list returned by IDStore.
func (ws *WatchStore) DeleteServerData(serverID string) error {
	if serverID == "" {
		return nil
	}
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.db.writeParams(`DELETE FROM user_watch_progress WHERE server_id = ?`, serverID)
}

func scanWatchRows(proxyUserID string, stmt *sqliteStmt) ([]WatchProgress, error) {
	var results []WatchProgress
	for {
		hasRow, err := stmt.step()
		if err != nil {
			return nil, err
		}
		if !hasRow {
			break
		}
		results = append(results, WatchProgress{
			ProxyUserID:       proxyUserID,
			VirtualItemID:     stmt.columnText(0),
			ServerID:          stmt.columnText(1),
			OriginalItemID:    stmt.columnText(2),
			ItemType:          stmt.columnText(3),
			SeriesVirtualID:   stmt.columnText(4),
			SeriesOriginalID:  stmt.columnText(5),
			SeriesName:        stmt.columnText(6),
			ParentIndexNumber: stmt.columnInt(7),
			IndexNumber:       stmt.columnInt(8),
			Name:              stmt.columnText(9),
			ProductionYear:    stmt.columnInt(10),
			ProviderTmdb:      stmt.columnText(11),
			PositionTicks:     stmt.columnInt64(12),
			RuntimeTicks:      stmt.columnInt64(13),
			Played:            stmt.columnInt(14) != 0,
			IsFavorite:        stmt.columnInt(15) != 0,
			LastPlayed:        stmt.columnInt64(16),
			UpdatedAt:         stmt.columnInt64(17),
			HiddenFromResume:  stmt.columnInt(18) != 0,
		})
	}
	return results, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
