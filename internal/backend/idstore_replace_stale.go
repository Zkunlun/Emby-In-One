package backend

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

func sanitizeUpstreamErrorForLog(err error) string {
	if err == nil {
		return ""
	}
	var httpErr *upstreamHTTPStatusError
	if errors.As(err, &httpErr) {
		return fmt.Sprintf("HTTP %d", httpErr.StatusCode)
	}
	if errors.Is(err, context.Canceled) {
		return "request canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "request timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "upstream timeout"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return "upstream transport error"
	}
	return "upstream request error"
}

// isStaleUpstreamItemStatus reports strictly HTTP 400 or 404 from an upstream
// item endpoint. Transient errors (5xx, timeout, cancel, 401, 403, 429) must
// never authorize removing a mapped same-server ID.
func isStaleUpstreamItemStatus(err error) bool {
	return upstreamStatusIs(err, http.StatusBadRequest) || upstreamStatusIs(err, http.StatusNotFound)
}

func validReplacementItemsCollection(payload any) bool {
	raw := payload
	if wrapper, ok := payload.(map[string]any); ok {
		var present bool
		raw, present = wrapper["Items"]
		if !present {
			raw, present = wrapper["items"]
		}
		if !present {
			return false
		}
	}
	items, ok := raw.([]any)
	if !ok {
		return false
	}
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok || mergeWireItemID(m) == "" {
			return false
		}
	}
	return true
}

func validLatestItemsPayload(payload any) bool {
	if items, ok := payload.([]any); ok {
		for _, item := range items {
			m, ok := item.(map[string]any)
			if !ok || mergeWireItemID(m) == "" {
				return false
			}
		}
		return true
	}
	return validReplacementItemsCollection(payload)
}

func validThemeMediaPayload(payload any) bool {
	m, ok := payload.(map[string]any)
	if !ok {
		return false
	}
	found := false
	for _, key := range []string{"ThemeVideosResult", "ThemeSongsResult", "SoundtrackSongsResult"} {
		if section, present := m[key]; present {
			if !validReplacementItemsCollection(section) {
				return false
			}
			found = true
		}
	}
	return found
}

// confirmStaleUpstreamItemID checks directly against the upstream item detail
// endpoint (with a bounded 3s timeout) whether staleID returns HTTP 400/404.
// Ambiguous sub-resource failures (missing Season, next-season 404) must never
// authorize deleting a mapped ID without direct item confirmation.
func (a *App) confirmStaleUpstreamItemID(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, staleID string) bool {
	if a == nil || client == nil || staleID == "" || !a.isServerAllowed(reqCtx, client.ID) {
		return false
	}
	checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, _, err := client.requestJSONWithStatus(checkCtx, reqCtx, a.Identity, http.MethodGet,
		"/Users/"+client.clientUserID()+"/Items/"+staleID, nil, nil)
	return err != nil && isStaleUpstreamItemStatus(err)
}

// normalizeWatchSeriesMetadataLocked canonicalizes SeriesVirtualID and drops or
// refreshes a stale SeriesOriginalID under watchLifecycleMu.RLock(). It never
// acquires watchLifecycleMu or watchPlayback.mu.
func (a *App) normalizeWatchSeriesMetadataLocked(metadata *WatchProgress) {
	if a == nil || a.IDStore == nil || metadata == nil || metadata.SeriesVirtualID == "" {
		return
	}
	if canon := a.IDStore.CanonicalMergeID(metadata.SeriesVirtualID); canon != "" {
		metadata.SeriesVirtualID = canon
	}
	if metadata.SeriesOriginalID != "" && metadata.ServerID != "" &&
		!a.watchItemHasOriginalID(metadata.SeriesVirtualID, metadata.ServerID, metadata.SeriesOriginalID) {
		metadata.SeriesOriginalID = a.watchItemOriginalID(metadata.SeriesVirtualID, metadata.ServerID)
	}
}

func promoteLiveSameServerMembers(members []mergeStoredMember, serverID, liveOriginalID string) []mergeStoredMember {
	firstIdx := -1
	for i, m := range members {
		if m.Ref.ServerID == serverID {
			firstIdx = i
			break
		}
	}
	if firstIdx < 0 {
		return members
	}
	var promoted, rest []mergeStoredMember
	for i := firstIdx; i < len(members); i++ {
		if members[i].Ref.ServerID == serverID && members[i].Ref.ItemID == liveOriginalID {
			promoted = append(promoted, members[i])
		} else {
			rest = append(rest, members[i])
		}
	}
	if len(promoted) == 0 {
		return members
	}
	out := make([]mergeStoredMember, 0, len(members))
	out = append(out, members[:firstIdx]...)
	out = append(out, promoted...)
	out = append(out, rest...)
	return out
}

func promoteLiveSameServerInstances(items []AdditionalInstance, serverID, liveOriginalID string) []AdditionalInstance {
	firstIdx := -1
	for i, item := range items {
		if item.ServerID == serverID {
			firstIdx = i
			break
		}
	}
	if firstIdx < 0 {
		return items
	}
	var promoted, rest []AdditionalInstance
	for i := firstIdx; i < len(items); i++ {
		if items[i].ServerID == serverID && items[i].OriginalID == liveOriginalID {
			promoted = append(promoted, items[i])
		} else {
			rest = append(rest, items[i])
		}
	}
	if len(promoted) == 0 {
		return items
	}
	out := make([]AdditionalInstance, 0, len(items))
	out = append(out, items[:firstIdx]...)
	out = append(out, promoted...)
	out = append(out, rest...)
	return out
}

// replaceStaleSameServerInstances atomically removes confirmed 400/404 old IDs
// for serverID in virtualID once liveOriginalID for the same (virtualID, serverID)
// has been confirmed with HTTP 200. It must only be called after network I/O
// finishes (never holding locks across I/O).
func (a *App) replaceStaleSameServerInstances(reqCtx *RequestContext, virtualID, serverID string, staleOriginalIDs []string, liveOriginalID string) {
	if a == nil || a.IDStore == nil || virtualID == "" || serverID == "" || liveOriginalID == "" || len(staleOriginalIDs) == 0 {
		return
	}

	// Strict global lock order: watchLifecycleMu -> watchPlayback.mu -> IDStore.mu -> WatchStore.mu -> db.withWriteTx.
	a.watchLifecycleMu.Lock()
	if a.lifecyclePending || !a.mediaAccessScopeLocked(reqCtx).allows(serverID) {
		a.watchLifecycleMu.Unlock()
		return
	}
	a.watchPlayback.mu.Lock()
	a.IDStore.mu.Lock()
	if a.WatchStore != nil {
		a.WatchStore.mu.Lock()
	}
	defer func() {
		if a.WatchStore != nil {
			a.WatchStore.mu.Unlock()
		}
		a.IDStore.mu.Unlock()
		a.watchPlayback.mu.Unlock()
		a.watchLifecycleMu.Unlock()
	}()

	s := a.IDStore
	if s.closed || !s.sourceAllowedForMergeLocked(serverID) {
		return
	}
	virtualID = s.canonicalMergeIDLocked(virtualID)
	existingGroup := s.storedMergeGroupLocked(virtualID)
	existingEntry := s.virtualToOriginal[virtualID]
	if existingGroup == nil && existingEntry == nil {
		return
	}

	var currentInstances []AdditionalInstance
	if existingGroup != nil {
		currentInstances = mergeGroupInstances(existingGroup)
	} else {
		currentInstances = append([]AdditionalInstance{{OriginalID: existingEntry.OriginalID, ServerID: existingEntry.ServerID}}, existingEntry.OtherInstances...)
	}

	hasLive := false
	currentServerIDs := make(map[string]bool, len(currentInstances))
	for _, inst := range currentInstances {
		if inst.ServerID == serverID {
			currentServerIDs[inst.OriginalID] = true
			if inst.OriginalID == liveOriginalID {
				hasLive = true
			}
		}
	}
	if !hasLive {
		return
	}

	staleSet := make(map[string]bool, len(staleOriginalIDs))
	staleIDs := make([]string, 0, len(staleOriginalIDs))
	for _, raw := range staleOriginalIDs {
		id := strings.TrimSpace(raw)
		if id == "" || id == liveOriginalID || staleSet[id] || !currentServerIDs[id] {
			continue
		}
		staleSet[id] = true
		staleIDs = append(staleIDs, id)
	}
	if len(staleIDs) == 0 {
		return
	}

	watchIDs := []string{virtualID}
	if existingGroup != nil {
		watchIDs = append(watchIDs, existingGroup.Aliases...)
	}

	// Find item-qualified media-source routing handles belonging to stale IDs,
	// skipping any handle still owned by another merge group or non-handle mapping.
	hasSurvivingHandleOwner := func(item, source string) bool {
		target := AdditionalInstance{ServerID: serverID, OriginalID: item}
		for gid, g := range s.mergeState.Groups {
			if g == nil || gid == virtualID {
				continue
			}
			for _, m := range g.Members {
				if m.Ref.ServerID == serverID && m.Ref.ItemID == item && (m.Ref.MediaSourceID == source || m.Ref.MediaSourceID == "") {
					return true
				}
			}
			if containsInstance(g.LegacyItems, target) {
				return true
			}
			for _, v := range g.LegacyVersions {
				if v.ServerID == serverID && v.ItemID == item && containsString(v.SourceIDs, source) {
					return true
				}
			}
		}
		for otherVID, otherEntry := range s.virtualToOriginal {
			if otherEntry == nil || otherVID == virtualID {
				continue
			}
			otherCanon := s.canonicalMergeIDLocked(otherVID)
			if otherCanon == virtualID {
				continue
			}
			if _, isGroup := s.mergeState.Groups[otherCanon]; isGroup {
				continue
			}
			if _, _, isHandle := decodeMergeSourceRoute(otherEntry.OriginalID); isHandle {
				continue
			}
			if otherEntry.ServerID == serverID && otherEntry.OriginalID == item {
				return true
			}
			if containsInstance(otherEntry.OtherInstances, target) {
				return true
			}
		}
		return false
	}

	var staleHandleIDs []string
	staleHandleOrigs := make(map[string]string)
	for handleID, entry := range s.virtualToOriginal {
		if entry == nil || entry.ServerID != serverID {
			continue
		}
		if item, source, ok := decodeMergeSourceRoute(entry.OriginalID); ok && staleSet[item] {
			if hasSurvivingHandleOwner(item, source) {
				continue
			}
			staleHandleIDs = append(staleHandleIDs, handleID)
			staleHandleOrigs[handleID] = entry.OriginalID
		}
	}

	var updatedGroup *mergeStoredGroup
	var updatedInstances []AdditionalInstance
	if existingGroup != nil {
		originalServerOrder := uniqueServerOrder(currentInstances)
		group := cloneMergeGroup(existingGroup)
		promotedMembers := promoteLiveSameServerMembers(group.Members, serverID, liveOriginalID)
		var keptMembers []mergeStoredMember
		for _, member := range promotedMembers {
			if member.Ref.ServerID == serverID && staleSet[member.Ref.ItemID] {
				continue
			}
			keptMembers = append(keptMembers, member)
		}
		group.Members = keptMembers

		promotedLegacy := promoteLiveSameServerInstances(group.LegacyItems, serverID, liveOriginalID)
		var keptLegacy []AdditionalInstance
		for _, item := range promotedLegacy {
			if item.ServerID == serverID && staleSet[item.OriginalID] {
				continue
			}
			keptLegacy = append(keptLegacy, item)
		}
		group.LegacyItems = keptLegacy

		var keptLegacyVersions []mergeLegacyVersions
		for _, v := range group.LegacyVersions {
			if v.ServerID == serverID && staleSet[v.ItemID] {
				continue
			}
			keptLegacyVersions = append(keptLegacyVersions, v)
		}
		group.LegacyVersions = keptLegacyVersions

		if group.Policy == mergePolicyExact && len(group.LegacyItems) != 0 {
			return
		}
		if !validStoredMergeGroup(group) {
			return
		}
		group.ServerOrder = nil
		nextInstances := mergeGroupInstances(group)
		if len(nextInstances) == 0 || !containsInstance(nextInstances, AdditionalInstance{ServerID: serverID, OriginalID: liveOriginalID}) {
			return
		}
		nextServerOrder := uniqueServerOrder(nextInstances)
		survivingSet := make(map[string]bool, len(nextServerOrder))
		for _, sid := range nextServerOrder {
			survivingSet[sid] = true
		}
		survivingServerOrder := make([]string, 0, len(originalServerOrder))
		for _, sid := range originalServerOrder {
			if survivingSet[sid] {
				survivingServerOrder = append(survivingServerOrder, sid)
			}
		}
		if !slices.Equal(nextServerOrder, survivingServerOrder) || len(existingGroup.ServerOrder) > 0 {
			group.ServerOrder = survivingServerOrder
		}
		updatedGroup = group
	} else {
		promoted := promoteLiveSameServerInstances(currentInstances, serverID, liveOriginalID)
		kept := make([]AdditionalInstance, 0, len(promoted))
		for _, inst := range promoted {
			if inst.ServerID == serverID && staleSet[inst.OriginalID] {
				continue
			}
			kept = append(kept, inst)
		}
		if len(kept) == 0 || !containsInstance(kept, AdditionalInstance{ServerID: serverID, OriginalID: liveOriginalID}) {
			return
		}
		updatedInstances = kept
	}

	if s.db != nil && s.persistent {
		sameWatchDB := a.WatchStore != nil && a.WatchStore.db != nil && a.WatchStore.db == s.db
		err := s.db.withWriteTx(func() error {
			if updatedGroup != nil {
				if err := s.writeMergeGroupSQL(updatedGroup, nil); err != nil {
					return err
				}
			} else {
				if err := s.db.execParams(
					`INSERT INTO id_mappings(virtual_id, original_id, server_id) VALUES(?, ?, ?)
 ON CONFLICT(virtual_id) DO UPDATE SET original_id=excluded.original_id, server_id=excluded.server_id`,
					virtualID, updatedInstances[0].OriginalID, updatedInstances[0].ServerID); err != nil {
					return err
				}
				if err := s.db.execParams(`DELETE FROM id_additional_instances WHERE virtual_id = ?`, virtualID); err != nil {
					return err
				}
				for _, inst := range updatedInstances[1:] {
					if err := s.db.execParams(
						`INSERT INTO id_additional_instances(virtual_id, original_id, server_id) VALUES(?, ?, ?)`,
						virtualID, inst.OriginalID, inst.ServerID); err != nil {
						return err
					}
				}
			}
			for _, handleID := range staleHandleIDs {
				if err := s.db.execParams(`DELETE FROM id_additional_instances WHERE virtual_id = ?`, handleID); err != nil {
					return err
				}
				if err := s.db.execParams(`DELETE FROM id_mappings WHERE virtual_id = ?`, handleID); err != nil {
					return err
				}
			}
			if sameWatchDB {
				for _, wid := range watchIDs {
					for _, staleID := range staleIDs {
						if err := s.db.execParams(
							`UPDATE user_watch_progress SET original_item_id = ? WHERE virtual_item_id = ? AND server_id = ? AND original_item_id = ?`,
							liveOriginalID, wid, serverID, staleID); err != nil {
							return err
						}
						if err := s.db.execParams(
							`UPDATE user_watch_progress SET series_original_id = ? WHERE series_virtual_id = ? AND server_id = ? AND series_original_id = ?`,
							liveOriginalID, wid, serverID, staleID); err != nil {
							return err
						}
					}
				}
			}
			return nil
		})
		if err != nil {
			if a.Logger != nil {
				a.Logger.Warnf("Failed to replace stale same-server ID(s) for virtualId=%s server=%s: %s", virtualID, serverID, redactURLInError(err))
			}
			return
		}
	}

	if updatedGroup != nil {
		s.publishMergeGroupLocked(updatedGroup, nil)
	} else {
		s.virtualToOriginal[virtualID] = &idEntry{
			OriginalID:     updatedInstances[0].OriginalID,
			ServerID:       updatedInstances[0].ServerID,
			OtherInstances: append([]AdditionalInstance(nil), updatedInstances[1:]...),
		}
	}
	for _, handleID := range staleHandleIDs {
		orig := staleHandleOrigs[handleID]
		delete(s.virtualToOriginal, handleID)
		delete(s.activeStreamServer, handleID)
		delete(s.originalToVirtual, compositeKey(orig, serverID))
		if list := s.originalIDToVirtual[orig]; len(list) > 0 {
			filtered := list[:0]
			for _, id := range list {
				if id != handleID {
					filtered = append(filtered, id)
				}
			}
			if len(filtered) == 0 {
				delete(s.originalIDToVirtual, orig)
			} else {
				s.originalIDToVirtual[orig] = filtered
			}
		}
	}
	s.rebuildIndexesLocked()
	for _, entry := range a.watchPlayback.entries {
		if entry == nil || entry.Metadata.ServerID != serverID || entry.Metadata.SeriesVirtualID == "" {
			continue
		}
		if (containsString(watchIDs, entry.Metadata.SeriesVirtualID) ||
			s.canonicalMergeIDLocked(entry.Metadata.SeriesVirtualID) == virtualID) &&
			staleSet[entry.Metadata.SeriesOriginalID] {
			entry.Metadata.SeriesVirtualID = virtualID
			entry.Metadata.SeriesOriginalID = liveOriginalID
		}
	}
	if a.Logger != nil {
		a.Logger.Infof("Replaced %d stale same-server ID(s) for virtualId=%s server=%s", len(staleIDs), virtualID, serverID)
	}
}

func containsInstance(items []AdditionalInstance, target AdditionalInstance) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func appendUniqueString(items []string, value string) []string {
	if value == "" || containsString(items, value) {
		return items
	}
	return append(items, value)
}

func uniqueServerOrder(instances []AdditionalInstance) []string {
	var order []string
	for _, inst := range instances {
		order = appendUniqueString(order, inst.ServerID)
	}
	return order
}
