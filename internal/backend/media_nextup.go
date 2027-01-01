package backend

import (
	"net/http"
	"net/url"
	"strconv"
)

func (a *App) handleShowsNextUp(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	// Non-admin users: compute NextUp from local WatchStore
	if a.WatchStore != nil && reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin" {
		a.handleLocalNextUp(w, r, reqCtx)
		return
	}
	query := cloneValues(r.URL.Query())
	seriesID := firstQueryValue(query, "SeriesId", "seriesId", "seriesid")
	if seriesID != "" {
		resolved, routeOK := a.resolveRequestRouteID(w, r, seriesID)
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
			instQuery.Set("SeriesId", inst.OriginalID)
			instQuery.Del("seriesId")
			instQuery.Del("seriesid")
			requestMergeFields(instQuery)
			payload, err := inst.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet, "/Shows/NextUp", instQuery, nil)
			if err != nil {
				continue
			}
			successful = true
			filtered := filterSeriesItems(asItems(payload), originalIDs)
			if len(filtered) > 0 {
				for _, item := range filtered {
					if kind, _ := item["Type"].(string); kind == "" {
						item["Type"] = "Episode"
					}
				}
				filtered = a.rewriteMergeResponseItems(r, filtered, inst.ServerID, true)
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
	results := a.fetchItemsAcrossUpstreams(r.Context(), requestContextFrom(r.Context()), "/Shows/NextUp", query, nil)
	if a.failAllMediaListUpstreams(w, r, results) {
		return
	}
	payload := a.mergedItemsPayload(results, a.clientFacingUserIDFor(r), reqCtx)
	sanitizeRegularMediaPayload(r, payload)
	writeJSON(w, http.StatusOK, payload)
}

// handleLocalNextUp computes NextUp from local WatchStore for non-admin users.
// For each series the user has watched, queries upstream for the next unwatched episode.
func (a *App) handleLocalNextUp(w http.ResponseWriter, r *http.Request, reqCtx *RequestContext) {
	query := cloneValues(r.URL.Query())
	empty := map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0}

	// If SeriesId specified, only compute for that series
	seriesID := firstQueryValue(query, "SeriesId", "seriesId", "seriesid")
	if seriesID != "" {
		resolved, routeOK := a.resolveRequestRouteID(w, r, seriesID)
		if !routeOK {
			return
		}
		if resolved == nil {
			writeJSON(w, http.StatusOK, empty)
			return
		}
		if !a.requireServerAccess(w, r, resolved) {
			return
		}
		// Get the user's highest played episode for this series
		var seriesProgress *WatchProgress
		err := a.withVisibleWatchScope(reqCtx, true, func(scope mediaAccessScope) error {
			var err error
			seriesProgress, err = a.WatchStore.GetVisibleNextUpForSeries(scope, a.IDStore.CanonicalMergeID(seriesID))
			return err
		})
		if err != nil {
			a.logVisibleWatchReadError(err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "Failed to read next-up state"})
			return
		}
		if seriesProgress == nil {
			writeJSON(w, http.StatusOK, empty)
			return
		}
		instances := a.collectAllowedInstances(reqCtx, resolved)
		allowedAtStart := len(instances) > 0
		staleIDsByServer := map[string][]string{}
		var nextEp map[string]any
		var loaded, winningExact200 bool
		var winning seriesInstance
		for _, inst := range instances {
			if !a.isServerAllowed(reqCtx, inst.ServerID) {
				continue
			}
			ep, ok, stale, exact200 := a.fetchNextEpisodeWithStatus(r, reqCtx, inst.Client, inst.OriginalID, inst.ServerID, seriesProgress)
			if ok {
				nextEp, loaded, winning, winningExact200 = ep, true, inst, exact200
				break
			}
			if stale {
				staleIDsByServer[inst.ServerID] = appendUniqueString(staleIDsByServer[inst.ServerID], inst.OriginalID)
				continue
			}
			break
		}
		if allowedAtStart && !loaded && r.Context().Err() == nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream next-up metadata unavailable"})
			return
		}
		if loaded && winningExact200 {
			if staleIDs := staleIDsByServer[winning.ServerID]; len(staleIDs) > 0 {
				var confirmed []string
				for _, staleID := range staleIDs {
					if a.confirmStaleUpstreamItemID(r.Context(), reqCtx, winning.Client, staleID) {
						confirmed = append(confirmed, staleID)
					}
				}
				if len(confirmed) > 0 {
					a.replaceStaleSameServerInstances(reqCtx, seriesID, winning.ServerID, confirmed, winning.OriginalID)
				}
			}
		}
		if nextEp == nil || !a.isServerAllowed(reqCtx, winning.ServerID) {
			writeJSON(w, http.StatusOK, empty)
			return
		}
		items := a.projectNextEpisode(r, nextEp, winning.ServerID, seriesProgress)
		a.overlayLocalUserDataItems(r, items)
		writeJSON(w, http.StatusOK, watchResponsePage(items, query))
		return
	}

	// No SeriesId: compute for all series the user is watching
	var seriesList []WatchProgress
	err := a.withVisibleWatchScope(reqCtx, true, func(scope mediaAccessScope) error {
		var err error
		seriesList, err = a.WatchStore.GetVisibleNextUpSeries(scope)
		return err
	})
	if err != nil {
		a.logVisibleWatchReadError(err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"message": "Failed to read next-up state"})
		return
	}
	if len(seriesList) == 0 {
		writeJSON(w, http.StatusOK, empty)
		return
	}

	var nextUpItems []map[string]any
	attempted, confirmed := 0, 0
	for _, sp := range seriesList {
		resolved, err := a.resolveAuthorizedRouteID(reqCtx, sp.SeriesVirtualID)
		if err != nil || resolved == nil {
			continue
		}
		instances := a.collectAllowedInstances(reqCtx, resolved)
		if len(instances) == 0 {
			continue
		}
		attempted++
		staleIDsByServer := map[string][]string{}
		var nextEp map[string]any
		var loaded, winningExact200 bool
		var winning seriesInstance
		for _, inst := range instances {
			if !a.isServerAllowed(reqCtx, inst.ServerID) {
				continue
			}
			ep, ok, stale, exact200 := a.fetchNextEpisodeWithStatus(r, reqCtx, inst.Client, inst.OriginalID, inst.ServerID, &sp)
			if ok {
				nextEp, loaded, winning, winningExact200 = ep, true, inst, exact200
				break
			}
			if stale {
				staleIDsByServer[inst.ServerID] = appendUniqueString(staleIDsByServer[inst.ServerID], inst.OriginalID)
				continue
			}
			break
		}
		if loaded {
			confirmed++
			if winningExact200 {
				if staleIDs := staleIDsByServer[winning.ServerID]; len(staleIDs) > 0 {
					var confirmedStale []string
					for _, staleID := range staleIDs {
						if a.confirmStaleUpstreamItemID(r.Context(), reqCtx, winning.Client, staleID) {
							confirmedStale = append(confirmedStale, staleID)
						}
					}
					if len(confirmedStale) > 0 {
						a.replaceStaleSameServerInstances(reqCtx, sp.SeriesVirtualID, winning.ServerID, confirmedStale, winning.OriginalID)
					}
				}
			}
		}
		if nextEp != nil && a.isServerAllowed(reqCtx, winning.ServerID) {
			items := a.projectNextEpisode(r, nextEp, winning.ServerID, &sp)
			nextUpItems = append(nextUpItems, items...)
		}
	}

	if attempted > 0 && confirmed == 0 {
		if r.Context().Err() == nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream next-up metadata unavailable"})
		}
		return
	}
	a.overlayLocalUserDataItems(r, nextUpItems)
	writeJSON(w, http.StatusOK, watchResponsePage(nextUpItems, query))
}

// resolveSeriesServer returns an online server/client for a series watch entry.
// If the recorded server is offline, it tries OtherInstances via IDStore.
func (a *App) resolveSeriesServer(sp *WatchProgress) (serverID string, seriesOriginalID string, client *UpstreamClient) {
	c := a.Upstream.ClientByID(sp.ServerID)
	if c != nil && c.IsOnline() {
		return sp.ServerID, sp.SeriesOriginalID, c
	}
	if sp.SeriesVirtualID == "" {
		return "", "", nil
	}
	resolved := a.IDStore.ResolveVirtualID(sp.SeriesVirtualID)
	if resolved == nil {
		return "", "", nil
	}
	if resolved.ServerID != sp.ServerID {
		alt := a.Upstream.ClientByID(resolved.ServerID)
		if alt != nil && alt.IsOnline() {
			return resolved.ServerID, resolved.OriginalID, alt
		}
	}
	for _, other := range resolved.OtherInstances {
		alt := a.Upstream.ClientByID(other.ServerID)
		if alt != nil && alt.IsOnline() {
			return other.ServerID, other.OriginalID, alt
		}
	}
	return "", "", nil
}

// fetchNextEpisode queries the upstream for the next unwatched episode after
// the user's last played episode in a series.
// The second result reports a confirmed upstream request, even if the source
// genuinely has no next episode. This prevents HTTP errors from becoming an
// indistinguishable empty NextUp page while retaining offline/empty behavior.
func (a *App) fetchNextEpisode(r *http.Request, reqCtx *RequestContext, client *UpstreamClient, seriesOriginalID string, serverID string, lastPlayed *WatchProgress) (map[string]any, bool) {
	item, loaded, _, _ := a.fetchNextEpisodeWithStatus(r, reqCtx, client, seriesOriginalID, serverID, lastPlayed)
	return item, loaded
}

func (a *App) fetchNextEpisodeWithStatus(r *http.Request, reqCtx *RequestContext, client *UpstreamClient, seriesOriginalID string, serverID string, lastPlayed *WatchProgress) (map[string]any, bool, bool, bool) {
	if !a.isServerAllowed(reqCtx, serverID) {
		return nil, false, false, false
	}
	q := url.Values{}
	q.Set("Fields", "BasicSyncInfo,CanDelete,PrimaryImageAspectRatio,Overview,DateCreated,MediaSources,Path,SortName,Studios,Taglines,Genres,CommunityRating,OfficialRating,CumulativeRunTimeTicks,Chapters,ProviderIds")
	q.Set("UserId", client.clientUserID())
	q.Set("Season", strconv.Itoa(lastPlayed.ParentIndexNumber))
	q.Set("SortBy", "SortName")
	q.Set("SortOrder", "Ascending")

	payload, status, err := client.requestJSONWithStatus(r.Context(), reqCtx, a.Identity, http.MethodGet, "/Shows/"+seriesOriginalID+"/Episodes", q, nil)
	if err != nil {
		return nil, false, isStaleUpstreamItemStatus(err), false
	}
	exact200 := status == http.StatusOK && validReplacementItemsCollection(payload)
	items := asItems(payload)
	// Find the first episode after the user's last played one
	foundCurrent := false
	var sameSeasonFallback map[string]any
	var fallbackIndex int64
	for _, ep := range items {
		parentVal := playbackTicksFromBody(ep, "ParentIndexNumber")
		epVal := playbackTicksFromBody(ep, "IndexNumber")
		hasParent := parentVal.valid()
		hasIdx := epVal.valid()

		if hasParent && hasIdx && parentVal.Ticks == int64(lastPlayed.ParentIndexNumber) && epVal.Ticks == int64(lastPlayed.IndexNumber) {
			foundCurrent = true
			// If the current episode is not fully played yet (still in progress),
			// it IS the next-up item (user hasn't finished it)
			if !lastPlayed.Played && lastPlayed.PositionTicks > 0 {
				return ep, true, false, exact200
			}
			continue
		}
		if foundCurrent {
			return ep, true, false, exact200
		}
		// The remembered episode is not in this page — an upstream that renumbered the
		// season, or a page that stops before reaching it. Remember the first same-season
		// episode numbered after it instead of walking straight past the season.
		if hasParent && hasIdx && parentVal.Ticks == int64(lastPlayed.ParentIndexNumber) && epVal.Ticks > int64(lastPlayed.IndexNumber) {
			if sameSeasonFallback == nil || epVal.Ticks < fallbackIndex {
				sameSeasonFallback = ep
				fallbackIndex = epVal.Ticks
			}
			continue
		}
		// Handle case where episodes are in a later season
		if hasParent && parentVal.Ticks > int64(lastPlayed.ParentIndexNumber) {
			return ep, true, false, exact200
		}
	}
	if sameSeasonFallback != nil {
		return sameSeasonFallback, true, false, exact200
	}

	// If we didn't find a next episode in this season and the current one was played,
	// try the next season
	if lastPlayed.Played {
		if !a.isServerAllowed(reqCtx, client.ID) {
			return nil, true, false, false
		}
		q2 := url.Values{}
		q2.Set("Fields", q.Get("Fields"))
		q2.Set("UserId", client.clientUserID())
		q2.Set("Season", strconv.Itoa(lastPlayed.ParentIndexNumber+1))
		q2.Set("SortBy", "SortName")
		q2.Set("SortOrder", "Ascending")
		q2.Set("Limit", "1")

		payload2, status2, err2 := client.requestJSONWithStatus(r.Context(), reqCtx, a.Identity, http.MethodGet, "/Shows/"+seriesOriginalID+"/Episodes", q2, nil)
		if err2 != nil {
			// The next-season lookup is required to determine NextUp. A
			// successful empty current season cannot mask its upstream failure.
			// Never treat a next-season 400/404 as proof the series itself is stale.
			return nil, false, false, false
		}
		exact200 = exact200 && status2 == http.StatusOK && validReplacementItemsCollection(payload2)
		items2 := asItems(payload2)
		if len(items2) > 0 {
			return items2[0], true, false, exact200
		}
	}
	return nil, true, false, exact200
}
