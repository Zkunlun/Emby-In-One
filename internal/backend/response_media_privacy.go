package backend

import (
	"net/http"
	"strings"
)

func sanitizeRegularMediaPayload(r *http.Request, payload any) {
	if isRegularProxyUser(r) {
		sanitizeMediaPayload(payload)
	}
}

func sanitizeMediaPayload(value any) {
	switch value := value.(type) {
	case []any:
		for _, child := range value {
			sanitizeMediaPayload(child)
		}
	case []map[string]any:
		for _, child := range value {
			sanitizeMediaPayload(child)
		}
	case map[string]any:
		delete(value, "Path")
		for _, source := range mediaSourceMaps(value["MediaSources"]) {
			delete(source, "DirectStreamUrl")
			delete(source, "TranscodingUrl")
			sanitizeMediaSourcePrivacy(source)
		}
		for _, stream := range mediaSourceMaps(value["MediaStreams"]) {
			delete(stream, "DeliveryUrl")
		}
		for _, child := range value {
			sanitizeMediaPayload(child)
		}
	}
}

func sanitizeMediaSourcePrivacy(source map[string]any) {
	delete(source, "Path")
	delete(source, "RequiredHttpHeaders")
	if strings.EqualFold(itemText(source, "Protocol"), "Http") {
		source["Protocol"] = "File"
	}
	name := strings.TrimSpace(itemText(source, "Name"))
	lowerName := strings.ToLower(name)
	if strings.HasPrefix(lowerName, "http://") || strings.HasPrefix(lowerName, "https://") {
		suffix := ""
		if i := strings.LastIndex(name, " ["); i >= 0 && strings.HasSuffix(name, "]") {
			suffix = name[i:]
		}
		source["Name"] = "Version" + suffix
	}
	for _, stream := range mediaSourceMaps(source["MediaStreams"]) {
		delete(stream, "Path")
	}
}
