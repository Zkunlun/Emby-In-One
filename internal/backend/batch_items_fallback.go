package backend

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// A long ID list may use the two batch endpoints, but it must not turn into
// thousands of detail requests if neither endpoint supports batching.
const maxBatchDetailRequests = 64

const maxBatchItemRequests = maxBatchDetailRequests + 2

const maxBatchDetailConcurrency = 4

var errBatchItemBudgetExhausted = errors.New("upstream item lookup budget exhausted or closed")

// One upstream can contribute both item metadata and parent-series proof to
// a single response. Neither lookup gets a fresh allowance after the other.
type batchItemBudget struct {
	mu       sync.Mutex
	requests int
	stopped  bool
}

func (b *batchItemBudget) reserve() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped || b.requests >= maxBatchItemRequests {
		return false
	}
	b.requests++
	return true
}

func (b *batchItemBudget) remaining() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped {
		return 0
	}
	rem := maxBatchItemRequests - b.requests
	if rem < 0 {
		return 0
	}
	return rem
}

func (b *batchItemBudget) stop() {
	b.mu.Lock()
	b.stopped = true
	b.mu.Unlock()
}

func (b *batchItemBudget) used() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.requests
}

func upstreamStatusIs(err error, status int) bool {
	var response *upstreamHTTPStatusError
	return errors.As(err, &response) && response.StatusCode == status
}

func shouldFallbackBatchStatus(err error) bool {
	return upstreamStatusIs(err, http.StatusBadRequest) ||
		upstreamStatusIs(err, http.StatusMethodNotAllowed)
}

func hasBatchItemIDs(query url.Values) bool {
	for name, values := range query {
		if isItemIDsKey(name) {
			for _, value := range values {
				if strings.TrimSpace(value) != "" {
					return true
				}
			}
		}
	}
	return false
}

func isItemIDsKey(key string) bool {
	return strings.EqualFold(key, "Ids") || strings.EqualFold(key, "ItemIds")
}

func extractWantedBatchIDs(query url.Values) map[string]bool {
	wanted := make(map[string]bool)
	for name, values := range query {
		if !isItemIDsKey(name) {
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

func expandSameServerAliasIDs(wanted map[string]bool, serverID string, idStore *IDStore) map[string]bool {
	if len(wanted) == 0 || idStore == nil || serverID == "" {
		return wanted
	}
	var expanded map[string]bool
	add := func(alias string) {
		if alias == "" || wanted[alias] || expanded[alias] {
			return
		}
		if expanded == nil {
			expanded = make(map[string]bool, len(wanted)+2)
			for existing := range wanted {
				expanded[existing] = true
			}
		}
		expanded[alias] = true
	}
	for id := range wanted {
		if _, resolved, ok := idStore.ResolveOriginalIDForServer(id, serverID); ok && resolved != nil {
			if resolved.ServerID == serverID {
				add(resolved.OriginalID)
			}
			for _, other := range resolved.OtherInstances {
				if other.ServerID == serverID {
					add(other.OriginalID)
				}
			}
		}
		for _, gid := range idStore.MergeGroupsForItem(serverID, id) {
			group := idStore.ResolveMergeGroup(gid)
			if group == nil {
				continue
			}
			for _, member := range group.Members {
				if member.Ref.ServerID == serverID {
					add(member.Ref.ItemID)
				}
			}
			for _, legacy := range group.LegacyItems {
				if legacy.ServerID == serverID {
					add(legacy.OriginalID)
				}
			}
		}
	}
	if expanded != nil {
		return expanded
	}
	return wanted
}

// inspectBatchIDsPayload detects upstreams that answer HTTP 200 on /Items or
// /Users/{uid}/Items while ignoring Ids= (for example returning root
// CollectionFolder libraries). Any foreign or identity-less item rejects the
// whole payload so unrelated records are never returned.
func inspectBatchIDsPayload(payload any, wanted map[string]bool) (any, bool) {
	if len(wanted) == 0 {
		return payload, false
	}
	for _, item := range asItems(payload) {
		id := mergeWireItemID(item)
		if id == "" || !wanted[id] {
			return nil, true
		}
	}
	return payload, false
}

func emptyItemsPayload() map[string]any {
	return map[string]any{
		"Items":            []any{},
		"TotalRecordCount": 0,
		"StartIndex":       0,
	}
}

// query carries IDs already translated into this client's namespace. Return
// whether all results are detail DTOs so callers can skip duplicate hydration.
func (a *App) requestBatchItems(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, query url.Values, budget *batchItemBudget) (any, bool, error) {
	payload, fullSources, _, _, err := a.requestBatchItemsModeStatus(ctx, reqCtx, client, query, budget, false)
	return payload, fullSources, err
}

// requestBatchItemsManaged is for EIO-managed callers that enforce ParentId,
// Genres, Years, SearchTerm, Filters, type filters, and sorting locally.
// During detail fallback it ignores unsupported list query parameters and caps
// IDs to the remaining budget instead of failing the entire list.
func (a *App) requestBatchItemsManaged(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, query url.Values, budget *batchItemBudget) (any, bool, error) {
	payload, fullSources, _, _, err := a.requestBatchItemsModeStatus(ctx, reqCtx, client, query, budget, true)
	return payload, fullSources, err
}

func (a *App) requestBatchItemsManagedWithStatus(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, query url.Values, budget *batchItemBudget) (any, bool, bool, bool, error) {
	return a.requestBatchItemsModeStatus(ctx, reqCtx, client, query, budget, true)
}

func (a *App) requestBatchItemsModeStatus(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, query url.Values, budget *batchItemBudget, relaxed bool) (_ any, _ bool, _ bool, _ bool, retErr error) {
	defer func() {
		if retErr != nil {
			budget.stop()
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, false, false, false, err
	}
	if !a.isServerAllowed(reqCtx, client.ID) {
		return nil, false, false, false, errMediaAccessDenied
	}
	fetch := func(callCtx context.Context, path string, params url.Values) (any, int, error) {
		if !budget.reserve() {
			return nil, 0, errBatchItemBudgetExhausted
		}
		return client.requestJSONWithStatus(callCtx, reqCtx, a.Identity, http.MethodGet, path, params, nil)
	}

	rootQuery := cloneValues(query)
	removePathScopedItemsUserQuery(rootQuery)
	userID := client.clientUserID()
	if userID != "" {
		rootQuery.Set("UserId", userID)
	}
	userPath := "/Users/" + url.PathEscape(userID) + "/Items"
	userQuery := cloneValues(query)
	removePathScopedItemsUserQuery(userQuery)
	wantedIDs := expandSameServerAliasIDs(extractWantedBatchIDs(userQuery), client.ID, a.IDStore)

	detailOnly, capGen := client.batchIDsCapability()
	if userID != "" && detailOnly {
		if ids, detailQuery, ok := batchDetailQuery(userQuery, relaxed); ok {
			payload, fullSources, err := a.fetchBatchDetailItems(ctx, reqCtx, client, userPath, query, ids, detailQuery, budget, relaxed, true, false, capGen)
			return payload, fullSources, false, true, err
		}
	}

	cachedCap, limitCapGen := client.queryLimitCapability()
	sentLimit, hasSentLimit := parseQueryLimit(userQuery)
	effectiveLimit := sentLimit
	if cachedCap > 0 && hasSentLimit && cachedCap < sentLimit {
		effectiveLimit = cachedCap
		rootQuery = withQueryLimit(rootQuery, cachedCap)
		userQuery = withQueryLimit(userQuery, cachedCap)
	}

	payload, status, err := fetch(ctx, "/Items", rootQuery)
	step1BadRequest := upstreamStatusIs(err, http.StatusBadRequest)
	step1Ignored := false
	step1FallbackStatus := false
	if err == nil {
		payload, step1Ignored = inspectBatchIDsPayload(payload, wantedIDs)
		if !step1Ignored {
			return payload, false, status == http.StatusOK && validReplacementItemsCollection(payload), false, nil
		}
	} else {
		step1FallbackStatus = shouldFallbackBatchStatus(err)
	}
	if userID == "" || (!step1Ignored && !step1FallbackStatus) {
		if step1Ignored {
			return emptyItemsPayload(), false, false, false, nil
		}
		return payload, false, false, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, false, false, err
	}
	if !a.isServerAllowed(reqCtx, client.ID) {
		return nil, false, false, false, errMediaAccessDenied
	}

	payload, status, err = fetch(ctx, userPath, userQuery)
	step2BadRequest := upstreamStatusIs(err, http.StatusBadRequest)
	step2Ignored := false
	step2FallbackStatus := false
	if err == nil {
		payload, step2Ignored = inspectBatchIDsPayload(payload, wantedIDs)
		if !step2Ignored {
			return payload, false, status == http.StatusOK && validReplacementItemsCollection(payload), false, nil
		}
	} else {
		step2FallbackStatus = shouldFallbackBatchStatus(err)
	}
	if !step2Ignored && !step2FallbackStatus {
		return payload, false, false, false, err
	}

	// An oversized Limit can make both list endpoints reject valid Ids.
	// Probe smaller limits only after two HTTP 400s so pseudo-200 and 405
	// responses continue through the existing detail fallback.
	if step1BadRequest && step2BadRequest && hasSentLimit && effectiveLimit > upstreamQueryLimitFallbacks[0] {
		endpoints := [...]struct {
			path  string
			query url.Values
		}{{"/Items", rootQuery}, {userPath, userQuery}}
		for _, fallbackLimit := range upstreamQueryLimitFallbacks {
			if fallbackLimit >= effectiveLimit {
				continue
			}
			anyBadRequest := false
			for _, endpoint := range endpoints {
				if err := ctx.Err(); err != nil {
					return nil, false, false, false, err
				}
				if !a.isServerAllowed(reqCtx, client.ID) {
					return nil, false, false, false, errMediaAccessDenied
				}
				retryPayload, retryStatus, retryErr := fetch(ctx, endpoint.path, withQueryLimit(endpoint.query, fallbackLimit))
				if upstreamStatusIs(retryErr, http.StatusBadRequest) {
					anyBadRequest = true
					continue
				}
				if upstreamStatusIs(retryErr, http.StatusMethodNotAllowed) {
					continue
				}
				if retryErr != nil {
					return nil, false, false, false, retryErr
				}
				if !a.isServerAllowed(reqCtx, client.ID) {
					return nil, false, false, false, errMediaAccessDenied
				}
				checkedPayload, ignored := inspectBatchIDsPayload(retryPayload, wantedIDs)
				if !ignored {
					client.setQueryLimitCapIfGen(fallbackLimit, limitCapGen)
					return checkedPayload, false, retryStatus == http.StatusOK && validReplacementItemsCollection(checkedPayload), false, nil
				}
			}
			if !anyBadRequest {
				break
			}
		}
	}

	ids, detailQuery, ok := batchDetailQuery(userQuery, relaxed)
	if !ok {
		if step2Ignored {
			return emptyItemsPayload(), false, false, false, nil
		}
		return nil, false, false, false, err
	}
	markDetailOnlyOnSuccess := step2Ignored || (step1FallbackStatus && step2FallbackStatus)
	payload, fullSources, err := a.fetchBatchDetailItems(ctx, reqCtx, client, userPath, query, ids, detailQuery, budget, relaxed, false, markDetailOnlyOnSuccess, capGen)
	return payload, fullSources, false, true, err
}

func (a *App) fetchBatchDetailItems(
	ctx context.Context,
	reqCtx *RequestContext,
	client *UpstreamClient,
	userPath string,
	query url.Values,
	ids []string,
	detailQuery url.Values,
	budget *batchItemBudget,
	relaxed bool,
	alreadyDetailOnly bool,
	markDetailOnlyOnSuccess bool,
	capGen uint64,
) (any, bool, error) {
	rem := budget.remaining()
	if !relaxed {
		if len(ids) > rem {
			return nil, false, errBatchItemBudgetExhausted
		}
	} else {
		if rem <= 0 {
			return nil, false, errBatchItemBudgetExhausted
		}
		if len(ids) > rem {
			ids = ids[:rem]
		}
	}

	timeout := time.Duration(a.ConfigStore.Snapshot().Timeouts.Global) * time.Millisecond
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	detailCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	slots := make([]map[string]any, len(ids))
	var (
		mu             sync.Mutex
		succeeded      int
		notFound       int
		lastBadRequest error
		fatalErr       error
	)

	recordFatal := func(err error) {
		mu.Lock()
		if fatalErr == nil {
			fatalErr = err
		}
		mu.Unlock()
		cancel()
	}

	fetchOne := func(idx int, id string) bool {
		if err := detailCtx.Err(); err != nil {
			recordFatal(err)
			return false
		}
		if !a.isServerAllowed(reqCtx, client.ID) {
			recordFatal(errMediaAccessDenied)
			return false
		}
		if !budget.reserve() {
			recordFatal(errBatchItemBudgetExhausted)
			return false
		}
		value, err := client.RequestJSON(detailCtx, reqCtx, a.Identity, http.MethodGet, userPath+"/"+url.PathEscape(id), detailQuery, nil)
		switch {
		case upstreamStatusIs(err, http.StatusNotFound):
			mu.Lock()
			notFound++
			mu.Unlock()
			return true
		case upstreamStatusIs(err, http.StatusBadRequest):
			mu.Lock()
			lastBadRequest = err
			mu.Unlock()
			return true
		case err != nil:
			recordFatal(err)
			return false
		}
		item, ok := value.(map[string]any)
		if !ok || mergeWireItemID(item) != id {
			return true
		}
		mu.Lock()
		succeeded++
		mu.Unlock()
		if batchDetailTypeMatches(query, item, relaxed) {
			slots[idx] = item
		}
		return true
	}

	startIdx := 0
	if !alreadyDetailOnly && len(ids) > 1 {
		// Probe the first item sequentially before fanning out so an upstream
		// error or early client cancellation aborts after a single detail call.
		if !fetchOne(0, ids[0]) {
			mu.Lock()
			err := fatalErr
			mu.Unlock()
			if err == nil {
				err = detailCtx.Err()
			}
			return nil, false, err
		}
		if err := detailCtx.Err(); err != nil {
			return nil, false, err
		}
		if !a.isServerAllowed(reqCtx, client.ID) {
			return nil, false, errMediaAccessDenied
		}
		startIdx = 1
	}

	remaining := len(ids) - startIdx
	if remaining > 0 {
		workers := min(maxBatchDetailConcurrency, remaining)
		nextIdx := int64(startIdx) - 1
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func() {
				defer wg.Done()
				for {
					if detailCtx.Err() != nil {
						return
					}
					idx := int(atomic.AddInt64(&nextIdx, 1))
					if idx >= len(ids) {
						return
					}
					if !fetchOne(idx, ids[idx]) {
						return
					}
				}
			}()
		}
		wg.Wait()
	}

	if fatalErr != nil {
		return nil, false, fatalErr
	}
	if err := detailCtx.Err(); err != nil {
		return nil, false, err
	}
	if !a.isServerAllowed(reqCtx, client.ID) {
		return nil, false, errMediaAccessDenied
	}
	if succeeded == 0 && notFound == 0 && lastBadRequest != nil {
		return nil, false, lastBadRequest
	}
	if succeeded > 0 && markDetailOnlyOnSuccess {
		client.markDetailOnlyBatchIDsIfGen(capGen)
	}

	items := make([]map[string]any, 0, len(ids))
	for _, item := range slots {
		if item != nil {
			items = append(items, item)
		}
	}
	if relaxed {
		return map[string]any{
			"Items":            toAnySlice(items),
			"TotalRecordCount": len(items),
			"StartIndex":       0,
		}, true, nil
	}
	sortItemMetadata(items, query, true)
	return paginateItems(items, query), true, nil
}

func batchDetailQuery(query url.Values, relaxed bool) ([]string, url.Values, bool) {
	detail := make(url.Values)
	ids := make([]string, 0)
	seen := make(map[string]bool)
	idKey := false
	for name, values := range query {
		switch strings.ToLower(name) {
		case "ids", "itemids":
			if !relaxed && idKey {
				return nil, nil, false
			}
			idKey = true
			for _, value := range values {
				for _, id := range splitQueryList(value) {
					if id == "." || id == ".." || strings.ContainsAny(id, "/\\") {
						return nil, nil, false
					}
					if !seen[id] {
						ids = append(ids, id)
						seen[id] = true
					}
				}
			}
		case "enableimages", "enableuserdata", "imagetypelimit", "enableimagetypes":
			detail[name] = values
		case "fields", "startindex", "limit", "recursive", "enabletotalrecordcount",
			"sortby", "sortorder", "includeitemtypes", "excludeitemtypes",
			"api_key", "apikey", "x-emby-token", "x-mediabrowser-token",
			"x-emby-client", "x-emby-client-version", "x-emby-device-name", "x-emby-device-id",
			"x-emby-language", "x-emby-authorization", "user-agent", "reqformat":
			// Fields are a list selector. Paging, type filters and sorting are local.
		case "parentid", "genres", "years", "searchterm", "mediatypes",
			"collapseboxsetitems", "groupitemsintocollections", "userid":
			if !relaxed {
				return nil, nil, false
			}
			// Explicit allowlist of parameters that EIO's managed callers
			// enforce locally (ParentId, Genres, Years, SearchTerm, MediaTypes)
			// or that are presentation/user-scoping hints.
		default:
			// Never bypass unsupported list filters such as PersonIds, Studios,
			// Tags, OfficialRatings, or unstripped Filters (e.g. Likes) even
			// in managed mode.
			return nil, nil, false
		}
	}
	if !relaxed {
		for _, key := range splitQueryList(query.Get(queryKey(query, "SortBy"))) {
			if _, supported := localItemLess(key, false); !supported {
				return nil, nil, false
			}
		}
		return ids, detail, len(ids) > 0 && len(ids) <= maxBatchDetailRequests
	}
	return ids, detail, len(ids) > 0
}

func queryMediaTypes(query url.Values) []string {
	var out []string
	for key, values := range query {
		if !strings.EqualFold(key, "MediaTypes") {
			continue
		}
		for _, raw := range values {
			out = append(out, splitQueryList(raw)...)
		}
	}
	return out
}

func itemMatchesMediaTypes(item map[string]any, mediaTypes []string) bool {
	if len(mediaTypes) == 0 {
		return true
	}
	mediaType := strings.TrimSpace(itemText(item, "MediaType"))
	if mediaType != "" {
		for _, wanted := range mediaTypes {
			if strings.EqualFold(mediaType, wanted) {
				return true
			}
		}
		return false
	}
	kind := strings.TrimSpace(itemText(item, "Type"))
	for _, wanted := range mediaTypes {
		switch strings.ToLower(wanted) {
		case "video":
			switch strings.ToLower(kind) {
			case "movie", "episode", "video", "musicvideo", "trailer":
				return true
			}
		case "audio":
			switch strings.ToLower(kind) {
			case "audio", "musictrack", "audiobook":
				return true
			}
		case "photo":
			if strings.EqualFold(kind, "photo") {
				return true
			}
		case "book":
			if strings.EqualFold(kind, "book") {
				return true
			}
		}
	}
	return false
}

func batchDetailTypeMatches(query url.Values, item map[string]any, relaxed bool) bool {
	if !itemMatchesMediaTypes(item, queryMediaTypes(query)) {
		return false
	}
	if relaxed {
		return true
	}
	kind := itemText(item, "Type")
	included := splitQueryList(query.Get(queryKey(query, "IncludeItemTypes")))
	excluded := splitQueryList(query.Get(queryKey(query, "ExcludeItemTypes")))
	return (len(included) == 0 || containsFilter(included, kind)) && !containsFilter(excluded, kind)
}
