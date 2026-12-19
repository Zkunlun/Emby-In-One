package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

const adminLogsStreamPath = "/admin/api/logs/stream"

func (a *App) handleAdminLogsStream(w http.ResponseWriter, r *http.Request) {
	if !supportsLogStreamFlush(w) || a.Logger == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Log streaming unavailable"})
		return
	}
	limit := 200
	if n, err := strconv.ParseInt(r.URL.Query().Get("limit"), 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		limit = int(max(0, min(n, 1000)))
	}

	header := w.Header()
	header.Set("Content-Type", "text/event-stream; charset=utf-8")
	header.Set("Cache-Control", "no-store, no-transform")
	header.Set("Connection", "keep-alive")
	header.Set("X-Accel-Buffering", "no")

	ctx := r.Context()
	reqCtx := requestContextFrom(ctx)
	// A GET pattern also matches HEAD. Return the stream headers without subscribing.
	if r.Method == http.MethodHead {
		return
	}
	snapshot, entries, unsubscribe := a.Logger.subscribe(limit)
	defer unsubscribe()
	controller := http.NewResponseController(w)
	writeFrame := func(frame string) bool {
		// Bound writes to a stalled connection even after its subscription fills.
		if controller.SetWriteDeadline(time.Now().Add(10*time.Second)) == nil {
			defer controller.SetWriteDeadline(time.Time{})
		}
		_, err := io.WriteString(w, frame)
		return err == nil && controller.Flush() == nil
	}
	send := func(event string, payload any) bool {
		data, err := json.Marshal(payload)
		return err == nil && writeFrame(fmt.Sprintf("event: %s\ndata: %s\n\n", event, data))
	}
	if !send("snapshot", snapshot) {
		return
	}

	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case entry, ok := <-entries:
			if !ok || ctx.Err() != nil || !a.currentRequestAuthorized(reqCtx) || !send("entry", entry) {
				return
			}
		case <-heartbeat.C:
			if !a.currentRequestAuthorized(reqCtx) || !writeFrame(": ping\n\n") {
				return
			}
		}
	}
}

func supportsLogStreamFlush(w http.ResponseWriter) bool {
	for {
		// Inspect the underlying writer because audit wrappers forward Flush.
		if wrapper, ok := w.(interface{ Unwrap() http.ResponseWriter }); ok {
			w = wrapper.Unwrap()
			continue
		}
		_, ok := w.(http.Flusher)
		return ok
	}
}
