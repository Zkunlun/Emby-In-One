package backend

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// All local client settings and browse aliases are scoped to the token owner.
func matchesLocalClientUser(reqCtx *RequestContext, user string) bool {
	return user == "" || strings.EqualFold(user, "me") ||
		IsCurrentUserAlias(user, reqCtx, upstreamAuthSnapshot{}, nil)
}

func localClientUserQueryMatches(reqCtx *RequestContext, query url.Values) bool {
	for key, values := range query {
		if strings.EqualFold(key, "UserId") {
			for _, value := range values {
				if !matchesLocalClientUser(reqCtx, value) {
					return false
				}
			}
		}
	}
	return true
}

type itemPrefix struct {
	Name  string
	Value string
}

func (a *App) handleItemsPrefixes(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	query := r.URL.Query()
	if !matchesLocalClientUser(reqCtx, r.PathValue("userId")) || !localClientUserQueryMatches(reqCtx, query) {
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "Access denied"})
		return
	}
	removePathScopedItemsUserQuery(query)
	items := make([]itemPrefix, 0)
	parent, ok := extractSingleQueryValueFold(query, "ParentId")
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "Conflicting ParentId parameters"})
		return
	}
	clients := a.aggregatedClients(reqCtx)
	if parent != "" && !isRootMediaParent(parent) {
		resolved, ok := a.resolveRequestRouteID(w, r, parent)
		if !ok {
			return
		}
		if resolved == nil || isHiddenLibraryItem(a.hiddenLibrariesFor(reqCtx), resolved.ServerID, map[string]any{"Id": resolved.OriginalID}) {
			writeJSON(w, http.StatusOK, items)
			return
		}
		query.Set("ParentId", resolved.OriginalID)
		clients = []*UpstreamClient{resolved.Client}
	}
	timeout := time.Duration(a.ConfigStore.Snapshot().Timeouts.Global) * time.Millisecond
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	type prefixResult struct {
		source string
		items  []map[string]any
		err    error
	}
	results := fanOutClients(clients, func(client *UpstreamClient) prefixResult {
		result := prefixResult{source: client.ID}
		if !a.isServerAllowed(reqCtx, client.ID) {
			result.err = errMediaAccessDenied
			return result
		}
		params, ok := translateBatchIDQueryForServer(query, client.ID, a.IDStore)
		if !ok {
			result.err = errBatchQueryNotTranslatable
			return result
		}
		setOptionalClientUserID(params, client)
		payload, err := client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, "/Items/Prefixes", params, nil)
		result.items, result.err = asItems(payload), err
		return result
	})
	seen := map[string]bool{}
	available, unsupported, failed := 0, 0, 0
	for _, result := range results {
		if !a.isServerAllowed(reqCtx, result.source) {
			continue
		}
		switch {
		case result.err == nil:
			available++
		case errors.Is(result.err, errBatchQueryNotTranslatable):
			continue
		case upstreamStatusIs(result.err, http.StatusNotFound), upstreamStatusIs(result.err, http.StatusMethodNotAllowed):
			unsupported++
			continue
		default:
			failed++
			continue
		}
		for _, item := range result.items {
			name := strings.TrimSpace(itemText(item, "Name"))
			if name != "" && !seen[name] {
				seen[name] = true
				items = append(items, itemPrefix{Name: name, Value: itemText(item, "Value")})
			}
		}
	}
	if available == 0 && failed > 0 {
		writeJSON(w, http.StatusBadGateway, map[string]string{"message": "Upstream item prefixes unavailable"})
		return
	}
	if available == 0 && unsupported > 0 {
		for _, letter := range "#ABCDEFGHIJKLMNOPQRSTUVWXYZ" {
			prefix := string(letter)
			items = append(items, itemPrefix{Name: prefix, Value: prefix})
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	writeJSON(w, http.StatusOK, items)
}

func setOptionalClientUserID(params url.Values, client *UpstreamClient) {
	if uid := client.clientUserID(); uid != "" {
		params.Set("UserId", uid)
	} else {
		params.Del("UserId")
	}
}

func extractSingleQueryValueFold(query url.Values, target string) (string, bool) {
	var selected string
	for key, values := range query {
		if !strings.EqualFold(key, target) {
			continue
		}
		query.Del(key)
		for _, raw := range values {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" {
				continue
			}
			if selected != "" && selected != trimmed {
				return "", false
			}
			selected = trimmed
		}
	}
	return selected, true
}
