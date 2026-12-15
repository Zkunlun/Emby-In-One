package backend

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"time"
)

func (a *App) observeMergeDetail(reqCtx *RequestContext, id, server, original string, data map[string]any, full bool) error {
	if returned, _ := data["Id"].(string); returned != "" && returned != original {
		return errMediaMappingMissing
	}
	data["Id"] = original
	group := a.IDStore.ResolveMergeGroup(id)
	if group != nil && data["Type"] == nil && group.MediaType != "" {
		data["Type"] = group.MediaType
	}
	candidate := newMergeCandidate(server, data, nil, full)
	if kind := candidate.Identity.Type; kind != "Movie" && kind != "Episode" && kind != "Series" && kind != "Season" {
		return nil
	}
	return a.bindHTTPMergePlaceholder(reqCtx, id, candidate)
}

func (a *App) handleMergeItemDetail(w http.ResponseWriter, r *http.Request, userPath bool) {
	id := r.PathValue("itemId")
	resolved, ok := a.resolveRequestRouteID(w, r, id)
	if !ok {
		return
	}
	if resolved == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"message": "Item not found"})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	reqCtx := requestContextFrom(r.Context())
	instances := a.collectAllowedInstances(reqCtx, resolved)
	sourceID, err := explicitMediaSourceID(r.URL.Query(), nil)
	if err != nil {
		writeMediaSelectionError(w, err)
		return
	}
	var selected *mediaSourceSelection
	if sourceID != "" {
		if err := a.prepareMergePlaybackItem(r, id, resolved); err != nil {
			writeMediaSelectionError(w, err)
			return
		}
		selected, err = a.selectAuthorizedMediaSource(r, id, sourceID, resolved)
		if err != nil {
			writeMediaSelectionError(w, err)
			return
		}
		instances = []seriesInstance{{ServerID: selected.ServerID, OriginalID: selected.ItemOriginalID, Client: selected.Client}}
	}
	cfg := a.ConfigStore.Snapshot()
	timeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	fetch := func(batch []seriesInstance) []upstreamItemsResult {
		tasks := make([]upstreamTask, len(batch))
		for i, inst := range batch {
			instance := inst
			tasks[i] = upstreamTask{index: i, fn: func(ctx context.Context) upstreamItemsResult {
				if !a.isServerAllowed(reqCtx, instance.ServerID) {
					return upstreamItemsResult{Err: errMediaAccessDenied}
				}
				query := cloneValues(r.URL.Query())
				if selected != nil {
					setSelectedMediaSource(query, nil, selected)
				}
				query.Set("UserId", instance.Client.clientUserID())
				full := requestMergeFields(query)
				// A single-item detail returns the complete DTO; Fields is
				// a list-only selector in Emby's official ItemsService.
				query.Del("Fields")
				endpoint := "/Items/" + instance.OriginalID
				if userPath {
					endpoint = "/Users/" + instance.Client.clientUserID() + endpoint
				}
				payload, err := instance.Client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, endpoint, query, nil)
				if err != nil {
					return upstreamItemsResult{Err: err}
				}
				data, valid := payload.(map[string]any)
				if !valid {
					return upstreamItemsResult{Err: errMediaMappingMissing}
				}
				if returned, _ := data["Id"].(string); returned != "" && returned != instance.OriginalID {
					// Some upstreams resolve a library view's GUID to a distinct
					// CollectionFolder ID. Never alias the two IDs: only accept
					// the exact view issued to this upstream user by /Views.
					if kind, _ := data["Type"].(string); selected == nil && isLibraryViewType(kind) {
						if verified := a.matchingLibraryViewDetail(ctx, reqCtx, instance); verified != nil {
							data = verified
						}
					}
					if actual, _ := data["Id"].(string); actual != instance.OriginalID {
						if a.Logger != nil {
							a.Logger.Warnf("Item detail ID mismatch: item=%s upstream=%s expected=%s returned=%s type=%v", id, instance.ServerID, instance.OriginalID, returned, data["Type"])
						}
						return upstreamItemsResult{Err: errMediaMappingMissing}
					}
				}
				data["Id"] = instance.OriginalID
				if selected == nil {
					a.hydrateSingleItemSources(ctx, reqCtx, id, instance, data)
				}
				return upstreamItemsResult{ServerID: instance.ServerID, Items: []map[string]any{data}, FullSources: full, RequestScope: reqCtx}
			}}
		}
		return a.aggregateUpstreams(r.Context(), aggregationConfig{gracePeriod: time.Duration(cfg.Timeouts.MetadataGracePeriod) * time.Millisecond, globalTimeout: timeout}, tasks)

	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	r = r.WithContext(ctx)
	var results []upstreamItemsResult
	seenInstances := map[AdditionalInstance]bool{}
	pending := instances
	for len(pending) > 0 && ctx.Err() == nil {
		for _, inst := range pending {
			seenInstances[AdditionalInstance{ServerID: inst.ServerID, OriginalID: inst.OriginalID}] = true
		}
		for _, result := range fetch(pending) {
			if len(result.Items) == 0 || !a.isServerAllowed(reqCtx, result.ServerID) {
				continue
			}
			raw := result.Items[0]
			original := mergeWireItemID(raw)
			if err := a.observeMergeDetail(reqCtx, id, result.ServerID, original, raw, result.FullSources); err != nil {
				a.logMergeHTTPError(err)
				continue
			}
			results = append(results, result)
		}
		if selected != nil {
			break
		}
		updated, err := a.resolveAuthorizedRouteID(reqCtx, id)
		if err != nil || updated == nil {
			break
		}
		pending = nil
		for _, inst := range a.collectAllowedInstances(reqCtx, updated) {
			if !seenInstances[AdditionalInstance{ServerID: inst.ServerID, OriginalID: inst.OriginalID}] {
				pending = append(pending, inst)
			}
		}
	}
	order := make(map[string]int, len(cfg.Upstream))
	for rank, server := range cfg.Upstream {
		order[server.ID] = rank
	}
	sort.SliceStable(results, func(i, j int) bool {
		left, right := results[i], results[j]
		if left.ServerID == right.ServerID {
			return mergeWireItemID(left.Items[0]) < mergeWireItemID(right.Items[0])
		}
		return order[left.ServerID] < order[right.ServerID]
	})
	var posters []mergePosterObservation
	var base map[string]any
	baseServer := ""
	var sources []any
	for _, result := range results {
		if len(result.Items) == 0 || !a.isServerAllowed(reqCtx, result.ServerID) {
			continue
		}
		raw := result.Items[0]
		posters = append(posters, mergePosterObservation{id: id, server: result.ServerID, item: raw})
		projected := a.projectMergeItem(raw, result.ServerID, id, a.clientFacingUserIDFor(r))
		if projected == nil {
			continue
		}
		if selected != nil {
			var only []any
			for _, source := range asItems(projected["MediaSources"]) {
				if source["Id"] == selected.VirtualID {
					only = append(only, source)
				}
			}
			projected["MediaSources"] = only
		}
		if base == nil || isBetterMetadata(base, baseServer, projected, result.ServerID, cfg) {
			base = projected
			baseServer = result.ServerID
		}
		for _, source := range asItems(map[string]any{"Items": projected["MediaSources"]}) {
			if virtual, _ := source["Id"].(string); virtual != "" {
				a.rememberMediaMembership(reqCtx, virtual, id, result.ServerID)
			}
			sources = append(sources, source)
		}
	}
	if base == nil || !a.isServerAllowed(reqCtx, baseServer) {
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream request failed"})
		return
	}
	if len(sources) > 0 || base["MediaSources"] != nil {
		base["MediaSources"] = mergeProjectedSources(sources)
		base["MediaSourceCount"] = len(asItems(base["MediaSources"]))
	}
	a.completeMergePosters(reqCtx, order, posters, func(string) map[string]any { return base })
	a.overlayLocalUserData(r, id, base)
	writeJSON(w, http.StatusOK, base)
}

// An upstream may return a different physical CollectionFolder for a view GUID.
// Use only the exact user-visible view, not the mismatched DTO or its numeric ID.
func (a *App) matchingLibraryViewDetail(ctx context.Context, reqCtx *RequestContext, instance seriesInstance) map[string]any {
	if instance.Client == nil || instance.OriginalID == "" || !a.isServerAllowed(reqCtx, instance.ServerID) {
		return nil
	}
	user := instance.Client.clientUserID()
	if user == "" {
		return nil
	}
	query := url.Values{}
	query.Set("UserId", user)
	payload, err := instance.Client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, "/Users/"+user+"/Views", query, nil)
	if err != nil {
		return nil
	}
	for _, view := range asItems(payload) {
		viewID, _ := view["Id"].(string)
		kind, _ := view["Type"].(string)
		if viewID == instance.OriginalID && isLibraryViewType(kind) {
			return view
		}
	}
	return nil
}

func (a *App) prepareMergePlaybackItem(r *http.Request, id string, resolved *routeResolution) error {
	group := a.IDStore.ResolveMergeGroup(id)
	if group == nil || group.MediaType == "" || (group.MediaType != "Movie" && group.MediaType != "Episode") {
		return nil
	}
	if group.Policy == mergePolicyWork {
		for _, member := range group.Members {
			if member.Ref.ServerID == resolved.ServerID && member.Ref.ItemID == resolved.OriginalID && member.Ref.MediaSourceID != "" {
				return nil
			}
		}
	}
	query := cloneValues(r.URL.Query())
	query.Del("MediaSourceId")
	query.Del("mediaSourceId")
	requestMergeFields(query)
	// Single-item detail has no Fields Query parameter.
	query.Del("Fields")
	payload, err := resolved.Client.RequestJSON(r.Context(), requestContextFrom(r.Context()), a.Identity, http.MethodGet,
		"/Users/"+resolved.Client.clientUserID()+"/Items/"+resolved.OriginalID, query, nil)
	if err != nil {
		return errMediaSourceUnavailable
	}
	data, ok := payload.(map[string]any)
	if !ok {
		return errMediaMappingMissing
	}
	if err := a.observeMergeDetail(requestContextFrom(r.Context()), id, resolved.ServerID, resolved.OriginalID, data, true); err != nil {
		return err
	}
	updated, err := a.resolveAuthorizedRouteID(requestContextFrom(r.Context()), id)
	if err != nil {
		return err
	}
	if updated == nil {
		return errMediaMappingMissing
	}
	*resolved = *updated
	return nil
}

// PlaybackInfo may reveal additional versions after an earlier partial list.
func (a *App) observeMergePlaybackSources(reqCtx *RequestContext, id, server, item string, data map[string]any) error {
	group := a.IDStore.ResolveMergeGroup(id)
	if group == nil || group.MediaType == "" {
		return nil
	}
	for _, member := range group.Members {
		if member.Ref.ServerID != server || member.Ref.ItemID != item {
			continue
		}
		raw := map[string]any{"Id": item, "Type": group.MediaType, "MediaSources": data["MediaSources"]}
		candidate := newMergeCandidate(server, raw, nil, false)
		candidate.Identity = member.Identity
		candidate.Parent = member.Parent
		candidate.Season = member.Season
		candidate.Episode = member.Episode
		return a.bindHTTPMergePlaceholder(reqCtx, id, candidate)
	}
	return nil
}

func (a *App) mergePlaybackSources(id, server, item string, raw []map[string]any, explicit string) []map[string]any {
	kept := []map[string]any{}
	for _, source := range raw {
		sourceID, _ := source["Id"].(string)
		if explicit != "" && sourceID != explicit {
			continue
		}
		if a.IDStore.MergeMemberAllowed(id, server, item, sourceID) {
			kept = append(kept, source)
		}
	}
	return kept
}

// Negotiation must be requested for the chosen group's actual version, even
// when the client omitted MediaSourceId and the upstream item's default differs.
func (a *App) defaultMergeSource(id, server, item string) string {
	group := a.IDStore.ResolveMergeGroup(id)
	if group == nil || group.Policy != mergePolicyExact {
		return ""
	}
	for _, member := range group.Members {
		if member.Ref.ServerID == server && member.Ref.ItemID == item && member.Ref.MediaSourceID != "" {
			return member.Ref.MediaSourceID
		}
	}
	return ""
}
