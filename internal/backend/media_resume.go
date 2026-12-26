package backend

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func (a *App) handleUserItemsResume(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	// Non-admin users: serve resume from local WatchStore
	if a.WatchStore != nil && reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" {
		a.handleLocalResume(w, r, reqCtx)
		return
	}
	query := cloneValues(r.URL.Query())
	parentID := firstQueryValue(query, "ParentId", "parentId", "parentid")
	if parentID != "" && !isRootMediaParent(parentID) {
		resolved, routeOK := a.resolveRequestRouteID(w, r, parentID)
		if !routeOK {
			return
		}
		if resolved == nil {
			writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
			return
		}
		if !a.requireServerAccess(w, r, resolved) {
			return
		}
		instances := a.collectAllowedInstances(requestContextFrom(r.Context()), resolved)
		originalIDs := map[string]struct{}{}
		for _, inst := range instances {
			originalIDs[inst.OriginalID] = struct{}{}
		}
		successful := false
		for _, inst := range instances {
			instQuery := cloneValues(query)
			instQuery.Set("ParentId", inst.OriginalID)
			instQuery.Set("UserId", inst.Client.clientUserID())
			instQuery.Del("parentId")
			instQuery.Del("parentid")
			payload, err := inst.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet, "/Users/"+inst.Client.clientUserID()+"/Items/Resume", instQuery, nil)
			if err != nil {
				continue
			}
			successful = true
			filtered := filterSeriesItems(asItems(payload), originalIDs)
			if len(filtered) > 0 {
				a.rewriteItems(filtered, inst.ServerID, a.clientFacingUserIDFor(r))
				sanitizeRegularMediaPayload(r, filtered)
				writeJSON(w, http.StatusOK, map[string]any{"Items": filtered, "TotalRecordCount": len(filtered), "StartIndex": 0})
				return
			}
		}
		if len(instances) > 0 && !successful {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "All available upstream media requests failed"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
		return
	}
	clearRootMediaParent(query)
	results := a.fetchItemsAcrossUpstreams(r.Context(), requestContextFrom(r.Context()), "/Users/%s/Items/Resume", query, nil)
	if a.failAllMediaListUpstreams(w, r, results) {
		return
	}
	payload := a.mergedItemsPayload(results, a.clientFacingUserIDFor(r), reqCtx)
	sanitizeRegularMediaPayload(r, payload)
	writeJSON(w, http.StatusOK, payload)
}

// handleLocalResume serves resume items from local WatchStore for non-admin users.
// It fetches item metadata from upstream servers to build complete responses.
func (a *App) handleLocalResume(w http.ResponseWriter, r *http.Request, reqCtx *RequestContext) {
	query := cloneValues(r.URL.Query())
	parentID := firstQueryValue(query, "ParentId", "parentId", "parentid")
	if parentID != "" && !isRootMediaParent(parentID) {
		if _, routeOK := a.resolveRequestRouteID(w, r, parentID); !routeOK {
			return
		}
	}
	if isRootMediaParent(parentID) {
		parentID = ""
		clearRootMediaParent(query)
	}
	var items []WatchProgress
	err := a.withVisibleWatchScope(reqCtx, true, func(scope mediaAccessScope) error {
		var err error
		items, err = a.WatchStore.GetVisibleResumeCandidates(scope, a.IDStore.CanonicalMergeID(parentID))
		return err
	})
	if err != nil {
		a.logVisibleWatchReadError(err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "Failed to read resume state"})
		return
	}
	enriched, metadataUnavailable := a.enrichWatchItems(r, reqCtx, items)
	if metadataUnavailable {
		if r.Context().Err() == nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream resume metadata unavailable"})
		}
		return
	}
	writeJSON(w, http.StatusOK, watchResponsePage(enriched, query))
}

// enrichWatchItems fetches fresh metadata from upstream for a list of WatchProgress items,
// groups by server, batch-fetches via GET /Items?Ids=..., overlays local UserData.
// When a recorded server is offline, items are remapped to an online OtherInstance via IDStore.
func (a *App) enrichWatchItems(r *http.Request, reqCtx *RequestContext, items []WatchProgress) ([]map[string]any, bool) {

	// Group by server ID, collecting ALL authorized online original IDs per server
	// so merged UUID siblings are fetched and matched, while keeping ordered
	// candidates per item for cross-server fallback.
	type serverGroup struct {
		originalIDs []string
		seenIDs     map[string]bool
	}
	groups := map[string]*serverGroup{}
	itemCandidates := make([][]seriesInstance, len(items))
	for i := range items {
		resolved, err := a.resolveAuthorizedRouteID(reqCtx, items[i].VirtualItemID)
		if err != nil || resolved == nil {
			continue // all instances offline
		}
		instances := a.collectAllowedInstances(reqCtx, resolved)
		if len(instances) == 0 {
			continue
		}
		itemCandidates[i] = instances
		items[i].ServerID = instances[0].ServerID
		items[i].OriginalItemID = instances[0].OriginalID
		for _, inst := range instances {
			g, exists := groups[inst.ServerID]
			if !exists {
				g = &serverGroup{seenIDs: map[string]bool{}}
				groups[inst.ServerID] = g
			}
			if !g.seenIDs[inst.OriginalID] {
				g.seenIDs[inst.OriginalID] = true
				g.originalIDs = append(g.originalIDs, inst.OriginalID)
			}
		}
	}

	// Fetch metadata per server (all groups now point to online servers)
	// Original item IDs belong to an upstream namespace, not a global one.
	fetched := map[resumeMetadataKey]map[string]any{}
	fetchedFull := map[resumeMetadataKey]bool{}
	attempted, confirmed := 0, 0
	for serverID, g := range groups {
		client := a.Upstream.ClientByID(serverID)
		if client == nil || !client.IsOnline() || !a.isServerAllowed(reqCtx, serverID) {
			continue
		}
		q := url.Values{}
		budget := &batchItemBudget{}
		q.Set("Fields", "BasicSyncInfo,CanDelete,PrimaryImageAspectRatio,Overview,DateCreated,Path,SortName,Studios,Taglines,Genres,CommunityRating,OfficialRating,CumulativeRunTimeTicks,Chapters,ProviderIds")
		queryFullSources := requestMergeFields(q)
		for _, chunk := range chunkBatchIDs(g.originalIDs, maxBatchIDCount, maxBatchIDsQueryBytes) {
			if !a.isServerAllowed(reqCtx, serverID) {
				break
			}
			q.Set("Ids", joinComma(chunk))
			attempted++
			payload, batchFullSources, err := a.requestBatchItemsManaged(r.Context(), reqCtx, client, q, budget)
			if err != nil || !a.isServerAllowed(reqCtx, serverID) {
				break
			}
			confirmed++
			itemFull := queryFullSources || batchFullSources
			for _, item := range asItems(payload) {
				if id, _ := item["Id"].(string); id != "" {
					key := resumeMetadataKey{serverID: serverID, originalID: id}
					fetched[key] = item
					fetchedFull[key] = itemFull
				}
			}
		}
	}

	// Build result in original order, then run the same local UserData normalizer
	// used by every other media response so percentage/history fields cannot leak.
	var result []map[string]any
	for i, wp := range items {
		candidates := itemCandidates[i]
		if len(candidates) == 0 {
			continue
		}
		matchedServerID := ""
		matchedOrigID := ""
		var item map[string]any
		var key resumeMetadataKey
		ok := false
		for _, cand := range candidates {
			if !a.isServerAllowed(reqCtx, cand.ServerID) {
				continue
			}
			candKey := resumeMetadataKey{serverID: cand.ServerID, originalID: cand.OriginalID}
			if foundItem, found := fetched[candKey]; found {
				matchedServerID = cand.ServerID
				matchedOrigID = cand.OriginalID
				key = candKey
				item = foundItem
				ok = true
				break
			}
			if a.IDStore != nil {
				if sibID, sibItem, sibOK := findFetchedSameServerSibling(a.IDStore, wp.VirtualItemID, cand.ServerID, cand.OriginalID, fetched); sibOK {
					matchedServerID = cand.ServerID
					matchedOrigID = sibID
					key = resumeMetadataKey{serverID: cand.ServerID, originalID: sibID}
					item = sibItem
					ok = true
					break
				}
			}
		}
		if !ok || !a.isServerAllowed(reqCtx, matchedServerID) {
			continue
		}
		item = deepCloneMap(item)
		if err := a.observeMergeDetail(reqCtx, wp.VirtualItemID, matchedServerID, matchedOrigID, item, fetchedFull[key]); err != nil {
			a.logMergeHTTPError(err)
			continue
		}
		item = a.projectMergeItem(item, matchedServerID, a.IDStore.CanonicalMergeID(wp.VirtualItemID), a.clientFacingUserIDFor(r))
		if item == nil {
			continue
		}
		if _, ok := item["UserData"].(map[string]any); !ok {
			item["UserData"] = map[string]any{}
		}
		result = append(result, item)
	}
	a.overlayLocalUserDataItems(r, result)
	// A real upstream 200 (even with zero rows) is not a request failure.
	// Offline/unresolvable authorized history has zero attempts and retains
	// its existing empty response; never infer an outage from its absence.
	return result, attempted > 0 && confirmed == 0
}

type resumeMetadataKey struct {
	serverID   string
	originalID string
}

func findFetchedSameServerSibling(idStore *IDStore, virtualID, serverID, primaryOrigID string, fetched map[resumeMetadataKey]map[string]any) (string, map[string]any, bool) {
	if idStore == nil || serverID == "" || len(fetched) == 0 {
		return "", nil, false
	}
	tryCandidate := func(origID string) (string, map[string]any, bool) {
		if origID == "" {
			return "", nil, false
		}
		if item, ok := fetched[resumeMetadataKey{serverID: serverID, originalID: origID}]; ok {
			return origID, item, true
		}
		return "", nil, false
	}
	if canonical := idStore.CanonicalMergeID(virtualID); canonical != "" {
		if group := idStore.ResolveMergeGroup(canonical); group != nil {
			for _, member := range group.Members {
				if member.Ref.ServerID == serverID {
					if id, item, ok := tryCandidate(member.Ref.ItemID); ok {
						return id, item, true
					}
				}
			}
			for _, inst := range group.LegacyItems {
				if inst.ServerID == serverID {
					if id, item, ok := tryCandidate(inst.OriginalID); ok {
						return id, item, true
					}
				}
			}
		}
	}
	if resolved := idStore.ResolveVirtualID(virtualID); resolved != nil {
		if resolved.ServerID == serverID {
			if id, item, ok := tryCandidate(resolved.OriginalID); ok {
				return id, item, true
			}
		}
		for _, other := range resolved.OtherInstances {
			if other.ServerID == serverID {
				if id, item, ok := tryCandidate(other.OriginalID); ok {
					return id, item, true
				}
			}
		}
	}
	if primaryOrigID != "" {
		for _, gid := range idStore.MergeGroupsForItem(serverID, primaryOrigID) {
			group := idStore.ResolveMergeGroup(gid)
			if group == nil {
				continue
			}
			for _, member := range group.Members {
				if member.Ref.ServerID == serverID {
					if id, item, ok := tryCandidate(member.Ref.ItemID); ok {
						return id, item, true
					}
				}
			}
		}
	}
	return "", nil, false
}

// resolveWatchItemServer returns the serverID and originalItemID to use for
// fetching metadata. If the item's recorded server is offline, it tries to find
// an online OtherInstance via IDStore.
func (a *App) resolveWatchItemServer(wp *WatchProgress) (serverID string, originalItemID string, ok bool) {
	client := a.Upstream.ClientByID(wp.ServerID)
	if client != nil && client.IsOnline() {
		return wp.ServerID, wp.OriginalItemID, true
	}
	resolved := a.IDStore.ResolveVirtualID(wp.VirtualItemID)
	if resolved == nil {
		return "", "", false
	}
	// Try IDStore primary (may differ from wp.ServerID if mapping was updated)
	if resolved.ServerID != wp.ServerID {
		alt := a.Upstream.ClientByID(resolved.ServerID)
		if alt != nil && alt.IsOnline() {
			return resolved.ServerID, resolved.OriginalID, true
		}
	}
	// Try OtherInstances
	for _, other := range resolved.OtherInstances {
		alt := a.Upstream.ClientByID(other.ServerID)
		if alt != nil && alt.IsOnline() {
			return other.ServerID, other.OriginalID, true
		}
	}
	return "", "", false
}

// joinComma joins strings with commas.
func joinComma(ss []string) string {
	if len(ss) == 0 {
		return ""
	}
	result := ss[0]
	for _, s := range ss[1:] {
		result += "," + s
	}
	return result
}

// queryInt extracts an integer from a url.Values query parameter.
func queryInt(values url.Values, key string) (int, bool) {
	s := strings.TrimSpace(values.Get(key))
	if s == "" {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}
