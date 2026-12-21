package backend

import (
	"context"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var requiredMediaCounts = [...]string{"MovieCount", "SeriesCount", "EpisodeCount"}

var officialOptionalCounts = [...]string{
	"AlbumCount", "ArtistCount", "BookCount", "BoxSetCount", "GameCount",
	"GameSystemCount", "ItemCount", "MusicVideoCount", "ProgramCount", "SongCount",
	"TrailerCount",
}

func (a *App) handleItemsCounts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	reqCtx := requestContextFrom(r.Context())
	for key, values := range r.URL.Query() {
		if !strings.EqualFold(key, "UserId") {
			continue
		}
		for _, userID := range values {
			if userID != "" && !IsCurrentUserAlias(userID, reqCtx, upstreamAuthSnapshot{}, reqCtx.Identifiers) {
				writeJSON(w, http.StatusForbidden, map[string]string{"message": "Forbidden"})
				return
			}
		}
	}

	clients := a.aggregatedClients(reqCtx)
	if len(clients) == 0 {
		writeJSON(w, http.StatusOK, map[string]int64{"MovieCount": 0, "SeriesCount": 0, "EpisodeCount": 0})
		return
	}
	ctx := r.Context()
	if timeout := a.ConfigStore.Snapshot().Timeouts.Global; timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(timeout)*time.Millisecond)
		defer cancel()
	}
	results := fanOutClients(clients, func(client *UpstreamClient) map[string]int64 {
		return a.fetchMediaCounts(ctx, reqCtx, client)
	})
	if r.Context().Err() != nil {
		return
	}
	if !a.currentRequestAuthorized(reqCtx) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "Authentication required"})
		return
	}

	// Each upstream field fits in int64. The sum across upstreams may be wider.
	var totals map[string]*big.Int
	for _, counts := range results {
		if counts == nil {
			continue
		}
		if totals == nil {
			totals = make(map[string]*big.Int, len(counts))
			for name, count := range counts {
				totals[name] = big.NewInt(count)
			}
			continue
		}
		// Keep optional fields only while every successful response includes them.
		for name, total := range totals {
			if count, ok := counts[name]; ok {
				total.Add(total, big.NewInt(count))
			} else {
				delete(totals, name)
			}
		}
	}
	if totals == nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"message": "Failed to fetch media counts from upstream"})
		return
	}
	writeJSON(w, http.StatusOK, totals)
}

func (a *App) fetchMediaCounts(ctx context.Context, reqCtx *RequestContext, client *UpstreamClient) map[string]int64 {
	query := url.Values{}
	if userID := client.clientUserID(); userID != "" {
		query.Set("UserId", userID)
	}
	payload, err := client.RequestJSON(ctx, reqCtx, a.Identity, http.MethodGet, "/Items/Counts", query, nil)
	if err != nil {
		if a.Logger != nil {
			a.Logger.Debugf("[%s] /Items/Counts request failed (%T)", client.Name, err)
		}
		return nil
	}
	fields, _ := payload.(map[string]any)
	counts := make(map[string]int64, len(requiredMediaCounts)+len(officialOptionalCounts))
	for _, name := range requiredMediaCounts {
		count, ok := numericInt64(fields[name])
		if !ok || count < 0 {
			if a.Logger != nil {
				a.Logger.Debugf("[%s] /Items/Counts response has missing or invalid %s", client.Name, name)
			}
			return nil
		}
		counts[name] = count
	}
	for _, name := range officialOptionalCounts {
		if count, ok := numericInt64(fields[name]); ok && count >= 0 {
			counts[name] = count
		}
	}
	return counts
}
