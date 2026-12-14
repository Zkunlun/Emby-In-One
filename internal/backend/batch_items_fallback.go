package backend

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// A long ID list may use the two batch endpoints, but it must not turn into
// thousands of detail requests if neither endpoint supports batching.
const maxBatchDetailRequests = 64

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
func (a *App) requestBatchItems(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, query url.Values) (any, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if !a.isServerAllowed(reqCtx, client.ID) {
		return nil, false, errMediaAccessDenied
	}
	rootQuery := cloneValues(query)
	removePathScopedItemsUserQuery(rootQuery)
	userID := client.clientUserID()
	if userID != "" {
		rootQuery.Set("UserId", userID)
	}
	payload, err := client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, "/Items", rootQuery, nil)
	if !upstreamStatusIs(err, http.StatusBadRequest) || userID == "" {
		return payload, false, err
	}
	if ctx.Err() != nil || !a.isServerAllowed(reqCtx, client.ID) {
		return nil, false, err
	}
	userPath := "/Users/" + url.PathEscape(userID) + "/Items"
	userQuery := cloneValues(query)
	removePathScopedItemsUserQuery(userQuery)
	payload, err = client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, userPath, userQuery, nil)
	if !upstreamStatusIs(err, http.StatusBadRequest) {
		return payload, false, err
	}
	ids, detailQuery, ok := batchDetailQuery(userQuery)
	if !ok {
		return nil, false, err
	}
	timeout := time.Duration(a.ConfigStore.Snapshot().Timeouts.Global) * time.Millisecond
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	detailCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	items := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		if err := detailCtx.Err(); err != nil {
			return nil, false, err
		}
		if !a.isServerAllowed(reqCtx, client.ID) {
			return nil, false, errMediaAccessDenied
		}
		value, err := client.RequestJSON(detailCtx, reqCtx, a.Identity, http.MethodGet, userPath+"/"+url.PathEscape(id), detailQuery, nil)
		if upstreamStatusIs(err, http.StatusNotFound) || upstreamStatusIs(err, http.StatusBadRequest) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		item, ok := value.(map[string]any)
		if ok && mergeWireItemID(item) == id && batchDetailTypeMatches(query, itemText(item, "Type")) {
			items = append(items, item)
		}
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
