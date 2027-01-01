package backend

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (a *App) handleItemsCollection(w http.ResponseWriter, r *http.Request) {
	query := cloneValues(r.URL.Query())
	nativeSort := hasNativeItemSort(query)
	if !hasBatchIDQuery(query) {
		parent := firstQueryValue(query, "ParentId", "parentId", "parentid")
		filter, localFilter := a.prepareLocalUserFilter(w, r, query)
		if !localFilter {
			search := strings.TrimSpace(query.Get("SearchTerm")) != ""
			if (search || nativeSort) && (parent == "" || isRootMediaParent(parent)) {
				// Some clients search via /Items rather than /Search/Hints.
				// Keep all results inside the same authorized merge/ID rewrite
				// pipeline instead of forwarding raw upstream item IDs.
				clearRootMediaParent(query)
				if nativeSort {
					requestMergedCandidateSet(query)
					prepareNativeItemSort(query)
				} else {
					requestBoundedSearchCandidateSet(query, r.URL.Query())
				}
				reqCtx := requestContextFrom(r.Context())
				results := a.fetchItemsAcrossUpstreams(r.Context(), reqCtx, "/Items", query, nil)
				if nativeSort && a.failAllMediaListUpstreams(w, r, results) {
					return
				}
				if hidden := a.hiddenLibrariesFor(reqCtx); len(hidden) > 0 {
					dropHiddenLibraryViews(results, hidden)
				}
				merged := a.mergedItemsPayload(results, a.clientFacingUserIDFor(r), reqCtx)
				items := asItems(merged)
				if nativeSort {
					sortItemMetadata(items, r.URL.Query(), true)
				}
				a.writePagedUserItems(w, r, items)
				return
			}
			a.handleFallbackProxy(w, r)
			return
		}
		if parent != "" && !isRootMediaParent(parent) {
			a.handleUserItems(w, r)
			return
		}
		clearRootMediaParent(query)
		reqCtx := requestContextFrom(r.Context())
		if filter.hasPositiveLocalPredicate() {
			a.serveExactLocalUserFilter(w, r, reqCtx, filter, query, nil, "")
			return
		}
		// A regular user's IsUnplayed-only filter cannot be forwarded to the shared
		// upstream account. Fetch the candidate set across allowed servers, then
		// filter/page it locally using virtual IDs.
		results := a.fetchItemsAcrossUpstreams(r.Context(), reqCtx, "/Items", query, nil)
		if hidden := a.hiddenLibrariesFor(reqCtx); len(hidden) > 0 {
			dropHiddenLibraryViews(results, hidden)
		}
		merged := a.mergedItemsPayload(results, a.clientFacingUserIDFor(r), reqCtx)
		items := asItems(merged)
		kept, recency := a.filterItemsByLocalUserState(r, items, filter)
		localItemSort(kept, r.URL.Query(), recency)
		a.writePagedUserItems(w, r, kept)
		return
	}
	if parent := firstQueryValue(query, "ParentId", "parentId", "parentid"); parent != "" && !isRootMediaParent(parent) {
		a.handleUserItems(w, r)
		return
	}
	clearRootMediaParent(query)
	// Fetch bounded candidates from each source and paginate the combined result.
	filter, localFilter := a.localUserStateIntersect(w, r, query)
	isBatch := hasBatchItemIDs(query)
	if isBatch && localFilter {
		ensureExactLookupFilterFields(query, r.URL.Query())
	}
	if isBatch && !localFilter {
		requestMergedBatchCandidateSet(query)
	} else {
		requestMergedCandidateSet(query)
	}
	if nativeSort && !localFilter {
		prepareNativeItemSort(query)
	}
	reqCtx := requestContextFrom(r.Context())
	clients := a.allowedClients(reqCtx)
	var batchScope mediaAccessScope
	if isBatch && localFilter {
		a.watchLifecycleMu.RLock()
		batchScope = a.mediaAccessScopeLocked(reqCtx)
		a.watchLifecycleMu.RUnlock()
	}

	cfg := a.ConfigStore.Snapshot()
	globalTimeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if globalTimeout <= 0 {
		globalTimeout = 15 * time.Second
	}

	tasks := make([]upstreamTask, 0, len(clients))
	for i, client := range clients {
		c := client
		var serverQuery url.Values
		var ok bool
		if isBatch && localFilter {
			serverQuery, ok = translateAllBatchIDsForServer(query, c.ID, batchScope, a.IDStore)
		} else {
			serverQuery, ok = translateBatchIDQueryForServer(query, c.ID, a.IDStore)
		}
		if !ok {
			continue
		}
		tasks = append(tasks, upstreamTask{
			index: i,
			fn: func(bgCtx context.Context) upstreamItemsResult {
				fullSources := requestMergeFields(serverQuery)
				budget := &batchItemBudget{}
				var payload any
				var err error
				if hasBatchItemIDs(serverQuery) {
					if localFilter {
						payload, fullSources, err = a.requestChunkedBatchItems(bgCtx, reqCtx, c, serverQuery, budget)
					} else {
						payload, fullSources, err = a.requestBatchItems(bgCtx, reqCtx, c, serverQuery, budget)
					}
				} else {
					payload, _, _, err = a.requestUpstreamJSONWithLimitFallback(bgCtx, reqCtx, c, http.MethodGet, "/Items", serverQuery, nil)
				}
				if err != nil {
					return upstreamItemsResult{Err: err}
				}
				return upstreamItemsResult{ServerID: c.ID, Items: asItems(payload), FullSources: fullSources, RequestScope: reqCtx, BatchBudget: budget}
			},
		})
	}
	if len(tasks) == 0 {
		a.writePagedUserItems(w, r, nil)
		return
	}

	collected := a.aggregateUpstreams(r.Context(), aggregationConfig{
		globalTimeout:      globalTimeout,
		cancelOnParentDone: hasBatchItemIDs(query),
	}, tasks)
	if len(collected) == 0 {
		if r.Context().Err() == nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"message": "All available upstream media requests failed"})
		}
		return
	}
	if isBatch && localFilter {
		for i := range collected {
			collected[i].Items = filterItemsByExactQueryPredicates(collected[i].Items, r.URL.Query())
		}
	}
	collected = a.hydrateMergeResults(r, collected)
	if hidden := a.hiddenLibrariesFor(reqCtx); len(hidden) > 0 {
		dropHiddenLibraryViews(collected, hidden)
	}
	merged := a.mergedItemsPayload(collected, a.clientFacingUserIDFor(r), reqCtx)
	items := a.filterRequestedMergeItems(query, asItems(merged))
	if localFilter {
		kept, recency := a.filterItemsByLocalUserState(r, items, filter)
		localItemSort(kept, r.URL.Query(), recency)
		a.writePagedUserItems(w, r, kept)
		return
	}
	if nativeSort {
		sortItemMetadata(items, r.URL.Query(), true)
	}
	a.writePagedUserItems(w, r, items)
}

func batchQueryIDSet(query url.Values) map[string]bool {
	wanted := make(map[string]bool)
	for key, values := range query {
		if !isItemIDsKey(key) {
			continue
		}
		for _, value := range values {
			for _, id := range splitQueryList(value) {
				if id != "" {
					wanted[id] = true
				}
			}
		}
	}
	return wanted
}

func (a *App) handleUserItems(w http.ResponseWriter, r *http.Request) {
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
		deleteQueryKeysInsensitive(query, "ParentId")
		// A user-state filter is answered from the local record: the upstream still
		// scopes the query to the requested container, but it no longer decides which
		// of that container's items the user sees.
		filter, localFilter := a.prepareLocalUserFilter(w, r, query)
		isBatch := hasBatchItemIDs(query)
		reqCtx := requestContextFrom(r.Context())
		if localFilter && !isBatch && filter.hasPositiveLocalPredicate() {
			removePathScopedItemsUserQuery(query)
			a.serveExactLocalUserFilter(w, r, reqCtx, filter, query, resolved, parentID)
			return
		}
		if isBatch && !localFilter {
			requestMergedBatchCandidateSet(query)
			if hasNativeItemSort(r.URL.Query()) {
				prepareNativeItemSort(query)
			}
		}
		if isBatch && localFilter {
			ensureItemFields(query, []string{"ParentId"})
			ensureExactLookupFilterFields(query, r.URL.Query())
		}
		fullSources := requestMergeFields(query)
		removePathScopedItemsUserQuery(query)
		instances := a.collectAllowedInstances(reqCtx, resolved)
		staleIDsByServer := map[string][]string{}
		var payload any
		var err error
		var budget *batchItemBudget
		var translated url.Values
		var winning seriesInstance
		winningExact200 := false
		for _, inst := range instances {
			if !a.isServerAllowed(reqCtx, inst.ServerID) {
				continue
			}
			instQuery := cloneValues(query)
			instQuery.Set("ParentId", inst.OriginalID)
			instFullSources := fullSources
			var instBudget *batchItemBudget
			var instTranslated url.Values
			instExact200 := false
			firstPageStale := false
			if isBatch {
				var ok bool
				if localFilter {
					a.watchLifecycleMu.RLock()
					scope := a.mediaAccessScopeLocked(reqCtx)
					instTranslated, ok = translateAllBatchIDsForServer(instQuery, inst.ServerID, scope, a.IDStore)
					a.watchLifecycleMu.RUnlock()
				} else {
					instTranslated, ok = translateBatchIDQueryForServer(instQuery, inst.ServerID, a.IDStore)
				}
				if !ok {
					a.writePagedUserItems(w, r, nil)
					return
				}
				instBudget = &batchItemBudget{}
				if localFilter {
					payload, instFullSources, err = a.requestChunkedBatchItems(r.Context(), reqCtx, inst.Client, instTranslated, instBudget)
				} else {
					payload, instFullSources, err = a.requestBatchItems(r.Context(), reqCtx, inst.Client, instTranslated, instBudget)
				}
				firstPageStale = isStaleUpstreamItemStatus(err)
			} else {
				path := "/Users/" + inst.Client.clientUserID() + "/Items"
				if localFilter {
					payload, _, instExact200, firstPageStale, err = a.requestUpstreamCandidateCollection(r.Context(), reqCtx, inst.Client, path, instQuery, localFilterScanLimit, validReplacementItemsCollection)
				} else {
					var status int
					payload, status, err = inst.Client.requestJSONWithStatus(r.Context(), reqCtx, a.Identity, http.MethodGet, path, instQuery, nil)
					instExact200 = err == nil && status == http.StatusOK && validReplacementItemsCollection(payload)
					firstPageStale = isStaleUpstreamItemStatus(err)
				}
			}
			if err != nil {
				if firstPageStale {
					staleIDsByServer[inst.ServerID] = appendUniqueString(staleIDsByServer[inst.ServerID], inst.OriginalID)
					continue
				}
				break
			}
			winning = inst
			winningExact200 = instExact200
			fullSources = instFullSources
			budget = instBudget
			translated = instTranslated
			query = instQuery
			break
		}
		if winning.Client == nil || err != nil {
			// The upstream HTTP error may include its raw response body, which is
			// internal diagnostic data rather than a client-safe API message.
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream items request failed"})
			return
		}
		if !isBatch && winningExact200 {
			if staleIDs := staleIDsByServer[winning.ServerID]; len(staleIDs) > 0 {
				a.replaceStaleSameServerInstances(reqCtx, parentID, winning.ServerID, staleIDs, winning.OriginalID)
			}
		}
		resolved = &routeResolution{OriginalID: winning.OriginalID, ServerID: winning.ServerID, Client: winning.Client}
		if !a.requireServerAccess(w, r, resolved) {
			return
		}
		rawItems := asItems(payload)
		if isBatch && localFilter {
			recursive := strings.EqualFold(strings.TrimSpace(firstQueryValue(r.URL.Query(), "Recursive", "recursive")), "true")
			ancestorCache := make(map[string]bool)
			var needFallback, canceled bool
			rawItems, needFallback, canceled = a.filterParentScopedRawItems(r.Context(), reqCtx, resolved, rawItems, recursive, ancestorCache)
			if canceled {
				if !a.requireServerAccess(w, r, resolved) {
					return
				}
				return
			}
			if needFallback {
				if !a.requireServerAccess(w, r, resolved) {
					return
				}
				var scanErr error
				rawItems, fullSources, scanErr = a.fetchContainerFallbackItems(r.Context(), reqCtx, resolved, query, r.URL.Query(), batchQueryIDSet(translated))
				if scanErr != nil {
					if errors.Is(scanErr, errMediaAccessDenied) {
						a.requireServerAccess(w, r, resolved)
						return
					}
					writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream items request failed"})
					return
				}
				if !a.requireServerAccess(w, r, resolved) {
					return
				}
			}
		}
		if isBatch {
			if hidden := a.hiddenLibrariesFor(reqCtx); len(hidden) > 0 {
				filteredResults := []upstreamItemsResult{{ServerID: resolved.ServerID, Items: rawItems}}
				dropHiddenLibraryViews(filteredResults, hidden)
				rawItems = filteredResults[0].Items
			}
			if localFilter {
				rawItems = filterItemsByExactQueryPredicates(rawItems, r.URL.Query())
			}
		}
		items := a.rewriteMergeResponseItems(r, rawItems, resolved.ServerID, fullSources, budget)
		if isBatch {
			items = a.filterRequestedMergeItems(query, items)
		}
		if block, ok := payload.(map[string]any); ok {
			block["Items"] = toAnySlice(items)
		}
		if localFilter {
			kept, recency := a.filterItemsByLocalUserState(r, items, filter)
			localItemSort(kept, r.URL.Query(), recency)
			a.writePagedUserItems(w, r, kept)
			return
		}
		a.overlayLocalUserDataItems(r, items)
		if isBatch {
			if hasNativeItemSort(r.URL.Query()) {
				sortItemMetadata(items, r.URL.Query(), true)
			}
			a.writePagedUserItems(w, r, items)
			return
		}
		writeJSON(w, http.StatusOK, payload)
		return
	}
	clearRootMediaParent(query)
	if hasBatchItemIDs(query) {
		a.handleItemsCollection(w, r)
		return
	}
	filter, localFilter := a.prepareLocalUserFilter(w, r, query)
	if localFilter && filter.hasPositiveLocalPredicate() {
		a.serveExactLocalUserFilter(w, r, requestContextFrom(r.Context()), filter, query, nil, "")
		return
	}
	nativeSort := hasNativeItemSort(r.URL.Query())
	if !localFilter {
		if strings.TrimSpace(query.Get("SearchTerm")) != "" && !nativeSort {
			requestBoundedSearchCandidateSet(query, r.URL.Query())
		} else {
			requestMergedCandidateSet(query)
		}
		prepareNativeItemSort(query)
	}
	results := a.fetchItemsAcrossUpstreams(r.Context(), requestContextFrom(r.Context()), "/Users/%s/Items", query, nil)
	if a.failAllMediaListUpstreams(w, r, results) {
		return
	}
	// Root-level listings include the library views themselves; some clients
	// browse the root through this endpoint instead of /Users/{id}/Views, so
	// hidden libraries must be dropped here too. Content items are never
	// touched — dropHiddenLibraryViews matches on the library item types only.
	if hidden := a.hiddenLibrariesFor(requestContextFrom(r.Context())); len(hidden) > 0 {
		dropHiddenLibraryViews(results, hidden)
	}
	merged := a.mergedItemsPayload(results, a.clientFacingUserIDFor(r), requestContextFrom(r.Context()))
	if items, ok := merged["Items"].([]any); ok {
		asMaps := make([]map[string]any, 0, len(items))
		for _, item := range items {
			if m, ok := item.(map[string]any); ok {
				asMaps = append(asMaps, m)
			}
		}
		if localFilter {
			kept, recency := a.filterItemsByLocalUserState(r, asMaps, filter)
			localItemSort(kept, r.URL.Query(), recency)
			a.writePagedUserItems(w, r, kept)
			return
		}
		if len(asMaps) >= mergedItemsScanLimit {
			a.warnTruncatedMerge(len(asMaps))
		}
		if nativeSort {
			sortItemMetadata(asMaps, r.URL.Query(), true)
		}
		a.writePagedUserItems(w, r, asMaps)
		return
	}
	writeJSON(w, http.StatusOK, merged)
}

func (a *App) handleUserItemsLatest(w http.ResponseWriter, r *http.Request) {
	query := cloneValues(r.URL.Query())
	filter, localFilter := a.prepareLocalUserFilter(w, r, query)
	parentID := firstQueryValue(query, "ParentId", "parentId", "parentid")
	if parentID != "" && !isRootMediaParent(parentID) {
		resolved, routeOK := a.resolveRequestRouteID(w, r, parentID)
		if !routeOK {
			return
		}
		if resolved == nil {
			writeJSON(w, http.StatusOK, []any{})
			return
		}
		if !a.requireServerAccess(w, r, resolved) {
			return
		}
		deleteQueryKeysInsensitive(query, "ParentId")
		reqCtx := requestContextFrom(r.Context())
		instances := a.collectAllowedInstances(reqCtx, resolved)
		staleIDsByServer := map[string][]string{}
		var payload any
		var err error
		var fullSources bool
		var winning seriesInstance
		winningExact200 := false
		for _, inst := range instances {
			if !a.isServerAllowed(reqCtx, inst.ServerID) {
				continue
			}
			instQuery := cloneValues(query)
			instQuery.Set("ParentId", inst.OriginalID)
			instQuery.Set("UserId", inst.Client.clientUserID())
			instFullSources := requestMergeFields(instQuery)
			var status int
			payload, status, err = inst.Client.requestJSONWithStatus(r.Context(), reqCtx, a.Identity, http.MethodGet, "/Users/"+inst.Client.clientUserID()+"/Items/Latest", instQuery, nil)
			if err != nil {
				if isStaleUpstreamItemStatus(err) {
					staleIDsByServer[inst.ServerID] = appendUniqueString(staleIDsByServer[inst.ServerID], inst.OriginalID)
					continue
				}
				break
			}
			winning = inst
			winningExact200 = status == http.StatusOK && validLatestItemsPayload(payload)
			fullSources = instFullSources
			break
		}
		if winning.Client == nil || err != nil {
			// Keep real gateway failures visible without disclosing the upstream
			// response body or source-specific internal diagnostics.
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream latest items request failed"})
			return
		}
		if winningExact200 {
			if staleIDs := staleIDsByServer[winning.ServerID]; len(staleIDs) > 0 {
				a.replaceStaleSameServerInstances(reqCtx, parentID, winning.ServerID, staleIDs, winning.OriginalID)
			}
		}
		resolved = &routeResolution{OriginalID: winning.OriginalID, ServerID: winning.ServerID, Client: winning.Client}
		if !a.requireServerAccess(w, r, resolved) {
			return
		}
		items := a.rewriteMergeResponseItems(r, asItems(payload), winning.ServerID, fullSources)
		if localFilter {
			var recency map[string]int64
			items, recency = a.filterItemsByLocalUserState(r, items, filter)
			localItemSort(items, r.URL.Query(), recency)
			items = asItems(paginateItems(items, r.URL.Query()))
		}
		a.overlayLocalUserDataItems(r, items)
		writeJSON(w, http.StatusOK, items)
		return
	}
	clearRootMediaParent(query)
	reqCtx := requestContextFrom(r.Context())
	clients := a.allowedClients(reqCtx)
	cfg := a.ConfigStore.Snapshot()
	globalTimeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if globalTimeout <= 0 {
		globalTimeout = 15 * time.Second
	}

	tasks := make([]upstreamTask, len(clients))
	for i, client := range clients {
		c := client
		tasks[i] = upstreamTask{
			index: i,
			fn: func(bgCtx context.Context) upstreamItemsResult {
				instQuery := cloneValues(query)
				instQuery.Set("UserId", c.clientUserID())
				fullSources := requestMergeFields(instQuery)
				payload, err := c.RequestJSON(bgCtx, reqCtx, a.Identity, http.MethodGet, "/Users/"+c.clientUserID()+"/Items/Latest", instQuery, nil)
				if err != nil {
					return upstreamItemsResult{Err: err}
				}
				if !a.isServerAllowed(reqCtx, c.ID) {
					return upstreamItemsResult{Err: errMediaAccessDenied}
				}
				return upstreamItemsResult{ServerID: c.ID, Items: asItems(payload), FullSources: fullSources, RequestScope: reqCtx}
			},
		}
	}

	collected := a.aggregateUpstreams(r.Context(), aggregationConfig{
		gracePeriod:   time.Duration(cfg.Timeouts.LatestGracePeriod) * time.Millisecond,
		globalTimeout: globalTimeout,
	}, tasks)
	if a.failAllMediaListUpstreams(w, r, collected) {
		return
	}
	collected = a.hydrateMergeResults(r, collected)
	allItems := a.mergeRoundRobinItems(collected, a.clientFacingUserIDFor(r), reqCtx)
	if localFilter {
		var recency map[string]int64
		allItems, recency = a.filterItemsByLocalUserState(r, allItems, filter)
		localItemSort(allItems, r.URL.Query(), recency)
		allItems = asItems(paginateItems(allItems, r.URL.Query()))
	}
	a.overlayLocalUserDataItems(r, allItems)
	writeJSON(w, http.StatusOK, allItems)
}

func (a *App) handleUserItemByID(w http.ResponseWriter, r *http.Request) {
	a.handleMergeItemDetail(w, r, true)
}

func (a *App) handleItemByID(w http.ResponseWriter, r *http.Request) {
	a.handleMergeItemDetail(w, r, false)
}

func (a *App) handleItemSimilar(w http.ResponseWriter, r *http.Request) {
	itemID := r.PathValue("itemId")
	resolved, routeOK := a.resolveRequestRouteID(w, r, itemID)
	if !routeOK {
		return
	}
	if resolved == nil {
		writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	reqCtx := requestContextFrom(r.Context())
	baseQuery := cloneValues(r.URL.Query())
	filter, localFilter := a.prepareLocalUserFilter(w, r, baseQuery)
	instances := a.collectAllowedInstances(reqCtx, resolved)
	staleIDsByServer := map[string][]string{}
	var payload any
	var err error
	var winning seriesInstance
	winningExact200 := false
	for _, inst := range instances {
		if !a.isServerAllowed(reqCtx, inst.ServerID) {
			continue
		}
		query := cloneValues(baseQuery)
		query.Set("UserId", inst.Client.clientUserID())
		var status int
		payload, status, err = inst.Client.requestJSONWithStatus(r.Context(), reqCtx, a.Identity, http.MethodGet, "/Items/"+inst.OriginalID+"/Similar", query, nil)
		if err != nil {
			if isStaleUpstreamItemStatus(err) {
				staleIDsByServer[inst.ServerID] = appendUniqueString(staleIDsByServer[inst.ServerID], inst.OriginalID)
				continue
			}
			break
		}
		winning = inst
		winningExact200 = status == http.StatusOK && validReplacementItemsCollection(payload)
		break
	}
	if winning.Client == nil || err != nil {
		// RequestJSON errors can embed full upstream responses and private details.
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream similar items request failed"})
		return
	}
	if winningExact200 {
		if staleIDs := staleIDsByServer[winning.ServerID]; len(staleIDs) > 0 {
			a.replaceStaleSameServerInstances(reqCtx, itemID, winning.ServerID, staleIDs, winning.OriginalID)
		}
	}
	resolved = &routeResolution{OriginalID: winning.OriginalID, ServerID: winning.ServerID, Client: winning.Client}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	items := a.rewriteMergeResponseItems(r, asItems(payload), winning.ServerID, false)
	if page, ok := payload.(map[string]any); ok {
		page["Items"] = toAnySlice(items)
	}
	if localFilter {
		kept, recency := a.filterItemsByLocalUserState(r, items, filter)
		localItemSort(kept, r.URL.Query(), recency)
		a.writePagedUserItems(w, r, kept)
		return
	}
	a.overlayLocalUserDataItems(r, items)
	writeJSON(w, http.StatusOK, payload)
}

func (a *App) handleItemThemeMedia(w http.ResponseWriter, r *http.Request) {
	itemID := r.PathValue("itemId")
	resolved, routeOK := a.resolveRequestRouteID(w, r, itemID)
	if !routeOK {
		return
	}
	if resolved == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ThemeVideosResult":     map[string]any{"Items": []any{}, "TotalRecordCount": 0},
			"ThemeSongsResult":      map[string]any{"Items": []any{}, "TotalRecordCount": 0},
			"SoundtrackSongsResult": map[string]any{"Items": []any{}, "TotalRecordCount": 0},
		})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	reqCtx := requestContextFrom(r.Context())
	baseQuery := cloneValues(r.URL.Query())
	instances := a.collectAllowedInstances(reqCtx, resolved)
	staleIDsByServer := map[string][]string{}
	var payload any
	var err error
	var winning seriesInstance
	winningExact200 := false
	for _, inst := range instances {
		if !a.isServerAllowed(reqCtx, inst.ServerID) {
			continue
		}
		query := cloneValues(baseQuery)
		query.Set("UserId", inst.Client.clientUserID())
		var status int
		payload, status, err = inst.Client.requestJSONWithStatus(r.Context(), reqCtx, a.Identity, http.MethodGet, "/Items/"+inst.OriginalID+"/ThemeMedia", query, nil)
		if err != nil {
			if isStaleUpstreamItemStatus(err) {
				staleIDsByServer[inst.ServerID] = appendUniqueString(staleIDsByServer[inst.ServerID], inst.OriginalID)
				continue
			}
			break
		}
		winning = inst
		winningExact200 = status == http.StatusOK && validThemeMediaPayload(payload)
		break
	}
	if winning.Client == nil || err != nil {
		// Upstream HTTP errors contain raw response bodies. Do not return them
		// to media clients; keep the genuine gateway failure status instead.
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream theme media request failed"})
		return
	}
	if winningExact200 {
		if staleIDs := staleIDsByServer[winning.ServerID]; len(staleIDs) > 0 {
			a.replaceStaleSameServerInstances(reqCtx, itemID, winning.ServerID, staleIDs, winning.OriginalID)
		}
	}
	resolved = &routeResolution{OriginalID: winning.OriginalID, ServerID: winning.ServerID, Client: winning.Client}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	payload = a.rewriteVersionAwarePayload(r, payload, winning.ServerID)
	a.normalizeLocalUserDataPayload(r, payload)
	writeJSON(w, http.StatusOK, payload)
}

// A /Users/{UserId}/Items endpoint already scopes its user in the path.
// Discard all case variants of the redundant Query alias; do not change
// /Items (whose Query UserId is meaningful) or other endpoints.
func removePathScopedItemsUserQuery(query url.Values) {
	for key := range query {
		if strings.EqualFold(key, "UserId") {
			delete(query, key)
		}
	}
}

func (a *App) fetchItemsAcrossUpstreams(ctx context.Context, reqCtx *RequestContext, pathTemplate string, query url.Values, body any) []upstreamItemsResult {
	clients := a.allowedClients(reqCtx)
	if len(clients) == 0 {
		return nil
	}
	cfg := a.ConfigStore.Snapshot()
	globalTimeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if globalTimeout <= 0 {
		globalTimeout = 15 * time.Second
	}

	tasks := make([]upstreamTask, len(clients))
	for i, client := range clients {
		c := client
		tasks[i] = upstreamTask{
			index: i,
			fn: func(bgCtx context.Context) upstreamItemsResult {
				serverQuery := cloneValues(query)
				fullSources := requestMergeFields(serverQuery)
				// /Items needs a real upstream Query UserId, while the
				// /Users/{id}/Items route already encodes it in its path.
				removePathScopedItemsUserQuery(serverQuery)
				if pathTemplate != "/Users/%s/Items" {
					serverQuery.Set("UserId", c.clientUserID())
				}
				if hasBatchIDQuery(serverQuery) {
					translated, ok := translateBatchIDQueryForServer(serverQuery, c.ID, a.IDStore)
					if !ok {
						return upstreamItemsResult{Err: errBatchQueryNotTranslatable}
					}
					serverQuery = translated
				}
				path := strings.Replace(pathTemplate, "%s", c.clientUserID(), 1)
				batchItems := hasBatchItemIDs(serverQuery) && (pathTemplate == "/Items" || pathTemplate == "/Users/%s/Items")
				var budget *batchItemBudget
				var payload any
				var err error
				if batchItems {
					budget = &batchItemBudget{}
					payload, fullSources, err = a.requestBatchItems(bgCtx, reqCtx, c, serverQuery, budget)
				} else {
					payload, _, _, err = a.requestUpstreamJSONWithLimitFallback(bgCtx, reqCtx, c, http.MethodGet, path, serverQuery, body)
				}
				// Some Emby-compatible upstreams implement only one of the
				// /Items and /Users/{id}/Items search surfaces. Only root-level
				// nonblank SearchTerm queries may try the sibling endpoint.
				// Never fall back after auth/server/transport errors or for
				// ParentId-scoped browsing, which must stay within its library.
				parent := firstQueryValue(serverQuery, "ParentId", "parentId", "parentid")
				canTrySibling := !batchItems && (pathTemplate == "/Items" || pathTemplate == "/Users/%s/Items") &&
					strings.TrimSpace(serverQuery.Get("SearchTerm")) != "" &&
					(parent == "" || parent == "0" || parent == "root") &&
					c.clientUserID() != ""
				if canTrySibling &&
					((err == nil && len(asItems(payload)) == 0) || searchEndpointUnsupported(err, path)) &&
					bgCtx.Err() == nil && a.isServerAllowed(reqCtx, c.ID) {
					alternative := "/Items"
					if pathTemplate == "/Items" {
						alternative = "/Users/" + url.PathEscape(c.clientUserID()) + "/Items"
					}
					bounded, valid := boundedSearchAlternativeQuery(serverQuery, c.clientUserID())
					if valid {
						if pathTemplate == "/Items" {
							// /Items -> /Users/{id}/Items sibling fallback:
							// keep the real path user, never duplicate it.
							removePathScopedItemsUserQuery(bounded)
						}
						alternativePayload, alternativeErr := c.RequestJSON(bgCtx, reqCtx, a.Identity, http.MethodGet, alternative, bounded, nil)
						if alternativeErr == nil {
							payload, err = alternativePayload, nil
						} else if a.Logger != nil && a.noticeThrottle.allow("user-items-search-alternative:"+c.ID) {
							a.Logger.Warnf("Items search alternate endpoint failed (no query or credentials logged)")
						}
					}
				}
				if err != nil {
					return upstreamItemsResult{Err: err}
				}
				items := asItems(payload)
				if pathTemplate == "/Shows/NextUp" {
					for _, item := range items {
						if kind, _ := item["Type"].(string); kind == "" {
							item["Type"] = "Episode"
						}
					}
				}
				return upstreamItemsResult{ServerID: c.ID, Items: items, FullSources: fullSources, RequestScope: reqCtx, BatchBudget: budget}
			},
		}
	}

	results := a.aggregateUpstreams(ctx, aggregationConfig{
		gracePeriod:   time.Duration(cfg.Timeouts.SearchGracePeriod) * time.Millisecond,
		globalTimeout: globalTimeout,
	}, tasks)
	return a.hydrateMergeResults((&http.Request{}).WithContext(ctx), results)
}

// getItemKey generates a deduplication key for an item.
// Returns empty string if the item cannot be deduplicated.
func getItemKey(item map[string]any) string {
	// Priority 1: TMDB ID
	if providerIDs, ok := item["ProviderIds"].(map[string]any); ok {
		if tmdb, ok := providerIDs["Tmdb"].(string); ok && tmdb != "" {
			return "tmdb:" + tmdb
		}
	}
	// Priority 2: Movie/Series by Name + Year
	itemType, _ := item["Type"].(string)
	if itemType == "Movie" || itemType == "Series" {
		name, _ := item["Name"].(string)
		year := ""
		if y, ok := numericInt(item["ProductionYear"]); ok {
			year = strconv.Itoa(y)
		}
		return "name:" + strings.ToLower(name) + ":" + year
	}
	// Priority 3: Episode by SeriesName + Season:Episode
	if itemType == "Episode" {
		seriesName, _ := item["SeriesName"].(string)
		parentIdx, okP := numericInt(item["ParentIndexNumber"])
		idx, okE := numericInt(item["IndexNumber"])
		if seriesName != "" && okP && okE {
			return "ep:" + strings.ToLower(seriesName) + ":S" + strconv.Itoa(parentIdx) + "E" + strconv.Itoa(idx)
		}
	}
	return ""
}

// containsChinese checks if a string contains CJK Unified Ideographs (U+4E00–U+9FA5).
func containsChinese(s string) bool {
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FA5 {
			return true
		}
	}
	return false
}

// isBetterMetadata returns true if the candidate item from candidateServerID has
// better metadata than the existing item from existingServerID, using the V1.2
// 4-level priority: priorityMetadata flag → Chinese in Overview → longer
// Overview → earlier upstream order.
func isBetterMetadata(existing map[string]any, existingServerID string, candidate map[string]any, candidateServerID string, cfg Config) bool {
	// 1. priorityMetadata flag
	existingPriority := false
	candidatePriority := false
	existingOrder := len(cfg.Upstream)
	candidateOrder := len(cfg.Upstream)
	for idx, u := range cfg.Upstream {
		if u.ID == existingServerID {
			existingPriority = u.PriorityMetadata
			existingOrder = idx
		}
		if u.ID == candidateServerID {
			candidatePriority = u.PriorityMetadata
			candidateOrder = idx
		}
	}
	if candidatePriority && !existingPriority {
		return true
	}
	if existingPriority && !candidatePriority {
		return false
	}

	// 2. Chinese in Overview
	existingOverview, _ := existing["Overview"].(string)
	candidateOverview, _ := candidate["Overview"].(string)
	hasChinese1 := containsChinese(existingOverview)
	hasChinese2 := containsChinese(candidateOverview)
	if hasChinese2 && !hasChinese1 {
		return true
	}
	if hasChinese1 && !hasChinese2 {
		return false
	}

	// 3. Longer Overview
	if len(candidateOverview) > len(existingOverview) {
		return true
	}
	if len(existingOverview) > len(candidateOverview) {
		return false
	}

	// 4. Lower server index (order in cfg.Upstream)
	return candidateOrder < existingOrder
}

func (a *App) mergedItemsPayload(results []upstreamItemsResult, clientUserID string, requestScopes ...*RequestContext) map[string]any {
	merged := a.mergeRoundRobinItems(results, clientUserID, requestScopes...)
	return map[string]any{
		"Items":            toAnySlice(merged),
		"TotalRecordCount": len(merged),
		"StartIndex":       0,
	}
}

// Demand discovery uses precise version membership, never whole-item source projection.
func (a *App) mergeRoundRobinItems(results []upstreamItemsResult, clientUserID string, requestScopes ...*RequestContext) []map[string]any {
	var reqCtx *RequestContext
	if len(requestScopes) > 0 {
		reqCtx = requestScopes[0]
		results = a.filterAllowedUpstreamResults(reqCtx, results)
	}
	return a.mergeHTTPItems(results, clientUserID, reqCtx)
}

// mergedItemsScanLimit caps how many items one merged (no ParentId) item query may pull
// from each upstream.
const mergedItemsScanLimit = 5000

// requestMergedCandidateSet asks the upstreams for the candidate set instead of the
// client's page. Paging belongs to the proxy on this path: the answers are merged and
// deduplicated before the page is cut, so a window forwarded upstream would be cut
// twice — once there, once by paginateItems — and the merged total would be the page
// size rather than the library size, telling the client there is no page 2.
func requestMergedCandidateSet(query url.Values) {
	for key := range query {
		if strings.EqualFold(key, "StartIndex") || strings.EqualFold(key, "Limit") {
			query.Del(key)
		}
	}
	query.Set("StartIndex", "0")
	query.Set("Limit", strconv.Itoa(mergedItemsScanLimit))
}

// requestMergedBatchCandidateSet starts small batches at the first fallback limit.
func requestMergedBatchCandidateSet(query url.Values) {
	deleteQueryKeysInsensitive(query, "StartIndex", "Limit")
	limit := upstreamQueryLimitFallbacks[0]
	if len(batchQueryIDSet(query)) > limit {
		limit = mergedItemsScanLimit
	}
	query.Set("StartIndex", "0")
	query.Set("Limit", strconv.Itoa(limit))
}

// Search pages only need the candidate prefix that could fill the requested
// window. Do not fetch the inherited 5000-item generic listing limit on each
// keystroke. Keep the legacy safety cap and merge-before-page semantics.
func requestBoundedSearchCandidateSet(query, requested url.Values) {
	start := 0
	if parsed, err := strconv.Atoi(requested.Get("StartIndex")); err == nil && parsed > 0 {
		start = parsed
	}
	pageSize := 20
	if parsed, err := strconv.Atoi(requested.Get("Limit")); err == nil && parsed > 0 {
		pageSize = parsed
	}
	candidateCount := mergedItemsScanLimit
	if start < mergedItemsScanLimit && pageSize < mergedItemsScanLimit-start {
		candidateCount = start + pageSize
	}
	query.Set("StartIndex", "0")
	query.Set("Limit", strconv.Itoa(candidateCount))
}

// warnTruncatedMerge reports that the merged candidate set hit the scan cap, so the
// reported total is a lower bound and the tail of the library is unreachable.
func (a *App) warnTruncatedMerge(count int) {
	if a.Logger == nil || !a.noticeThrottle.allow("merged-scan") {
		return
	}
	a.Logger.Warnf("merged item query scanned %d upstream items (limit %d): the total and the tail of the list may be truncated",
		count, mergedItemsScanLimit)
}

// Overlay only the rows the client will actually receive. The full candidate
// set is still used for cross-source merge, local filtering and accurate totals.
// Overlaying thousands of off-page rows wastes SQLite batch reads and heap.
func (a *App) writePagedUserItems(w http.ResponseWriter, r *http.Request, items []map[string]any) {
	page := paginateItems(items, r.URL.Query())
	a.overlayLocalUserDataItems(r, asItems(page))
	writeJSON(w, http.StatusOK, page)
}

func paginateItems(merged []map[string]any, query url.Values) map[string]any {
	totalCount := len(merged)
	startIndex := 0
	if s := query.Get(queryKey(query, "StartIndex")); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v >= 0 {
			startIndex = v
		}
	}
	if startIndex > len(merged) {
		startIndex = len(merged)
	}
	merged = merged[startIndex:]
	if lim := query.Get(queryKey(query, "Limit")); lim != "" {
		if v, err := strconv.Atoi(lim); err == nil && v >= 0 && v < len(merged) {
			merged = merged[:v]
		}
	}
	return map[string]any{
		"Items":            toAnySlice(merged),
		"TotalRecordCount": totalCount,
		"StartIndex":       startIndex,
	}
}

// The Emby root may be expressed by omitted ParentId, 0, or root.
func isRootMediaParent(value string) bool {
	value = strings.TrimSpace(value)
	return value == "0" || strings.EqualFold(value, "root")
}

func clearRootMediaParent(query url.Values) {
	if isRootMediaParent(firstQueryValue(query, "ParentId", "parentId", "parentid")) {
		deleteQueryKeysInsensitive(query, "ParentId")
	}
}

// Partial results are allowed; only an actual total failure among reachable,
// authorized sources becomes 502. Empty successful pages and zero accessible
// online sources retain their existing successful empty-list contract.
func (a *App) failAllMediaListUpstreams(w http.ResponseWriter, r *http.Request, successful []upstreamItemsResult) bool {
	if len(successful) > 0 || len(a.allowedClients(requestContextFrom(r.Context()))) == 0 {
		return false
	}
	if r.Context().Err() != nil {
		return true
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{"message": "All available upstream media requests failed"})
	return true
}

func firstQueryValue(values url.Values, keys ...string) string {
	for _, key := range keys {
		if value := values.Get(key); value != "" {
			return value
		}
	}
	if len(values) == 0 || len(keys) == 0 {
		return ""
	}
	sortedKeys := make([]string, 0, len(values))
	for k := range values {
		sortedKeys = append(sortedKeys, k)
	}
	sort.Strings(sortedKeys)
	for _, key := range keys {
		for _, k := range sortedKeys {
			if strings.EqualFold(k, key) {
				for _, v := range values[k] {
					if v != "" {
						return v
					}
				}
			}
		}
	}
	return ""
}

// translateAllBatchIDsForServer expands each requested virtual ID to all
// authorized original IDs on serverID so parent-scoped local-filter batch
// lookups do not drop a same-server merged sibling belonging to the parent.
func translateAllBatchIDsForServer(values url.Values, serverID string, scope mediaAccessScope, idStore *IDStore) (url.Values, bool) {
	if idStore == nil {
		return translateBatchIDQueryForServer(values, serverID, nil)
	}
	cloned := cloneValues(values)
	for key, rawValues := range cloned {
		if !isBatchIDQueryKey(key) {
			continue
		}
		translatedValues := make([]string, 0, len(rawValues))
		for _, raw := range rawValues {
			parts := strings.Split(raw, ",")
			if len(parts) > maxBatchIDCount {
				return nil, false
			}
			translatedParts := make([]string, 0, len(parts))
			seen := make(map[string]struct{}, len(parts))
			for _, part := range parts {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				resolved := idStore.ResolveVirtualID(part)
				if resolved == nil {
					if translated, ok := translateVirtualIDForServer(part, serverID, idStore); ok {
						if _, dup := seen[translated]; !dup {
							seen[translated] = struct{}{}
							translatedParts = append(translatedParts, translated)
						}
					}
					continue
				}
				for _, inst := range authorizedMediaInstances(scope, resolved) {
					if inst.ServerID != serverID || inst.OriginalID == "" {
						continue
					}
					if _, dup := seen[inst.OriginalID]; dup {
						continue
					}
					seen[inst.OriginalID] = struct{}{}
					translatedParts = append(translatedParts, inst.OriginalID)
				}
			}
			if len(translatedParts) == 0 {
				return nil, false
			}
			translatedValues = append(translatedValues, strings.Join(translatedParts, ","))
		}
		cloned[key] = translatedValues
	}
	return cloned, true
}

// requestChunkedBatchItems splits expanded Ids/ItemIds queries into bounded
// chunks (by count and encoded query byte size) while sharing one per-server
// budget across all chunks.
func (a *App) requestChunkedBatchItems(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, query url.Values, budget *batchItemBudget) (any, bool, error) {
	ids := make([]string, 0)
	seen := make(map[string]struct{})
	for key, values := range query {
		if !isItemIDsKey(key) {
			continue
		}
		for _, raw := range values {
			for _, id := range splitQueryList(raw) {
				if id == "" {
					continue
				}
				if _, dup := seen[id]; dup {
					continue
				}
				seen[id] = struct{}{}
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return a.requestBatchItemsManaged(ctx, reqCtx, client, query, budget)
	}

	var baseQuery url.Values
	var combined []map[string]any
	var seenItems map[string]struct{}
	allFullSources := true
	for remaining, firstChunk := ids, true; len(remaining) > 0; firstChunk = false {
		chunk, rest := nextBatchIDChunk(remaining, effectiveBatchChunkLimit(client), maxBatchIDsQueryBytes)
		remaining = rest
		chunkQuery := query
		if !firstChunk || len(remaining) > 0 {
			if baseQuery == nil {
				baseQuery = cloneValues(query)
				deleteQueryKeysInsensitive(baseQuery, "Ids", "ItemIds")
			}
			chunkQuery = cloneValues(baseQuery)
			chunkQuery.Set("Ids", strings.Join(chunk, ","))
		}
		payload, fullSources, _, usedDetail, err := a.requestBatchItemsManagedWithStatus(ctx, reqCtx, client, chunkQuery, budget)
		if err != nil {
			if errors.Is(err, errBatchItemBudgetExhausted) && len(combined) > 0 {
				break
			}
			return nil, false, err
		}
		rawItems := asItems(payload)
		if !usedDetail {
			if missing := missingChunkIDsAfterLimitDrop(chunk, rawItems, client, a.IDStore); len(missing) > 0 {
				remaining = prependStrings(missing, remaining)
			}
		}
		if firstChunk {
			if len(remaining) == 0 {
				return payload, fullSources, nil
			}
			combined = make([]map[string]any, 0, len(ids))
			seenItems = make(map[string]struct{}, len(ids))
		}
		if !fullSources {
			allFullSources = false
		}
		for _, item := range rawItems {
			if id := mergeWireItemID(item); id != "" {
				if _, dup := seenItems[id]; dup {
					continue
				}
				seenItems[id] = struct{}{}
			}
			combined = append(combined, item)
		}
	}
	return map[string]any{
		"Items":            toAnySlice(combined),
		"TotalRecordCount": len(combined),
		"StartIndex":       0,
	}, allFullSources, nil
}
