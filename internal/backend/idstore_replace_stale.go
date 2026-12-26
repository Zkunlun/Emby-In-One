package backend

import (
	"net/http"
	"strings"
)

// isStaleUpstreamItemStatus reports strictly HTTP 400 or 404 from an upstream
// item endpoint. Transient errors (5xx, timeout, cancel, 401, 403, 429) must
// never authorize removing a mapped same-server ID.
func isStaleUpstreamItemStatus(err error) bool {
	return upstreamStatusIs(err, http.StatusBadRequest) || upstreamStatusIs(err, http.StatusNotFound)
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
func (a *App) replaceStaleSameServerInstances(virtualID, serverID string, staleOriginalIDs []string, liveOriginalID string) {
	if a == nil || a.IDStore == nil || virtualID == "" || serverID == "" || liveOriginalID == "" || len(staleOriginalIDs) == 0 {
		return
	}

	// Strict global lock order: watchLifecycleMu -> IDStore.mu -> WatchStore.mu -> db.withWriteTx.
	a.watchLifecycleMu.Lock()
	if a.lifecyclePending {
		a.watchLifecycleMu.Unlock()
		return
	}
	a.IDStore.mu.Lock()
	if a.WatchStore != nil {
		a.WatchStore.mu.Lock()
	}
	defer func() {
		if a.WatchStore != nil {
			a.WatchStore.mu.Unlock()
		}
		a.IDStore.mu.Unlock()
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

	// Find item-qualified media-source routing handles belonging to stale IDs.
	var staleHandleIDs []string
	staleHandleOrigs := make(map[string]string)
	for handleID, entry := range s.virtualToOriginal {
		if entry == nil || entry.ServerID != serverID {
			continue
		}
		if item, _, ok := decodeMergeSourceRoute(entry.OriginalID); ok && staleSet[item] {
			staleHandleIDs = append(staleHandleIDs, handleID)
			staleHandleOrigs[handleID] = entry.OriginalID
		}
	}

	var updatedGroup *mergeStoredGroup
	var updatedInstances []AdditionalInstance
	if existingGroup != nil {
		group := cloneMergeGroup(existingGroup)
		var keptMembers []mergeStoredMember
		for _, member := range group.Members {
			if member.Ref.ServerID == serverID && staleSet[member.Ref.ItemID] {
				continue
			}
			keptMembers = append(keptMembers, member)
		}
		group.Members = promoteLiveSameServerMembers(keptMembers, serverID, liveOriginalID)

		var keptLegacy []AdditionalInstance
		for _, item := range group.LegacyItems {
			if item.ServerID == serverID && staleSet[item.OriginalID] {
				continue
			}
			keptLegacy = append(keptLegacy, item)
		}
		group.LegacyItems = promoteLiveSameServerInstances(keptLegacy, serverID, liveOriginalID)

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
		nextInstances := mergeGroupInstances(group)
		if len(nextInstances) == 0 || !containsInstance(nextInstances, AdditionalInstance{ServerID: serverID, OriginalID: liveOriginalID}) {
			return
		}
		updatedGroup = group
	} else {
		kept := make([]AdditionalInstance, 0, len(currentInstances))
		for _, inst := range currentInstances {
			if inst.ServerID == serverID && staleSet[inst.OriginalID] {
				continue
			}
			kept = append(kept, inst)
		}
		kept = promoteLiveSameServerInstances(kept, serverID, liveOriginalID)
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
	if a.Logger != nil {
		a.Logger.Infof("Replaced stale same-server ID(s) %v with %s for virtualId=%s server=%s", staleIDs, liveOriginalID, virtualID, serverID)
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
