package backend

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAdminLogsStreamRequiresAdmin(t *testing.T) {
	panelWorkspace(t)
	app, handler := newTestApp(t)
	user, err := app.UserStore.Create("regular-user", "fixture-password", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, userToken, err := app.Auth.AuthenticateUser(user, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		token string
		want  int
	}{
		{"anonymous", "", http.StatusUnauthorized},
		{"regular user", userToken, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, adminLogsStreamPath, nil)
			req.Header.Set("X-Emby-Token", tc.token)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)
			if rr.Code != tc.want || strings.HasPrefix(rr.Header().Get("Content-Type"), "text/event-stream") {
				t.Fatalf("rejected stream returned HTTP %d with %q Content-Type", rr.Code, rr.Header().Get("Content-Type"))
			}
		})
	}

	token := loginToken(t, handler, "secret")
	req := httptest.NewRequest(http.MethodGet, adminLogsStreamPath, nil)
	req.Header.Set("X-Emby-Token", token)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(struct{ http.ResponseWriter }{rr}, req)
	if rr.Code != http.StatusInternalServerError || strings.HasPrefix(rr.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatal("SSE must fail before subscribing when the underlying writer cannot flush")
	}
}

func TestAdminLogsStreamSnapshotAndLiveEntryBypassGzip(t *testing.T) {
	panelWorkspace(t)
	app, handler := newTestApp(t)
	token := loginToken(t, handler, "secret")
	if err := app.Logger.ClearFile(); err != nil {
		t.Fatal(err)
	}
	app.Logger.Debugf("older log")
	history := strings.Repeat("buffering check ", 100)
	app.Logger.Debugf("%s", history)

	stopped := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(stopped)
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+adminLogsStreamPath+"?limit=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Emby-Token", token)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream returned HTTP %d", resp.StatusCode)
	}
	for key, want := range map[string]string{
		"Content-Type": "text/event-stream; charset=utf-8", "Cache-Control": "no-store, no-transform",
		"X-Accel-Buffering": "no", "Connection": "keep-alive", "Content-Encoding": "",
	} {
		if got := resp.Header.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	scanner := bufio.NewScanner(resp.Body)
	var snapshot []LogEntry
	readAdminLogEvent(t, scanner, "snapshot", &snapshot)
	if len(snapshot) != 1 || snapshot[0].Message != history || snapshot[0].Level != "debug" {
		t.Fatal("snapshot must contain only the latest log entry for limit=1")
	}

	if err := app.Logger.ClearFile(); err != nil {
		t.Fatal(err)
	}
	app.Logger.Infof("Log file cleared by admin")
	var live LogEntry
	readAdminLogEvent(t, scanner, "entry", &live)
	if live.Message != "Log file cleared by admin" || live.Level != "info" || live.Timestamp == "" {
		t.Fatal("existing subscriber missed the post-clear log entry")
	}
	app.Logger.Debugf("new log\nwith a newline")
	readAdminLogEvent(t, scanner, "entry", &live)
	if live.Message != "new log\nwith a newline" {
		t.Fatal("entry content did not survive SSE framing")
	}

	cancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not stop after request cancellation")
	}
	app.Logger.mu.Lock()
	subscribed := len(app.Logger.subscribers)
	app.Logger.mu.Unlock()
	if subscribed != 0 {
		t.Fatalf("%d subscribers remain after disconnect", subscribed)
	}
}

func TestAdminLogsStreamCloseSubscribers(t *testing.T) {
	logger := NewLogger(LogConfig{DataDir: t.TempDir()})
	t.Cleanup(func() { _ = logger.Close() })
	_, entries, unsubscribe := logger.subscribe(0)
	defer unsubscribe()
	logger.CloseSubscribers()
	if _, ok := <-entries; ok {
		t.Fatal("expected subscriber channel to be closed on shutdown")
	}
	logger.mu.Lock()
	remaining := len(logger.subscribers)
	logger.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("%d subscribers remain after CloseSubscribers", remaining)
	}
}

func readAdminLogEvent(t *testing.T, scanner *bufio.Scanner, event string, target any) {
	t.Helper()
	if !scanner.Scan() || scanner.Text() != "event: "+event {
		t.Fatalf("wanted event %q, got %q (error %v)", event, scanner.Text(), scanner.Err())
	}
	if !scanner.Scan() || !strings.HasPrefix(scanner.Text(), "data: ") {
		t.Fatalf("wanted SSE data line (error %v)", scanner.Err())
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(scanner.Text(), "data: ")), target); err != nil {
		t.Fatal(err)
	}
	if !scanner.Scan() || scanner.Text() != "" {
		t.Fatalf("wanted blank SSE terminator (error %v)", scanner.Err())
	}
}

func TestAdminLogsStreamDropsLaggingSubscriber(t *testing.T) {
	logger := NewLogger(LogConfig{DataDir: t.TempDir()})
	t.Cleanup(func() { _ = logger.Close() })
	logger.Debugf("previous log")
	snapshot, entries, unsubscribe := logger.subscribe(0)
	defer unsubscribe()
	if snapshot == nil || len(snapshot) != 0 {
		t.Fatal("zero history limit must produce an empty array")
	}

	writesDone := make(chan struct{})
	go func() {
		defer close(writesDone)
		for i := 0; i <= logSubscriberBuffer; i++ {
			logger.Debugf("entry %d", i)
		}
	}()
	select {
	case <-writesDone:
	case <-time.After(2 * time.Second):
		t.Fatal("slow subscriber blocked logging")
	}
	for i := 0; i < logSubscriberBuffer; i++ {
		if entry, ok := <-entries; !ok || entry.Message != fmt.Sprintf("entry %d", i) {
			t.Fatalf("subscriber lost ordering before its buffer filled at %d", i)
		}
	}
	if _, ok := <-entries; ok {
		t.Fatal("lagging subscriber was not disconnected")
	}
	if history := logger.Entries(1); len(history) != 1 || history[0].Message != fmt.Sprintf("entry %d", logSubscriberBuffer) {
		t.Fatal("overflow entry is missing from the history buffer")
	}
}
