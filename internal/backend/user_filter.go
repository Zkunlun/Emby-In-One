package backend

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The upstream answers item queries with the *shared* account's user state, so a
// filter like IsFavorite returns someone else's favorites — and worse, it narrows
// the candidate set, so an item the local user favorited but the shared account
// never did cannot come back at all. The proxy answers the filters it can compute
// from the local WatchStore itself.
const (
	filterIsFavorite  = "isfavorite"
	filterIsPlayed    = "isplayed"
	filterIsResumable = "isresumable"
	filterIsUnplayed  = "isunplayed"
)

// localFilterScanLimit caps how many upstream items one locally-answered filter may
// pull. The shared account's filter cannot narrow the candidate set — that is the
// whole problem — so the proxy asks for the unfiltered set and intersects it
// locally. Past this many items the page is served from a truncated candidate set,
// which is logged.
const localFilterScanLimit = 5000

// filterNoticeHeader carries the "this filter is not isolated per user" hint to
// callers that can read response headers. Emby clients ignore unknown headers.
const filterNoticeHeader = "X-Emby-In-One-Filter-Notice"

// noticeInterval throttles the operator hints so paging through a list cannot flood
// the log with the same line.
const noticeInterval = time.Minute

// localSortFields are the item fields the local sort reads. A client that sorts by a
// field it never asked for would otherwise get a page sorted by missing values.
var localSortFields = []string{"SortName", "DateCreated", "ProductionYear", "CommunityRating"}

// userStateFilter is the parsed Filters query parameter.
type userStateFilter struct {
	favorite  bool
	played    bool
	resumable bool
	unplayed  bool
	// passthrough keeps every filter value the proxy cannot answer locally; it stays
	// in the upstream query so the client's intent is never silently dropped.
	passthrough []string
	// notices names the user-state values that had to be passed through, so the
	// operator can be told that they still follow the shared account.
	notices []string
}

// active reports whether any part of the filter is answered locally.
func (f userStateFilter) active() bool { return f.favorite || f.played || f.resumable || f.unplayed }

// hasPositiveLocalPredicate reports whether at least one local predicate can
// narrow the candidate set directly from WatchStore instead of scanning upstreams.
func (f userStateFilter) hasPositiveLocalPredicate() bool {
	return f.favorite || f.played || f.resumable
}

// parseUserStateFilter reads the Filters query parameter. Contradictory or unknown
// values are kept verbatim in passthrough.
func parseUserStateFilter(values url.Values) userStateFilter {
	var f userStateFilter
	key := queryKey(values, "Filters")
	if key == "" {
		return f
	}
	seen := map[string]bool{}
	for _, raw := range values[key] {
		for _, part := range strings.Split(raw, ",") {
			value := strings.TrimSpace(part)
			if value == "" {
				continue
			}
			normalized := strings.ToLower(value)
			if seen[normalized] {
				continue
			}
			seen[normalized] = true
			switch normalized {
			case filterIsFavorite:
				f.favorite = true
			case filterIsPlayed:
				f.played = true
			case filterIsResumable:
				f.resumable = true
			case filterIsUnplayed:
				f.unplayed = true
			default:
				f.passthrough = append(f.passthrough, value)
				if isUnlocalizedUserFilter(normalized) {
					f.notices = append(f.notices, value)
				}
			}
		}
	}
	return f
}

// isUnlocalizedUserFilter names the remaining user-state filters the local store
// cannot answer. Likes/Dislikes are not recorded, and IsFavoriteOrLiked includes likes.
func isUnlocalizedUserFilter(normalized string) bool {
	switch normalized {
	case "likes", "dislikes", "isfavoriteorliked":
		return true
	default:
		return false
	}
}

func containsFilter(values []string, normalized string) bool {
	for _, value := range values {
		if strings.EqualFold(value, normalized) {
			return true
		}
	}
	return false
}

// stripFrom rewrites the Filters values in place, dropping the ones answered
// locally and keeping the rest under their original spelling.
func (f userStateFilter) stripFrom(values url.Values) {
	key := queryKey(values, "Filters")
	if key == "" {
		return
	}
	values.Del(key)
	if len(f.passthrough) > 0 {
		values.Set(key, strings.Join(f.passthrough, ","))
	}
}

// localUserStateFilter parses the request's filters and emits the hint for the ones
// the proxy cannot answer per user. Admins are left out: the shared account's state
// is their own state, so the hint would be misleading.
func (a *App) localUserStateFilter(w http.ResponseWriter, r *http.Request, values url.Values) userStateFilter {
	f := parseUserStateFilter(values)
	if len(f.notices) > 0 && isRegularProxyUser(r) {
		a.hintUnlocalizedFilter(w, f.notices)
	}
	return f
}

// prepareLocalUserFilter rewrites an upstream item query for a locally-answered
// filter. It returns true only when the caller must serve the response differently:
// the localizable filters are removed and the upstream is asked for the whole
// candidate set instead of the shared account's page, so the caller has to intersect
// the response locally and then sort and page it itself.
func (a *App) prepareLocalUserFilter(w http.ResponseWriter, r *http.Request, values url.Values) (userStateFilter, bool) {
	f := a.localUserStateFilter(w, r, values)
	if a.WatchStore == nil || !isRegularProxyUser(r) || !f.active() {
		return f, false
	}
	f.stripFrom(values)
	// What comes back is a candidate set, not the answer.
	deleteQueryKeysInsensitive(values, "StartIndex", "Limit")
	values.Set("StartIndex", "0")
	values.Set("Limit", strconv.Itoa(localFilterScanLimit))
	ensureSortFields(values)
	prepareNativeItemSort(values)
	return f, true
}

// localUserStateIntersect is the variant for endpoints whose candidate set is fixed
// by the request itself (GET /Items?Ids=...). The filters are still stripped so the
// shared account cannot hide the items. Fetch every bounded requested ID before
// applying local predicates and the original client page.
func (a *App) localUserStateIntersect(w http.ResponseWriter, r *http.Request, values url.Values) (userStateFilter, bool) {
	f := a.localUserStateFilter(w, r, values)
	if a.WatchStore == nil || !isRegularProxyUser(r) || !f.active() {
		return f, false
	}
	f.stripFrom(values)
	deleteQueryKeysInsensitive(values, "StartIndex", "Limit")
	values.Set("StartIndex", "0")
	values.Set("Limit", strconv.Itoa(maxBatchIDCount))
	ensureSortFields(values)
	prepareNativeItemSort(values)
	return f, true
}

func deleteQueryKeysInsensitive(values url.Values, targets ...string) {
	for key := range values {
		for _, target := range targets {
			if strings.EqualFold(key, target) {
				values.Del(key)
				break
			}
		}
	}
}

// isRegularProxyUser reports whether the request carries a non-admin proxy user,
// the only callers with a local record of their own.
func isRegularProxyUser(r *http.Request) bool {
	reqCtx := requestContextFrom(r.Context())
	return reqCtx != nil && reqCtx.ProxyUser != nil && reqCtx.ProxyUser.Role != "admin"
}

// hintUnlocalizedFilter tells the operator that a filter still follows the shared
// upstream account. The response is the only channel a client can see, so the hint
// is a header plus a throttled log line for the panel.
func (a *App) hintUnlocalizedFilter(w http.ResponseWriter, values []string) {
	if len(values) == 0 {
		return
	}
	joined := strings.Join(values, ",")
	if w != nil {
		w.Header().Set(filterNoticeHeader, joined+" is not isolated per user")
	}
	if a.Logger == nil || !a.noticeThrottle.allow(joined) {
		return
	}
	a.Logger.Warnf("Filters=%s is not computed per user: it still follows the shared upstream account", joined)
}

// noticeThrottle keeps one paging session from flooding the log with the same hint.
// Each App owns one, so tests and restarts start clean.
type noticeThrottle struct {
	mu     sync.Mutex
	lastAt map[string]time.Time
}

func (t *noticeThrottle) allow(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.lastAt == nil {
		t.lastAt = map[string]time.Time{}
	}
	now := time.Now()
	if last, ok := t.lastAt[key]; ok && now.Sub(last) < noticeInterval {
		return false
	}
	t.lastAt[key] = now
	return true
}

// localUserStateRows returns the local records satisfying every locally-computed
// predicate, keyed by virtual item ID.
func (a *App) localUserStateRows(proxyUserID string, f userStateFilter) map[string]WatchProgress {
	var rows []WatchProgress
	var err error
	// Start from the narrowest set the store can produce, then apply the rest in
	// memory — every row carries all three fields.
	switch {
	case f.favorite:
		rows, err = a.WatchStore.GetFavoriteItems(proxyUserID)
	case f.resumable:
		rows, err = a.WatchStore.GetResumableItems(proxyUserID)
	default:
		rows, err = a.WatchStore.GetPlayedItems(proxyUserID)
	}
	if err != nil {
		if a.Logger != nil {
			a.Logger.Warnf("local user-state filter read failed: %s", redactURLInError(err))
		}
		return nil
	}
	matched := make(map[string]WatchProgress, len(rows))
	for _, row := range rows {
		if !satisfiesUserState(row, f) {
			continue
		}
		matched[row.VirtualItemID] = row
	}
	return matched
}

func (a *App) localVisibleUserStateRows(reqCtx *RequestContext, f userStateFilter) ([]WatchProgress, error) {
	var rows []WatchProgress
	err := a.withVisibleWatchScope(reqCtx, true, func(scope mediaAccessScope) error {
		var readErr error
		switch {
		case f.favorite:
			rows, readErr = a.WatchStore.GetVisibleFavoriteItems(scope)
		case f.resumable:
			rows, readErr = a.WatchStore.GetVisibleResumableItems(scope)
		default:
			rows, readErr = a.WatchStore.GetVisiblePlayedItems(scope)
		}
		return readErr
	})
	if err != nil {
		a.logVisibleWatchReadError(err)
		return nil, err
	}
	matched := make([]WatchProgress, 0, len(rows))
	for _, row := range rows {
		if !satisfiesUserState(row, f) || (f.unplayed && row.Played) {
			continue
		}
		matched = append(matched, row)
	}
	return matched, nil
}

const maxBatchIDsQueryBytes = 4096

func chunkBatchIDs(ids []string, maxCount, maxEncodedBytes int) [][]string {
	var chunks [][]string
	for len(ids) > 0 {
		chunk, rest := nextBatchIDChunk(ids, maxCount, maxEncodedBytes)
		chunks = append(chunks, append([]string(nil), chunk...))
		ids = rest
	}
	return chunks
}

func nextBatchIDChunk(ids []string, maxCount, maxEncodedBytes int) (chunk, rest []string) {
	if maxCount <= 0 {
		maxCount = maxBatchIDCount
	}
	count := min(maxCount, len(ids))
	encodedBytes := 0
	for i, id := range ids[:count] {
		encodedLen := len(url.QueryEscape(id))
		if i > 0 {
			encodedLen += 3 // URL-encoded comma (%2C) separating IDs.
			if maxEncodedBytes > 0 && encodedBytes+encodedLen > maxEncodedBytes {
				return ids[:i], ids[i:]
			}
		}
		encodedBytes += encodedLen
	}
	return ids[:count], ids[count:]
}

func effectiveBatchChunkLimit(client *UpstreamClient) int {
	if capLimit, _ := client.queryLimitCapability(); capLimit > 0 {
		return min(maxBatchIDCount, capLimit)
	}
	return maxBatchIDCount
}

func missingChunkIDsAfterLimitDrop(chunk []string, rawItems []map[string]any, client *UpstreamClient, idStore *IDStore) []string {
	capLimit, _ := client.queryLimitCapability()
	if capLimit <= 0 || len(chunk) <= capLimit || len(rawItems) < capLimit {
		return nil
	}
	returned := make(map[string]bool, len(rawItems))
	for _, item := range rawItems {
		if id := mergeWireItemID(item); id != "" {
			returned[id] = true
		}
	}
	returned = expandSameServerAliasIDs(returned, client.ID, idStore)
	var missing []string
	for _, id := range chunk {
		if !returned[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 || len(missing) == len(chunk) {
		return nil
	}
	return missing
}

func prependStrings(head, tail []string) []string {
	combined := make([]string, 0, len(head)+len(tail))
	combined = append(combined, head...)
	return append(combined, tail...)
}

func ensureExactLookupFilterFields(query, clientQuery url.Values) {
	var extra []string
	if strings.TrimSpace(firstQueryValue(clientQuery, "SearchTerm", "searchTerm", "searchterm")) != "" {
		extra = append(extra, "OriginalTitle", "SeriesName")
	}
	if len(splitGenresQuery(clientQuery)) > 0 {
		extra = append(extra, "Genres")
	}
	if _, hasYears := parseYearsQuery(clientQuery); hasYears {
		extra = append(extra, "ProductionYear")
	}
	if len(extra) > 0 {
		ensureItemFields(query, extra)
	}
}

func splitGenresQuery(values url.Values) []string {
	key := queryKey(values, "Genres")
	if key == "" {
		return nil
	}
	var out []string
	for _, raw := range values[key] {
		for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '|' }) {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

func parseYearsQuery(values url.Values) (map[int]bool, bool) {
	key := queryKey(values, "Years")
	if key == "" {
		return nil, false
	}
	years := make(map[int]bool)
	hasAny := false
	for _, raw := range values[key] {
		for _, part := range strings.Split(raw, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			hasAny = true
			if y, err := strconv.Atoi(trimmed); err == nil {
				years[y] = true
			}
		}
	}
	if !hasAny {
		return nil, false
	}
	return years, true
}

func itemHasAnyGenre(item map[string]any, wanted []string) bool {
	switch raw := item["Genres"].(type) {
	case []string:
		for _, g := range raw {
			if containsFilter(wanted, g) {
				return true
			}
		}
	case []any:
		for _, entry := range raw {
			if g, ok := entry.(string); ok && containsFilter(wanted, g) {
				return true
			}
		}
	}
	return false
}

func filterItemsByExactQueryPredicates(items []map[string]any, clientQuery url.Values) []map[string]any {
	includeTypes := splitQueryList(clientQuery.Get(queryKey(clientQuery, "IncludeItemTypes")))
	excludeTypes := splitQueryList(clientQuery.Get(queryKey(clientQuery, "ExcludeItemTypes")))
	mediaTypes := queryMediaTypes(clientQuery)
	searchTerm := strings.ToLower(strings.TrimSpace(firstQueryValue(clientQuery, "SearchTerm", "searchTerm", "searchterm")))
	genres := splitGenresQuery(clientQuery)
	years, hasYears := parseYearsQuery(clientQuery)
	if len(includeTypes) == 0 && len(excludeTypes) == 0 && len(mediaTypes) == 0 && searchTerm == "" && len(genres) == 0 && !hasYears {
		return items
	}
	kept := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if len(includeTypes) > 0 && !containsFilter(includeTypes, itemText(item, "Type")) {
			continue
		}
		if len(excludeTypes) > 0 && containsFilter(excludeTypes, itemText(item, "Type")) {
			continue
		}
		if len(mediaTypes) > 0 && !itemMatchesMediaTypes(item, mediaTypes) {
			continue
		}
		if searchTerm != "" {
			matched := false
			for _, field := range []string{"Name", "OriginalTitle", "SortName", "SeriesName"} {
				if strings.Contains(strings.ToLower(itemText(item, field)), searchTerm) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		if len(genres) > 0 && !itemHasAnyGenre(item, genres) {
			continue
		}
		if hasYears {
			year, ok := numericInt(item["ProductionYear"])
			if !ok || !years[year] {
				continue
			}
		}
		kept = append(kept, item)
	}
	return kept
}

func (a *App) filterParentScopedRawItems(
	ctx context.Context,
	reqCtx *RequestContext,
	parent *routeResolution,
	rawItems []map[string]any,
	recursive bool,
	ancestorCache map[string]bool,
) (kept []map[string]any, needFallback bool, canceled bool) {
	if len(rawItems) == 0 {
		return rawItems, false, false
	}
	toCheck := make([]string, 0)
	queued := make(map[string]struct{})
	for _, item := range rawItems {
		rawParent, _ := item["ParentId"].(string)
		if rawParent == parent.OriginalID {
			continue
		}
		if !recursive {
			continue
		}
		origID := mergeWireItemID(item)
		if origID == "" {
			continue
		}
		if _, checked := ancestorCache[origID]; checked {
			continue
		}
		if _, dup := queued[origID]; dup {
			continue
		}
		queued[origID] = struct{}{}
		toCheck = append(toCheck, origID)
	}

	if len(toCheck) > 0 {
		timeout := time.Duration(a.ConfigStore.Snapshot().Timeouts.Global) * time.Millisecond
		if timeout <= 0 {
			timeout = 15 * time.Second
		}
		ancCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		var ancMu sync.Mutex
		var fallback atomic.Bool
		var wasCanceled atomic.Bool
		jobs := make(chan string, len(toCheck))
		for _, id := range toCheck {
			jobs <- id
		}
		close(jobs)

		workers := min(len(toCheck), 4)
		var wg sync.WaitGroup
		uid := parent.Client.clientUserID()
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for origID := range jobs {
					if ancCtx.Err() != nil {
						return
					}
					if !a.isServerAllowed(reqCtx, parent.ServerID) {
						wasCanceled.Store(true)
						cancel()
						return
					}
					ancQuery := url.Values{}
					if uid != "" {
						ancQuery.Set("UserId", uid)
					}
					ancPayload, err := parent.Client.RequestJSON(ancCtx, reqCtx, a.Identity, http.MethodGet, "/Items/"+url.PathEscape(origID)+"/Ancestors", ancQuery, nil)
					if err != nil {
						if ctx.Err() != nil {
							wasCanceled.Store(true)
						} else {
							fallback.Store(true)
						}
						cancel()
						return
					}
					ancList, ok := ancPayload.([]any)
					if !ok {
						fallback.Store(true)
						cancel()
						return
					}
					isMember := false
					for _, entry := range ancList {
						if m, ok := entry.(map[string]any); ok && mergeWireItemID(m) == parent.OriginalID {
							isMember = true
							break
						}
					}
					ancMu.Lock()
					ancestorCache[origID] = isMember
					ancMu.Unlock()
				}
			}()
		}
		wg.Wait()

		if wasCanceled.Load() || ctx.Err() != nil {
			return nil, false, true
		}
		if fallback.Load() {
			return nil, true, false
		}
	}

	kept = make([]map[string]any, 0, len(rawItems))
	for _, item := range rawItems {
		rawParent, _ := item["ParentId"].(string)
		if rawParent == parent.OriginalID {
			kept = append(kept, item)
			continue
		}
		if !recursive {
			continue
		}
		origID := mergeWireItemID(item)
		if origID != "" && ancestorCache[origID] {
			kept = append(kept, item)
		}
	}
	return kept, false, false
}

func (a *App) fetchContainerFallbackItems(ctx context.Context, reqCtx *RequestContext, parent *routeResolution, baseQuery url.Values, rawQuery url.Values, wanted map[string]bool) ([]map[string]any, bool, error) {
	items, fullSources, _, _, err := a.fetchContainerFallbackItemsWithStatus(ctx, reqCtx, parent, baseQuery, rawQuery, wanted)
	return items, fullSources, err
}

func (a *App) fetchContainerFallbackItemsWithStatus(ctx context.Context, reqCtx *RequestContext, parent *routeResolution, baseQuery url.Values, rawQuery url.Values, wanted map[string]bool) ([]map[string]any, bool, bool, bool, error) {
	scanQuery := cloneValues(baseQuery)
	deleteQueryKeysInsensitive(scanQuery, "StartIndex", "Limit", "Ids", "ItemIds")
	removePathScopedItemsUserQuery(scanQuery)
	fullSources := requestMergeFields(scanQuery)
	ensureSortFields(scanQuery)
	prepareNativeItemSort(scanQuery)
	ensureExactLookupFilterFields(scanQuery, rawQuery)

	pageLimit := localFilterScanLimit
	if capLimit, _ := parent.Client.queryLimitCapability(); capLimit > 0 && capLimit < pageLimit {
		pageLimit = capLimit
	}
	startIndex := 0
	seenRawIDs := make(map[string]struct{})
	matched := make([]map[string]any, 0, len(wanted))
	matchedIDs := make(map[string]struct{}, len(wanted))
	exact200 := true
	gotPage := false

	for {
		if ctx.Err() != nil {
			return nil, fullSources, false, false, ctx.Err()
		}
		pageQuery := withQueryPaging(scanQuery, startIndex, pageLimit)
		payload, status, effectiveLimit, err := a.requestUpstreamJSONWithLimitFallback(ctx, reqCtx, parent.Client, http.MethodGet, "/Users/"+parent.Client.clientUserID()+"/Items", pageQuery, nil)
		if err != nil {
			return nil, fullSources, false, !gotPage && isStaleUpstreamItemStatus(err), err
		}
		if effectiveLimit > 0 && effectiveLimit < pageLimit {
			pageLimit = effectiveLimit
		}
		gotPage = true
		if status != http.StatusOK || !validReplacementItemsCollection(payload) {
			exact200 = false
		}
		a.watchLifecycleMu.RLock()
		scope := a.mediaAccessScopeLocked(reqCtx)
		_, allowed := scope.allowed[parent.ServerID]
		a.watchLifecycleMu.RUnlock()
		if !allowed {
			return nil, fullSources, false, false, errMediaAccessDenied
		}

		pageItems := asItems(payload)
		if len(pageItems) == 0 {
			break
		}
		newOnPage := 0
		for _, item := range pageItems {
			id := mergeWireItemID(item)
			if id != "" {
				if _, dup := seenRawIDs[id]; dup {
					continue
				}
				seenRawIDs[id] = struct{}{}
				newOnPage++
			}
			if wanted == nil {
				matched = append(matched, item)
			} else if id != "" && wanted[id] {
				matched = append(matched, item)
				matchedIDs[id] = struct{}{}
			}
		}
		if wanted != nil && len(matchedIDs) >= len(wanted) {
			break
		}
		if newOnPage == 0 {
			break
		}
		startIndex += len(pageItems)
		total := 0
		if m, ok := payload.(map[string]any); ok {
			if n, ok := numericInt64(m["TotalRecordCount"]); ok && n > 0 {
				total = int(n)
			}
		}
		if total > 0 && startIndex >= total {
			break
		}
	}
	return matched, fullSources, exact200 && gotPage, false, nil
}

func (a *App) fallbackContainerLocalUserFilter(w http.ResponseWriter, r *http.Request, reqCtx *RequestContext, filter userStateFilter, baseQuery url.Values, parent *routeResolution, budget *batchItemBudget, wanted map[string]bool) {
	rawItems, fullSources, err := a.fetchContainerFallbackItems(r.Context(), reqCtx, parent, baseQuery, r.URL.Query(), wanted)
	if err != nil {
		if errors.Is(err, errMediaAccessDenied) {
			a.requireServerAccess(w, r, parent)
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream items request failed"})
		return
	}
	if !a.requireServerAccess(w, r, parent) {
		return
	}
	if hidden := a.hiddenLibrariesFor(reqCtx); len(hidden) > 0 {
		filteredResults := []upstreamItemsResult{{ServerID: parent.ServerID, Items: rawItems}}
		dropHiddenLibraryViews(filteredResults, hidden)
		rawItems = filteredResults[0].Items
	}
	rawItems = filterItemsByExactQueryPredicates(rawItems, r.URL.Query())
	items := a.rewriteMergeResponseItems(r, rawItems, parent.ServerID, fullSources, budget)
	kept, recency := a.filterItemsByLocalUserState(r, items, filter)
	localItemSort(kept, r.URL.Query(), recency)
	a.writePagedUserItems(w, r, kept)
}

func (a *App) serveExactLocalUserFilter(w http.ResponseWriter, r *http.Request, reqCtx *RequestContext, filter userStateFilter, baseQuery url.Values, parent *routeResolution, parentVirtualID string) {
	rows, err := a.localVisibleUserStateRows(reqCtx, filter)
	if err != nil || len(rows) == 0 {
		a.writePagedUserItems(w, r, nil)
		return
	}

	query := cloneValues(baseQuery)
	deleteQueryKeysInsensitive(query, "StartIndex", "Limit", "Ids", "ItemIds")
	removePathScopedItemsUserQuery(query)
	query.Set("StartIndex", "0")
	query.Set("Limit", strconv.Itoa(maxBatchIDCount))
	mergeFullSources := requestMergeFields(query)
	ensureSortFields(query)
	prepareNativeItemSort(query)
	if parent != nil {
		ensureItemFields(query, []string{"ParentId"})
	}
	ensureExactLookupFilterFields(query, r.URL.Query())

	if parent != nil {
		parentInstances := a.collectAllowedInstances(reqCtx, parent)
		recursive := strings.EqualFold(strings.TrimSpace(firstQueryValue(r.URL.Query(), "Recursive", "recursive")), "true")
		hidden := a.hiddenLibrariesFor(reqCtx)
		usedBudget := 0
		staleParentByServer := map[string][]string{}
		var winningParent *routeResolution
		var winningAllItems []map[string]any
		winningExact200 := false
		winningUsedDetailFallback := false
		winningContainerFallback := false
		winningContainerExact200 := false
		attempted := false
		hadError := false

		for idx, inst := range parentInstances {
			if !a.isServerAllowed(reqCtx, inst.ServerID) || inst.Client == nil || !inst.Client.IsOnline() {
				continue
			}
			a.watchLifecycleMu.RLock()
			scope := a.mediaAccessScopeLocked(reqCtx)
			var originalIDs []string
			wantedOrig := make(map[string]bool)
			for _, row := range rows {
				resolved := a.IDStore.ResolveVirtualID(row.VirtualItemID)
				for _, itemInst := range authorizedMediaInstances(scope, resolved) {
					if itemInst.ServerID != inst.ServerID || itemInst.OriginalID == "" {
						continue
					}
					if !wantedOrig[itemInst.OriginalID] {
						wantedOrig[itemInst.OriginalID] = true
						originalIDs = append(originalIDs, itemInst.OriginalID)
					}
				}
			}
			a.watchLifecycleMu.RUnlock()
			if len(originalIDs) == 0 {
				continue
			}

			attempted = true
			instQuery := cloneValues(query)
			instQuery.Set("ParentId", inst.OriginalID)
			attemptParent := &routeResolution{OriginalID: inst.OriginalID, ServerID: inst.ServerID, Client: inst.Client}
			ancestorCache := make(map[string]bool)
			allItems := make([]map[string]any, 0, len(originalIDs))
			seenIDs := make(map[string]struct{}, len(originalIDs))
			attemptBudget := &batchItemBudget{requests: usedBudget}
			attemptOK := true
			attemptAllExact200 := true
			attemptUsedDetailFallback := false
			attemptContainerFallback := false
			attemptContainerExact200 := false

			for remaining := originalIDs; len(remaining) > 0; {
				chunk, rest := nextBatchIDChunk(remaining, effectiveBatchChunkLimit(inst.Client), maxBatchIDsQueryBytes)
				remaining = rest
				chunkQuery := cloneValues(instQuery)
				chunkQuery.Set("Ids", strings.Join(chunk, ","))
				payload, batchFullSources, chunkExact200, chunkDetail, reqErr := a.requestBatchItemsManagedWithStatus(r.Context(), reqCtx, inst.Client, chunkQuery, attemptBudget)
				if reqErr != nil {
					if errors.Is(reqErr, errBatchItemBudgetExhausted) && len(allItems) > 0 {
						if !a.requireServerAccess(w, r, attemptParent) {
							return
						}
						break
					}
					if isStaleUpstreamItemStatus(reqErr) && len(allItems) == 0 {
						staleParentByServer[inst.ServerID] = appendUniqueString(staleParentByServer[inst.ServerID], inst.OriginalID)
						attemptOK = false
						hadError = true
						break
					}
					if r.Context().Err() != nil {
						return
					}
					hadError = true
					attemptOK = false
					usedBudget = max(usedBudget, attemptBudget.used())
					writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream items request failed"})
					return
				}
				if !chunkExact200 {
					attemptAllExact200 = false
				}
				if chunkDetail {
					attemptUsedDetailFallback = true
				}
				if !a.requireServerAccess(w, r, attemptParent) {
					return
				}
				rawItems := asItems(payload)
				if !chunkDetail {
					if missing := missingChunkIDsAfterLimitDrop(chunk, rawItems, inst.Client, a.IDStore); len(missing) > 0 {
						remaining = prependStrings(missing, remaining)
					}
				}
				rawItems, needFallback, canceled := a.filterParentScopedRawItems(r.Context(), reqCtx, attemptParent, rawItems, recursive, ancestorCache)
				if canceled {
					if !a.requireServerAccess(w, r, attemptParent) {
						return
					}
					return
				}
				if needFallback {
					if !a.requireServerAccess(w, r, attemptParent) {
						return
					}
					fbItems, fbFullSources, fbExact200, firstPageFailedStale, scanErr := a.fetchContainerFallbackItemsWithStatus(r.Context(), reqCtx, attemptParent, instQuery, r.URL.Query(), wantedOrig)
					if scanErr != nil {
						if errors.Is(scanErr, errMediaAccessDenied) {
							a.requireServerAccess(w, r, attemptParent)
							return
						}
						if firstPageFailedStale && len(allItems) == 0 {
							staleParentByServer[inst.ServerID] = appendUniqueString(staleParentByServer[inst.ServerID], inst.OriginalID)
							attemptOK = false
							hadError = true
							break
						}
						if r.Context().Err() != nil {
							return
						}
						writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream items request failed"})
						return
					}
					if !a.requireServerAccess(w, r, attemptParent) {
						return
					}
					attemptContainerFallback = true
					attemptContainerExact200 = fbExact200
					rawItems = fbItems
					batchFullSources = fbFullSources
					allItems = allItems[:0]
					seenIDs = make(map[string]struct{}, len(rawItems))
				}
				if len(hidden) > 0 {
					filteredResults := []upstreamItemsResult{{ServerID: attemptParent.ServerID, Items: rawItems}}
					dropHiddenLibraryViews(filteredResults, hidden)
					rawItems = filteredResults[0].Items
				}
				rawItems = filterItemsByExactQueryPredicates(rawItems, r.URL.Query())
				items := a.rewriteMergeResponseItems(r, rawItems, attemptParent.ServerID, mergeFullSources || batchFullSources, attemptBudget)
				for _, item := range items {
					id := itemID(item)
					if id != "" {
						if _, dup := seenIDs[id]; dup {
							continue
						}
						seenIDs[id] = struct{}{}
					}
					allItems = append(allItems, item)
				}
				if attemptContainerFallback {
					break
				}
			}
			usedBudget = max(usedBudget, attemptBudget.used())
			if !attemptOK {
				continue
			}
			hasMoreSameServer := false
			for _, rem := range parentInstances[idx+1:] {
				if rem.ServerID == inst.ServerID {
					hasMoreSameServer = true
					break
				}
			}
			if attemptUsedDetailFallback && !attemptContainerFallback && len(allItems) == 0 && hasMoreSameServer {
				continue
			}
			winningParent = attemptParent
			winningAllItems = allItems
			winningExact200 = attemptAllExact200
			winningUsedDetailFallback = attemptUsedDetailFallback
			winningContainerFallback = attemptContainerFallback
			winningContainerExact200 = attemptContainerExact200
			break
		}

		if winningParent == nil {
			if !attempted || !hadError {
				a.writePagedUserItems(w, r, nil)
				return
			}
			if r.Context().Err() == nil {
				writeJSON(w, http.StatusBadGateway, map[string]any{"message": "Upstream items request failed"})
			}
			return
		}
		if parentVirtualID != "" {
			if staleIDs := staleParentByServer[winningParent.ServerID]; len(staleIDs) > 0 {
				var winningEvidenceOK bool
				if winningContainerFallback {
					winningEvidenceOK = winningContainerExact200
				} else {
					winningEvidenceOK = winningExact200 && !winningUsedDetailFallback
				}
				if winningEvidenceOK {
					allConfirmed := true
					for _, staleID := range staleIDs {
						if !a.confirmStaleUpstreamItemID(r.Context(), reqCtx, winningParent.Client, staleID) {
							allConfirmed = false
							break
						}
					}
					if allConfirmed {
						a.replaceStaleSameServerInstances(reqCtx, parentVirtualID, winningParent.ServerID, staleIDs, winningParent.OriginalID)
					}
				}
			}
		}
		kept, recency := a.filterItemsByLocalUserState(r, winningAllItems, filter)
		localItemSort(kept, r.URL.Query(), recency)
		a.writePagedUserItems(w, r, kept)
		return
	}

	type exactTargetCandidate struct {
		serverID   string
		originalID string
		client     *UpstreamClient
	}
	type exactRowTarget struct {
		candidates []exactTargetCandidate
		nextIdx    int
	}

	a.watchLifecycleMu.RLock()
	scope := a.mediaAccessScopeLocked(reqCtx)
	targets := make([]*exactRowTarget, 0, len(rows))
	for _, row := range rows {
		resolved := a.IDStore.ResolveVirtualID(row.VirtualItemID)
		instances := authorizedMediaInstances(scope, resolved)
		var candidates []exactTargetCandidate
		for _, inst := range instances {
			if a.Upstream == nil {
				break
			}
			client := a.Upstream.ClientByID(inst.ServerID)
			if client == nil || !client.IsOnline() {
				continue
			}
			candidates = append(candidates, exactTargetCandidate{
				serverID:   inst.ServerID,
				originalID: inst.OriginalID,
				client:     client,
			})
		}
		if len(candidates) > 0 {
			targets = append(targets, &exactRowTarget{candidates: candidates})
		}
	}
	a.watchLifecycleMu.RUnlock()

	if len(targets) == 0 {
		a.writePagedUserItems(w, r, nil)
		return
	}

	cfg := a.ConfigStore.Snapshot()
	globalTimeout := time.Duration(cfg.Timeouts.Global) * time.Millisecond
	if globalTimeout <= 0 {
		globalTimeout = 15 * time.Second
	}

	type serverIDGroup struct {
		client            *UpstreamClient
		originalIDs       []string
		seen              map[string]struct{}
		targetsByOriginal map[string][]*exactRowTarget
	}

	var collected []upstreamItemsResult
	budgetsByServer := make(map[string]*batchItemBudget)
	remaining := targets
	for len(remaining) > 0 {
		groups := make(map[string]*serverIDGroup)
		var groupOrder []string
		for _, target := range remaining {
			if target.nextIdx >= len(target.candidates) {
				continue
			}
			cand := target.candidates[target.nextIdx]
			target.nextIdx++
			g, ok := groups[cand.serverID]
			if !ok {
				g = &serverIDGroup{
					client:            cand.client,
					seen:              make(map[string]struct{}),
					targetsByOriginal: make(map[string][]*exactRowTarget),
				}
				groups[cand.serverID] = g
				groupOrder = append(groupOrder, cand.serverID)
			}
			if _, dup := g.seen[cand.originalID]; !dup {
				g.seen[cand.originalID] = struct{}{}
				g.originalIDs = append(g.originalIDs, cand.originalID)
			}
			g.targetsByOriginal[cand.originalID] = append(g.targetsByOriginal[cand.originalID], target)
		}
		if len(groupOrder) == 0 {
			break
		}

		tasks := make([]upstreamTask, 0, len(groupOrder))
		for idx, serverID := range groupOrder {
			g := groups[serverID]
			c := g.client
			serverBudget := budgetsByServer[serverID]
			if serverBudget == nil {
				serverBudget = &batchItemBudget{}
				budgetsByServer[serverID] = serverBudget
			}
			tasks = append(tasks, upstreamTask{
				index: idx,
				fn: func(bgCtx context.Context) upstreamItemsResult {
					serverItems := make([]map[string]any, 0, len(g.originalIDs))
					seenWire := make(map[string]struct{}, len(g.originalIDs))
					allFullSources := len(g.originalIDs) > 0
					for remaining := g.originalIDs; len(remaining) > 0; {
						chunk, rest := nextBatchIDChunk(remaining, effectiveBatchChunkLimit(c), maxBatchIDsQueryBytes)
						remaining = rest
						chunkQuery := cloneValues(query)
						chunkQuery.Set("Ids", strings.Join(chunk, ","))
						payload, chunkFullSources, _, chunkDetail, reqErr := a.requestBatchItemsManagedWithStatus(bgCtx, reqCtx, c, chunkQuery, serverBudget)
						if reqErr != nil {
							if errors.Is(reqErr, errBatchItemBudgetExhausted) && len(serverItems) > 0 {
								break
							}
							return upstreamItemsResult{Err: reqErr}
						}
						allFullSources = allFullSources && (mergeFullSources || chunkFullSources)
						rawItems := asItems(payload)
						if !chunkDetail {
							if missing := missingChunkIDsAfterLimitDrop(chunk, rawItems, c, a.IDStore); len(missing) > 0 {
								remaining = prependStrings(missing, remaining)
							}
						}
						for _, item := range rawItems {
							wireID := mergeWireItemID(item)
							if wireID != "" {
								if _, dup := seenWire[wireID]; dup {
									continue
								}
								seenWire[wireID] = struct{}{}
							}
							serverItems = append(serverItems, item)
						}
					}
					return upstreamItemsResult{
						ServerID:     c.ID,
						Items:        serverItems,
						FullSources:  allFullSources,
						RequestScope: reqCtx,
						BatchBudget:  serverBudget,
					}
				},
			})
		}

		roundCollected := a.aggregateUpstreams(r.Context(), aggregationConfig{
			globalTimeout:      globalTimeout,
			cancelOnParentDone: true,
		}, tasks)
		if r.Context().Err() != nil {
			return
		}

		clientQuery := r.URL.Query()
		returnedByServer := make(map[string]map[string]struct{}, len(roundCollected))
		for _, res := range roundCollected {
			matched := filterItemsByExactQueryPredicates(res.Items, clientQuery)
			res.Items = matched
			collected = append(collected, res)
			set := make(map[string]struct{}, len(matched))
			for _, item := range matched {
				if wireID := mergeWireItemID(item); wireID != "" {
					set[wireID] = struct{}{}
				}
			}
			returnedByServer[res.ServerID] = set
		}

		var nextRemaining []*exactRowTarget
		for _, serverID := range groupOrder {
			g := groups[serverID]
			returned := returnedByServer[serverID]
			for origID, assigned := range g.targetsByOriginal {
				if returned != nil {
					if _, found := returned[origID]; found {
						continue
					}
				}
				for _, target := range assigned {
					if target.nextIdx < len(target.candidates) {
						nextRemaining = append(nextRemaining, target)
					}
				}
			}
		}
		remaining = nextRemaining
	}

	if len(collected) == 0 {
		if r.Context().Err() == nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"message": "All available upstream media requests failed"})
		}
		return
	}
	collected = a.hydrateMergeResults(r, collected)
	if hidden := a.hiddenLibrariesFor(reqCtx); len(hidden) > 0 {
		dropHiddenLibraryViews(collected, hidden)
	}
	merged := a.mergedItemsPayload(collected, a.clientFacingUserIDFor(r), reqCtx)
	items := filterItemsByExactQueryPredicates(asItems(merged), r.URL.Query())
	kept, recency := a.filterItemsByLocalUserState(r, items, filter)
	localItemSort(kept, r.URL.Query(), recency)
	a.writePagedUserItems(w, r, kept)
}

func satisfiesUserState(p WatchProgress, f userStateFilter) bool {
	if f.favorite && !p.IsFavorite {
		return false
	}
	if f.played && !p.Played {
		return false
	}
	if f.resumable && (p.PositionTicks <= 0 || p.HiddenFromResume) {
		return false
	}
	return true
}

// filterItemsByLocalUserState evaluates user-state predicates against the exact
// candidate set. This also makes IsUnplayed local: an item with no local row is
// naturally unwatched instead of inheriting the shared upstream account's state.
func (a *App) filterItemsByLocalUserState(r *http.Request, items []map[string]any, f userStateFilter) ([]map[string]any, map[string]int64) {
	reqCtx := requestContextFrom(r.Context())
	if reqCtx == nil || reqCtx.ProxyUser == nil || a.WatchStore == nil {
		return items, nil
	}
	if len(items) >= localFilterScanLimit && a.Logger != nil {
		a.Logger.Warnf("local user-state filter scanned %d upstream items (limit %d): the result may be truncated",
			len(items), localFilterScanLimit)
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if id := itemID(item); id != "" {
			ids = append(ids, id)
		}
	}
	rows, err := a.visibleWatchProgressBatch(r, ids)
	if err != nil {
		a.logVisibleWatchReadError(err)
		return []map[string]any{}, nil
	}
	visible := a.authorizedMediaVisibilityBatch(reqCtx, ids)
	kept := make([]map[string]any, 0, len(items))
	recency := make(map[string]int64, len(items))
	for _, item := range items {
		id := itemID(item)
		if !visible[id] {
			continue
		}
		row, exists := rows[id]
		if !satisfiesCandidateUserState(row, exists, f) {
			continue
		}
		if exists {
			stamp := row.UpdatedAt
			if stamp <= 0 {
				stamp = row.LastPlayed
			}
			recency[id] = stamp
		}
		kept = append(kept, item)
	}
	return kept, recency
}

func satisfiesCandidateUserState(p WatchProgress, exists bool, f userStateFilter) bool {
	if f.favorite && (!exists || !p.IsFavorite) {
		return false
	}
	if f.played && (!exists || !p.Played) {
		return false
	}
	if f.resumable && (!exists || p.PositionTicks <= 0 || p.HiddenFromResume) {
		return false
	}
	if f.unplayed && exists && p.Played {
		return false
	}
	return true
}

// localItemSort re-orders a locally filtered page. The metadata batch that feeds it
// comes back in no meaningful order, so the client's SortBy has to be applied here.
// Only a few keys exist in the local records; any other key degrades to the user's
// own last-played order, which is also the tiebreaker for the keys that are known.
func localItemSort(items []map[string]any, query url.Values, recency map[string]int64) {
	order := strings.TrimSpace(query.Get(queryKey(query, "SortOrder")))
	// Absent SortOrder means most-recently-touched first, the only sensible default
	// for a list the user asked to see by their own state.
	ascending := strings.EqualFold(order, "Ascending")
	sortItemsByRecency(items, recency, ascending)

	sortItemMetadata(items, query, hasNativeItemSort(query))
}

func sortItemMetadata(items []map[string]any, query url.Values, multiple bool) {
	keys := splitQueryList(query.Get(queryKey(query, "SortBy")))
	orders := splitQueryList(query.Get(queryKey(query, "SortOrder")))
	if !multiple && len(keys) > 1 {
		keys = keys[:1]
	}
	var comparators []func(map[string]any, map[string]any) bool
	for i, key := range keys {
		order := ""
		if len(orders) > 0 {
			order = orders[0]
		}
		if i < len(orders) {
			order = orders[i]
		}
		if less, supported := localItemLess(key, strings.EqualFold(order, "Descending")); supported {
			comparators = append(comparators, less)
		}
	}
	if len(comparators) == 0 {
		return
	}
	sort.SliceStable(items, func(i, j int) bool {
		for _, less := range comparators {
			if less(items[i], items[j]) {
				return true
			}
			if less(items[j], items[i]) {
				return false
			}
		}
		return false
	})
}

func sortItemsByRecency(items []map[string]any, recency map[string]int64, ascending bool) {
	sort.SliceStable(items, func(x, y int) bool {
		left := recency[itemID(items[x])]
		right := recency[itemID(items[y])]
		if left == right {
			return false
		}
		if ascending {
			return left < right
		}
		return left > right
	})
}

// localItemLess returns a comparator for a SortBy key, or false when the key is one
// the local records cannot sort by.
func localItemLess(key string, descending bool) (func(a, b map[string]any) bool, bool) {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "sortname":
		return textLess(itemSortName, descending), true
	case "name":
		return textLess(func(m map[string]any) string { return itemText(m, "Name") }, descending), true
	case "datecreated":
		return textLess(func(m map[string]any) string { return itemText(m, "DateCreated") }, descending), true
	case "productionyear":
		return numberLess(func(m map[string]any) float64 { return itemNumber(m, "ProductionYear") }, descending), true
	case "communityrating":
		return numberLess(func(m map[string]any) float64 { return itemNumber(m, "CommunityRating") }, descending), true
	case "datelastcontentadded", "datelastmediaadded", "premieredate":
		field := nativeItemSortField(key)
		return optionalItemLess(func(item map[string]any) (time.Time, bool) {
			return itemSortDate(item, field)
		}, time.Time.Compare, descending), true
	case "runtimeticks", "runtime":
		return optionalItemLess(func(item map[string]any) (int64, bool) {
			n, valid := numericInt64(item["RunTimeTicks"])
			return n, valid && n > 0
		}, cmp.Compare[int64], descending), true
	case "criticrating":
		return optionalItemLess(func(item map[string]any) (float64, bool) {
			return itemOptionalNumber(item["CriticRating"])
		}, cmp.Compare[float64], descending), true
	default:
		return nil, false
	}
}

func optionalItemLess[T any](value func(map[string]any) (T, bool), compare func(T, T) int, descending bool) func(map[string]any, map[string]any) bool {
	return func(a, b map[string]any) bool {
		left, leftOK := value(a)
		right, rightOK := value(b)
		if !leftOK || !rightOK {
			return leftOK && !rightOK
		}
		diff := compare(left, right)
		if descending {
			return diff > 0
		}
		return diff < 0
	}
}

func itemSortDate(item map[string]any, field string) (time.Time, bool) {
	stamp, ok := parseItemSortDate(itemText(item, field))
	if !ok && (field == "DateLastContentAdded" || field == "DateLastMediaAdded") {
		return parseItemSortDate(itemText(item, "DateCreated"))
	}
	return stamp, ok
}

func parseItemSortDate(raw string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", time.DateOnly} {
		if stamp, err := time.Parse(layout, raw); err == nil && !stamp.IsZero() {
			return stamp, true
		}
	}
	return time.Time{}, false
}

func nativeItemSortField(key string) string {
	switch strings.ToLower(key) {
	case "datelastcontentadded":
		return "DateLastContentAdded"
	case "datelastmediaadded":
		return "DateLastMediaAdded"
	case "premieredate":
		return "PremiereDate"
	case "runtimeticks", "runtime":
		return "RunTimeTicks"
	case "criticrating":
		return "CriticRating"
	}
	return ""
}

func hasNativeItemSort(query url.Values) bool {
	for _, key := range splitQueryList(query.Get(queryKey(query, "SortBy"))) {
		if nativeItemSortField(key) != "" {
			return true
		}
	}
	return false
}

// Use portable upstream selectors for the bounded candidate query. The final
// order still uses the client's original keys and the returned item metadata.
func prepareNativeItemSort(query url.Values) {
	if !hasNativeItemSort(query) {
		return
	}
	key := queryKey(query, "SortBy")
	keys := splitQueryList(query.Get(key))
	var fields []string
	for i, sortKey := range keys {
		switch nativeItemSortField(sortKey) {
		case "DateLastContentAdded", "DateLastMediaAdded":
			fields = append(fields, "DateCreated")
			keys[i] = "DateCreated"
		case "RunTimeTicks":
			keys[i] = "Runtime"
		}
		if strings.EqualFold(sortKey, "SortName") {
			fields = append(fields, "SortName")
		}
	}
	query.Set(key, strings.Join(keys, ","))
	ensureItemFields(query, fields)
}

// textLess compares by byte order, which for the ASCII sort names Emby stores is the
// same order the upstream would produce. Items whose field is missing group together
// in their previous (recency) order.
func textLess(value func(map[string]any) string, descending bool) func(a, b map[string]any) bool {
	return func(a, b map[string]any) bool {
		left, right := value(a), value(b)
		if left == right {
			return false
		}
		if descending {
			return left > right
		}
		return left < right
	}
}

func numberLess(value func(map[string]any) float64, descending bool) func(a, b map[string]any) bool {
	return func(a, b map[string]any) bool {
		left, right := value(a), value(b)
		if left == right {
			return false
		}
		if descending {
			return left > right
		}
		return left < right
	}
}

// ensureSortFields asks the upstream for the fields the local sort reads, on top of
// whatever the client already requested.
func ensureSortFields(values url.Values) {
	ensureItemFields(values, localSortFields)
}

func ensureItemFields(values url.Values, fields []string) {
	if len(fields) == 0 {
		return
	}
	key := queryKey(values, "Fields")
	if key == "" {
		key = "Fields"
	}
	existing := splitQueryList(values.Get(key))
	seen := make(map[string]bool, len(existing))
	for _, field := range existing {
		seen[strings.ToLower(field)] = true
	}
	for _, field := range fields {
		if !seen[strings.ToLower(field)] {
			existing = append(existing, field)
			seen[strings.ToLower(field)] = true
		}
	}
	values.Set(key, strings.Join(existing, ","))
}

// queryKey returns the spelling a parameter actually uses, or "" when absent.
func queryKey(values url.Values, name string) string {
	for key := range values {
		if strings.EqualFold(key, name) {
			return key
		}
	}
	return ""
}

func splitQueryList(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func itemID(m map[string]any) string {
	id, _ := m["Id"].(string)
	return id
}

func itemText(m map[string]any, key string) string {
	value, _ := m[key].(string)
	return value
}

// itemSortName falls back to Name for the items the upstream returned without the
// SortName field.
func itemSortName(m map[string]any) string {
	if name := itemText(m, "SortName"); name != "" {
		return name
	}
	return itemText(m, "Name")
}

func itemNumber(m map[string]any, key string) float64 {
	n, _ := itemOptionalNumber(m[key])
	return n
}

func itemOptionalNumber(value any) (float64, bool) {
	var n float64
	var err error
	switch typed := value.(type) {
	case float64:
		n = typed
	case float32:
		n = float64(typed)
	case int:
		n = float64(typed)
	case int64:
		n = float64(typed)
	case json.Number:
		n, err = typed.Float64()
	case string:
		n, err = strconv.ParseFloat(typed, 64)
	default:
		return 0, false
	}
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	return n, true
}
