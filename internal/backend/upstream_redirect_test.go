package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	redirectUpstreamToken = "REDIRECT-UPSTREAM-TOKEN"
	redirectUpstreamUser  = "redirect-user-1"
)

// configWithFollowRedirects is singleUpstreamConfig with an explicit
// followRedirects value, which singleUpstreamConfig never emits.
func configWithFollowRedirects(url string, follow bool) string {
	return fmt.Sprintf(`server:
  port: 8096
  name: "Test"
  id: "svr"
admin:
  username: "admin"
  password: "secret"
playback:
  mode: "proxy"
timeouts:
  api: 30000
  global: 15000
  login: 10000
  healthCheck: 10000
  healthInterval: 60000
proxies: []
upstream:
  - name: "A"
    url: %q
    username: "u1"
    password: "p1"
    followRedirects: %v
`, url, follow)
}

// configWithDeadStreamingURL points an upstream's stream base at an address
// nothing listens on, so a stream request fails at connect time.
func configWithDeadStreamingURL(url, streamingURL string) string {
	base := configWithFollowRedirects(url, true)
	return base + fmt.Sprintf("    streamingUrl: %q\n", streamingURL)
}

// redirectingUpstream answers the login, redirects the item request to
// /redirected, and answers that path with the payload the tests look for.
func redirectingUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": redirectUpstreamToken,
				"User":        map[string]any{"Id": redirectUpstreamUser},
			})
		case r.URL.Path == "/redirected":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "orig-item", "Name": "from-redirect", "Type": "Movie"})
		default:
			// An upstream that moved its content elsewhere.
			http.Redirect(w, r, "/redirected", http.StatusFound)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// Following is the shipped default. A configuration that does not mention the
// key must keep following, exactly as it did before the setting was wired up.
func TestUpstreamRedirectFollowedByDefault(t *testing.T) {
	upstream := redirectingUpstream(t)

	withTempAppConfig(t, singleUpstreamConfig(upstream.URL), func(app *App, handler http.Handler) {
		client := app.Upstream.GetClient(0)
		if client == nil {
			t.Fatalf("upstream 0 is missing")
		}
		if !client.Config.FollowRedirects {
			t.Fatalf("a configuration that omits followRedirects must default to following")
		}

		token := loginToken(t, handler, "secret")
		virtualItem := app.IDStore.GetOrCreateVirtualID("orig-item", app.Upstream.Clients()[0].ID)
		rr := doJSONRequest(t, handler, http.MethodGet, "/Items/"+virtualItem, nil, token)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200, body=%s", rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "from-redirect") {
			t.Fatalf("the redirect was not followed: %s", rr.Body.String())
		}
	})
}

// Turning following off stops the request at the upstream's redirect. The proxy
// reports an upstream failure and never hands the redirect target to the client
// as a successful response.
func TestUpstreamRedirectNotFollowed(t *testing.T) {
	upstream := redirectingUpstream(t)

	withTempAppConfig(t, configWithFollowRedirects(upstream.URL, false), func(app *App, handler http.Handler) {
		client := app.Upstream.GetClient(0)
		if client == nil {
			t.Fatalf("upstream 0 is missing")
		}
		if client.Config.FollowRedirects {
			t.Fatalf("followRedirects: false was not parsed")
		}

		token := loginToken(t, handler, "secret")
		virtualItem := app.IDStore.GetOrCreateVirtualID("orig-item", app.Upstream.Clients()[0].ID)
		rr := doJSONRequest(t, handler, http.MethodGet, "/Items/"+virtualItem, nil, token)

		if rr.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502, body=%s", rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), "from-redirect") {
			t.Fatalf("the redirect target was served to the client: %s", rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), redirectUpstreamToken) {
			t.Fatalf("the upstream token reached the client: %s", rr.Body.String())
		}
	})
}

// A stream request is the one shape that carries the upstream token in its query
// string, so it is where an upstream failure could hand that credential to the
// client. A refused redirect is not that case: net/http builds the error from the
// redirect *target*, not from the request this proxy sent. What matters here is
// that the redirect is not served as a stream.
func TestUpstreamRedirectNotFollowedStreamIsAnError(t *testing.T) {
	upstream := redirectingUpstream(t)

	withTempAppConfig(t, configWithFollowRedirects(upstream.URL, false), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualItem := app.IDStore.GetOrCreateVirtualID("orig-item", app.Upstream.Clients()[0].ID)

		req := httptest.NewRequest(http.MethodGet, "/Videos/"+virtualItem+"/master.m3u8", nil)
		req.Header.Set("X-Emby-Token", token)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		if rr.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502, body=%s", rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), "from-redirect") {
			t.Fatalf("the redirect target was served as a stream: %s", rr.Body.String())
		}
	})
}

func TestUpstreamRedirectStreamPreservesRequest(t *testing.T) {
	const (
		source        = "https://127.0.0.1"
		cdn           = "https://127.0.0.2"
		streamPath    = "/Videos/item/stream.mp4"
		redirectQuery = "sig=a%20b&api_key=" + redirectUpstreamToken + "&part=1&part=2"
		localToken    = "local-proxy-token"
	)
	for _, tc := range []struct {
		name, target string
		status       int
		wantRecovery bool
	}{
		{"cross-origin media", cdn, http.StatusPartialContent, false},
		{"cross-origin unauthorized", cdn, http.StatusUnauthorized, false},
		{"same-origin unauthorized", source, http.StatusUnauthorized, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newUpstreamClient(Config{}, UpstreamConfig{URL: source, SpoofClient: "infuse", FollowRedirects: true}, 0, nil)
			client.setOnline(redirectUpstreamToken, redirectUpstreamUser)
			recovery := make(chan struct{}, 1)
			client.onAuthError = func(*UpstreamClient, uint64) { recovery <- struct{}{} }
			var paths []string
			transport := phase7BRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				paths = append(paths, req.URL.Path)
				assertClientHeaders(t, req.Header, infuseClientHeaderWant(), redirectUpstreamUser, redirectUpstreamToken)
				if req.URL.Query().Get("api_key") != redirectUpstreamToken || req.Header.Get("If-Range") != `"etag"` ||
					!slices.Equal(req.Header.Values("X-Custom-Client"), []string{"first", "second"}) {
					t.Errorf("stream request to %s lost query authentication or client headers", req.URL.Host)
				}
				if strings.Contains(req.URL.String(), localToken) || strings.Contains(fmt.Sprint(req.Header), localToken) {
					t.Error("local proxy token reached the stream transport")
				}
				resp := &http.Response{Request: req, Header: make(http.Header), Body: http.NoBody, StatusCode: tc.status}
				if req.URL.Path == streamPath {
					resp.StatusCode = http.StatusFound
					resp.Header.Set("Location", tc.target+"/cdn?"+redirectQuery)
				} else if req.URL.RawQuery != redirectQuery {
					t.Error("redirect query changed before reaching the target")
				}
				return resp, nil
			})
			client.streamHTTPClient = newStreamHTTPClient(transport, true)

			req := httptest.NewRequest(http.MethodGet, streamPath+"?api_key="+localToken, nil)
			req.Header.Set("User-Agent", "real-client")
			req.Header.Set("X-Emby-Client", "real-client")
			req.Header.Set("X-Emby-Token", localToken)
			req.Header.Set("Authorization", "Bearer "+localToken)
			req.Header.Set("If-Range", `"etag"`)
			req.Header.Add("X-Custom-Client", "first")
			req.Header.Add("X-Custom-Client", "second")
			ctx := &RequestContext{ProxyToken: localToken, Headers: req.Header}
			resp, err := client.Stream(req.Context(), ctx, nil, streamPath, req.URL.Query(), streamRequestHeaders(req))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.status || !slices.Equal(paths, []string{streamPath, "/cdn"}) {
				t.Fatalf("stream returned %d after paths %v", resp.StatusCode, paths)
			}
			if tc.wantRecovery {
				select {
				case <-recovery:
				case <-time.After(time.Second):
					t.Fatal("same-origin 401 did not schedule auth recovery")
				}
			} else if tc.status == http.StatusUnauthorized {
				select {
				case <-recovery:
					t.Fatal("cross-origin stream 401 scheduled auth recovery")
				case <-time.After(50 * time.Millisecond):
				}
			}
		})
	}
}

func TestUpstreamRedirectStreamRestoresAuthorization(t *testing.T) {
	const source, cdn1, cdn2 = "https://127.0.0.1/stream", "https://127.0.0.2/cdn1", "https://127.0.0.3/cdn2"
	authorization := []string{"Bearer upstream-credential", "Basic fixture"}
	transport := phase7BRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp := &http.Response{Request: req, Body: http.NoBody, Header: make(http.Header)}
		switch req.URL.String() {
		case source:
			resp.StatusCode = http.StatusFound
			resp.Header.Set("Location", cdn1)
		case cdn1:
			if !slices.Equal(req.Header.Values("Authorization"), authorization) {
				t.Error("first redirect did not preserve the upstream Authorization values")
			}
			resp.StatusCode = http.StatusFound
			resp.Header.Set("Location", cdn2)
		default:
			resp.StatusCode = http.StatusPartialContent
			if !slices.Equal(req.Header.Values("Authorization"), authorization) {
				t.Error("second redirect did not preserve the upstream Authorization values")
			}
		}
		return resp, nil
	})
	req, err := http.NewRequest(http.MethodGet, source, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header["Authorization"] = authorization
	resp, err := newStreamHTTPClient(transport, true).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || resp.Request.URL.String() != cdn2 {
		t.Fatalf("redirect returned %d from %s", resp.StatusCode, resp.Request.URL)
	}
}

func TestStreamRedirectPolicyGuards(t *testing.T) {
	policy := streamRedirectPolicy(true)
	if err := policy(httptest.NewRequest(http.MethodGet, "http://127.0.0.2/next", nil), make([]*http.Request, 10)); err == nil {
		t.Fatal("stream redirect policy allowed a tenth hop")
	}
	if err := policy(httptest.NewRequest(http.MethodGet, "http://0.0.0.0/blocked", nil), []*http.Request{httptest.NewRequest(http.MethodGet, "http://127.0.0.1/start", nil)}); err == nil || !strings.Contains(err.Error(), "ssrf check:") {
		t.Fatalf("stream redirect policy did not reject blocked IP, got %v", err)
	}
}

// A transport failure is the case that does carry the request this proxy sent:
// net/http builds it from the request URL, which for a stream request holds the
// upstream token. The error reaches the client, so it has to be redacted first.
func TestUpstreamConnectFailureDoesNotLeakToken(t *testing.T) {
	upstream := redirectingUpstream(t)
	// Nothing listens here, so the stream request fails to connect.
	config := configWithDeadStreamingURL(upstream.URL, "http://127.0.0.1:1")

	withTempAppConfig(t, config, func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		virtualItem := app.IDStore.GetOrCreateVirtualID("orig-item", app.Upstream.Clients()[0].ID)

		req := httptest.NewRequest(http.MethodGet, "/Videos/"+virtualItem+"/master.m3u8", nil)
		req.Header.Set("X-Emby-Token", token)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		if rr.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502, body=%s", rr.Code, rr.Body.String())
		}
		body := rr.Body.String()
		if strings.Contains(body, redirectUpstreamToken) {
			t.Fatalf("the upstream token reached the client: %s", body)
		}
		if !strings.Contains(body, "api_key=[redacted") && !strings.Contains(body, "[redacted") {
			t.Fatalf("the request URL was not redacted in the client-facing error: %s", body)
		}
		// The URL is still useful for diagnosis: the path survives.
		if !strings.Contains(body, "/Videos/orig-item/master.m3u8") {
			t.Fatalf("the error lost the request path: %s", body)
		}
	})
}

// The refused redirect stays identifiable through the redaction wrapper, and the
// wrapper keeps errors.Is working for the cancellation checks handlers rely on.
func TestUpstreamRedirectPolicyShape(t *testing.T) {
	follow := redirectPolicy(true)
	if follow == nil {
		t.Fatal("following must install a redirect policy")
	}
	if err := follow(httptest.NewRequest(http.MethodGet, "http://127.0.0.1/next", nil), make([]*http.Request, 10)); err == nil {
		t.Fatal("redirect policy allowed a tenth hop")
	}
	check := redirectPolicy(false)
	if check == nil {
		t.Fatalf("not following must install a CheckRedirect")
	}
	err := check(nil, nil)
	if !errors.Is(err, errUpstreamRedirectNotFollowed) {
		t.Fatalf("CheckRedirect error = %v, want errUpstreamRedirectNotFollowed", err)
	}

	wrapped := &redactedError{err: fmt.Errorf("Get %q: %w", "http://up.test/Items?api_key="+redirectUpstreamToken, errUpstreamRedirectNotFollowed)}
	if !errors.Is(wrapped, errUpstreamRedirectNotFollowed) {
		t.Fatalf("the redaction wrapper broke errors.Is")
	}
	if strings.Contains(wrapped.Error(), redirectUpstreamToken) {
		t.Fatalf("the redaction wrapper kept a credential: %s", wrapped.Error())
	}
	// The parameter name may remain; only its value has to be gone.
	t.Logf("redacted message: %s", wrapped.Error())

	// A cancellation still has to be recognisable through the wrapper: the stream
	// handler decides whether to answer the client based on it.
	cancelErr := &redactedError{err: fmt.Errorf("stream: %w", context.Canceled)}
	if !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("the redaction wrapper hid a cancellation")
	}
}

func TestUpstreamRedirectCredentialsByOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, from, to string
		keep           bool
	}{
		{"same origin default port", "http://LOCALHOST:80", "http://localhost", true},
		{"distinct hostname spelling", "http://localhost.", "http://localhost", false},
		{"different host", "http://127.0.0.1", "http://127.0.0.2", false},
		{"different port", "http://127.0.0.1:8080", "http://127.0.0.1:8081", false},
		{"downgrade", "https://127.0.0.1", "http://127.0.0.1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prior := httptest.NewRequest(http.MethodGet, tc.from+"/first?api_key="+redirectUpstreamToken, nil)
			req := httptest.NewRequest(http.MethodGet, tc.to+"/next?API_KEY="+redirectUpstreamToken+"&api_key=cdn-value&sig=a%20b&expires=123", nil)
			headers := []string{"X-Emby-Token", "X-MediaBrowser-Token", "X-Emby-Authorization", "Authorization", "Cookie", "Proxy-Authorization"}
			for _, name := range headers {
				prior.Header.Set(name, redirectUpstreamToken)
				req.Header[strings.ToLower(name)] = []string{redirectUpstreamToken}
			}
			req.Header.Set("Referer", prior.URL.String())
			check := redirectPolicy(true)
			if check == nil {
				t.Fatal("missing redirect policy")
			}
			if err := check(req, []*http.Request{prior}); err != nil {
				t.Fatal(err)
			}
			for _, name := range headers {
				_, present := req.Header[strings.ToLower(name)]
				if present != tc.keep {
					t.Errorf("header %s present=%v, want %v", name, present, tc.keep)
				}
			}
			if (req.URL.Query().Get("API_KEY") != "") != tc.keep || (req.Header.Get("Referer") != "") != tc.keep {
				t.Error("redirect query or referrer did not respect the origin boundary")
			}
			if !strings.Contains(req.URL.RawQuery, "api_key=cdn-value&sig=a%20b&expires=123") {
				t.Error("unrelated CDN query changed")
			}
		})
	}
}

func TestUpstreamRedirectAuthRequestsRefuseReplay(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		for _, mode := range []outboundAuthMode{authModePasswordLogin, authModeAPIKeyValidation} {
			t.Run(fmt.Sprintf("%s/%d", mode, status), func(t *testing.T) {
				var targetCalls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/destination" {
						targetCalls.Add(1)
						w.WriteHeader(http.StatusOK)
						return
					}
					http.Redirect(w, r, "/destination?api_key="+redirectUpstreamToken, status)
				}))
				defer srv.Close()
				client := &UpstreamClient{BaseURL: srv.URL, httpClient: srv.Client()}
				method, path := http.MethodPost, "/Users/AuthenticateByName"
				var body any = map[string]any{"Username": "fixture", "Pw": "fixture"}
				if mode == authModeAPIKeyValidation {
					method, path, body = http.MethodGet, "/Users/Me", nil
					client.AccessToken = redirectUpstreamToken
				}
				resp, err := client.doRequestOnce(context.Background(), nil, method, path, nil, body, http.Header{}, false, mode, srv.URL)
				if resp != nil {
					resp.Body.Close()
				}
				if !errors.Is(err, errUpstreamRedirectNotFollowed) || targetCalls.Load() != 0 {
					t.Error("authentication redirect was not refused before contacting its target")
				}
				if err != nil && strings.Contains(err.Error(), redirectUpstreamToken) {
					t.Error("authentication redirect error exposed the relative Location credential")
				}
			})
		}
	}
}

func TestUpstreamRedirectAuthFollowsConfiguredSameOrigin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			http.Redirect(w, r, "/emby/Users/AuthenticateByName", http.StatusPermanentRedirect)
		case "/emby/Users/AuthenticateByName":
			if r.Method != http.MethodPost {
				http.Error(w, "method changed", http.StatusMethodNotAllowed)
				return
			}
			_, _ = io.WriteString(w, `{"AccessToken":"fixture-token","User":{"Id":"fixture-user"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client := &UpstreamClient{
		BaseURL: srv.URL, httpClient: srv.Client(), Config: UpstreamConfig{FollowRedirects: true},
		timeouts: TimeoutsConfig{Login: 1000},
	}
	client.Login(context.Background(), nil, NewClientIdentityService())
	if !client.IsOnline() {
		t.Fatalf("same-origin login failed: %s", client.LastError)
	}
}

func TestUpstreamRedirectRejectsBlockedTargetThroughProxy(t *testing.T) {
	var calls atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, "http://0.0.0.0/blocked", http.StatusFound)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL), DialContext: upstreamTransportDialer()}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: redirectPolicy(true)}
	resp, err := client.Get("http://127.0.0.2/initial")
	if resp != nil && err == nil {
		resp.Body.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "ssrf check:") || calls.Load() != 1 {
		t.Fatalf("redirect guard did not reject the blocked target before proxying it (calls=%d)", calls.Load())
	}
}
