package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type indexedItem struct {
	Item     map[string]any
	ServerID string
	SortA    int
	SortB    int
}

func (a *App) registerLibraryAndImageRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /Items/Counts", a.withContext(a.requireAuth(a.handleItemsCounts)))
	mux.HandleFunc("GET /Items/Prefixes", a.withContext(a.requireAuth(a.handleItemsPrefixes)))
	mux.HandleFunc("GET /Users/{userId}/Items/Prefixes", a.withContext(a.requireAuth(a.handleItemsPrefixes)))
	mux.HandleFunc("GET /Library/VirtualFolders", a.withContext(a.requireAuth(a.handleLibraryVirtualFolders)))
	mux.HandleFunc("GET /Library/SelectableRemoteLibraries", a.withContext(a.requireAuth(a.handleLibrarySelectableRemoteLibraries)))
	mux.HandleFunc("GET /Library/MediaFolders", a.withContext(a.requireAuth(a.handleLibraryMediaFolders)))
	for _, endpoint := range []string{"Genres", "MusicGenres", "Studios", "Persons", "Artists", "Artists/AlbumArtists"} {
		current := endpoint
		mux.HandleFunc("GET /"+current, a.withContext(a.requireAuth(func(w http.ResponseWriter, r *http.Request) {
			a.handleLibraryTaxonomy(w, r, current)
		})))
	}
	mux.HandleFunc("GET /Shows/{seriesId}/Seasons", a.withContext(a.requireAuth(a.handleShowsSeasons)))
	mux.HandleFunc("GET /Shows/{seriesId}/Episodes", a.withContext(a.requireAuth(a.handleShowsEpisodes)))
	mux.HandleFunc("GET /Search/Hints", a.withContext(a.requireAuth(a.handleSearchHints)))
	mux.HandleFunc("GET /Items/{itemId}/Images/{imageType}", a.withContext(a.handleItemImage))
	mux.HandleFunc("GET /Items/{itemId}/Images/{imageType}/{imageIndex}", a.withContext(a.handleItemImage))
	mux.HandleFunc("GET /Users/{userId}/Images/{imageType}", a.withContext(a.handleUserImageNotFound))
	mux.HandleFunc("GET /Users/{userId}/Images/{imageType}/{imageIndex}", a.withContext(a.handleUserImageNotFound))
}

func (a *App) handleLibraryVirtualFolders(w http.ResponseWriter, r *http.Request) {
	a.handleLibraryNamedArray(w, r, "/Library/VirtualFolders")
}

func (a *App) handleLibrarySelectableRemoteLibraries(w http.ResponseWriter, r *http.Request) {
	a.handleLibraryNamedArray(w, r, "/Library/SelectableRemoteLibraries")
}

func (a *App) handleLibraryNamedArray(w http.ResponseWriter, r *http.Request, upstreamPath string) {
	reqCtx := requestContextFrom(r.Context())
	onlineClients := a.allowedClients(reqCtx)
	cfg := a.ConfigStore.Snapshot()
	multiSource := len(onlineClients) > 1
	hidden := a.hiddenLibrariesFor(reqCtx)

	groups := fanOutClients(onlineClients, func(c *UpstreamClient) []map[string]any {
		payload, err := c.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet, upstreamPath, cloneValues(r.URL.Query()), nil)
		if err != nil {
			return nil
		}
		items := asItems(payload)
		items = filterHiddenLibraryItems(items, c.ID, hidden)
		for _, item := range items {
			rewriteResponseIDs(item, c.ID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
			if multiSource {
				if name, _ := item["Name"].(string); name != "" {
					item["Name"] = name + " (" + c.Name + ")"
				}
			}
		}
		return items
	})
	items := flattenItems(groups)
	sanitizeRegularMediaPayload(r, items)
	writeJSON(w, http.StatusOK, items)
}

func (a *App) handleLibraryMediaFolders(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	clients := a.allowedClients(reqCtx)
	cfg := a.ConfigStore.Snapshot()
	hidden := a.hiddenLibrariesFor(reqCtx)

	groups := fanOutClients(clients, func(c *UpstreamClient) []map[string]any {
		payload, err := c.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet, "/Library/MediaFolders", cloneValues(r.URL.Query()), nil)
		if err != nil {
			return nil
		}
		items := asItems(payload)
		items = filterHiddenLibraryItems(items, c.ID, hidden)
		for _, item := range items {
			rewriteResponseIDs(item, c.ID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
		}
		return items
	})
	results := flattenItems(groups)
	sanitizeRegularMediaPayload(r, results)
	writeJSON(w, http.StatusOK, map[string]any{"Items": toAnySlice(results), "TotalRecordCount": len(results), "StartIndex": 0})
}

func (a *App) handleLibraryTaxonomy(w http.ResponseWriter, r *http.Request, endpoint string) {
	reqCtx := requestContextFrom(r.Context())
	clients := a.allowedClients(reqCtx)
	baseQuery := r.URL.Query()
	parent := firstQueryValue(baseQuery, "ParentId", "parentId", "parentid")
	if parent != "" && !isRootMediaParent(parent) {
		resolved, ok := a.resolveRequestRouteID(w, r, parent)
		if !ok {
			return
		}
		if resolved == nil {
			writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
			return
		}
		clients = []*UpstreamClient{resolved.Client}
		baseQuery.Del("parentId")
		baseQuery.Del("parentid")
		baseQuery.Set("ParentId", resolved.OriginalID)
	}
	cfg := a.ConfigStore.Snapshot()

	groups := fanOutClients(clients, func(c *UpstreamClient) []map[string]any {
		query := cloneValues(baseQuery)
		query.Set("UserId", c.clientUserID())
		if hasBatchIDQuery(query) {
			translated, ok := translateBatchIDQueryForServer(query, c.ID, a.IDStore)
			if !ok {
				return nil
			}
			query = translated
		}
		payload, err := c.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet, "/"+endpoint, query, nil)
		if err != nil {
			return nil
		}
		items := asItems(payload)
		for _, item := range items {
			rewriteResponseIDs(item, c.ID, a.IDStore, cfg.Server.ID, a.clientFacingUserIDFor(r))
		}
		return items
	})
	results := flattenItems(groups)
	sanitizeRegularMediaPayload(r, results)
	writeJSON(w, http.StatusOK, map[string]any{"Items": toAnySlice(results), "TotalRecordCount": len(results), "StartIndex": 0})
}
func (a *App) handleShowsSeasons(w http.ResponseWriter, r *http.Request) {
	a.handleMergeShows(w, r, "Season", "Seasons")
}
func (a *App) handleShowsEpisodes(w http.ResponseWriter, r *http.Request) {
	a.handleMergeShows(w, r, "Episode", "Episodes")
}

func queryHasField(query url.Values, target string) bool {
	for key, values := range query {
		if !strings.EqualFold(key, "Fields") {
			continue
		}
		for _, value := range values {
			for _, raw := range strings.Split(value, ",") {
				if strings.EqualFold(strings.TrimSpace(raw), target) {
					return true
				}
			}
		}
	}
	return false
}

func (a *App) handleMergeShows(w http.ResponseWriter, r *http.Request, kind, endpoint string) {
	resolved, ok := a.resolveRequestRouteID(w, r, r.PathValue("seriesId"))
	if !ok {
		return
	}
	empty := map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0}
	if resolved == nil {
		writeJSON(w, http.StatusOK, empty)
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	reqCtx := requestContextFrom(r.Context())
	queryTemplate := cloneValues(r.URL.Query())
	filter, localFilter := a.prepareLocalUserFilter(w, r, queryTemplate)
	if !localFilter {
		requestMergedCandidateSet(queryTemplate)
	}
	full := requestMergeFields(queryTemplate)
	if strings.EqualFold(endpoint, "Episodes") && queryHasField(r.URL.Query(), "MediaSources") && !queryHasField(queryTemplate, "MediaSources") {
		if current := strings.TrimSpace(queryTemplate.Get("Fields")); current != "" {
			queryTemplate.Set("Fields", current+",MediaSources")
		} else {
			queryTemplate.Set("Fields", "MediaSources")
		}
	}
	seasonID := firstQueryValue(queryTemplate, "SeasonId", "seasonId", "seasonid")
	if seasonID != "" {
		season, valid := a.resolveRequestRouteID(w, r, seasonID)
		if !valid {
			return
		}
		if season == nil {
			writeJSON(w, http.StatusOK, empty)
			return
		}
	}
	// A slow secondary must not hold the entire show's season/episode list.
	// Reuse the bounded parallel aggregator already used by other media lists.
	instances := a.collectAllowedInstances(reqCtx, resolved)
	var seasonMapping *ResolvedID
	if seasonID != "" {
		seasonMapping = a.IDStore.ResolveVirtualID(seasonID)
	}
	type showTaskOutcome struct {
		serverID      string
		originalID    string
		client        *UpstreamClient
		stale         bool
		succeeded     bool
		exact200      bool
		winningSeason string
	}
	var outcomeMu sync.Mutex
	outcomes := make([]showTaskOutcome, 0, len(instances))
	staleSeasonCandidatesByServer := map[string][]string{}
	tasks := make([]upstreamTask, 0, len(instances))
	for _, inst := range instances {
		if !a.isServerAllowed(reqCtx, inst.ServerID) {
			continue
		}
		query := cloneValues(queryTemplate)
		query.Set("UserId", inst.Client.clientUserID())
		var seasonCandidates []string
		if seasonID != "" {
			seasonCandidates = resolvedOriginalIDsForServer(seasonMapping, inst.ServerID)
			if len(seasonCandidates) == 0 {
				continue
			}
			query.Del("seasonId")
			query.Del("seasonid")
		}
		taskIdx := len(tasks)
		outcomes = append(outcomes, showTaskOutcome{serverID: inst.ServerID, originalID: inst.OriginalID, client: inst.Client})
		current := inst
		queryCopy := query
		seasonsCopy := seasonCandidates
		tasks = append(tasks, upstreamTask{
			index: taskIdx,
			fn: func(ctx context.Context) upstreamItemsResult {
				var payload any
				var err error
				var allExact200, firstPageStale bool
				var staleSeasons []string
				winningSeason := ""
				if len(seasonsCopy) > 0 {
					for _, candidateSeason := range seasonsCopy {
						attemptQuery := cloneValues(queryCopy)
						attemptQuery.Set("SeasonId", candidateSeason)
						payload, _, allExact200, firstPageStale, err = a.requestUpstreamCandidateCollection(ctx, reqCtx, current.Client,
							"/Shows/"+current.OriginalID+"/"+endpoint, attemptQuery, mergedItemsScanLimit, validShowsCollection)
						if err == nil {
							winningSeason = candidateSeason
							break
						}
						if firstPageStale {
							staleSeasons = appendUniqueString(staleSeasons, candidateSeason)
							continue
						}
						break
					}
				} else {
					payload, _, allExact200, firstPageStale, err = a.requestUpstreamCandidateCollection(ctx, reqCtx, current.Client,
						"/Shows/"+current.OriginalID+"/"+endpoint, queryCopy, mergedItemsScanLimit, validShowsCollection)
				}
				if len(staleSeasons) > 0 {
					outcomeMu.Lock()
					for _, staleS := range staleSeasons {
						staleSeasonCandidatesByServer[current.ServerID] = appendUniqueString(staleSeasonCandidatesByServer[current.ServerID], staleS)
					}
					outcomeMu.Unlock()
				}
				if err != nil {
					if firstPageStale {
						outcomeMu.Lock()
						outcomes[taskIdx].stale = true
						outcomeMu.Unlock()
					}
					return upstreamItemsResult{Err: err}
				}
				if !a.isServerAllowed(reqCtx, current.ServerID) {
					return upstreamItemsResult{Err: errMediaAccessDenied}
				}
				if !validShowsCollection(payload) {
					// HTTP 200 with a malformed body is not proof of a
					// genuinely empty season or episode list.
					return upstreamItemsResult{Err: errors.New("invalid upstream Shows collection")}
				}
				if err := a.observeLegacyShowsParent(reqCtx, current.ServerID, current.OriginalID); err != nil {
					a.logMergeHTTPError(err)
					return upstreamItemsResult{Err: err}
				}
				outcomeMu.Lock()
				outcomes[taskIdx].succeeded = true
				outcomes[taskIdx].exact200 = allExact200
				outcomes[taskIdx].winningSeason = winningSeason
				outcomeMu.Unlock()
				items := asItems(payload)
				for _, item := range items {
					if _, exists := item["Type"]; !exists {
						item["Type"] = kind
					}
					if _, exists := item["SeriesId"]; !exists {
						item["SeriesId"] = current.OriginalID
					}
				}
				return upstreamItemsResult{ServerID: current.ServerID, Items: items, FullSources: full, RequestScope: reqCtx}
			},
		})
	}
	cfg := a.ConfigStore.Snapshot()
	results := a.aggregateUpstreams(r.Context(), aggregationConfig{
		gracePeriod:     time.Duration(cfg.Timeouts.MetadataGracePeriod) * time.Millisecond,
		globalTimeout:   time.Duration(cfg.Timeouts.Global) * time.Millisecond,
		graceAfterItems: true,
	}, tasks)
	outcomeMu.Lock()
	clientByServer := make(map[string]*UpstreamClient)
	succeededServers := make(map[string]bool)
	succeededAllSeriesByServer := make(map[string]map[string]bool)
	succeededAllSeasonsByServer := make(map[string]map[string]bool)
	liveSeriesByServer := make(map[string]string)
	liveSeasonByServer := make(map[string]string)
	for _, out := range outcomes {
		if out.client != nil && clientByServer[out.serverID] == nil {
			clientByServer[out.serverID] = out.client
		}
		if out.succeeded {
			succeededServers[out.serverID] = true
			if succeededAllSeriesByServer[out.serverID] == nil {
				succeededAllSeriesByServer[out.serverID] = make(map[string]bool)
			}
			succeededAllSeriesByServer[out.serverID][out.originalID] = true
			if out.winningSeason != "" {
				if succeededAllSeasonsByServer[out.serverID] == nil {
					succeededAllSeasonsByServer[out.serverID] = make(map[string]bool)
				}
				succeededAllSeasonsByServer[out.serverID][out.winningSeason] = true
			}
			if out.exact200 {
				if liveSeriesByServer[out.serverID] == "" {
					liveSeriesByServer[out.serverID] = out.originalID
				}
				if out.winningSeason != "" && liveSeasonByServer[out.serverID] == "" {
					liveSeasonByServer[out.serverID] = out.winningSeason
				}
			}
		}
	}
	staleSeriesByServer := make(map[string][]string)
	for _, out := range outcomes {
		if !out.succeeded && out.stale && !succeededAllSeriesByServer[out.serverID][out.originalID] {
			staleSeriesByServer[out.serverID] = appendUniqueString(staleSeriesByServer[out.serverID], out.originalID)
		}
	}
	seasonReplacements := make([]struct {
		serverID string
		staleIDs []string
		liveID   string
	}, 0, len(staleSeasonCandidatesByServer))
	for serverID, candidates := range staleSeasonCandidatesByServer {
		liveID := liveSeasonByServer[serverID]
		if liveID == "" {
			continue
		}
		var filtered []string
		for _, sid := range candidates {
			if sid != liveID && !succeededAllSeasonsByServer[serverID][sid] {
				filtered = appendUniqueString(filtered, sid)
			}
		}
		if len(filtered) > 0 {
			seasonReplacements = append(seasonReplacements, struct {
				serverID string
				staleIDs []string
				liveID   string
			}{serverID: serverID, staleIDs: filtered, liveID: liveID})
		}
	}
	outcomesSnapshot := append([]showTaskOutcome(nil), outcomes...)
	outcomeMu.Unlock()
	seriesID := r.PathValue("seriesId")
	needsDirectSeriesConfirm := seasonID != "" || firstQueryValue(queryTemplate, "Season", "season") != "" || strings.EqualFold(endpoint, "Episodes")
	confirmedStaleSeries := make(map[string]map[string]bool)
	for serverID, staleIDs := range staleSeriesByServer {
		liveID := liveSeriesByServer[serverID]
		if liveID == "" {
			continue
		}
		if !needsDirectSeriesConfirm {
			a.replaceStaleSameServerInstances(reqCtx, seriesID, serverID, staleIDs, liveID)
			continue
		}
		client := clientByServer[serverID]
		var confirmed []string
		for _, staleID := range staleIDs {
			if a.confirmStaleUpstreamItemID(r.Context(), reqCtx, client, staleID) {
				confirmed = append(confirmed, staleID)
				if confirmedStaleSeries[serverID] == nil {
					confirmedStaleSeries[serverID] = make(map[string]bool)
				}
				confirmedStaleSeries[serverID][staleID] = true
			}
		}
		if len(confirmed) > 0 {
			a.replaceStaleSameServerInstances(reqCtx, seriesID, serverID, confirmed, liveID)
		}
	}
	for _, pair := range seasonReplacements {
		client := clientByServer[pair.serverID]
		var confirmed []string
		for _, staleID := range pair.staleIDs {
			if a.confirmStaleUpstreamItemID(r.Context(), reqCtx, client, staleID) {
				confirmed = append(confirmed, staleID)
			}
		}
		if len(confirmed) > 0 {
			a.replaceStaleSameServerInstances(reqCtx, seasonID, pair.serverID, confirmed, pair.liveID)
		}
	}
	ignoredStaleTasks := 0
	for _, out := range outcomesSnapshot {
		if !out.succeeded && out.stale {
			if (!needsDirectSeriesConfirm && succeededServers[out.serverID]) ||
				succeededAllSeriesByServer[out.serverID][out.originalID] ||
				confirmedStaleSeries[out.serverID][out.originalID] {
				ignoredStaleTasks++
			}
		}
	}
	hasItems := false
	for _, result := range results {
		if len(result.Items) > 0 {
			hasItems = true
			break
		}
	}
	// If every received response was empty but one or more requested sources
	// failed/timed out (excluding confirmed stale 400/404 IDs on a server that
	// returned HTTP 200 on a sibling ID), the aggregate is unknown, not empty.
	effectiveTasks := len(tasks) - ignoredStaleTasks
	if len(tasks) > 0 && (len(results) == 0 || (!hasItems && len(results) < effectiveTasks)) {
		if r.Context().Err() == nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream shows collection incomplete"})
		}
		return
	}
	results = a.hydrateMergeResults(r, results)
	items := a.mergeRoundRobinItems(results, a.clientFacingUserIDFor(r), reqCtx)
	sort.SliceStable(items, func(i, j int) bool {
		left, right := newMergeCandidate("", items[i], nil, false), newMergeCandidate("", items[j], nil, false)
		if left.Season.valid() != right.Season.valid() {
			return left.Season.valid()
		}
		if left.Season.Ticks != right.Season.Ticks {
			return left.Season.Ticks < right.Season.Ticks
		}
		if kind == "Episode" {
			if left.Episode.valid() != right.Episode.valid() {
				return left.Episode.valid()
			}
			return left.Episode.Ticks < right.Episode.Ticks
		}
		return false
	})
	if localFilter {
		var recency map[string]int64
		items, recency = a.filterItemsByLocalUserState(r, items, filter)
		if r.URL.Query().Get("SortBy") != "" {
			localItemSort(items, r.URL.Query(), recency)
		}
	}
	a.overlayLocalUserDataItems(r, items)
	if kind == "Season" {
		a.overlayLocalSeasonUnplayedCounts(r, resolved, items)
	}
	writeJSON(w, http.StatusOK, paginateItems(items, r.URL.Query()))
}

// A 200 response without an Items array cannot be interpreted as "no seasons".
// Allow both the standard Emby collection envelope and an array-only response.
func validShowsCollection(payload any) bool {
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
		if _, ok := item.(map[string]any); !ok {
			return false
		}
	}
	return true
}

// Only 404/405 for the exact endpoint authorize compatibility fallback.
// Authentication, upstream server failures and transport errors are not a
// reason to switch endpoints or silently retry with another identity.
func searchEndpointUnsupported(err error, path string) bool {
	var httpErr *upstreamHTTPStatusError
	return errors.As(err, &httpErr) && httpErr.Path == path &&
		(httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusMethodNotAllowed)
}

func searchHintsEndpointUnsupported(err error) bool {
	return searchEndpointUnsupported(err, "/Search/Hints")
}

// A live search may add at most two lightweight compatibility probes per
// authorized upstream, not an unbounded library query. Never modify the
// client's original paging or search parameters in place.
func boundedSearchAlternativeQuery(original url.Values, upstreamUserID string) (url.Values, bool) {
	if strings.TrimSpace(original.Get("SearchTerm")) == "" {
		return nil, false
	}
	query := cloneValues(original)
	query.Set("UserId", upstreamUserID)
	query.Set("Recursive", "true")
	limit, err := strconv.Atoi(query.Get("Limit"))
	if err != nil || limit <= 0 {
		limit = 20
	} else if limit > 100 {
		limit = 100
	}
	query.Set("Limit", strconv.Itoa(limit))
	return query, true
}

// SearchHints can use ItemId while Items responses normally use Id. Before
// registration, normalize to a single upstream locator to prevent a conflicting
// alias from creating an extra mapping or leaking a raw upstream ID.
func normalizeSearchHintIDs(items []map[string]any) []map[string]any {
	for _, item := range items {
		if id := mergeWireItemID(item); id != "" {
			item["Id"] = id
			item["ItemId"] = id
		}
	}
	return items
}

func (a *App) handleSearchHints(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	clients := a.allowedClients(reqCtx)

	// SearchHints is an optional upstream compatibility surface. A successful
	// but empty/unrecognized response is not conclusive evidence that /Items
	// cannot find the requested work. Only nonblank search terms may trigger
	// one bounded alternative query on the same authorized upstream.
	perClient := fanOutClients(clients, func(c *UpstreamClient) *upstreamItemsResult {
		query := cloneValues(r.URL.Query())
		query.Set("UserId", c.clientUserID())
		fullSources := requestMergeFields(query)
		fallbackItems := func(reason string) *upstreamItemsResult {
			fallback, valid := boundedSearchAlternativeQuery(query, c.clientUserID())
			if !valid || r.Context().Err() != nil {
				return nil
			}
			if a.Logger != nil && a.noticeThrottle.allow("search-fallback:"+reason+":"+c.ID) {
				a.Logger.Infof("SearchHints compatibility: %s; checking bounded Items search alternatives", reason)
			}
			paths := []string{"/Items"}
			if c.clientUserID() != "" {
				paths = append(paths, "/Users/"+url.PathEscape(c.clientUserID())+"/Items")
			}
			for _, path := range paths {
				if r.Context().Err() != nil || !a.isServerAllowed(reqCtx, c.ID) {
					return nil
				}
				outbound := fallback
				if path != "/Items" {
					// This sibling route already scopes the user in its path.
					outbound = cloneValues(fallback)
					removePathScopedItemsUserQuery(outbound)
				}
				result, err := c.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet, path, outbound, nil)
				if err != nil {
					if searchEndpointUnsupported(err, path) {
						continue
					}
					// Never move to another endpoint after a 401/403, 5xx,
					// or transport error from either alternate endpoint.
					if a.Logger != nil && a.noticeThrottle.allow("search-fallback-error:"+c.ID) {
						a.Logger.Warnf("SearchHints compatibility: Items search failed (status/transport error; no query or credentials logged)")
					}
					return nil
				}
				items := asItems(result)
				if len(items) > 0 {
					return &upstreamItemsResult{ServerID: c.ID, Items: normalizeSearchHintIDs(items), FullSources: fullSources, RequestScope: reqCtx}
				}
			}
			return nil
		}
		payload, err := c.RequestJSON(r.Context(), reqCtx, a.Identity, http.MethodGet, "/Search/Hints", query, nil)
		if err != nil {
			if searchHintsEndpointUnsupported(err) {
				return fallbackItems("endpoint unsupported")
			}
			// Auth errors and upstream/server failures must never be hidden by
			// silently switching to another endpoint with weaker guarantees.
			if a.Logger != nil && a.noticeThrottle.allow("search-hints-error:"+c.ID) {
				a.Logger.Warnf("SearchHints upstream request failed; no fallback for authentication, transport or server errors")
			}
			return nil
		}
		block, ok := payload.(map[string]any)
		if !ok {
			return fallbackItems("unexpected response type")
		}
		items := asItems(map[string]any{"Items": block["SearchHints"]})
		if len(items) == 0 {
			items = asItems(payload)
		}
		if len(items) == 0 {
			return fallbackItems("empty or unrecognized response")
		}
		return &upstreamItemsResult{ServerID: c.ID, Items: normalizeSearchHintIDs(items), FullSources: fullSources, RequestScope: reqCtx}
	})

	collected := make([]upstreamItemsResult, 0, len(perClient))
	for _, result := range perClient {
		if result != nil {
			collected = append(collected, *result)
		}
	}
	collected = a.hydrateMergeResults(r, collected)
	merged := a.mergeRoundRobinItems(collected, a.clientFacingUserIDFor(r), reqCtx)

	// Some upstreams supply Id, others ItemId. Never return the upstream ID
	// in either field, including legacy/untyped fallback search entries.
	for _, item := range merged {
		if id, _ := item["Id"].(string); id != "" {
			item["ItemId"] = id
		}
	}
	a.overlayLocalUserDataItems(r, merged)
	writeJSON(w, http.StatusOK, map[string]any{
		"SearchHints":      toAnySlice(merged),
		"TotalRecordCount": len(merged),
	})
}

const (
	imageCopyBufferSize    = 32 * 1024
	imageFlightMaxBytes    = 2 << 20
	imageFlightTimeout     = 30 * time.Second
	imageTagCacheControl   = "public, max-age=2592000, immutable"
	imageNoTagCacheControl = "public, max-age=86400"
)

var imageCopyBufferPool = sync.Pool{
	New: func() any {
		buf := make([]byte, imageCopyBufferSize)
		return &buf
	},
}

type imageFlightResult struct {
	statusCode int
	headers    http.Header
	body       []byte
}

type imagePassthroughResp struct {
	resp   *http.Response
	cancel context.CancelFunc
}

type imageFlightCall struct {
	done         chan struct{}
	result       *imageFlightResult
	err          error
	passthrough  bool
	leaderRespCh chan imagePassthroughResp
	leaderDone   chan struct{}
}

// imageFlightGroup coalesces concurrent in-flight fetches for the exact same
// upstream image key and immediately forgets the key once the fetch completes.
// Strictly zero caching.
type imageFlightGroup struct {
	mu    sync.Mutex
	calls map[string]*imageFlightCall
}

func (g *imageFlightGroup) acquire(key string) (call *imageFlightCall, leader bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.calls != nil {
		if existing, ok := g.calls[key]; ok {
			return existing, false
		}
	} else {
		g.calls = make(map[string]*imageFlightCall)
	}
	call = &imageFlightCall{
		done:         make(chan struct{}),
		leaderRespCh: make(chan imagePassthroughResp),
		leaderDone:   make(chan struct{}),
	}
	g.calls[key] = call
	return call, true
}

func (g *imageFlightGroup) release(key string, call *imageFlightCall) {
	g.mu.Lock()
	if g.calls[key] == call {
		delete(g.calls, key)
	}
	g.mu.Unlock()
}

func imageCacheControl(query url.Values) string {
	if strings.TrimSpace(firstQueryValue(query, "tag", "Tag")) != "" {
		return imageTagCacheControl
	}
	return imageNoTagCacheControl
}

func imageForwardConditionalHeaders(src http.Header) http.Header {
	var out http.Header
	for _, name := range []string{"If-None-Match", "If-Modified-Since"} {
		if value := src.Get(name); value != "" {
			if out == nil {
				out = make(http.Header, 2)
			}
			out.Set(name, value)
		}
	}
	return out
}

func copyImageResponseHeaders(dst, src http.Header, names []string) {
	for _, header := range names {
		if value := src.Get(header); value != "" {
			dst.Set(header, value)
		}
	}
}

var (
	image304Headers = []string{"ETag", "Last-Modified", "Expires"}
	image2xxHeaders = []string{"Content-Type", "Content-Length", "ETag", "Last-Modified", "Expires", "Content-Range"}
)

func writeImageStreamResponse(w http.ResponseWriter, r *http.Request, resp *http.Response, imageQuery url.Values) {
	if resp.StatusCode == http.StatusNotModified {
		copyImageResponseHeaders(w.Header(), resp.Header, image304Headers)
		w.Header().Set("Cache-Control", imageCacheControl(imageQuery))
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		w.Header().Set("Cache-Control", imageCacheControl(imageQuery))
	} else {
		// An upstream outage or missing image must not be cached.
		w.Header().Set("Cache-Control", "no-store")
	}
	copyImageResponseHeaders(w.Header(), resp.Header, image2xxHeaders)
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return
	}
	bufPtr := imageCopyBufferPool.Get().(*[]byte)
	defer imageCopyBufferPool.Put(bufPtr)
	_, _ = io.CopyBuffer(w, resp.Body, *bufPtr)
}

func buildItemImagePath(originalID, imageType, imageIndex string) string {
	imagePath := "/Items/" + originalID + "/Images/" + imageType
	if imageIndex != "" {
		imagePath += "/" + imageIndex
	}
	return imagePath
}

func (a *App) collectImageCandidates(reqCtx *RequestContext, resolved *routeResolution) []seriesInstance {
	if resolved == nil {
		return nil
	}
	if reqCtx != nil && reqCtx.ProxyUser != nil {
		return a.collectAllowedInstances(reqCtx, resolved)
	}
	candidates := make([]seriesInstance, 0, 1+len(resolved.OtherInstances))
	seen := make(map[string]struct{}, 1+len(resolved.OtherInstances))
	if resolved.Client != nil && resolved.Client.IsOnline() {
		key := resolved.ServerID + "\x00" + resolved.OriginalID
		seen[key] = struct{}{}
		candidates = append(candidates, seriesInstance{
			OriginalID: resolved.OriginalID,
			ServerID:   resolved.ServerID,
			Client:     resolved.Client,
		})
	}
	for _, other := range resolved.OtherInstances {
		key := other.ServerID + "\x00" + other.OriginalID
		if _, ok := seen[key]; ok {
			continue
		}
		alt := a.Upstream.ClientByID(other.ServerID)
		if alt != nil && alt.IsOnline() {
			seen[key] = struct{}{}
			candidates = append(candidates, seriesInstance{
				OriginalID: other.OriginalID,
				ServerID:   other.ServerID,
				Client:     alt,
			})
		}
	}
	return candidates
}

func shouldFallbackImageStatus(statusCode int) bool {
	return statusCode >= http.StatusBadRequest
}

func (a *App) fetchItemImageWithFallback(ctx context.Context, reqCtx *RequestContext, method string, candidates []seriesInstance, imageType, imageIndex string, imageQuery url.Values, extraHeaders http.Header) (*http.Response, error) {
	var lastErr error
	for i, cand := range candidates {
		imagePath := buildItemImagePath(cand.OriginalID, imageType, imageIndex)
		resp, err := cand.Client.StreamWithMethod(ctx, reqCtx, a.Identity, method, imagePath, imageQuery, extraHeaders)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return nil, err
			}
			continue
		}
		if i < len(candidates)-1 && shouldFallbackImageStatus(resp.StatusCode) {
			_ = resp.Body.Close()
			continue
		}
		return resp, nil
	}
	return nil, lastErr
}

func (a *App) streamItemImageDirect(w http.ResponseWriter, r *http.Request, candidates []seriesInstance, imageType, imageIndex string, imageQuery url.Values, extraHeaders http.Header) {
	resp, err := a.fetchItemImageWithFallback(r.Context(), requestContextFrom(r.Context()), r.Method, candidates, imageType, imageIndex, imageQuery, extraHeaders)
	if err != nil || resp == nil {
		if r.Context().Err() == nil {
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusBadGateway)
		}
		return
	}
	defer resp.Body.Close()
	writeImageStreamResponse(w, r, resp, imageQuery)
}

func (a *App) prioritizePrimaryPoster(candidates []seriesInstance, virtualID string, query url.Values) {
	tags := a.IDStore.PrimaryPosterTags(virtualID)
	requested := query.Get("tag")
	if requested == "" {
		requested = query.Get("Tag")
	}
	selected := -1
	if requested != "" {
		for i, candidate := range candidates {
			if tags[candidate.ServerID] == requested {
				selected = i
				break
			}
		}
	}
	if first, known := tags[candidates[0].ServerID]; selected < 0 && known && first == "" {
		cfg := a.ConfigStore.Snapshot()
		order := make(map[string]int, len(cfg.Upstream))
		for i, server := range cfg.Upstream {
			order[server.ID] = i
		}
		for i, candidate := range candidates {
			if tags[candidate.ServerID] != "" && (selected < 0 || order[candidate.ServerID] < order[candidates[selected].ServerID]) {
				selected = i
			}
		}
	}
	if selected > 0 {
		poster := candidates[selected]
		copy(candidates[1:selected+1], candidates[:selected])
		candidates[0] = poster
	}
}

func (a *App) handleItemImage(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	var resolved *routeResolution
	if reqCtx != nil && reqCtx.ProxyUser != nil {
		var routeOK bool
		resolved, routeOK = a.resolveRequestRouteID(w, r, r.PathValue("itemId"))
		if !routeOK {
			return
		}
	} else {
		resolved = a.resolveRouteID(r.PathValue("itemId"))
	}
	if resolved == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// Image URLs are embedded by clients and stay reachable without a token, so
	// the server access check only applies to authenticated requests.
	if reqCtx != nil && reqCtx.ProxyUser != nil && !a.isServerAllowed(reqCtx, resolved.ServerID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "Access denied"})
		return
	}
	candidates := a.collectImageCandidates(reqCtx, resolved)
	if len(candidates) == 0 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	imageType := r.PathValue("imageType")
	imageIndex := r.PathValue("imageIndex")
	imageQuery := cloneValues(r.URL.Query())
	imageQuery.Del("api_key")
	imageQuery.Del("ApiKey")
	if len(candidates) > 1 && strings.EqualFold(imageType, "Primary") && (imageIndex == "" || imageIndex == "0") {
		a.prioritizePrimaryPoster(candidates, r.PathValue("itemId"), imageQuery)
	}

	conditionalHeaders := imageForwardConditionalHeaders(r.Header)
	if r.Method == http.MethodHead || len(conditionalHeaders) > 0 {
		a.streamItemImageDirect(w, r, candidates, imageType, imageIndex, imageQuery, conditionalHeaders)
		return
	}

	var flightKeyBuilder strings.Builder
	for _, cand := range candidates {
		flightKeyBuilder.WriteString(cand.ServerID)
		flightKeyBuilder.WriteByte(0)
		flightKeyBuilder.WriteString(cand.OriginalID)
		flightKeyBuilder.WriteByte(1)
	}
	flightKeyBuilder.WriteString(imageType)
	flightKeyBuilder.WriteByte(0)
	flightKeyBuilder.WriteString(imageIndex)
	flightKeyBuilder.WriteByte(0)
	flightKeyBuilder.WriteString(imageQuery.Encode())
	flightKey := flightKeyBuilder.String()
	call, leader := a.imageFlight.acquire(flightKey)
	if leader {
		defer close(call.leaderDone)
		fetchCtx, fetchCancel := context.WithTimeout(context.WithoutCancel(r.Context()), imageFlightTimeout)
		go func() {
			resp, err := a.fetchItemImageWithFallback(fetchCtx, reqCtx, http.MethodGet, candidates, imageType, imageIndex, imageQuery, nil)
			if err != nil || resp == nil {
				fetchCancel()
				call.err = err
				a.imageFlight.release(flightKey, call)
				close(call.done)
				return
			}
			if resp.StatusCode == http.StatusOK && resp.ContentLength > 0 && resp.ContentLength <= imageFlightMaxBytes {
				body, readErr := io.ReadAll(io.LimitReader(resp.Body, imageFlightMaxBytes+1))
				_ = resp.Body.Close()
				fetchCancel()
				if readErr == nil && int64(len(body)) <= imageFlightMaxBytes {
					headers := make(http.Header, len(image2xxHeaders))
					copyImageResponseHeaders(headers, resp.Header, image2xxHeaders)
					call.result = &imageFlightResult{
						statusCode: resp.StatusCode,
						headers:    headers,
						body:       body,
					}
				} else if readErr != nil {
					call.err = readErr
				} else {
					call.passthrough = true
					close(call.leaderRespCh)
				}
				a.imageFlight.release(flightKey, call)
				close(call.done)
				return
			}
			// Non-200, unknown Content-Length, or oversized image: stream directly without fan-out.
			call.passthrough = true
			a.imageFlight.release(flightKey, call)
			close(call.done)
			select {
			case call.leaderRespCh <- imagePassthroughResp{resp: resp, cancel: fetchCancel}:
			case <-call.leaderDone:
				_ = resp.Body.Close()
				fetchCancel()
			}
		}()
	}

	select {
	case <-call.done:
	case <-r.Context().Done():
		return
	}

	if call.passthrough {
		if leader {
			select {
			case handed, ok := <-call.leaderRespCh:
				if ok {
					defer handed.cancel()
					defer handed.resp.Body.Close()
					writeImageStreamResponse(w, r, handed.resp, imageQuery)
					return
				}
			case <-r.Context().Done():
				return
			}
		}
		a.streamItemImageDirect(w, r, candidates, imageType, imageIndex, imageQuery, nil)
		return
	}
	if call.err != nil || call.result == nil {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	w.Header().Set("Cache-Control", imageCacheControl(imageQuery))
	copyImageResponseHeaders(w.Header(), call.result.headers, image2xxHeaders)
	w.WriteHeader(call.result.statusCode)
	_, _ = w.Write(call.result.body)
}

func (a *App) handleUserImageNotFound(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNotFound)
}

func numericInt(value any) (int, bool) {
	switch typed := value.(type) {
	case float64:
		return int(typed), true
	case float32:
		return int(typed), true
	case int:
		return typed, true
	case int64:
		return int(typed), true
	case json.Number:
		parsed, err := typed.Int64()
		if err == nil {
			return int(parsed), true
		}
	case string:
		parsed, err := strconv.Atoi(typed)
		if err == nil {
			return parsed, true
		}
	}
	return 0, false
}

func toAnySlice(items []map[string]any) []any {
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}
