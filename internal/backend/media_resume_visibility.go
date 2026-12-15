package backend

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func (a *App) handleHideFromResume(w http.ResponseWriter, r *http.Request) {
	reqCtx := requestContextFrom(r.Context())
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "Invalid resume query"})
		return
	}
	if !matchesLocalClientUser(reqCtx, r.PathValue("userId")) || !localClientUserQueryMatches(reqCtx, query) {
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "Access denied"})
		return
	}
	hide := true
	supplied := false
	for key, values := range query {
		if !strings.EqualFold(key, "Hide") {
			continue
		}
		if supplied || len(values) != 1 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "Invalid Hide parameter"})
			return
		}
		supplied = true
		hide, err = strconv.ParseBool(values[0])
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "Invalid Hide parameter"})
			return
		}
	}
	itemID := a.IDStore.CanonicalMergeID(r.PathValue("itemId"))
	if a.IDStore.ResolveVirtualID(itemID) == nil {
		http.NotFound(w, r)
		return
	}
	if reqCtx.ProxyUser.Role == "admin" {
		a.forwardHideFromResume(w, r, itemID, hide)
		return
	}
	if a.WatchStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"message": "Local resume state unavailable"})
		return
	}
	// Use the same authorization and per-item write gate as local favorites.
	// Offline authorized items can still be hidden before a source returns.
	var writeErr error
	err = a.authenticatedWatchMutation(reqCtx, itemID, func() error {
		itemID = a.IDStore.CanonicalMergeID(itemID)
		writeErr = a.watchPlayback.setResumeVisibilityWithScope(reqCtx.ProxyUser.UserID, itemID, hide, a.IDStore.CanonicalMergeID, func() ([]string, error) {
			return a.WatchStore.SetHiddenFromResumeAffected(reqCtx.ProxyUser.UserID, itemID, hide)
		})
		return writeErr
	})
	if writeErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "Failed to update resume state"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "Access denied"})
		return
	}
	data := map[string]any{"ItemId": itemID}
	a.overlayLocalUserData(r, itemID, data)
	writeJSON(w, http.StatusOK, data)
}

func (a *App) forwardHideFromResume(w http.ResponseWriter, r *http.Request, itemID string, hide bool) {
	resolved, ok := a.resolveRequestRouteID(w, r, itemID)
	if !ok {
		return
	}
	if resolved == nil {
		http.NotFound(w, r)
		return
	}
	path := "/Users/" + url.PathEscape(resolved.Client.clientUserID()) +
		"/Items/" + url.PathEscape(resolved.OriginalID) + "/HideFromResume"
	status, payload, err := a.forwardJSONOrNoContent(r, resolved.Client, http.MethodPost, path, url.Values{"Hide": {strconv.FormatBool(hide)}}, nil)
	if err != nil {
		if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
			w.WriteHeader(status)
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"message": "Failed to update upstream resume state"})
		return
	}
	if !a.requireServerAccess(w, r, resolved) {
		return
	}
	if payload == nil {
		w.WriteHeader(status)
		return
	}
	rewriteResponseIDs(payload, resolved.ServerID, a.IDStore, a.ConfigStore.Snapshot().Server.ID, a.clientFacingUserIDFor(r))
	if data, ok := payload.(map[string]any); ok {
		data["ItemId"] = itemID
	}
	writeJSON(w, status, payload)
}
