package backend

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

func (a *App) registerClientPreferencesRoutes(mux *http.ServeMux) {
	register := func(method, path string, native, partial bool) {
		mux.HandleFunc(method+" "+path, a.withContext(a.requireAuth(func(w http.ResponseWriter, r *http.Request) {
			a.handleClientPreferences(w, r, native, partial)
		})))
	}
	for _, prefix := range []string{"/DisplayPreferences", "/Users/{userId}/DisplayPreferences"} {
		register("GET", prefix+"/{target}", false, false)
		register("POST", prefix+"/{target}", false, false)
		register("POST", prefix+"/usersettings/Partial", false, true)
	}
	register("GET", "/UserSettings/{userId}", true, false)
	register("POST", "/UserSettings/{userId}", true, false)
	register("POST", "/UserSettings/{userId}/Partial", true, true)
}

func clientPreferencesClient(r *http.Request, query url.Values) string {
	for _, field := range []string{"client", "X-Emby-Client"} {
		if name := strings.TrimSpace(query.Get(queryKey(query, field))); name != "" {
			return name
		}
	}
	if name := strings.TrimSpace(r.Header.Get("X-Emby-Client")); name != "" {
		return name
	}
	for _, field := range []string{"X-Emby-Authorization", "Authorization"} {
		if parsed, ok := parseAuthorizationIdentityStrict(r.Header.Get(field)); ok {
			if name := authorizationIdentityParameter(parsed, "Client"); name != "" {
				return name
			}
		}
	}
	return "emby"
}

func (a *App) handleClientPreferences(w http.ResponseWriter, r *http.Request, native, partial bool) {
	reqCtx := requestContextFrom(r.Context())
	query := r.URL.Query()
	if !matchesLocalClientUser(reqCtx, r.PathValue("userId")) || !localClientUserQueryMatches(reqCtx, query) {
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "Access denied"})
		return
	}
	target := r.PathValue("target")
	if native || partial || strings.EqualFold(target, userSettingsPreferenceID) {
		target = userSettingsPreferenceID
	}
	key := clientPreferencesKey{user: visibilityUserID(reqCtx.ProxyUser), target: target, client: clientPreferencesClient(r, query)}
	var prefs map[string]any
	if r.Method == http.MethodPost {
		var err error
		prefs, err = decodeClientPreferences(r, native, partial)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "Invalid client preferences"})
			return
		}
	}
	status, body := a.clientPreferencesResponse(reqCtx, key, prefs, r.Method, native, partial)
	if body == nil {
		w.WriteHeader(status)
		return
	}
	writeJSON(w, status, body)
}

func (a *App) clientPreferencesResponse(reqCtx *RequestContext, key clientPreferencesKey, prefs map[string]any, method string, native, partial bool) (int, map[string]any) {
	// Recheck identity after reading the body and serialize against user/source
	// deletion. Preference reads and writes never hold the gate across network I/O.
	a.watchLifecycleMu.RLock()
	defer a.watchLifecycleMu.RUnlock()
	scope := a.mediaAccessScopeLocked(reqCtx)
	if scope.userID == "" {
		return http.StatusUnauthorized, map[string]any{"message": "Authentication required"}
	}
	visibility := preferenceMediaVisibility{
		ids: a.IDStore, scope: scope, hidden: a.hiddenLibrariesFor(reqCtx),
		known: map[string]bool{}, blocked: map[string]bool{},
	}
	if visibility.excludes(key.target, false) || visibility.hasBlockedReference(key.target) {
		return http.StatusForbidden, map[string]any{"message": "Access denied"}
	}
	if a.clientPreferences == nil {
		return http.StatusServiceUnavailable, map[string]any{"message": "Client preferences unavailable"}
	}
	if method != http.MethodPost {
		saved, err := a.clientPreferences.load(key)
		if err != nil {
			return http.StatusInternalServerError, map[string]any{"message": "Failed to read client preferences"}
		}
		visibility.filterObject(saved)
		if native {
			return http.StatusOK, preferencesCustomFields(saved)
		}
		saved["Id"], saved["Client"] = key.target, key.client
		saved["CustomPrefs"] = preferencesCustomFields(saved)
		if _, ok := saved["SortBy"]; !ok {
			saved["SortBy"] = "SortName"
		}
		if _, ok := saved["SortOrder"]; !ok {
			saved["SortOrder"] = "Ascending"
		}
		return http.StatusOK, saved
	}
	var err error
	if partial {
		err = a.clientPreferences.patch(key, prefs)
	} else {
		err = a.clientPreferences.save(key, prefs)
	}
	switch {
	case errors.Is(err, errClientPreferencesTooLarge):
		return http.StatusRequestEntityTooLarge, map[string]any{"message": "Client preferences are too large"}
	case err != nil:
		return http.StatusInternalServerError, map[string]any{"message": "Failed to write client preferences"}
	case native:
		return http.StatusOK, nil
	default:
		return http.StatusNoContent, nil
	}
}

func decodeClientPreferences(r *http.Request, native, partial bool) (map[string]any, error) {
	payload, err := decodeOptionalJSON(r)
	if err != nil {
		return nil, err
	}
	if entries, ok := payload.([]any); ok && native && !partial {
		custom := make(map[string]any, len(entries))
		for _, entry := range entries {
			pair, _ := entry.(map[string]any)
			name, value := itemText(pair, "Name"), itemText(pair, "Value")
			if name == "" {
				return nil, errors.New("invalid user setting name")
			}
			custom[name] = value
		}
		return map[string]any{"CustomPrefs": custom}, nil
	}
	prefs, ok := payload.(map[string]any)
	if !ok || prefs == nil {
		return nil, errors.New("client preferences must be an object")
	}
	// Older clients write UserSettings through a DisplayPreferences envelope.
	// Native UserSettings uses a flat dictionary and omits the envelope on reads.
	if partial {
		if value, wrapped := prefs["CustomPrefs"]; wrapped && !native {
			custom, ok := value.(map[string]any)
			if !ok {
				return nil, errors.New("CustomPrefs must be an object")
			}
			return custom, nil
		}
		return prefs, nil
	}
	if native {
		return map[string]any{"CustomPrefs": prefs}, nil
	}
	delete(prefs, "Id")
	delete(prefs, "Client")
	prefs["CustomPrefs"] = preferencesCustomFields(prefs)
	return prefs, nil
}

type preferenceMediaVisibility struct {
	ids     *IDStore
	scope   mediaAccessScope
	hidden  map[string]map[string]struct{}
	known   map[string]bool
	blocked map[string]bool
}

func (v preferenceMediaVisibility) excludes(id string, requireMapping bool) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	if known, checked := v.known[id]; checked {
		return v.blocked[id] || (requireMapping && !known)
	}
	if v.ids == nil {
		return requireMapping
	}
	resolution := v.ids.ResolveVirtualID(id)
	v.known[id] = resolution != nil
	if resolution == nil {
		return requireMapping
	}
	for _, instance := range authorizedMediaInstances(v.scope, resolution) {
		if _, hidden := v.hidden[instance.ServerID][instance.OriginalID]; !hidden {
			return false
		}
	}
	v.blocked[id] = true
	return true
}

func (v preferenceMediaVisibility) hasBlockedReference(text string) bool {
	for _, id := range fallbackVirtualIDPattern.FindAllString(text, -1) {
		if v.excludes(id, false) {
			return true
		}
	}
	return false
}

func isPreferenceLibraryList(key string) bool {
	switch strings.ToLower(key) {
	case "orderedviews", "latestitemsexcludes", "mymediaexcludes", "groupedfolders", "channelids",
		"includedfolders", "excludedfolders", "excludedsubfolders", "enabledfolders":
		return true
	}
	return false
}

func (v preferenceMediaVisibility) filterObject(object map[string]any) {
	for key, value := range object {
		if v.hasBlockedReference(key) {
			delete(object, key)
		} else if filtered, keep := v.filterValue(value, v.ids != nil && isPreferenceLibraryList(key), false); keep {
			object[key] = filtered
		} else {
			delete(object, key)
		}
	}
}

func (v preferenceMediaVisibility) filterValue(value any, requireMapping, inSlice bool) (any, bool) {
	switch data := value.(type) {
	case map[string]any:
		if requireMapping {
			return nil, false
		}
		v.filterObject(data)
	case []any:
		filtered := make([]any, 0, len(data))
		for _, entry := range data {
			if entry, keep := v.filterValue(entry, requireMapping, true); keep {
				filtered = append(filtered, entry)
			}
		}
		return filtered, true
	case string:
		if requireMapping || v.hasBlockedReference(data) {
			if strings.HasPrefix(strings.TrimSpace(data), "[") {
				var entries []any
				if json.Unmarshal([]byte(data), &entries) == nil {
					filtered, _ := v.filterValue(entries, requireMapping, false)
					payload, _ := json.Marshal(filtered)
					return string(payload), true
				}
			}
			if requireMapping || strings.Contains(data, ",") {
				parts := splitQueryList(data)
				kept := parts[:0]
				for _, id := range parts {
					if !v.hasBlockedReference(id) && (!requireMapping || !v.excludes(id, true)) {
						kept = append(kept, id)
					}
				}
				if len(kept) > 0 || (requireMapping && !inSlice) {
					return strings.Join(kept, ","), true
				}
			}
			return nil, false
		}
	default:
		if requireMapping {
			return nil, false
		}
	}
	return value, true
}
