package backend

import (
	"context"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
)

func requestMergeFields(query url.Values) bool {
	// MediaSources is a BaseItemDto response property, not an allowed Emby
	// ItemsService Fields selector. Never send this previously injected token.
	// Preserve client-requested fields and their order, including optional
	// upstream extensions that the proxy does not understand.
	fields := []string{}
	seen := map[string]bool{}
	var fieldKeys []string
	for key := range query {
		if strings.EqualFold(key, "Fields") {
			fieldKeys = append(fieldKeys, key)
		}
	}
	sort.Strings(fieldKeys)
	for _, key := range fieldKeys {
		values := query[key]
		delete(query, key)
		for _, value := range values {
			for _, raw := range strings.Split(value, ",") {
				field := strings.TrimSpace(raw)
				if field == "" || strings.EqualFold(field, "MediaSources") {
					continue
				}
				folded := strings.ToLower(field)
				if !seen[folded] {
					fields = append(fields, field)
					seen[folded] = true
				}
			}
		}
	}
	if !seen["providerids"] {
		fields = append(fields, "ProviderIds")
	}
	query.Set("Fields", strings.Join(fields, ","))
	// A requested field cannot prove completeness of MediaSources. The caller
	// needs independent evidence from real upstream detail / hydration.
	return false
}

// Complete metadata is requested only for items already encountered by this
// request. No startup/library traversal or third-party ID lookup is introduced.
func (a *App) hydrateMergeResults(r *http.Request, results []upstreamItemsResult) []upstreamItemsResult {
	reqCtx := requestContextFrom(r.Context())
	cfg := a.ConfigStore.Snapshot()
	timeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	requestedPath := false
	if !isRegularProxyUser(r) && r.URL != nil {
		for key, values := range r.URL.Query() {
			if !strings.EqualFold(key, "Fields") {
				continue
			}
			for _, value := range values {
				for _, field := range strings.Split(value, ",") {
					if strings.EqualFold(strings.TrimSpace(field), "Path") {
						requestedPath = true
					}
				}
			}
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	budgets := make(map[string]*batchItemBudget, len(results))
	for _, result := range results {
		if result.BatchBudget != nil {
			budgets[result.ServerID] = result.BatchBudget
		} else if budgets[result.ServerID] == nil {
			budgets[result.ServerID] = &batchItemBudget{}
		}
	}

	// Only independent first-pass metadata HTTP requests fan out. All parent
	// proof, DTO mutation, IDStore reads/writes, and merge publication below
	// remain in stable source order on this goroutine.
	prefetched := make([]map[string]map[string]any, len(results))
	workers := len(results)
	if workers > 4 {
		workers = 4
	}
	jobs := make(chan int)
	var group sync.WaitGroup
	for n := 0; n < workers; n++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for index := range jobs {
				result := &results[index]
				if !a.isServerAllowed(reqCtx, result.ServerID) || ctx.Err() != nil {
					continue
				}
				client := a.Upstream.ClientByID(result.ServerID)
				if client == nil || !client.IsOnline() {
					continue
				}
				missing := []string{}
				seen := map[string]bool{}
				for _, item := range result.Items {
					id := mergeWireItemID(item)
					kind, _ := item["Type"].(string)
					sources, _ := item["MediaSources"].([]any)
					path, _ := item["Path"].(string)
					needsFull := !result.FullSources && (kind == "" || ((kind == "Movie" || kind == "Episode") && len(sources) == 0))
					needsPath := !result.FullSources && requestedPath && (kind == "Movie" || kind == "Episode") && path == ""
					if id != "" && (needsFull || needsPath) && !seen[id] {
						missing = append(missing, id)
						seen[id] = true
					}
				}
				if len(missing) > 0 {
					prefetched[index] = a.fetchEncounteredMergeMetadata(ctx, reqCtx, client, missing, requestedPath, budgets[result.ServerID])
				}
			}
		}()
	}
	for i := range results {
		jobs <- i
	}
	close(jobs)
	group.Wait()
	for i := range results {
		result := &results[i]
		if !a.isServerAllowed(reqCtx, result.ServerID) {
			continue
		}
		client := a.Upstream.ClientByID(result.ServerID)
		if client == nil || !client.IsOnline() {
			continue
		}
		if result.Parents == nil {
			result.Parents = map[string]*mergeSeriesEvidence{}
		}
		if result.CompleteItems == nil {
			result.CompleteItems = map[string]bool{}
		}
		missing := []string{}
		seen := map[string]bool{}
		for _, item := range result.Items {
			id := mergeWireItemID(item)
			kind, _ := item["Type"].(string)
			if parent := newMergeSeriesEvidence(result.ServerID, item); parent != nil {
				result.Parents[id] = parent
			}
			sources, _ := item["MediaSources"].([]any)
			path, _ := item["Path"].(string)
			needsFull := kind == "" || ((kind == "Movie" || kind == "Episode") && len(sources) == 0)
			needsPath := requestedPath && (kind == "Movie" || kind == "Episode") && path == ""
			if id != "" && (needsFull || needsPath) && !seen[id] {
				missing = append(missing, id)
				seen[id] = true
			}
		}
		metadata := prefetched[i]
		for _, item := range result.Items {
			id := mergeWireItemID(item)
			if data := metadata[id]; data != nil {
				kind, _ := item["Type"].(string)
				sources, _ := item["MediaSources"].([]any)
				if (kind == "Movie" || kind == "Episode") && len(sources) > 0 {
					// The list already has authorized source candidates. A Path-only
					// lookup must not replace their version list or other metadata.
					if requestedPath {
						if path, ok := data["Path"].(string); ok && path != "" {
							item["Path"] = path
						}
					}
					continue
				}
				for key, value := range data {
					if strings.EqualFold(key, "LocationType") {
						incomingLoc, _ := value.(string)
						existingLoc, _ := item["LocationType"].(string)
						if strings.EqualFold(incomingLoc, "Virtual") && !strings.EqualFold(existingLoc, "Virtual") {
							continue
						}
					}
					item[key] = value
				}
				result.CompleteItems[id] = true
			}
		}
		missing = nil
		seen = map[string]bool{}
		for _, item := range result.Items {
			kind, _ := item["Type"].(string)
			if kind != "Season" && kind != "Episode" {
				continue
			}
			parentID, _ := item["SeriesId"].(string)
			if parentID == "" && kind == "Season" {
				parentID, _ = item["ParentId"].(string)
			}
			if parentID == "" || result.Parents[parentID] != nil || seen[parentID] {
				continue
			}
			seen[parentID] = true
			// A saved, source-qualified parent member remains proof through metadata edits.
			owner := a.IDStore.ResolveMergeMember(result.ServerID, parentID, "")
			if group := a.IDStore.ResolveMergeGroup(owner); group != nil && group.MediaType == "Series" {
				for _, member := range group.Members {
					if member.Ref.ServerID == result.ServerID && member.Ref.ItemID == parentID {
						result.Parents[parentID] = &mergeSeriesEvidence{ServerID: result.ServerID, SeriesID: parentID, Identity: member.Identity}
						break
					}
				}
			}
			if result.Parents[parentID] == nil {
				missing = append(missing, parentID)
			}
		}
		for id, item := range a.fetchEncounteredMergeMetadata(ctx, reqCtx, client, missing, false, budgets[result.ServerID]) {
			if parent := newMergeSeriesEvidence(result.ServerID, item); parent != nil {
				result.Parents[id] = parent
			}
		}
	}
	var parents []upstreamItemsResult
	for _, result := range results {
		entry := upstreamItemsResult{ServerID: result.ServerID}
		ids := make([]string, 0, len(result.Parents))
		for id := range result.Parents {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			parent := result.Parents[id]
			providers := map[string]any{}
			for key, value := range parent.Identity.ProviderIDs {
				providers[key] = value
			}
			body := map[string]any{"Id": id, "Type": "Series", "Name": parent.Identity.Name, "ProviderIds": providers}
			if parent.Identity.YearValid {
				body["ProductionYear"] = parent.Identity.Year
			}
			entry.Items = append(entry.Items, body)
		}
		if len(entry.Items) > 0 {
			parents = append(parents, entry)
		}
	}
	if len(parents) > 0 {
		a.mergeHTTPItems(parents, a.clientFacingUserIDFor(r), reqCtx)
	}
	return results
}

func (a *App) fetchEncounteredMergeMetadata(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, ids []string, includePath bool, budget *batchItemBudget) map[string]map[string]any {
	metadata := map[string]map[string]any{}
	for start := 0; start < len(ids); start += maxBatchIDCount {
		if ctx.Err() != nil || !a.isServerAllowed(reqCtx, client.ID) {
			break
		}
		end := start + maxBatchIDCount
		if end > len(ids) {
			end = len(ids)
		}
		requested := map[string]bool{}
		for _, id := range ids[start:end] {
			requested[id] = true
		}
		q := url.Values{"Ids": {strings.Join(ids[start:end], ",")}, "UserId": {client.clientUserID()}}
		if includePath {
			q.Set("Fields", "Path")
		}
		requestMergeFields(q)
		payload, _, err := a.requestBatchItems(ctx, reqCtx, client, q, budget)
		if err != nil || !a.isServerAllowed(reqCtx, client.ID) {
			break
		}
		for _, item := range asItems(payload) {
			id := mergeWireItemID(item)
			if requested[id] {
				metadata[id] = item
			}
		}
	}
	return metadata
}

func mergeResultCandidate(result upstreamItemsResult, item map[string]any) mergeCandidate {
	parentID, _ := item["SeriesId"].(string)
	if parentID == "" && item["Type"] == "Season" {
		parentID, _ = item["ParentId"].(string)
	}
	id := mergeWireItemID(item)
	return newMergeCandidate(result.ServerID, item, result.Parents[parentID], result.FullSources || result.CompleteItems[id])
}

func (a *App) invalidateMergedWatchAliases(ids []string) {
	if len(ids) == 0 {
		return
	}
	changed := map[string]bool{}
	for _, id := range ids {
		changed[id] = true
	}
	a.watchPlayback.mu.Lock()
	defer a.watchPlayback.mu.Unlock()
	for key := range a.watchPlayback.shared {
		if changed[key.ItemID] {
			delete(a.watchPlayback.shared, key)
		}
	}
	for key := range a.watchPlayback.entries {
		if changed[key.VirtualItemID] {
			delete(a.watchPlayback.entries, key)
		}
	}
}

// Mutations and cache publication share the authorization lifecycle gate.
func (a *App) mergeHTTPBefore(candidates ...mergeCandidate) map[string]*mergeStoredGroup {
	before := map[string]*mergeStoredGroup{}
	for _, candidate := range candidates {
		for _, id := range a.IDStore.MergeGroupsForItem(candidate.ServerID, candidate.ItemID) {
			before[id] = a.IDStore.ResolveMergeGroup(id)
		}
	}
	return before
}

func (a *App) publishHTTPMergeChange(id string, before map[string]*mergeStoredGroup) {
	after := a.IDStore.ResolveMergeGroup(id)
	if len(before) == 1 && reflect.DeepEqual(before[id], after) {
		return
	}
	ids := a.IDStore.MergeStateIDs(id)
	a.invalidateMergedWatchAliases(ids)
	// Invalidate membership hints, preserving exact negotiated sessions and leases.
	if a.playbackRoutes != nil {
		changed := map[string]bool{}
		for _, old := range ids {
			changed[old] = true
		}
		a.playbackRoutes.mu.Lock()
		for key, entry := range a.playbackRoutes.mediaSource {
			if changed[entry.ItemID] {
				entry.ItemID = ""
				a.playbackRoutes.mediaSource[key] = entry
			}
		}
		a.playbackRoutes.mu.Unlock()
	}
}

func (a *App) associateHTTPMerge(reqCtx *RequestContext, left, right mergeCandidate, sourceLeft, sourceRight, target string) (string, error) {
	a.watchLifecycleMu.Lock()
	defer a.watchLifecycleMu.Unlock()
	if reqCtx != nil {
		scope := a.mediaAccessScopeLocked(reqCtx)
		if !scope.allows(left.ServerID) || !scope.allows(right.ServerID) {
			return "", errMediaAccessDenied
		}
	}
	before := a.mergeHTTPBefore(left, right)
	id, err := a.IDStore.AssociateMergePair(left, right, sourceLeft, sourceRight, target)
	if err == nil {
		a.publishHTTPMergeChange(id, before)
	}
	return id, err
}

func (a *App) associateHistoricalWork(reqCtx *RequestContext, candidate mergeCandidate) (string, bool) {
	if candidate.Identity.Type != "Movie" && candidate.Identity.Type != "Series" {
		return "", false
	}
	currentOwner := a.IDStore.CanonicalMergeID(a.IDStore.ResolveMergeMember(candidate.ServerID, candidate.ItemID, ""))
	for _, saved := range a.IDStore.HistoricalWorkCandidates(candidate) {
		if saved.Candidate.ServerID == candidate.ServerID && saved.Candidate.ItemID == candidate.ItemID {
			continue
		}
		if currentOwner != "" && a.IDStore.CanonicalMergeID(saved.VirtualID) == currentOwner {
			// Associating with another anchor from the candidate's own group proves
			// nothing new and can hide a split historical group later in the index.
			continue
		}
		if reqCtx != nil && !a.isServerAllowed(reqCtx, saved.Candidate.ServerID) {
			continue
		}
		id, err := a.associateHTTPMerge(reqCtx, saved.Candidate, candidate, "", "", saved.VirtualID)
		if err == nil {
			return id, true
		}
	}
	return "", false
}

func (a *App) registerHTTPMerge(reqCtx *RequestContext, candidate mergeCandidate, target string) (string, error) {
	a.watchLifecycleMu.Lock()
	defer a.watchLifecycleMu.Unlock()
	if reqCtx != nil && !a.mediaAccessScopeLocked(reqCtx).allows(candidate.ServerID) {
		return "", errMediaAccessDenied
	}
	before := a.mergeHTTPBefore(candidate)
	if _, err := a.IDStore.CaptureLegacyMergeVersions(candidate); err != nil {
		return "", err
	}
	id, err := a.IDStore.RegisterMergeItem(independentMergeCandidate(candidate), target)
	if err == nil {
		a.publishHTTPMergeChange(id, before)
	}
	return id, err
}

func (a *App) bindHTTPMergePlaceholder(reqCtx *RequestContext, id string, candidate mergeCandidate) error {
	_, err := a.registerHTTPMerge(reqCtx, candidate, id)
	return err
}

type httpMergeUnit struct {
	Candidate mergeCandidate
	SourceID  string
	VirtualID string
	Item      map[string]any
	ServerID  string
}

func (a *App) mergeHTTPItems(results []upstreamItemsResult, clientUserID string, reqCtx *RequestContext) []map[string]any {
	cfg := a.ConfigStore.Snapshot()
	results = append([]upstreamItemsResult(nil), results...)
	order := map[string]int{}
	for i, server := range cfg.Upstream {
		order[server.ID] = i
	}
	sort.SliceStable(results, func(i, j int) bool { return order[results[i].ServerID] < order[results[j].ServerID] })
	legacyRawIDs := make(map[string][]string, len(results))
	for _, result := range results {
		if reqCtx != nil && !a.isServerAllowed(reqCtx, result.ServerID) {
			continue
		}
		for _, item := range result.Items {
			kind := itemText(item, "Type")
			switch kind {
			case "", "Movie", "Episode", "Series", "Season":
				continue
			}
			legacyRawIDs[result.ServerID] = append(legacyRawIDs[result.ServerID], mergeWireItemID(item))
		}
	}
	legacyIDs := make(map[string]map[string]string, len(legacyRawIDs))
	for serverID, rawIDs := range legacyRawIDs {
		legacyIDs[serverID] = a.IDStore.GetOrCreateVirtualIDsBatch(serverID, rawIDs)
	}
	var units []httpMergeUnit
	index := map[string][]int{}
	maxLen := 0
	for _, result := range results {
		if len(result.Items) > maxLen {
			maxLen = len(result.Items)
		}
	}
	for row := 0; row < maxLen; row++ {
		for _, result := range results {
			if row >= len(result.Items) || (reqCtx != nil && !a.isServerAllowed(reqCtx, result.ServerID)) {
				continue
			}
			item := result.Items[row]
			candidate := mergeResultCandidate(result, item)
			kind := candidate.Identity.Type
			if candidate.ItemID == "" {
				continue
			}
			if kind == "" {
				// Failed type hydration must not mint a new whole-item legacy exception.
				if _, _, known := a.IDStore.ResolveOriginalIDForServer(candidate.ItemID, result.ServerID); !known {
					continue
				}
			}
			if kind != "Movie" && kind != "Episode" && kind != "Series" && kind != "Season" {
				id := legacyIDs[result.ServerID][candidate.ItemID]
				if kind == "" {
					id = a.IDStore.GetOrCreateVirtualID(candidate.ItemID, result.ServerID)
				}
				units = append(units, httpMergeUnit{Item: deepCloneMap(item), ServerID: result.ServerID, VirtualID: id})
				continue
			}
			unit := httpMergeUnit{Candidate: candidate, Item: deepCloneMap(item), ServerID: result.ServerID}
			hints := candidate.lookupKeys()
			if candidate.Parent != nil {
				parent := a.IDStore.ResolveMergeMember(candidate.Parent.ServerID, candidate.Parent.SeriesID, "")
				if key := candidate.savedParentLookupKey(parent); key != "" {
					hints = append(hints, key)
				}
			}
			matches := map[int]bool{}
			for _, hint := range hints {
				for _, other := range index[hint] {
					matches[other] = true
				}
			}
			ordered := make([]int, 0, len(matches))
			for other := range matches {
				ordered = append(ordered, other)
			}
			sort.Ints(ordered)
			for _, other := range ordered {
				previous := units[other]
				target := a.IDStore.CanonicalMergeID(previous.VirtualID)
				id, err := a.associateHTTPMerge(reqCtx, previous.Candidate, candidate, "", "", target)
				if err == nil {
					unit.VirtualID = id
					break
				}
			}
			if unit.VirtualID == "" {
				if id, ok := a.associateHistoricalWork(reqCtx, candidate); ok {
					unit.VirtualID = id
				}
			}
			if unit.VirtualID == "" {
				id, err := a.registerHTTPMerge(reqCtx, candidate, "")
				if err != nil {
					a.logMergeHTTPError(err)
					continue
				}
				unit.VirtualID = id
			}
			current := len(units)
			units = append(units, unit)
			for _, hint := range hints {
				index[hint] = append(index[hint], current)
			}
		}
	}
	// Fold after all associations so an absorbed ID cannot leave a second tile.
	merged := []map[string]any{}
	seen := map[string]int{}
	servers := map[string]string{}
	var posters []mergePosterObservation
	for _, unit := range units {
		if unit.VirtualID == "" || (reqCtx != nil && !a.isServerAllowed(reqCtx, unit.ServerID)) {
			continue
		}
		id := a.IDStore.CanonicalMergeID(unit.VirtualID)
		posters = append(posters, mergePosterObservation{id: id, server: unit.ServerID, item: unit.Item})
		item := a.projectMergeItem(unit.Item, unit.ServerID, id, clientUserID)
		if item == nil {
			continue
		}
		if pos, ok := seen[id]; ok {
			combined := mergeProjectedSources(merged[pos]["MediaSources"], item["MediaSources"])
			if isBetterMetadata(merged[pos], servers[id], item, unit.ServerID, cfg) {
				retainKnownProductionYear(item, merged[pos])
				retainNativeSortMetadata(item, merged[pos])
				merged[pos] = item
				servers[id] = unit.ServerID
			} else {
				retainKnownProductionYear(merged[pos], item)
				retainNativeSortMetadata(merged[pos], item)
			}
			if len(combined) > 0 {
				merged[pos]["MediaSources"] = combined
				merged[pos]["MediaSourceCount"] = len(combined)
			}
			continue
		}
		seen[id] = len(merged)
		servers[id] = unit.ServerID
		merged = append(merged, item)
	}
	a.completeMergePosters(reqCtx, order, posters, func(id string) map[string]any {
		if index, ok := seen[id]; ok {
			return merged[index]
		}
		return nil
	})
	return merged
}

// These fields belong to the merged work and can be absent from the source
// selected for its Overview. Media-source-specific data stays on its version.
func retainNativeSortMetadata(selected, alternative map[string]any) {
	for _, field := range []string{"DateLastContentAdded", "DateLastMediaAdded", "PremiereDate"} {
		current, currentOK := parseItemSortDate(itemText(selected, field))
		other, otherOK := parseItemSortDate(itemText(alternative, field))
		if otherOK && (!currentOK || (field != "PremiereDate" && other.After(current))) {
			selected[field] = alternative[field]
		}
	}
	if _, ok := itemOptionalNumber(selected["CriticRating"]); !ok {
		if _, otherOK := itemOptionalNumber(alternative["CriticRating"]); otherOK {
			selected["CriticRating"] = alternative["CriticRating"]
		}
	}
	if ticks, ok := numericInt64(selected["RunTimeTicks"]); !ok || ticks <= 0 {
		if other, otherOK := numericInt64(alternative["RunTimeTicks"]); otherOK && other > 0 {
			selected["RunTimeTicks"] = alternative["RunTimeTicks"]
		}
	}
}

// Preserve a real, positive production year from another confirmed member of
// the same merged work when the preferred Overview's source lacks one. Do not
// combine parent IDs, season indices, child counts, or other source-scoped data.
func retainKnownProductionYear(selected, alternative map[string]any) {
	if year, ok := numericInt(selected["ProductionYear"]); ok && year > 0 {
		return
	}
	if year, ok := numericInt(alternative["ProductionYear"]); ok && year > 0 {
		selected["ProductionYear"] = alternative["ProductionYear"]
	}
}

// Virtual source IDs include both upstream and original item identity.
func mergeProjectedSources(values ...any) []any {
	var sources []any
	seen := map[string]bool{}
	for _, value := range values {
		for _, source := range asItems(value) {
			id, _ := source["Id"].(string)
			if id != "" && !seen[id] {
				sources = append(sources, source)
				seen[id] = true
			}
		}
	}
	return sources
}

func (a *App) logMergeHTTPError(err error) {
	if a.Logger != nil {
		a.Logger.Warnf("Version association: %s", redactURLInError(err))
	}
}

// Explicit virtual item/source fields are restored after generic rewriting,
// which must never remint a group or fall back from a multi-version raw item.
func (a *App) projectMergeItem(raw map[string]any, server, id, user string) map[string]any {
	item := deepCloneMap(raw)
	bindLibraryDisplayPreferencesID(item)
	original, _ := raw["Id"].(string)
	var sources []any
	_, hasSources := raw["MediaSources"]
	serverName := ""
	if hasSources && a.Upstream != nil {
		if client := a.Upstream.ClientByID(server); client != nil {
			serverName = client.Name
		}
	}
	for _, source := range asItems(map[string]any{"Items": raw["MediaSources"]}) {
		sourceID, _ := source["Id"].(string)
		if sourceID == "" || !a.IDStore.MergeMemberAllowed(id, server, original, sourceID) {
			continue
		}
		virtual, err := a.IDStore.GetMergeMediaSourceID(server, original, sourceID)
		if err != nil {
			a.logMergeHTTPError(err)
			return nil
		}
		copy := deepCloneMap(source)
		copy["Id"] = virtual
		copy["ItemId"] = id
		copy["Name"] = formatMediaSourceDisplayName(copy, serverName)
		sources = append(sources, copy)
	}
	delete(item, "MediaSources")
	delete(item, "Id")
	self := map[string]bool{}
	for field := range simpleIDFields {
		if value, _ := item[field].(string); value == original && original != "" {
			self[field] = true
			delete(item, field)
		}
	}
	if ud, ok := item["UserData"].(map[string]any); ok {
		delete(ud, "ItemId")
	}
	cfg := a.ConfigStore.Snapshot()
	rewriteResponseIDs(item, server, a.IDStore, cfg.Server.ID, user)
	item["Id"] = id
	for field := range self {
		item[field] = id
	}
	if ud, ok := item["UserData"].(map[string]any); ok {
		ud["ItemId"] = id
	}
	if hasSources {
		item["MediaSources"] = sources
		item["MediaSourceCount"] = len(sources)
	}
	if group := a.IDStore.ResolveMergeGroup(id); group != nil && group.Policy == mergePolicyExact && len(sources) == 1 {
		source := sources[0].(map[string]any)
		if runtime := mergePositiveTicks(source, "RunTimeTicks"); runtime.valid() {
			item["RunTimeTicks"] = runtime.Ticks
		}
	}
	return item
}

// Used by single-source endpoints: the acquisition is still demand driven and
// shares the same version model, without inventing cross-server requests.
func (a *App) rewriteMergeResponseItems(r *http.Request, items []map[string]any, server string, complete bool, budgets ...*batchItemBudget) []map[string]any {
	results := []upstreamItemsResult{{ServerID: server, Items: items, FullSources: complete, RequestScope: requestContextFrom(r.Context())}}
	if len(budgets) > 0 {
		results[0].BatchBudget = budgets[0]
	}
	results = a.hydrateMergeResults(r, results)
	return a.mergeRoundRobinItems(results, a.clientFacingUserIDFor(r), requestContextFrom(r.Context()))
}
