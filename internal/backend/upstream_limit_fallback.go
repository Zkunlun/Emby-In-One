package backend

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
)

var upstreamQueryLimitFallbacks = [...]int{500, 100}

const maxCandidateFallbackPages = 10

func parseQueryLimit(params url.Values) (int, bool) {
	limit, err := strconv.Atoi(firstQueryValue(params, "Limit", "limit"))
	if err != nil || limit <= 0 {
		return 0, false
	}
	return limit, true
}

func withQueryLimit(params url.Values, limit int) url.Values {
	cloned := cloneValues(params)
	deleteQueryKeysInsensitive(cloned, "Limit")
	cloned.Set("Limit", strconv.Itoa(limit))
	return cloned
}

func withQueryPaging(params url.Values, startIndex, limit int) url.Values {
	cloned := cloneValues(params)
	deleteQueryKeysInsensitive(cloned, "StartIndex", "Limit")
	cloned.Set("StartIndex", strconv.Itoa(startIndex))
	cloned.Set("Limit", strconv.Itoa(limit))
	return cloned
}

func (a *App) requestUpstreamJSONWithLimitFallback(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, method, path string, params url.Values, body any) (payload any, status int, effectiveLimit int, err error) {
	requestedLimit, hasLimit := parseQueryLimit(params)
	if !hasLimit || requestedLimit <= upstreamQueryLimitFallbacks[len(upstreamQueryLimitFallbacks)-1] {
		payload, status, err := client.requestJSONWithStatus(ctx, reqCtx, a.Identity, method, path, params, body)
		return payload, status, requestedLimit, err
	}

	cachedCap, capGen := client.queryLimitCapability()
	attemptLimit := requestedLimit
	outbound := params
	if cachedCap > 0 && cachedCap < attemptLimit {
		attemptLimit = cachedCap
		outbound = withQueryLimit(params, attemptLimit)
	}
	payload, status, err = client.requestJSONWithStatus(ctx, reqCtx, a.Identity, method, path, outbound, body)
	if err == nil {
		return payload, status, attemptLimit, nil
	}
	if !upstreamStatusIs(err, http.StatusBadRequest) || ctx.Err() != nil {
		return nil, status, attemptLimit, err
	}

	for _, fallbackLimit := range upstreamQueryLimitFallbacks {
		if fallbackLimit >= attemptLimit {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, 0, attemptLimit, err
		}
		if !a.isServerAllowed(reqCtx, client.ID) {
			return nil, 0, attemptLimit, errMediaAccessDenied
		}
		retryPayload, retryStatus, retryErr := client.requestJSONWithStatus(ctx, reqCtx, a.Identity, method, path, withQueryLimit(params, fallbackLimit), body)
		if retryErr == nil {
			if !a.isServerAllowed(reqCtx, client.ID) {
				return nil, 0, fallbackLimit, errMediaAccessDenied
			}
			client.setQueryLimitCapIfGen(fallbackLimit, capGen)
			return retryPayload, retryStatus, fallbackLimit, nil
		}
		if !upstreamStatusIs(retryErr, http.StatusBadRequest) {
			return nil, retryStatus, fallbackLimit, retryErr
		}
		status, err = retryStatus, retryErr
	}
	return nil, status, attemptLimit, err
}

// requestUpstreamCandidateCollection fills a bounded candidate set when an
// upstream needed a smaller page size. Only a first-page failure can establish
// that the requested item's ID is stale.
func (a *App) requestUpstreamCandidateCollection(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient, path string, params url.Values, maxItems int, validate func(any) bool) (payload any, status int, allExact200 bool, firstPageStale bool, err error) {
	payload, status, effectiveLimit, err := a.requestUpstreamJSONWithLimitFallback(ctx, reqCtx, client, http.MethodGet, path, params, nil)
	if err != nil {
		return nil, status, false, isStaleUpstreamItemStatus(err), err
	}
	if !a.isServerAllowed(reqCtx, client.ID) {
		return nil, 0, false, false, errMediaAccessDenied
	}
	if validate != nil && !validate(payload) {
		return payload, status, false, false, nil
	}

	requestedLimit, hasLimit := parseQueryLimit(params)
	if maxItems <= 0 {
		maxItems = mergedItemsScanLimit
	}
	if hasLimit && requestedLimit < maxItems {
		maxItems = requestedLimit
	}
	allExact := status == http.StatusOK && validReplacementItemsCollection(payload)
	if !hasLimit || effectiveLimit <= 0 || effectiveLimit >= maxItems || effectiveLimit >= requestedLimit {
		return payload, status, allExact, false, nil
	}

	pageItems := asItems(payload)
	total, hasTotal := 0, false
	if envelope, ok := payload.(map[string]any); ok {
		total, hasTotal = numericInt(envelope["TotalRecordCount"])
	}
	if len(pageItems) == 0 || (hasTotal && total > 0 && len(pageItems) >= total) || len(pageItems) < effectiveLimit {
		return payload, status, allExact, false, nil
	}

	seenIDs := make(map[string]struct{}, len(pageItems))
	combined := make([]map[string]any, 0, min(len(pageItems), maxItems))
	appendPage := func(items []map[string]any) int {
		before := len(combined)
		for _, item := range items {
			if len(combined) >= maxItems {
				break
			}
			if id := mergeWireItemID(item); id != "" {
				if _, exists := seenIDs[id]; exists {
					continue
				}
				seenIDs[id] = struct{}{}
			}
			combined = append(combined, item)
		}
		return len(combined) - before
	}
	appendPage(pageItems)
	startIndex := len(pageItems)
	for pages := 1; len(combined) < maxItems && pages < maxCandidateFallbackPages; pages++ {
		if hasTotal && total > 0 && startIndex >= total {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, 0, false, false, err
		}
		if !a.isServerAllowed(reqCtx, client.ID) {
			return nil, 0, false, false, errMediaAccessDenied
		}
		pageLimit := min(effectiveLimit, maxItems-len(combined))
		pagePayload, pageStatus, nextLimit, pageErr := a.requestUpstreamJSONWithLimitFallback(ctx, reqCtx, client, http.MethodGet, path, withQueryPaging(params, startIndex, pageLimit), nil)
		if pageErr != nil {
			return nil, pageStatus, false, false, pageErr
		}
		if nextLimit > 0 && nextLimit < effectiveLimit {
			effectiveLimit = nextLimit
		}
		if !a.isServerAllowed(reqCtx, client.ID) {
			return nil, 0, false, false, errMediaAccessDenied
		}
		if validate != nil && !validate(pagePayload) {
			return nil, pageStatus, false, false, errors.New("invalid upstream collection page")
		}
		if pageStatus != http.StatusOK || !validReplacementItemsCollection(pagePayload) {
			allExact = false
		}

		nextItems := asItems(pagePayload)
		newOnPage := appendPage(nextItems)
		startIndex += len(nextItems)
		if envelope, ok := pagePayload.(map[string]any); ok {
			if nextTotal, ok := numericInt(envelope["TotalRecordCount"]); ok && nextTotal > total {
				total, hasTotal = nextTotal, true
			}
		}
		// A retry may have returned a full page at a newly lowered limit.
		if len(nextItems) == 0 || newOnPage == 0 || len(nextItems) < min(pageLimit, effectiveLimit) {
			break
		}
	}

	result := map[string]any{"Items": toAnySlice(combined), "StartIndex": 0}
	if hasTotal && total > 0 {
		result["TotalRecordCount"] = max(len(combined), total)
	} else if hasTotal {
		result["TotalRecordCount"] = total
	}
	return result, http.StatusOK, allExact, false, nil
}
