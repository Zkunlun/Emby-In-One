package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newAuthRetryTestPool(t *testing.T, handler http.Handler) (*UpstreamPool, *UpstreamClient) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	cfg := Config{
		Timeouts: TimeoutsConfig{API: 5000, Login: 5000, HealthCheck: 5000},
		Upstream: []UpstreamConfig{{
			ID:          "up-1",
			Name:        "Up1",
			URL:         srv.URL,
			Username:    "u1",
			Password:    "p1",
			SpoofClient: "none",
		}},
	}
	pool := NewUpstreamPool(cfg, nil)
	t.Cleanup(func() { pool.stopHealthChecks() })
	client := pool.GetClient(0)
	client.setOnline("tok-1", "user-1")
	return pool, client
}

func TestUpstreamAuthRecoveryRetriesOnceWithNewToken(t *testing.T) {
	var loginCalls atomic.Int32
	var apiCalls atomic.Int32
	var seenTokens []string
	var mu sync.Mutex

	_, client := newAuthRetryTestPool(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			loginCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-2",
				"User":        map[string]any{"Id": "user-1"},
			})
		case "/Items/123":
			tok := r.Header.Get("X-Emby-Token")
			mu.Lock()
			seenTokens = append(seenTokens, tok)
			mu.Unlock()
			apiCalls.Add(1)
			if tok == "tok-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "123", "Ok": true})
		default:
			http.NotFound(w, r)
		}
	}))

	resp, err := client.doRequest(context.Background(), nil, http.MethodGet, "/Items/123", nil, nil, nil, false)
	if err != nil {
		t.Fatalf("doRequest error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if loginCalls.Load() != 1 {
		t.Fatalf("loginCalls = %d, want 1", loginCalls.Load())
	}
	if apiCalls.Load() != 2 {
		t.Fatalf("apiCalls = %d, want 2", apiCalls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenTokens) != 2 || seenTokens[0] != "tok-1" || seenTokens[1] != "tok-2" {
		t.Fatalf("seenTokens = %v, want [tok-1 tok-2]", seenTokens)
	}
}

func TestUpstreamAuthRecoveryConcurrentSingleflight(t *testing.T) {
	const workers = 4
	var loginCalls atomic.Int32
	var apiCalls atomic.Int32
	loginEntered := make(chan struct{}, workers)
	initial401s := make(chan struct{}, workers)
	releaseLogin := make(chan struct{})
	var releaseLoginOnce sync.Once
	unlockLogin := func() { releaseLoginOnce.Do(func() { close(releaseLogin) }) }

	_, client := newAuthRetryTestPool(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			loginCalls.Add(1)
			loginEntered <- struct{}{}
			<-releaseLogin
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-2",
				"User":        map[string]any{"Id": "user-1"},
			})
		case "/Items/shared":
			apiCalls.Add(1)
			if r.Header.Get("X-Emby-Token") == "tok-1" {
				w.WriteHeader(http.StatusUnauthorized)
				initial401s <- struct{}{}
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(unlockLogin)

	var wg sync.WaitGroup
	statuses := make([]int, workers)
	errs := make([]error, workers)
	start := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			resp, err := client.doRequest(context.Background(), nil, http.MethodGet, "/Items/shared", nil, nil, nil, false)
			errs[idx] = err
			if resp != nil {
				statuses[idx] = resp.StatusCode
				_ = resp.Body.Close()
			}
		}(i)
	}
	close(start)

	select {
	case <-loginEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for recovery login")
	}
	for i := 0; i < workers; i++ {
		select {
		case <-initial401s:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for initial 401 %d/%d", i+1, workers)
		}
	}
	unlockLogin()
	wg.Wait()

	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d error: %v", i, errs[i])
		}
		if statuses[i] != http.StatusNoContent {
			t.Fatalf("worker %d status = %d, want 204", i, statuses[i])
		}
	}
	if loginCalls.Load() != 1 {
		t.Fatalf("loginCalls = %d, want 1 (singleflight)", loginCalls.Load())
	}
	if apiCalls.Load() != workers*2 {
		t.Fatalf("apiCalls = %d, want %d", apiCalls.Load(), workers*2)
	}
}

func TestUpstreamAuthRecoverySameTokenDoesNotRetry(t *testing.T) {
	var loginCalls atomic.Int32
	var apiCalls atomic.Int32

	_, client := newAuthRetryTestPool(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			loginCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-1",
				"User":        map[string]any{"Id": "user-1"},
			})
		case "/Items/forbidden":
			apiCalls.Add(1)
			w.WriteHeader(http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))

	resp, err := client.doRequest(context.Background(), nil, http.MethodGet, "/Items/forbidden", nil, nil, nil, false)
	if err != nil {
		t.Fatalf("doRequest error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
	if loginCalls.Load() != 1 {
		t.Fatalf("loginCalls = %d, want 1", loginCalls.Load())
	}
	if apiCalls.Load() != 1 {
		t.Fatalf("apiCalls = %d, want 1 (must not retry when token unchanged)", apiCalls.Load())
	}
}

func TestUpstreamAuthRecoveryFailedLoginDoesNotRetry(t *testing.T) {
	var loginCalls atomic.Int32
	var apiCalls atomic.Int32

	_, client := newAuthRetryTestPool(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			loginCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		case "/Items/expired":
			apiCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}))

	resp, err := client.doRequest(context.Background(), nil, http.MethodGet, "/Items/expired", nil, nil, nil, false)
	if err != nil {
		t.Fatalf("doRequest error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	if loginCalls.Load() != 1 {
		t.Fatalf("loginCalls = %d, want 1", loginCalls.Load())
	}
	if apiCalls.Load() != 1 {
		t.Fatalf("apiCalls = %d, want 1", apiCalls.Load())
	}
}

func TestUpstreamAuthRecoveryStopsWhenContextCanceled(t *testing.T) {
	loginStarted := make(chan struct{})
	releaseLogin := make(chan struct{})
	defer close(releaseLogin)

	_, client := newAuthRetryTestPool(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			close(loginStarted)
			<-releaseLogin
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-2",
				"User":        map[string]any{"Id": "user-1"},
			})
		case "/Items/slow":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var respStatus int
	var reqErr error
	go func() {
		defer close(done)
		resp, err := client.doRequest(ctx, nil, http.MethodGet, "/Items/slow", nil, nil, nil, false)
		reqErr = err
		if resp != nil {
			respStatus = resp.StatusCode
			_ = resp.Body.Close()
		}
	}()

	select {
	case <-loginStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for login to start")
	}
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("doRequest hung after caller context cancellation during recovery")
	}
	if reqErr != nil {
		t.Fatalf("unexpected error: %v", reqErr)
	}
	if respStatus != http.StatusUnauthorized {
		t.Fatalf("status = %d, want original 401", respStatus)
	}
}

// TestUpstreamAuthRecoveryJoinsInFlightAfterObservationBump deterministically
// reproduces the I1 race window without time.Sleep: login #1 has already called
// advanceAuthObservation() and is blocked inside the HTTP login handler while
// request #2 receives 401 with the pre-login observation. Request #2 must still
// join authDone rather than missing singleflight and returning the stale 401.
func TestUpstreamAuthRecoveryJoinsInFlightAfterObservationBump(t *testing.T) {
	var loginCalls atomic.Int32
	var apiCalls atomic.Int32
	var firstItemSeen atomic.Bool

	req2Entered := make(chan struct{})
	loginEntered := make(chan struct{})
	releaseLogin := make(chan struct{})
	var req2Once, loginOnce, releaseOnce sync.Once
	markReq2Entered := func() { req2Once.Do(func() { close(req2Entered) }) }
	markLoginEntered := func() { loginOnce.Do(func() { close(loginEntered) }) }
	unlockLogin := func() { releaseOnce.Do(func() { close(releaseLogin) }) }

	_, client := newAuthRetryTestPool(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			loginCalls.Add(1)
			markLoginEntered()
			<-releaseLogin
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "tok-2",
				"User":        map[string]any{"Id": "user-1"},
			})
		case "/Items/race-check":
			apiCalls.Add(1)
			if r.Header.Get("X-Emby-Token") != "tok-1" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if firstItemSeen.CompareAndSwap(false, true) {
				// First request waits until request #2 has also snapshotted obsBefore.
				<-req2Entered
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			markReq2Entered()
			// Second request waits until login #1 has already bumped apiObservation.
			<-loginEntered
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		markReq2Entered()
		markLoginEntered()
		unlockLogin()
	})

	_, obsBefore := client.observedAuthSnapshot()

	var wg sync.WaitGroup
	statuses := make([]int, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			resp, err := client.doRequest(context.Background(), nil, http.MethodGet, "/Items/race-check", nil, nil, nil, false)
			errs[idx] = err
			if resp != nil {
				statuses[idx] = resp.StatusCode
				_ = resp.Body.Close()
			}
		}(i)
	}

	select {
	case <-loginEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for login #1 to enter HTTP handler")
	}

	// Login #1 called advanceAuthObservation() before hitting the HTTP handler.
	_, obsDuring := client.observedAuthSnapshot()
	if obsDuring == obsBefore {
		t.Fatalf("expected apiObservation to advance before login handler, stayed %d", obsDuring)
	}

	// Deterministic check of the exact race condition: stale obsBefore while login is in flight.
	done, started, retryNow := client.beginOrJoinAuthRecoveryForRetry(obsBefore, "tok-1", client.loginRetryNow(), true)
	if done == nil || started || retryNow {
		t.Fatalf("beginOrJoinAuthRecoveryForRetry(stale obs) = (done=%v, started=%v, retryNow=%v), want (non-nil, false, false)", done != nil, started, retryNow)
	}

	unlockLogin()
	wg.Wait()

	for i := 0; i < 2; i++ {
		if errs[i] != nil {
			t.Fatalf("request %d error: %v", i, errs[i])
		}
		if statuses[i] != http.StatusNoContent {
			t.Fatalf("request %d status = %d, want 204", i, statuses[i])
		}
	}
	if loginCalls.Load() != 1 {
		t.Fatalf("loginCalls = %d, want 1", loginCalls.Load())
	}
	if apiCalls.Load() != 4 {
		t.Fatalf("apiCalls = %d, want 4 (two 401s + two retries)", apiCalls.Load())
	}
}

func TestUpstreamAuthRecoveryDeniesReplayWhenRevokedDuringLogin(t *testing.T) {
	cases := []struct {
		name   string
		revoke func(t *testing.T, app *App, userID, serverID string)
	}{
		{
			name: "user_disabled_during_recovery",
			revoke: func(t *testing.T, app *App, userID, _ string) {
				t.Helper()
				disabled := false
				if err := app.UserStore.Update(userID, nil, nil, &disabled, nil); err != nil {
					t.Fatalf("disable user: %v", err)
				}
			},
		},
		{
			name: "server_grant_revoked_during_recovery",
			revoke: func(t *testing.T, app *App, userID, _ string) {
				t.Helper()
				empty := []string{}
				if err := app.UserStore.Update(userID, nil, nil, nil, &empty); err != nil {
					t.Fatalf("revoke server grant: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var blockLogin atomic.Bool
			loginEntered := make(chan struct{})
			releaseLogin := make(chan struct{})
			var loginOnce, releaseOnce sync.Once
			markLoginEntered := func() { loginOnce.Do(func() { close(loginEntered) }) }
			unlockLogin := func() { releaseOnce.Do(func() { close(releaseLogin) }) }
			var replayWithNewToken atomic.Int32
			var initialCalls atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/Users/AuthenticateByName":
					if blockLogin.Load() {
						markLoginEntered()
						<-releaseLogin
						_ = json.NewEncoder(w).Encode(map[string]any{
							"AccessToken": "tok-2",
							"User":        map[string]any{"Id": "user-1"},
						})
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"AccessToken": "tok-1",
						"User":        map[string]any{"Id": "user-1"},
					})
				case "/Users/user-1/FavoriteItems/item-1":
					if r.Header.Get("X-Emby-Token") == "tok-2" {
						replayWithNewToken.Add(1)
						w.WriteHeader(http.StatusNoContent)
						return
					}
					initialCalls.Add(1)
					w.WriteHeader(http.StatusUnauthorized)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			t.Cleanup(unlockLogin)

			withTempAppConfig(t, singleUpstreamConfig(srv.URL), func(app *App, handler http.Handler) {
				client := app.Upstream.GetClient(0)
				if client == nil {
					t.Fatal("expected upstream client")
				}
				userToken := createRegularUser(t, handler)
				info := app.Auth.ValidateToken(userToken)
				if info == nil {
					t.Fatal("expected valid regular user token")
				}
				reqCtx := &RequestContext{
					ProxyToken: userToken,
					ProxyUser:  info,
				}
				blockLogin.Store(true)

				done := make(chan error, 1)
				go func() {
					resp, err := client.doRequest(context.Background(), reqCtx, http.MethodPost, "/Users/user-1/FavoriteItems/item-1", nil, nil, nil, false)
					if resp != nil {
						_ = resp.Body.Close()
					}
					done <- err
				}()

				select {
				case <-loginEntered:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for recovery login")
				}

				tc.revoke(t, app, info.UserID, client.ID)
				unlockLogin()

				select {
				case err := <-done:
					if !errors.Is(err, errMediaAccessDenied) {
						t.Fatalf("doRequest err = %v, want errMediaAccessDenied", err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for doRequest to finish")
				}

				if initialCalls.Load() != 1 {
					t.Fatalf("initialCalls = %d, want 1", initialCalls.Load())
				}
				if replayWithNewToken.Load() != 0 {
					t.Fatalf("replayWithNewToken = %d, want 0 (must not replay after revocation)", replayWithNewToken.Load())
				}
			})
		})
	}
}

func TestUpstreamAuthRecoveryRedactsUserStateMutationErrorLog(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"/Users/secret-uid/PlayedItems/secret-item", "/Users/{uid}/PlayedItems/{id}"},
		{"/Users/secret-uid/PlayedItems/secret-item/Delete", "/Users/{uid}/PlayedItems/{id}/Delete"},
		{"/Users/secret-uid/FavoriteItems/secret-item", "/Users/{uid}/FavoriteItems/{id}"},
		{"/Users/secret-uid/Items/secret-item/UserData", "/Users/{uid}/Items/{id}/UserData"},
		{"/users/secret-uid/userdata", "/Users/{uid}/UserData"},
	}
	for _, tc := range cases {
		got, ok := redactedUserStateMutationRoute(tc.path)
		if !ok || got != tc.want {
			t.Fatalf("redactedUserStateMutationRoute(%q) = (%q, %v), want (%q, true)", tc.path, got, ok, tc.want)
		}
		if !isUserStateMutationPath(tc.path) {
			t.Fatalf("isUserStateMutationPath(%q) = false, want true", tc.path)
		}
	}

	logger := NewLogger(LogConfig{DataDir: t.TempDir()})
	t.Cleanup(func() { _ = logger.Close() })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := srv.URL
	srv.Close()

	cfg := Config{
		Timeouts: TimeoutsConfig{API: 2000, Login: 2000, HealthCheck: 2000},
		Upstream: []UpstreamConfig{{
			ID:          "up-1",
			Name:        "Up1",
			URL:         deadURL,
			Username:    "u1",
			Password:    "p1",
			SpoofClient: "none",
		}},
	}
	client := newUpstreamClient(cfg, cfg.Upstream[0], 0, logger, nil)
	client.setOnline("tok-secret", "real-upstream-uid-123")

	_, err := client.doRequest(context.Background(), nil, http.MethodPost, "/Users/real-upstream-uid-123/FavoriteItems/secret-item-456", nil, nil, nil, false)
	if err == nil {
		t.Fatal("expected transport error against closed server")
	}

	entries := logger.Entries(20)
	foundError := false
	for _, entry := range entries {
		if entry.Level != "error" {
			continue
		}
		foundError = true
		for _, forbidden := range []string{deadURL, "real-upstream-uid-123", "secret-item-456", "tok-secret"} {
			if strings.Contains(entry.Message, forbidden) {
				t.Fatalf("error log leaked %q: %s", forbidden, entry.Message)
			}
		}
		if !strings.Contains(entry.Message, "/Users/{uid}/FavoriteItems/{id}") {
			t.Fatalf("error log missing redacted route: %s", entry.Message)
		}
	}
	if !foundError {
		t.Fatalf("expected error log entry, got %+v", entries)
	}
}

type authRetryRoundTripperFunc func(*http.Request) (*http.Response, error)

func (f authRetryRoundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type blockingDrainReadCloser struct {
	inner       io.ReadCloser
	readOnce    sync.Once
	onRead      func()
	releaseRead <-chan struct{}
	closeOnce   sync.Once
	onClose     func()
}

func (b *blockingDrainReadCloser) Read(p []byte) (int, error) {
	b.readOnce.Do(func() {
		if b.onRead != nil {
			b.onRead()
		}
	})
	<-b.releaseRead
	return b.inner.Read(p)
}

func (b *blockingDrainReadCloser) Close() error {
	err := b.inner.Close()
	b.closeOnce.Do(func() {
		if b.onClose != nil {
			b.onClose()
		}
	})
	return err
}

func TestUpstreamAuthRecoveryDeniesReplayWhenRevokedDuringBodyDrain(t *testing.T) {
	cases := []struct {
		name   string
		revoke func(t *testing.T, app *App, userID, serverID string)
	}{
		{
			name: "user_disabled_during_body_drain",
			revoke: func(t *testing.T, app *App, userID, _ string) {
				t.Helper()
				disabled := false
				if err := app.UserStore.Update(userID, nil, nil, &disabled, nil); err != nil {
					t.Fatalf("disable user: %v", err)
				}
			},
		},
		{
			name: "server_grant_revoked_during_body_drain",
			revoke: func(t *testing.T, app *App, userID, _ string) {
				t.Helper()
				empty := []string{}
				if err := app.UserStore.Update(userID, nil, nil, nil, &empty); err != nil {
					t.Fatalf("revoke server grant: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var recoveryActive atomic.Bool
			var bodyClosed atomic.Bool
			var authCheckedAfterClose atomic.Bool
			var authCheckCalls atomic.Int32
			var replayWithNewToken atomic.Int32
			var initialCalls atomic.Int32

			readEntered := make(chan struct{})
			releaseRead := make(chan struct{})
			var readEnteredOnce, releaseReadOnce sync.Once
			markReadEntered := func() { readEnteredOnce.Do(func() { close(readEntered) }) }
			unlockRead := func() { releaseReadOnce.Do(func() { close(releaseRead) }) }

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/Users/AuthenticateByName":
					if recoveryActive.Load() {
						_ = json.NewEncoder(w).Encode(map[string]any{
							"AccessToken": "tok-2",
							"User":        map[string]any{"Id": "user-1"},
						})
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"AccessToken": "tok-1",
						"User":        map[string]any{"Id": "user-1"},
					})
				case "/Users/user-1/FavoriteItems/item-1":
					if r.Header.Get("X-Emby-Token") == "tok-2" {
						replayWithNewToken.Add(1)
						w.WriteHeader(http.StatusNoContent)
						return
					}
					initialCalls.Add(1)
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte("unauthorized-body"))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			t.Cleanup(unlockRead)

			withTempAppConfig(t, singleUpstreamConfig(srv.URL), func(app *App, handler http.Handler) {
				client := app.Upstream.GetClient(0)
				if client == nil {
					t.Fatal("expected upstream client")
				}
				baseRT := client.httpClient.Transport
				if baseRT == nil {
					baseRT = http.DefaultTransport
				}
				client.httpClient.Transport = authRetryRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
					resp, err := baseRT.RoundTrip(req)
					if err == nil && resp != nil && resp.StatusCode == http.StatusUnauthorized && req.URL.Path == "/Users/user-1/FavoriteItems/item-1" {
						resp.Body = &blockingDrainReadCloser{
							inner:       resp.Body,
							onRead:      markReadEntered,
							releaseRead: releaseRead,
							onClose:     func() { bodyClosed.Store(true) },
						}
					}
					return resp, err
				})

				client.mu.RLock()
				origAuth := client.canRetryRequest
				client.mu.RUnlock()
				if origAuth == nil {
					t.Fatal("expected retry authorizer to be configured")
				}
				app.Upstream.SetRetryAuthorizer(func(rc *RequestContext, serverID string) bool {
					authCheckCalls.Add(1)
					authCheckedAfterClose.Store(bodyClosed.Load())
					return origAuth(rc, serverID)
				})

				userToken := createRegularUser(t, handler)
				info := app.Auth.ValidateToken(userToken)
				if info == nil {
					t.Fatal("expected valid regular user token")
				}
				reqCtx := &RequestContext{
					ProxyToken: userToken,
					ProxyUser:  info,
				}
				recoveryActive.Store(true)

				done := make(chan error, 1)
				go func() {
					resp, err := client.doRequest(context.Background(), reqCtx, http.MethodPost, "/Users/user-1/FavoriteItems/item-1", nil, nil, nil, false)
					if resp != nil {
						_ = resp.Body.Close()
					}
					done <- err
				}()

				// readEntered only fires on the client side after recoverAuthForRetry
				// has finished and doRequestForMode has entered io.Copy(resp.Body).
				select {
				case <-readEntered:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for client-side 401 body drain to begin")
				}
				if authCheckCalls.Load() != 0 {
					t.Fatalf("retry authorization ran before body drain completed (calls=%d)", authCheckCalls.Load())
				}

				// Revoke authorization while the client is mid-drain, then allow drain + close to finish.
				tc.revoke(t, app, info.UserID, client.ID)
				unlockRead()

				select {
				case err := <-done:
					if !errors.Is(err, errMediaAccessDenied) {
						t.Fatalf("doRequest err = %v, want errMediaAccessDenied", err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for doRequest to finish")
				}

				if authCheckCalls.Load() != 1 {
					t.Fatalf("authCheckCalls = %d, want 1", authCheckCalls.Load())
				}
				if !authCheckedAfterClose.Load() {
					t.Fatal("retry authorization was checked before 401 response body was closed")
				}
				if initialCalls.Load() != 1 {
					t.Fatalf("initialCalls = %d, want 1", initialCalls.Load())
				}
				if replayWithNewToken.Load() != 0 {
					t.Fatalf("replayWithNewToken = %d, want 0 (must not replay after revocation during body drain)", replayWithNewToken.Load())
				}
			})
		})
	}
}

func TestUpstreamPoolRemoveUpstreamPreservesAuthRecoverCallback(t *testing.T) {
	cfg := Config{
		Timeouts: TimeoutsConfig{API: 5000, Login: 5000, HealthCheck: 5000},
		Upstream: []UpstreamConfig{
			{ID: "up-1", Name: "Up1", URL: "http://127.0.0.1:1", Username: "u1", Password: "p1"},
			{ID: "up-2", Name: "Up2", URL: "http://127.0.0.1:2", Username: "u2", Password: "p2"},
		},
	}
	pool := NewUpstreamPool(cfg, nil)
	t.Cleanup(func() { pool.stopHealthChecks() })

	// Force fallback client construction for up-2 by giving RemoveUpstream a config
	// containing a new upstream entry not present in oldByID.
	nextCfg := cfg
	nextCfg.Upstream = []UpstreamConfig{
		{ID: "up-3", Name: "Up3", URL: "http://127.0.0.1:3", Username: "u3", Password: "p3"},
	}
	pool.RemoveUpstream(nextCfg, "up-1")
	reconstructed := pool.ClientByID("up-3")
	if reconstructed == nil {
		t.Fatal("expected reconstructed client up-3")
	}
	reconstructed.mu.RLock()
	hasRecover := reconstructed.onAuthRecover != nil
	hasAuthErr := reconstructed.onAuthError != nil
	reconstructed.mu.RUnlock()
	if !hasRecover || !hasAuthErr {
		t.Fatalf("reconstructed client callbacks: onAuthRecover=%v onAuthError=%v, want both true", hasRecover, hasAuthErr)
	}
}
