package backend

import (
	"crypto/rand"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type AdditionalInstance struct {
	OriginalID string
	ServerID   string
}

type ResolvedID struct {
	OriginalID     string
	ServerID       string
	OtherInstances []AdditionalInstance
	MediaItemID    string // nonempty only for item-qualified media-source routing handles
}

type IDStoreStats struct {
	MappingCount int  `json:"mappingCount"`
	Persistent   bool `json:"persistent"`
}

type ServerRemovalResult struct {
	RemovedVirtualIDs  []string
	PromotedVirtualIDs []string
}

type idEntry struct {
	OriginalID     string
	ServerID       string
	OtherInstances []AdditionalInstance
}

type activeStreamEntry struct {
	OriginalID string
	ServerID   string
	CreatedAt  time.Time
}

// activeStreamTTL bounds how long a recorded playback server stays valid.
const activeStreamTTL = 4 * time.Hour

type IDStore struct {
	mu         sync.RWMutex
	db         *sqliteDB
	persistent bool
	logger     *Logger

	virtualToOriginal   map[string]*idEntry
	originalToVirtual   map[string]string
	originalIDToVirtual map[string][]string          // originalID → virtual IDs known for it
	activeStreamServer  map[string]activeStreamEntry // virtualItemID → last-chosen server
	configuredSources   map[string]bool              // nil for standalone/internal stores; production is explicit.
	mergeState          mergeStoreState
	primaryPosterTags   map[string]map[string]string
	closed              bool
}

func NewIDStore(dataDir string, logger *Logger, upstreamIDs ...string) (*IDStore, error) {
	if dataDir == "" {
		dataDir = defaultDataDir()
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}

	store := &IDStore{
		logger:              logger,
		virtualToOriginal:   map[string]*idEntry{},
		originalToVirtual:   map[string]string{},
		originalIDToVirtual: map[string][]string{},
		activeStreamServer:  map[string]activeStreamEntry{},
		mergeState:          emptyMergeStoreState(),
		primaryPosterTags:   make(map[string]map[string]string),
	}

	dbPath := filepath.Join(dataDir, "mappings.db")
	db, err := openSQLite(dbPath)
	if err != nil {
		if logger != nil {
			logger.Warnf("SQLite unavailable (%v), using in-memory ID store", err)
		}
		return store, nil
	}
	if err := migrateDatabaseToServerID(db, upstreamIDs, logger); err != nil {
		if logger != nil {
			logger.Errorf("SQLite database migration failed: %v", err)
		}
		_ = closeSQLite(db)
		return nil, fmt.Errorf("migrate database to server_id: %w", err)
	}
	if err := db.exec(`
        PRAGMA journal_mode = WAL;
        PRAGMA synchronous = NORMAL;
        PRAGMA temp_store = MEMORY;
        PRAGMA cache_size = -65536;
        CREATE TABLE IF NOT EXISTS id_mappings (
            virtual_id TEXT PRIMARY KEY,
            original_id TEXT NOT NULL,
            server_id TEXT NOT NULL
        );
        CREATE INDEX IF NOT EXISTS idx_original ON id_mappings(original_id, server_id);
        CREATE TABLE IF NOT EXISTS id_additional_instances (
            virtual_id TEXT NOT NULL,
            original_id TEXT NOT NULL,
            server_id TEXT NOT NULL,
            UNIQUE(virtual_id, original_id, server_id)
        );
        CREATE INDEX IF NOT EXISTS idx_additional_virtual ON id_additional_instances(virtual_id);
        CREATE INDEX IF NOT EXISTS idx_additional_server ON id_additional_instances(server_id);
    `); err != nil {
		_ = closeSQLite(db)
		return nil, err
	}
	store.db = db
	store.persistent = true
	if err := store.initMergeSchema(); err != nil {
		_ = closeSQLite(db)
		return nil, fmt.Errorf("merge schema: %w", err)
	}
	// The database holds user password hashes and per-user watch history, and sqlite
	// creates its files with the process umask. WAL mode adds -wal/-shm siblings.
	chmodPrivate(dbPath, dbPath+"-wal", dbPath+"-shm")
	if err := store.load(); err != nil {
		_ = closeSQLite(db)
		return nil, err
	}
	if logger != nil {
		logger.Infof("SQLite ID store initialized: %d primary mapping(s), %d additional instance mapping(s) loaded", len(store.virtualToOriginal), store.additionalCount())
	}
	return store, nil
}

// DB returns the underlying database handle for shared access.
func (s *IDStore) DB() *sqliteDB {
	return s.db
}

func (s *IDStore) additionalCount() int {
	count := 0
	for _, entry := range s.virtualToOriginal {
		count += len(entry.OtherInstances)
	}
	return count
}

func (s *IDStore) load() error {
	if s.db == nil {
		return nil
	}
	stmt, err := s.db.prepare(`SELECT virtual_id, original_id, server_id FROM id_mappings`)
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
		virtualID := stmt.columnText(0)
		originalID := stmt.columnText(1)
		serverID := stmt.columnText(2)
		s.virtualToOriginal[virtualID] = &idEntry{OriginalID: originalID, ServerID: serverID, OtherInstances: []AdditionalInstance{}}
		s.originalToVirtual[compositeKey(originalID, serverID)] = virtualID
	}

	var duplicateRoutingIDs map[string]bool
	addStmt, err := s.db.prepare(`SELECT virtual_id, original_id, server_id FROM id_additional_instances`)
	if err != nil {
		return err
	}
	defer addStmt.finalize()
	for {
		hasRow, err := addStmt.step()
		if err != nil {
			return err
		}
		if !hasRow {
			break
		}
		virtualID := addStmt.columnText(0)
		originalID := addStmt.columnText(1)
		serverID := addStmt.columnText(2)
		if entry, ok := s.virtualToOriginal[virtualID]; ok {
			candidate := AdditionalInstance{OriginalID: originalID, ServerID: serverID}
			beforeLen := len(entry.OtherInstances)
			isPrimaryDup := entry.OriginalID == originalID && entry.ServerID == serverID
			entry.OtherInstances = appendIfMissing(entry.OtherInstances, candidate)
			if isPrimaryDup || len(entry.OtherInstances) == beforeLen {
				if duplicateRoutingIDs == nil {
					duplicateRoutingIDs = map[string]bool{}
				}
				duplicateRoutingIDs[virtualID] = true
			}
			s.originalToVirtual[compositeKey(originalID, serverID)] = virtualID
		}
	}
	if err := s.loadMergeGroupsLocked(duplicateRoutingIDs); err != nil {
		return err
	}
	s.rebuildIndexesLocked()
	return nil
}

func (s *IDStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := closeSQLite(s.db)
	if err == nil {
		s.closed = true
	}
	return err
}

func compositeKey(originalID, serverID string) string {
	return fmt.Sprintf("%s:%s", originalID, serverID)
}

func (s *IDStore) LookupVirtualID(originalID, serverID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.originalToVirtual[compositeKey(originalID, serverID)]
}

func (s *IDStore) GetOrCreateVirtualID(originalID, serverID string) string {
	if originalID == "" {
		return originalID
	}
	s.mu.RLock()
	if s.configuredSources != nil && !s.configuredSources[serverID] {
		s.mu.RUnlock()
		return ""
	}
	existing, found := s.lookupOriginalIDLocked(originalID, serverID)
	s.mu.RUnlock()
	if found {
		return existing
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.configuredSources != nil && !s.configuredSources[serverID] {
		return ""
	}
	if existing, found := s.lookupOriginalIDLocked(originalID, serverID); found {
		return existing
	}
	virtualID := s.mintOriginalIDLocked(originalID, serverID)
	if s.db != nil {
		if err := s.db.writeParams(insertIDMapping, virtualID, originalID, serverID); err != nil && s.logger != nil {
			s.logger.Warnf("idstore: persist mapping %s -> %s@%s: %v", virtualID, originalID, serverID, err)
		}
	}
	return virtualID
}

const insertIDMapping = "INSERT OR IGNORE INTO id_mappings (virtual_id, original_id, server_id) VALUES (?, ?, ?)"

func (s *IDStore) lookupOriginalIDLocked(originalID, serverID string) (string, bool) {
	if id, ok := s.originalToVirtual[compositeKey(originalID, serverID)]; ok {
		return id, true
	}
	groups := s.mergeState.Items[mergeItemKey{serverID, originalID}]
	if len(groups) > 1 {
		// An ambiguous raw ID must be resolved through an explicit version.
		return "", true
	}
	for id := range groups {
		return id, true
	}
	return "", false
}

func (s *IDStore) mintOriginalIDLocked(originalID, serverID string) string {
	id := s.nextMergeIDLocked()
	s.virtualToOriginal[id] = &idEntry{OriginalID: originalID, ServerID: serverID, OtherInstances: []AdditionalInstance{}}
	s.originalToVirtual[compositeKey(originalID, serverID)] = id
	s.originalIDToVirtual[originalID] = append(s.originalIDToVirtual[originalID], id)
	return id
}

// GetOrCreateVirtualIDsBatch resolves distinct raw IDs with one read lock.
// Newly issued mappings are written together, using one prepared statement.
func (s *IDStore) GetOrCreateVirtualIDsBatch(serverID string, originalIDs []string) map[string]string {
	result := make(map[string]string, len(originalIDs))
	if len(originalIDs) == 0 {
		return result
	}
	var missing []string
	s.mu.RLock()
	if s.configuredSources != nil && !s.configuredSources[serverID] {
		s.mu.RUnlock()
		return result
	}
	for _, originalID := range originalIDs {
		if _, seen := result[originalID]; seen || originalID == "" {
			continue
		}
		id, found := s.lookupOriginalIDLocked(originalID, serverID)
		result[originalID] = id
		if !found {
			missing = append(missing, originalID)
		}
	}
	s.mu.RUnlock()
	if len(missing) == 0 {
		return result
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.configuredSources != nil && !s.configuredSources[serverID] {
		clear(result)
		return result
	}
	// Associations may have absorbed a warm mapping as well as created a
	// missing one while the read lock was released.
	for originalID := range result {
		result[originalID], _ = s.lookupOriginalIDLocked(originalID, serverID)
	}
	pending := missing[:0]
	for _, originalID := range missing {
		if id, found := s.lookupOriginalIDLocked(originalID, serverID); found {
			result[originalID] = id
			continue
		}
		result[originalID] = s.mintOriginalIDLocked(originalID, serverID)
		pending = append(pending, originalID)
	}
	if s.db == nil || len(pending) == 0 {
		return result
	}
	err := s.db.withWriteTx(func() error {
		stmt, err := s.db.prepare(insertIDMapping)
		if err != nil {
			return err
		}
		defer stmt.finalize()
		for _, originalID := range pending {
			if err := stmt.bindAll(result[originalID], originalID, serverID); err != nil {
				return err
			}
			if _, err := stmt.step(); err != nil {
				return err
			}
			if err := stmt.reset(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil && s.logger != nil {
		// Like the single insert, the issued IDs remain valid in this process.
		s.logger.Warnf("idstore: persist %d mappings for server=%s: %v", len(pending), serverID, err)
	}
	return result
}

// RecordPrimaryPosterTag stores an observed tag, including an explicit absence.
func (s *IDStore) RecordPrimaryPosterTag(virtualID, serverID, tag string) {
	s.mu.RLock()
	id := s.canonicalMergeIDLocked(virtualID)
	current, observed := s.primaryPosterTags[id][serverID]
	s.mu.RUnlock()
	if observed && current == tag {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	id = s.canonicalMergeIDLocked(virtualID)
	if s.virtualToOriginal[id] == nil || !s.sourceAllowedForMergeLocked(serverID) {
		return
	}
	tags := s.primaryPosterTags[id]
	if tags == nil {
		tags = make(map[string]string)
		s.primaryPosterTags[id] = tags
	}
	tags[serverID] = tag
}

// PrimaryPosterTags returns a detached snapshot for image routing.
func (s *IDStore) PrimaryPosterTags(virtualID string) map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return maps.Clone(s.primaryPosterTags[s.canonicalMergeIDLocked(virtualID)])
}

func (s *IDStore) prunePrimaryPosterSourceLocked(serverID string) {
	for id, tags := range s.primaryPosterTags {
		delete(tags, serverID)
		if len(tags) == 0 || s.virtualToOriginal[id] == nil {
			delete(s.primaryPosterTags, id)
		}
	}
}

func (s *IDStore) AssociateAdditionalInstance(virtualID, originalID, serverID string) {
	if virtualID == "" || originalID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.configuredSources != nil && !s.configuredSources[serverID] {
		return
	}
	entry, ok := s.virtualToOriginal[virtualID]
	if !ok {
		return
	}
	if s.storedMergeGroupLocked(virtualID) != nil {
		return
	} // precise groups require the transactional version API.
	if entry.OriginalID == originalID && entry.ServerID == serverID {
		return
	}
	entry.OtherInstances = appendIfMissing(entry.OtherInstances, AdditionalInstance{OriginalID: originalID, ServerID: serverID})
	s.originalToVirtual[compositeKey(originalID, serverID)] = virtualID
	if !containsString(s.originalIDToVirtual[originalID], virtualID) {
		s.originalIDToVirtual[originalID] = append(s.originalIDToVirtual[originalID], virtualID)
	}
	if s.db != nil {
		if err := s.db.writeParams(
			`INSERT OR IGNORE INTO id_additional_instances (virtual_id, original_id, server_id) VALUES (?, ?, ?)`,
			virtualID, originalID, serverID,
		); err != nil && s.logger != nil {
			s.logger.Warnf("idstore: persist additional instance %s -> %s@%s: %v", virtualID, originalID, serverID, err)
		}
	}
}

func appendIfMissing(instances []AdditionalInstance, candidate AdditionalInstance) []AdditionalInstance {
	for _, instance := range instances {
		if instance.OriginalID == candidate.OriginalID && instance.ServerID == candidate.ServerID {
			return instances
		}
	}
	return append(instances, candidate)
}

// ContainsVirtualID reports whether value is a virtual resource ID issued by this
// store. It answers the membership question inside the store's own lock instead of
// making every caller copy the whole mapping.
func (s *IDStore) ContainsVirtualID(value string) bool {
	if value == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.virtualToOriginal[value]
	return ok
}

// ContainsOriginalID reports whether value is an upstream ID this store has mapped.
func (s *IDStore) ContainsOriginalID(value string) bool {
	if value == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.originalIDToVirtual[value]) > 0
}

func (s *IDStore) ResolveVirtualID(virtualID string) *ResolvedID {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.virtualToOriginal[virtualID]
	if !ok {
		return nil
	}
	result := &ResolvedID{OriginalID: entry.OriginalID, ServerID: entry.ServerID, OtherInstances: append([]AdditionalInstance(nil), entry.OtherInstances...)}
	if item, source, ok := decodeMergeSourceRoute(entry.OriginalID); ok {
		result.OriginalID = source
		result.MediaItemID = item
	}
	return result
}

// ResolveByOriginalID finds a ResolvedID by original upstream ID.
// This handles clients that send raw upstream IDs instead of virtual IDs.
// ResolveByOriginalID finds a ResolvedID by original upstream ID. This handles clients
// that send raw upstream IDs instead of virtual IDs. The same upstream ID can be known to
// more than one server; the oldest mapping for it wins, which is the one the store issued
// first.
func (s *IDStore) ResolveByOriginalID(originalID string) *ResolvedID {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, virtualID := range s.originalIDToVirtual[originalID] {
		entry, ok := s.virtualToOriginal[virtualID]
		if !ok {
			continue
		}
		return &ResolvedID{
			OriginalID:     entry.OriginalID,
			ServerID:       entry.ServerID,
			OtherInstances: append([]AdditionalInstance(nil), entry.OtherInstances...),
		}
	}
	return nil
}

// ResolveOriginalIDForServer resolves only an explicitly qualified raw ID.
// Rebase the returned locator to that exact source; never choose the oldest
// same-text ID from a different upstream namespace.
func (s *IDStore) ResolveOriginalIDForServer(originalID, serverID string) (string, *ResolvedID, bool) {
	if originalID == "" || serverID == "" {
		return "", nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	virtualID, ok := s.originalToVirtual[compositeKey(originalID, serverID)]
	if !ok {
		return "", nil, false
	}
	entry := s.virtualToOriginal[virtualID]
	if entry == nil {
		return "", nil, false
	}
	instances := append([]AdditionalInstance{{OriginalID: entry.OriginalID, ServerID: entry.ServerID}}, entry.OtherInstances...)
	found := false
	remaining := make([]AdditionalInstance, 0, len(instances))
	for _, instance := range instances {
		if instance.ServerID == serverID && instance.OriginalID == originalID {
			found = true
		} else {
			remaining = append(remaining, instance)
		}
	}
	if !found {
		return "", nil, false
	}
	return virtualID, &ResolvedID{OriginalID: originalID, ServerID: serverID, OtherInstances: remaining}, true
}

func containsString(values []string, candidate string) bool {
	for _, value := range values {
		if value == candidate {
			return true
		}
	}
	return false
}

func (s *IDStore) Stats() IDStoreStats {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return IDStoreStats{MappingCount: len(s.virtualToOriginal), Persistent: s.persistent}
}

// evictExpiredStreamState drops active-stream records that outlived their TTL.
func (s *IDStore) evictExpiredStreamState() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, entry := range s.activeStreamServer {
		if now.Sub(entry.CreatedAt) > activeStreamTTL {
			delete(s.activeStreamServer, k)
		}
	}
}

// RemoveByServerID preserves a virtual identity when the deleted primary has a
// surviving additional instance. Only media with no remaining instance are removed.
func (s *IDStore) RemoveByServerID(serverID string) error {
	_, err := s.RemoveByServerIDPreservingInstances(serverID)
	return err
}

func (s *IDStore) RemoveByServerIDPreservingInstances(serverID string) (ServerRemovalResult, error) {
	var result ServerRemovalResult
	if serverID == "" {
		return result, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	mergeRemoval := s.planMergeSourceRemovalLocked(serverID, nil)
	type promotionPlan struct {
		primary AdditionalInstance
		others  []AdditionalInstance
	}
	promotions := map[string]promotionPlan{}
	removed := map[string]struct{}{}

	for virtualID, entry := range s.virtualToOriginal {
		if entry.ServerID != serverID {
			continue
		}
		remaining := make([]AdditionalInstance, 0, len(entry.OtherInstances))
		for _, other := range entry.OtherInstances {
			if other.ServerID != serverID {
				remaining = append(remaining, other)
			}
		}
		if len(remaining) == 0 {
			removed[virtualID] = struct{}{}
			result.RemovedVirtualIDs = append(result.RemovedVirtualIDs, virtualID)
			continue
		}
		promotions[virtualID] = promotionPlan{primary: remaining[0], others: append([]AdditionalInstance(nil), remaining[1:]...)}
		result.PromotedVirtualIDs = append(result.PromotedVirtualIDs, virtualID)
	}

	if s.db != nil {
		if err := s.db.withWriteTx(func() error {
			for virtualID, plan := range promotions {
				if err := s.db.execParams(`UPDATE id_mappings SET original_id = ?, server_id = ? WHERE virtual_id = ?`, plan.primary.OriginalID, plan.primary.ServerID, virtualID); err != nil {
					return err
				}
				if err := s.db.execParams(`DELETE FROM id_additional_instances WHERE virtual_id = ?`, virtualID); err != nil {
					return err
				}
				for _, other := range plan.others {
					if err := s.db.execParams(`INSERT OR IGNORE INTO id_additional_instances (virtual_id, original_id, server_id) VALUES (?, ?, ?)`, virtualID, other.OriginalID, other.ServerID); err != nil {
						return err
					}
				}
			}
			for virtualID := range removed {
				if err := s.db.execParams(`DELETE FROM id_additional_instances WHERE virtual_id = ?`, virtualID); err != nil {
					return err
				}
				if err := s.db.execParams(`DELETE FROM id_mappings WHERE virtual_id = ?`, virtualID); err != nil {
					return err
				}
			}
			// Surviving primaries only need the deleted server removed from their
			// additional-instance list.
			if err := s.db.execParams(`DELETE FROM id_additional_instances WHERE server_id = ?`, serverID); err != nil {
				return err
			}
			return s.writeMergeRemovalSQL(mergeRemoval)
		}); err != nil {
			return ServerRemovalResult{}, err
		}
	}

	for virtualID, entry := range s.virtualToOriginal {
		if plan, ok := promotions[virtualID]; ok {
			if active, exists := s.activeStreamServer[virtualID]; exists && active.ServerID == serverID {
				delete(s.activeStreamServer, virtualID)
			}
			entry.OriginalID = plan.primary.OriginalID
			entry.ServerID = plan.primary.ServerID
			entry.OtherInstances = append([]AdditionalInstance(nil), plan.others...)
			continue
		}
		if _, ok := removed[virtualID]; ok {
			delete(s.virtualToOriginal, virtualID)
			delete(s.activeStreamServer, virtualID)
			continue
		}
		kept := entry.OtherInstances[:0]
		for _, other := range entry.OtherInstances {
			if other.ServerID != serverID {
				kept = append(kept, other)
			}
		}
		entry.OtherInstances = kept
		if active, ok := s.activeStreamServer[virtualID]; ok && active.ServerID == serverID {
			delete(s.activeStreamServer, virtualID)
		}
	}
	s.publishMergeRemovalLocked(mergeRemoval)
	s.prunePrimaryPosterSourceLocked(serverID)
	s.rebuildIndexesLocked()
	return result, nil
}

// rebuildIndexesLocked recomputes both derived indexes from virtualToOriginal.
func (s *IDStore) rebuildIndexesLocked() {
	rebuilt := make(map[string]string, len(s.originalToVirtual))
	byOriginal := make(map[string][]string, len(s.originalIDToVirtual))
	for virtualID, entry := range s.virtualToOriginal {
		if group := s.storedMergeGroupLocked(virtualID); group != nil {
			if virtualID == group.VirtualID {
				for _, item := range group.LegacyItems {
					rebuilt[compositeKey(item.OriginalID, item.ServerID)] = virtualID
					if !containsString(byOriginal[item.OriginalID], virtualID) {
						byOriginal[item.OriginalID] = append(byOriginal[item.OriginalID], virtualID)
					}
				}
			}
			continue
		}
		rebuilt[compositeKey(entry.OriginalID, entry.ServerID)] = virtualID
		byOriginal[entry.OriginalID] = append(byOriginal[entry.OriginalID], virtualID)
		for _, other := range entry.OtherInstances {
			rebuilt[compositeKey(other.OriginalID, other.ServerID)] = virtualID
			if !containsString(byOriginal[other.OriginalID], virtualID) {
				byOriginal[other.OriginalID] = append(byOriginal[other.OriginalID], virtualID)
			}
		}
	}
	s.originalToVirtual = rebuilt
	s.originalIDToVirtual = byOriginal
}

func randomHex(byteLen int) string {
	bytes := make([]byte, byteLen)
	if _, err := rand.Read(bytes); err != nil {
		// Every virtual ID, proxy user ID and session token is derived from this. A
		// zero-filled fallback would hand out predictable identifiers, and no caller can
		// do anything meaningful with the failure.
		panic("crypto/rand unavailable: " + err.Error())
	}
	return fmt.Sprintf("%x", bytes)
}

func (s *IDStore) SetActiveStream(virtualItemID string, serverID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.configuredSources != nil && !s.configuredSources[serverID] {
		return
	}
	s.activeStreamServer[virtualItemID] = activeStreamEntry{ServerID: serverID, CreatedAt: time.Now()}
}

func (s *IDStore) GetActiveStream(virtualItemID string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.activeStreamServer[virtualItemID]
	if !ok {
		return "", false
	}
	if time.Since(entry.CreatedAt) > activeStreamTTL {
		return "", false
	}
	return entry.ServerID, true
}
