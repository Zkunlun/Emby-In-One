package backend

import (
	"context"
	"errors"
	"net/http"
)

type uaProfileUpstream struct {
	ServerID   string `json:"serverId"`
	ServerName string `json:"serverName"`
}

type adminUAProfile struct {
	uaProfile
	UsedBy []uaProfileUpstream `json:"usedBy"`
}

func (a *App) handleAdminUALibrary(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	a.watchLifecycleMu.RLock()
	defer a.watchLifecycleMu.RUnlock()
	references := make(map[string][]uaProfileUpstream)
	for _, source := range a.ConfigStore.Snapshot().Upstream {
		if source.SpoofClient == "resident" {
			id := source.ResidentProfileID
			references[id] = append(references[id], uaProfileUpstream{source.ID, source.Name})
		}
	}
	profiles := a.UALibrary.list()
	items := make([]adminUAProfile, 0, len(profiles))
	for _, profile := range profiles {
		usedBy := references[profile.ID]
		if usedBy == nil {
			usedBy = []uaProfileUpstream{}
		}
		items = append(items, adminUAProfile{uaProfile: profile, UsedBy: usedBy})
	}
	writeJSON(w, http.StatusOK, items)
}

func writeUAProfileError(w http.ResponseWriter, err error) {
	var validation *httpError
	switch {
	case errors.Is(err, errUAProfileDuplicate):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	case errors.Is(err, errUAProfileNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
	case errors.As(err, &validation):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Failed to save UA profile"})
	}
}

func (a *App) handleAdminUACreate(w http.ResponseWriter, r *http.Request) {
	var body uaProfileInput
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid request body"})
		return
	}
	profile, err := a.UALibrary.save("", body)
	if err != nil {
		writeUAProfileError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, profile)
}

func residentUpstreamIDs(cfg Config, profileID string) []string {
	var ids []string
	for _, source := range cfg.Upstream {
		if source.SpoofClient == "resident" && source.ResidentProfileID == profileID {
			ids = append(ids, source.ID)
		}
	}
	return ids
}

func (a *App) updateUAProfile(id string, input uaProfileInput) (uaProfile, []*UpstreamClient, error) {
	a.grantCapacityMu.Lock()
	defer a.grantCapacityMu.Unlock()
	cfg := a.ConfigStore.Snapshot()
	affected := residentUpstreamIDs(cfg, id)
	if len(affected) == 0 {
		profile, err := a.UALibrary.save(id, input)
		return profile, nil, err
	}

	a.watchLifecycleMu.Lock()
	defer a.watchLifecycleMu.Unlock()
	profile, err := a.UALibrary.save(id, input)
	if err != nil {
		return uaProfile{}, nil, err
	}
	a.Upstream.Reload(cfg)
	a.resumeCountsSourcesLocked()
	clients := make([]*UpstreamClient, 0, len(affected))
	for _, source := range affected {
		if client := a.Upstream.ClientByID(source); client != nil {
			clients = append(clients, client)
		}
	}
	return profile, clients, nil
}

func (a *App) handleAdminUAUpdate(w http.ResponseWriter, r *http.Request) {
	var body uaProfileInput
	if err := decodeJSONBody(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid request body"})
		return
	}
	profile, clients, err := a.updateUAProfile(r.PathValue("id"), body)
	if err != nil {
		writeUAProfileError(w, err)
		return
	}
	if len(clients) != 0 {
		go func() {
			for _, client := range clients {
				client.Login(context.Background(), nil, a.Identity)
			}
		}()
	}
	writeJSON(w, http.StatusOK, profile)
}

func (a *App) handleAdminUADelete(w http.ResponseWriter, r *http.Request) {
	a.grantCapacityMu.Lock()
	defer a.grantCapacityMu.Unlock()
	id := r.PathValue("id")
	if len(residentUpstreamIDs(a.ConfigStore.Snapshot(), id)) != 0 {
		writeJSON(w, http.StatusConflict, map[string]string{"code": "UA_PROFILE_IN_USE", "error": "UA profile is in use"})
		return
	}
	if err := a.UALibrary.remove(id); err != nil {
		writeUAProfileError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}
