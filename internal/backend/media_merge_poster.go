package backend

import (
	"maps"
	"slices"
)

type mergePosterObservation struct {
	id, server string
	item       map[string]any
}

type primaryPosterDonor struct {
	mergePosterObservation
	tag string
}

func primaryImageTag(item map[string]any) string {
	switch tags := item["ImageTags"].(type) {
	case map[string]any:
		if tag := itemText(tags, "Primary"); tag != "" {
			return tag
		}
	case map[string]string:
		if tag := tags["Primary"]; tag != "" {
			return tag
		}
	}
	return itemText(item, "PrimaryImageTag")
}

// completeMergePosters uses the items fetched for this response. The ID store
// retains per-source routing hints for later image requests.
func (a *App) completeMergePosters(reqCtx *RequestContext, order map[string]int, observations []mergePosterObservation, winner func(string) map[string]any) {
	if reqCtx == nil || len(observations) == 0 {
		return
	}
	a.watchLifecycleMu.RLock()
	defer a.watchLifecycleMu.RUnlock()
	scope := a.mediaAccessScopeLocked(reqCtx)
	donors := make(map[string]primaryPosterDonor)
	for _, sibling := range observations {
		if !slices.Contains(scope.onlineServerIDs, sibling.server) {
			continue
		}
		tag := primaryImageTag(sibling.item)
		a.IDStore.RecordPrimaryPosterTag(sibling.id, sibling.server, tag)
		current, exists := donors[sibling.id]
		if tag != "" && (!exists || order[sibling.server] < order[current.server]) {
			donors[sibling.id] = primaryPosterDonor{mergePosterObservation: sibling, tag: tag}
		}
	}
	for id, donor := range donors {
		if item := winner(id); item != nil && primaryImageTag(item) == "" {
			fillPrimaryPoster(item, donor.item, donor.tag)
		}
	}
}

func fillPrimaryPoster(winner, donor map[string]any, tag string) {
	tags := copyPosterMap(winner["ImageTags"])
	tags["Primary"] = tag
	winner["ImageTags"] = tags

	if itemText(donor, "PrimaryImageTag") != "" && itemText(winner, "PrimaryImageTag") == "" {
		winner["PrimaryImageTag"] = tag
	}
	if itemNumber(winner, "PrimaryImageAspectRatio") <= 0 && itemNumber(donor, "PrimaryImageAspectRatio") > 0 {
		winner["PrimaryImageAspectRatio"] = donor["PrimaryImageAspectRatio"]
	}

	var primary any
	switch hashes := donor["ImageBlurHashes"].(type) {
	case map[string]any:
		primary = hashes["Primary"]
	case map[string]map[string]string:
		primary = hashes["Primary"]
	}
	var hash string
	switch values := primary.(type) {
	case map[string]any:
		hash = itemText(values, tag)
	case map[string]string:
		hash = values[tag]
	}
	if hash != "" {
		hashes := copyPosterMap(winner["ImageBlurHashes"])
		hashes["Primary"] = map[string]any{tag: hash}
		winner["ImageBlurHashes"] = hashes
	}
}

func copyPosterMap(value any) map[string]any {
	result := make(map[string]any)
	switch original := value.(type) {
	case map[string]any:
		maps.Copy(result, original)
	case map[string]string:
		for key, value := range original {
			result[key] = value
		}
	case map[string]map[string]string:
		for key, values := range original {
			result[key] = values
		}
	}
	return result
}
