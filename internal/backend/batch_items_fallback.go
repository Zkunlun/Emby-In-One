package backend

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// A long ID list may use the two batch endpoints, but it must not turn into
// thousands of detail requests if neither endpoint supports batching.
const maxBatchDetailRequests = 64

const maxBatchItemRequests = maxBatchDetailRequests + 2

var errBatchItemBudgetExhausted = errors.New("upstream item lookup budget exhausted or closed")

// One upstream can contribute both item metadata and parent-series proof to
// a single response. Neither lookup gets a fresh allowance after the other.
type batchItemBudget struct {
	mu       sync.Mutex
	requests int
	stopped  bool
}

func upstreamStatusIs(err error, status int) bool {
	var response *upstreamHTTPStatusError
	return errors.As(err, &response) && response.StatusCode == status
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

// query carries IDs already translated into this client's namespace. Return
// whether all results are detail DTOs so callers can skip duplicate hydration.
func (a *App) requestBatchItems(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, query url.Values, budget *batchItemBudget) (_ any, _ bool, retErr error) {
	budget.mu.Lock()
	defer budget.mu.Unlock()
	defer func() {
		if retErr != nil {
			budget.stopped = true
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if !a.isServerAllowed(reqCtx, client.ID) {
		return nil, false, errMediaAccessDenied
	}
	fetch := func(ctx context.Context, path string, params url.Values) (any, error) {
		if budget.stopped || budget.requests >= maxBatchItemRequests {
			return nil, errBatchItemBudgetExhausted
		}
		budget.requests++
		return client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, path, params, nil)
	}
	rootQuery := cloneValues(query)
	removePathScopedItemsUserQuery(rootQuery)
	userID := client.clientUserID()
	if userID != "" {
		rootQuery.Set("UserId", userID)
	}
	payload, err := fetch(ctx, "/Items", rootQuery)
	if !upstreamStatusIs(err, http.StatusBadRequest) || userID == "" {
		return payload, false, err
	}
	if ctx.Err() != nil || !a.isServerAllowed(reqCtx, client.ID) {
		return nil, false, err
	}
	userPath := "/Users/" + url.PathEscape(userID) + "/Items"
	userQuery := cloneValues(query)
	removePathScopedItemsUserQuery(userQuery)
	payload, err = fetch(ctx, userPath, userQuery)
	if !upstreamStatusIs(err, http.StatusBadRequest) {
		return payload, false, err
	}
	ids, detailQuery, ok := batchDetailQuery(userQuery)
	if !ok {
		return nil, false, err
	}
	if len(ids) > maxBatchItemRequests-budget.requests {
		return nil, false, errBatchItemBudgetExhausted
	}
	timeout := time.Duration(a.ConfigStore.Snapshot().Timeouts.Global) * time.Millisecond
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	detailCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	items := make([]map[string]any, 0, len(ids))
	succeeded, notFound := 0, 0
	var lastBadRequest error
	for _, id := range ids {
		if err := detailCtx.Err(); err != nil {
			return nil, false, err
		}
		if !a.isServerAllowed(reqCtx, client.ID) {
			return nil, false, errMediaAccessDenied
		}
		value, err := fetch(detailCtx, userPath+"/"+url.PathEscape(id), detailQuery)
		switch {
		case upstreamStatusIs(err, http.StatusNotFound):
			notFound++
			continue
		case upstreamStatusIs(err, http.StatusBadRequest):
			lastBadRequest = err
			continue
		case err != nil:
			return nil, false, err
		}
		succeeded++
		item, ok := value.(map[string]any)
		if ok && mergeWireItemID(item) == id && batchDetailTypeMatches(query, itemText(item, "Type")) {
			items = append(items, item)
		}
	}
	if succeeded == 0 && notFound == 0 && lastBadRequest != nil {
		return nil, false, lastBadRequest
	}
	sortItemMetadata(items, query, true)
	return paginateItems(items, query), true, nil
}

func batchDetailQuery(query url.Values) ([]string, url.Values, bool) {
	detail := make(url.Values)
	ids := make([]string, 0)
	seen := make(map[string]bool)
	idKey := false
	for name, values := range query {
		switch strings.ToLower(name) {
		case "ids", "itemids":
			if idKey {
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
		default:
			// Item detail cannot enforce arbitrary list filters such as ParentId,
			// SearchTerm or Filters. Preserve the upstream error in this case.
			return nil, nil, false
		}
	}
	for _, key := range splitQueryList(query.Get(queryKey(query, "SortBy"))) {
		if _, supported := localItemLess(key, false); !supported {
			return nil, nil, false
		}
	}
	return ids, detail, len(ids) > 0 && len(ids) <= maxBatchDetailRequests
}

func batchDetailTypeMatches(query url.Values, kind string) bool {
	included := splitQueryList(query.Get(queryKey(query, "IncludeItemTypes")))
	excluded := splitQueryList(query.Get(queryKey(query, "ExcludeItemTypes")))
	return (len(included) == 0 || containsFilter(included, kind)) && !containsFilter(excluded, kind)
}
