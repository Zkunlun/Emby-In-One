package backend

import (
	"sync"
	"time"
)

const (
	playbackWatchCacheLimit = 1024
	playbackWatchFetchRetry = 30 * time.Second
)

type playbackWatchCacheKey struct {
	Session       playbackWatchSession
	VirtualItemID string
}

type playbackWatchCacheEntry struct {
	Metadata              WatchProgress
	Runtime               playbackRuntimeCandidate
	Position              playbackPositionCandidate
	Live                  bool
	Closed                bool
	Active                bool
	PlaybackInfoPreloaded bool
	PreloadGeneration     uint64
	Superseded            bool
	FetchAttempts         int
	Fetching              bool
	LastFetch             time.Time
	Seen                  time.Time
	NextSequence          uint64
	LastCommitted         uint64
}

type playbackWatchSnapshot struct {
	Key      playbackWatchCacheKey
	Entry    *playbackWatchCacheEntry
	Value    playbackWatchCacheEntry
	Sequence uint64
}

type playbackWatchSeriesHidden struct {
	Sequence uint64
	Seen     time.Time
}

type userStateMutationSeq struct {
	played   uint64
	favorite uint64
	position uint64
	seen     time.Time
}

func (s *userStateMutationSeq) maxSeq() uint64 {
	if s == nil {
		return 0
	}
	m := s.played
	if s.favorite > m {
		m = s.favorite
	}
	if s.position > m {
		m = s.position
	}
	return m
}

type playbackWatchCache struct {
	mu                  sync.Mutex
	entries             map[playbackWatchCacheKey]*playbackWatchCacheEntry
	shared              map[playbackWatchSharedKey]*playbackWatchSharedState
	seriesHidden        map[playbackWatchSharedKey]playbackWatchSeriesHidden
	userStateSeq        map[playbackWatchSharedKey]*userStateMutationSeq
	nextUserStateSeq    uint64
	evictedUserStateSeq uint64
	visibilitySeq       uint64
}

func (cache *playbackWatchCache) leaseMetadata(lease PlaybackLeaseSnapshot) WatchProgress {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	var metadata WatchProgress
	var seen time.Time
	for key, entry := range cache.entries {
		session := key.Session
		if key.VirtualItemID == lease.ItemID && session.ProxyUserID == lease.UserID &&
			session.Source.ServerID == lease.ServerID && session.PlaybackDeviceID == lease.DeviceID &&
			session.PlaySessionID == lease.PlaySessionID && entry.Seen.After(seen) &&
			(entry.Metadata.Name != "" || entry.Metadata.ItemType != "") {
			metadata, seen = entry.Metadata, entry.Seen
		}
	}
	return metadata
}

func (cache *playbackWatchCache) prune(now time.Time) {
	cache.pruneShared(now)
	for key, entry := range cache.entries {
		if now.Sub(entry.Seen) > activeStreamTTL {
			delete(cache.entries, key)
		}
	}
	for key, entry := range cache.seriesHidden {
		if now.Sub(entry.Seen) > activeStreamTTL {
			delete(cache.seriesHidden, key)
		}
	}
	for key, entry := range cache.userStateSeq {
		if now.Sub(entry.seen) > activeStreamTTL {
			cache.evictUserStateSeqLocked(key, entry)
		}
	}
}

func (cache *playbackWatchCache) room(now time.Time) {
	cache.prune(now)
	if cache.entries == nil {
		cache.entries = make(map[playbackWatchCacheKey]*playbackWatchCacheEntry)
	}
	if len(cache.entries) < playbackWatchCacheLimit {
		return
	}
	var oldestKey playbackWatchCacheKey
	var oldest *playbackWatchCacheEntry
	for key, entry := range cache.entries {
		if oldest == nil || entry.Seen.Before(oldest.Seen) {
			oldestKey, oldest = key, entry
		}
	}
	delete(cache.entries, oldestKey)
}

func samePlaybackWatchScope(a, b playbackWatchCacheKey) bool {
	return a.VirtualItemID == b.VirtualItemID &&
		a.Session.ProxyUserID == b.Session.ProxyUserID &&
		a.Session.PlaybackDeviceID == b.Session.PlaybackDeviceID &&
		a.Session.PlaySessionID == b.Session.PlaySessionID &&
		a.Session.Source.ServerID == b.Session.Source.ServerID &&
		a.Session.Source.OriginalItemID == b.Session.Source.OriginalItemID
}

func cachedWatchMediaSourceID(key playbackWatchCacheKey, entry *playbackWatchCacheEntry) string {
	if key.Session.Source.MediaSourceID != "" {
		return key.Session.Source.MediaSourceID
	}
	if entry.Runtime.SingleMediaSource {
		return entry.Runtime.Source.MediaSourceID
	}
	return ""
}

// PlaybackInfo preloads all versions. Only an actually observed active source,
// or an independently qualified single-source entry, may bridge an omitted ID.
func (cache *playbackWatchCache) activeKey(key playbackWatchCacheKey) playbackWatchCacheKey {
	if key.Session.PlaybackDeviceID == "" || key.Session.PlaySessionID == "" {
		return key
	}
	var selected playbackWatchCacheKey
	var latest *playbackWatchCacheEntry
	var mediaID string
	for candidate, entry := range cache.entries {
		id := cachedWatchMediaSourceID(candidate, entry)
		if !entry.Active || entry.Closed || id == "" || !samePlaybackWatchScope(key, candidate) ||
			(key.Session.Source.MediaSourceID != "" && key.Session.Source.MediaSourceID != id) {
			continue
		}
		if latest != nil && id != mediaID {
			return key // Multiple observed versions: the omitted ID is ambiguous.
		}
		if latest == nil || entry.Seen.After(latest.Seen) {
			selected, latest, mediaID = candidate, entry, id
		}
	}
	if latest != nil {
		return selected
	}
	return key
}

func (cache *playbackWatchCache) begin(key playbackWatchCacheKey, kind playbackWatchEventKind) (playbackWatchSnapshot, bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	now := time.Now()
	cache.prune(now)
	if kind != playbackWatchStarted {
		key = cache.activeKey(key)
	}
	entry := cache.entries[key]
	if entry != nil && entry.Closed && kind != playbackWatchStarted {
		return playbackWatchSnapshot{}, false
	}
	if entry != nil && kind == playbackWatchStarted {
		// Every new start clears old positions and supersedes in-flight work,
		// even if the client reused an ID after failing to report a prior stop.
		entry = &playbackWatchCacheEntry{
			Metadata: entry.Metadata, Runtime: entry.Runtime, Live: entry.Live,
			LastFetch: entry.LastFetch, FetchAttempts: entry.FetchAttempts,
		}
		cache.entries[key] = entry
	}
	if entry == nil {
		cache.room(now)
		entry = &playbackWatchCacheEntry{}
		cache.entries[key] = entry
	}
	entry.Seen = now
	entry.NextSequence++
	return playbackWatchSnapshot{Key: key, Entry: entry, Value: *entry, Sequence: entry.NextSequence}, true
}

func (cache *playbackWatchCache) claimFetch(snapshot playbackWatchSnapshot, kind playbackWatchEventKind) bool {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry := cache.entries[snapshot.Key]
	if entry != snapshot.Entry || (entry.Closed && kind != playbackWatchStarted) || entry.Fetching {
		return false
	}
	now := time.Now()
	if !entry.LastFetch.IsZero() &&
		(now.Sub(entry.LastFetch) < playbackWatchFetchRetry ||
			(kind == playbackWatchProgress && entry.FetchAttempts >= 3)) {
		return false
	}
	entry.Fetching, entry.LastFetch = true, now
	entry.FetchAttempts++
	return true
}

func (cache *playbackWatchCache) finishFetch(snapshot playbackWatchSnapshot, metadata WatchProgress, runtime playbackRuntimeCandidate, live, success bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry := cache.entries[snapshot.Key]
	if entry != snapshot.Entry {
		return
	}
	entry.Fetching = false
	if !success || entry.Closed {
		return
	}
	entry.Metadata = metadata
	if runtime.Source.valid() {
		entry.Runtime = runtime
	}
	entry.Live = entry.Live || live
}

// No network access is allowed inside commit/mutate. Both take cache.mu before
// WatchStore.mu, so an explicit reset cannot race an old snapshot's database write.
func (cache *playbackWatchCache) commit(snapshot playbackWatchSnapshot, metadata WatchProgress, event playbackWatchEvent, session playbackWatchSession, write func() error) error {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry := cache.entries[snapshot.Key]
	if entry != snapshot.Entry || entry.Closed ||
		(snapshot.Sequence < entry.LastCommitted && event.Kind != playbackWatchStopped) {
		return nil
	}
	if err := write(); err != nil {
		return err
	}
	// A terminal event must still close its own entry if a later progress write
	// finished while metadata was being fetched. A new start has a new pointer.
	if snapshot.Sequence > entry.LastCommitted {
		entry.LastCommitted = snapshot.Sequence
	}
	entry.Active = true
	entry.Seen = time.Now()
	if metadata.ItemType != "" {
		entry.Metadata = metadata
	}
	if event.Runtime.valid() && event.Runtime.Ticks > 0 {
		entry.Runtime = playbackRuntimeCandidate{
			Source: event.Source, Ticks: event.Runtime.Ticks,
			SingleMediaSource: entry.Runtime.SingleMediaSource,
		}
	}
	entry.Live = entry.Live || event.Live
	if event.Position.valid() && session.identified() {
		entry.Position = playbackPositionCandidate{Session: session, Position: event.Position}
	}
	if event.Kind == playbackWatchStopped {
		entry.Position = playbackPositionCandidate{}
		// Keep a bounded tombstone so delayed progress cannot revive this session.
		// Without a session ID, subsequent explicit progress cannot be classified
		// as belonging to an old playback and must remain usable.
		entry.Closed = session.PlaySessionID != ""
		if entry.Closed && session.PlaybackDeviceID != "" {
			for key, peer := range cache.entries {
				if samePlaybackWatchScope(snapshot.Key, key) {
					peer.Closed = true
					peer.Position = playbackPositionCandidate{}
				}
			}
		}
	}
	return nil
}

func (cache *playbackWatchCache) mutate(userID, virtualItemID string, reset bool, write func() error) error {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if reset {
		cache.invalidateShared(userID, virtualItemID)
		for key := range cache.entries {
			if key.Session.ProxyUserID == userID && key.VirtualItemID == virtualItemID {
				delete(cache.entries, key)
			}
		}
	}
	return write()
}

func (cache *playbackWatchCache) setResumeVisibility(userID, itemID string, hide bool, write func() error) error {
	return cache.setResumeVisibilityWithScope(userID, itemID, hide, nil, func() ([]string, error) {
		return nil, write()
	})
}

func (cache *playbackWatchCache) recordSeriesHidden(userID, seriesID string, seq uint64, now time.Time) {
	if seriesID == "" {
		return
	}
	if cache.seriesHidden == nil {
		cache.seriesHidden = make(map[playbackWatchSharedKey]playbackWatchSeriesHidden)
	}
	key := playbackWatchSharedKey{UserID: userID, ItemID: seriesID}
	if _, exists := cache.seriesHidden[key]; !exists && len(cache.seriesHidden) >= playbackWatchCacheLimit {
		var oldestKey playbackWatchSharedKey
		var oldestSeen time.Time
		for candidate, entry := range cache.seriesHidden {
			if oldestSeen.IsZero() || entry.Seen.Before(oldestSeen) {
				oldestKey, oldestSeen = candidate, entry.Seen
			}
		}
		delete(cache.seriesHidden, oldestKey)
	}
	cache.seriesHidden[key] = playbackWatchSeriesHidden{Sequence: seq, Seen: now}
}

func (cache *playbackWatchCache) isSeriesHiddenBefore(userID, seriesID string, visibilitySeq uint64) bool {
	if userID == "" || seriesID == "" || visibilitySeq == 0 {
		return false
	}
	entry, ok := cache.seriesHidden[playbackWatchSharedKey{UserID: userID, ItemID: seriesID}]
	return ok && visibilitySeq <= entry.Sequence
}

func (cache *playbackWatchCache) setResumeVisibilityWithScope(userID, itemID string, hide bool, canonical func(string) string, write func() ([]string, error)) error {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	affectedIDs, err := write()
	if err != nil {
		return err
	}
	now := time.Now()
	cache.prune(now)
	canon := func(id string) string {
		if canonical != nil {
			if resolved := canonical(id); resolved != "" {
				return resolved
			}
		}
		return id
	}
	targetSeries := canon(itemID)
	if !hide {
		delete(cache.seriesHidden, playbackWatchSharedKey{UserID: userID, ItemID: itemID})
		delete(cache.seriesHidden, playbackWatchSharedKey{UserID: userID, ItemID: targetSeries})
		return nil
	}
	cache.visibilitySeq++
	cache.recordSeriesHidden(userID, itemID, cache.visibilitySeq, now)
	if targetSeries != itemID {
		cache.recordSeriesHidden(userID, targetSeries, cache.visibilitySeq, now)
	}
	hideShared := func(id string) {
		if id == "" {
			return
		}
		if state := cache.shared[playbackWatchSharedKey{UserID: userID, ItemID: id}]; state != nil {
			state.ResumeHiddenThrough = state.NextSequence
		}
	}
	hideShared(itemID)
	hideShared(targetSeries)
	for _, id := range affectedIDs {
		hideShared(id)
		hideShared(canon(id))
	}
	for key, entry := range cache.entries {
		if key.Session.ProxyUserID != userID || entry == nil || entry.Metadata.SeriesVirtualID == "" {
			continue
		}
		if entry.Metadata.SeriesVirtualID == itemID || canon(entry.Metadata.SeriesVirtualID) == targetSeries {
			hideShared(key.VirtualItemID)
			hideShared(canon(key.VirtualItemID))
		}
	}
	return nil
}

func (cache *playbackWatchCache) remember(key playbackWatchCacheKey, metadata WatchProgress, runtime playbackRuntimeCandidate, live bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	now := time.Now()
	cache.prune(now)
	entry := cache.entries[key]
	if entry == nil || entry.Closed {
		cache.room(now)
		entry = &playbackWatchCacheEntry{}
		cache.entries[key] = entry
	}
	entry.Seen = now
	if metadata.ItemType != "" {
		entry.Metadata = metadata
	}
	if runtime.Source.valid() {
		entry.Runtime = runtime
		entry.PlaybackInfoPreloaded = true
		entry.Superseded = false
		if state := cache.shared[playbackWatchSharedKey{UserID: key.Session.ProxyUserID, ItemID: key.VirtualItemID}]; state != nil {
			entry.PreloadGeneration = state.Generation
		} else {
			entry.PreloadGeneration = 0
		}
	}
	entry.Live = entry.Live || live
}

func (cache *playbackWatchCache) evictUserStateSeqLocked(key playbackWatchSharedKey, entry *userStateMutationSeq) {
	if maxSeq := entry.maxSeq(); maxSeq > cache.evictedUserStateSeq {
		cache.evictedUserStateSeq = maxSeq
	}
	delete(cache.userStateSeq, key)
}

func (cache *playbackWatchCache) ensureUserStateSeqRoomLocked(now time.Time, protect playbackWatchSharedKey) {
	for key, entry := range cache.userStateSeq {
		if key != protect && now.Sub(entry.seen) > activeStreamTTL {
			cache.evictUserStateSeqLocked(key, entry)
		}
	}
	if len(cache.userStateSeq) < playbackWatchCacheLimit {
		return
	}
	var oldestKey playbackWatchSharedKey
	var oldest *userStateMutationSeq
	for candidate, val := range cache.userStateSeq {
		if candidate == protect {
			continue
		}
		if oldest == nil || val.seen.Before(oldest.seen) {
			oldestKey, oldest = candidate, val
		}
	}
	if oldest != nil {
		cache.evictUserStateSeqLocked(oldestKey, oldest)
	}
}

func (cache *playbackWatchCache) beginUserStateMutation(userID, itemID string) uint64 {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.nextUserStateSeq++
	return cache.nextUserStateSeq
}

func (cache *playbackWatchCache) userStateAspectAllowedForKeyLocked(userID, itemID, aspect string, seq uint64) bool {
	if itemID == "" {
		return true
	}
	entry := cache.userStateSeq[playbackWatchSharedKey{UserID: userID, ItemID: itemID}]
	if entry == nil {
		return seq > cache.evictedUserStateSeq
	}
	var committed uint64
	switch aspect {
	case "played":
		committed = entry.played
	case "favorite":
		committed = entry.favorite
	case "position":
		committed = entry.position
	default:
		return true
	}
	if committed == 0 {
		return seq > cache.evictedUserStateSeq
	}
	return seq >= committed
}

// userStateAspectAllowedLocked checks whether seq is not older than the last
// committed sequence for aspect across both initial and current canonical keys.
// Absent keys reject sequences at or below the eviction watermark.
// Must be called with cache.mu held.
func (cache *playbackWatchCache) userStateAspectAllowedLocked(userID, initialItemID, currentItemID, aspect string, seq uint64) bool {
	if seq == 0 {
		return true
	}
	if !cache.userStateAspectAllowedForKeyLocked(userID, initialItemID, aspect, seq) {
		return false
	}
	if currentItemID != initialItemID && !cache.userStateAspectAllowedForKeyLocked(userID, currentItemID, aspect, seq) {
		return false
	}
	return true
}

func (cache *playbackWatchCache) recordUserStateAspectKeyLocked(userID, itemID, aspect string, seq uint64, now time.Time, protect playbackWatchSharedKey) {
	if itemID == "" {
		return
	}
	if cache.userStateSeq == nil {
		cache.userStateSeq = make(map[playbackWatchSharedKey]*userStateMutationSeq)
	}
	key := playbackWatchSharedKey{UserID: userID, ItemID: itemID}
	entry := cache.userStateSeq[key]
	if entry == nil {
		cache.ensureUserStateSeqRoomLocked(now, protect)
		entry = &userStateMutationSeq{seen: now}
		cache.userStateSeq[key] = entry
	}
	entry.seen = now
	switch aspect {
	case "played":
		if seq > entry.played {
			entry.played = seq
		}
	case "favorite":
		if seq > entry.favorite {
			entry.favorite = seq
		}
	case "position":
		if seq > entry.position {
			entry.position = seq
		}
	}
}

// recordUserStateAspectLocked records seq as committed for aspect on both the
// current canonical key and (if changed by a merge during I/O) the initial key.
// Must be called with cache.mu held after the DB write succeeds.
func (cache *playbackWatchCache) recordUserStateAspectLocked(userID, initialItemID, currentItemID, aspect string, seq uint64) {
	if seq == 0 {
		return
	}
	now := time.Now()
	protect := playbackWatchSharedKey{UserID: userID, ItemID: currentItemID}
	cache.recordUserStateAspectKeyLocked(userID, currentItemID, aspect, seq, now, playbackWatchSharedKey{})
	if initialItemID != "" && initialItemID != currentItemID {
		cache.recordUserStateAspectKeyLocked(userID, initialItemID, aspect, seq, now, protect)
	}
}
