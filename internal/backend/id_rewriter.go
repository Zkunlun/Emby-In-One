package backend

import "strings"

var simpleIDFields = map[string]struct{}{
	"Id":                    {},
	"ItemId":                {},
	"ParentId":              {},
	"SeriesId":              {},
	"SeasonId":              {},
	"MediaSourceId":         {},
	"PlaylistItemId":        {},
	"DisplayPreferencesId":  {},
	"ParentLogoItemId":      {},
	"ParentBackdropItemId":  {},
	"ParentThumbItemId":     {},
	"ChannelId":             {},
	"AlbumId":               {},
	"ArtistId":              {},
	"PlaylistId":            {},
	"CollectionId":          {},
	"BoxSetId":              {},
	"ThemeSongId":           {},
	"ThemeVideoId":          {},
	"InternalId":            {},
	"TopParentId":           {},
	"BaseItemId":            {},
	"CollectionItemId":      {},
	"LiveStreamId":          {},
	"LibraryItemId":         {},
	"PresentationUniqueKey": {},
	"RemoteId":              {},
	"StreamId":              {},
}

// Bind a view's preferences to the same source item used for visibility checks.
// Some upstreams supply a separate preference ID that cannot identify the view.
func bindLibraryDisplayPreferencesID(item map[string]any) {
	if !isLibraryViewType(itemText(item, "Type")) || itemText(item, "DisplayPreferencesId") == "" {
		return
	}
	if id := itemID(item); id != "" && id != "0" {
		item["DisplayPreferencesId"] = id
	}
}

func rewriteResponseIDs(value any, serverID string, idStore *IDStore, proxyServerID, proxyUserID string) any {
	var originalIDs []string
	walkResponseIDs(value, proxyServerID, proxyUserID, func(id string) string {
		originalIDs = append(originalIDs, id)
		return id
	}, true)
	if len(originalIDs) == 0 {
		return value
	}
	virtualIDs := idStore.GetOrCreateVirtualIDsBatch(serverID, originalIDs)
	return walkResponseIDs(value, proxyServerID, proxyUserID, func(id string) string {
		return virtualIDs[id]
	}, false)
}

func walkResponseIDs(value any, proxyServerID, proxyUserID string, resolve func(string) string, collect bool) any {
	switch typed := value.(type) {
	case []any:
		for i := range typed {
			typed[i] = walkResponseIDs(typed[i], proxyServerID, proxyUserID, resolve, collect)
		}
		return typed
	case map[string]any:
		if collect {
			bindLibraryDisplayPreferencesID(typed)
		}
		for key, raw := range typed {
			switch key {
			case "ServerId":
				if _, ok := raw.(string); ok {
					typed[key] = proxyServerID
				}
				continue
			case "UserId":
				if text, ok := raw.(string); ok {
					if proxyUserID != "" {
						typed[key] = proxyUserID
					} else if text != "" {
						typed[key] = resolve(text)
					}
				}
				continue
			case "SessionId", "PlaySessionId":
				if text, ok := raw.(string); ok && text != "" {
					typed[key] = resolve(text)
				}
				continue
			case "ImageTags", "BackdropImageTags", "ParentBackdropImageTags", "ImageBlurHashes":
				continue
			case "UserData":
				if block, ok := raw.(map[string]any); ok {
					if itemID, ok := block["ItemId"].(string); ok && itemID != "" {
						block["ItemId"] = resolve(itemID)
					}
				}
				// The UserData block carries a single ID field (ItemId); recursing into it would
				// rewrite the virtual ID we just minted a second time (Node reference does the same).
				continue
			}

			if _, ok := simpleIDFields[key]; ok {
				if text, ok := raw.(string); ok && text != "" && text != "0" {
					typed[key] = resolve(text)
				}
				continue
			}

			if key == "Trickplay" {
				if block, ok := raw.(map[string]any); ok {
					if collect {
						for oldKey := range block {
							resolve(oldKey)
						}
					} else {
						rewritten := make(map[string]any, len(block))
						for oldKey, blockValue := range block {
							rewritten[resolve(oldKey)] = blockValue
						}
						typed[key] = rewritten
					}
				}
				continue
			}

			typed[key] = walkResponseIDs(raw, proxyServerID, proxyUserID, resolve, collect)
		}
		return typed
	default:
		return value
	}
}

func rewriteIDQueryValues(values map[string][]string, idStore *IDStore) (map[string][]string, string, bool) {
	if values == nil {
		return map[string][]string{}, "", false
	}
	out := map[string][]string{}
	serverID := ""
	serverDetected := false
	for key, rawValues := range values {
		cloned := append([]string(nil), rawValues...)
		for i, raw := range cloned {
			if _, ok := simpleIDFields[key]; ok || key == "PlaySessionId" || key == "SessionId" || strings.EqualFold(key, "MediaSourceId") {
				if resolved := idStore.ResolveVirtualID(raw); resolved != nil {
					cloned[i] = resolved.OriginalID
					if !serverDetected {
						serverID = resolved.ServerID
						serverDetected = true
					}
				}
			}
		}
		out[key] = cloned
	}
	return out, serverID, serverDetected
}
