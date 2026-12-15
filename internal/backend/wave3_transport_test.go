package backend

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestWave3AdminAssetGzipAndValidator(t *testing.T) {
	withEmbeddedPanel(t, func(h http.Handler) {
		const target = "/admin/vendor/tailwind.css"
		plain := fetchAdminPath(t, h, target)
		for _, tc := range []struct {
			coding, byteRange, wantEncoding string
			status                          int
		}{
			{"gzip", "", "gzip", 200},
			{"gzip;q=0, *;q=1", "", "", 200},
			{"*;q=0", "", "", 200},
			{"x-gzip", "", "", 200},
			{"gzip", "bytes=0-31", "", 206},
		} {
			req := httptest.NewRequest("GET", target, nil)
			req.Header.Set("Accept-Encoding", tc.coding)
			req.Header.Set("Range", tc.byteRange)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != tc.status || rr.Header().Get("Content-Encoding") != tc.wantEncoding {
				t.Errorf("%+v: status=%d encoding=%q", tc, rr.Code, rr.Header().Get("Content-Encoding"))
				continue
			}
			if tc.wantEncoding == "gzip" {
				gz, err := gzip.NewReader(rr.Body)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(gz)
				gz.Close()
				if err != nil || !bytes.Equal(body, plain.Body.Bytes()) || rr.Header().Get("Content-Length") != "" {
					t.Fatal("compressed response did not preserve bytes or remove Content-Length")
				}
			}
		}
		tag := plain.Header().Get("ETag")
		if !strings.HasPrefix(tag, "W/\"") || plain.Header().Get("Cache-Control") != "no-cache" ||
			!strings.Contains(strings.Join(plain.Header().Values("Vary"), ","), "Accept-Encoding") {
			t.Fatalf("asset validators: %v", plain.Header())
		}
		for _, method := range []string{"GET", "HEAD"} {
			req := httptest.NewRequest(method, target, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			req.Header.Set("If-None-Match", "\"different\", "+strings.TrimPrefix(tag, "W/"))
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != 304 || rr.Body.Len() != 0 || rr.Header().Get("ETag") != tag || rr.Header().Get("Content-Encoding") != "" {
				t.Fatalf("conditional %s: %d %v", method, rr.Code, rr.Header())
			}
		}
	})
}

func TestWave3AdminDiskValidatorRotates(t *testing.T) {
	withDiskPanel(t, func(h http.Handler) {
		const target = "/admin/admin.js"
		first := fetchAdminPath(t, h, target)
		tag := first.Header().Get("ETag")
		if tag == "" {
			t.Fatal("disk validator missing")
		}
		const edited = "// panel script edited on disk"
		if err := os.WriteFile("public/admin.js", []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("GET", target, nil)
		req.Header.Set("If-None-Match", tag)
		req.Header.Set("If-Modified-Since", time.Now().Add(24*time.Hour).UTC().Format(http.TimeFormat))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != 200 || rr.Body.String() != edited || rr.Header().Get("ETag") == tag || rr.Header().Get("ETag") == "" {
			t.Fatalf("disk override edit: %d %v %q", rr.Code, rr.Header(), rr.Body.String())
		}
	})
}

func TestWave3CountsHeadGzipBypass(t *testing.T) {
	app, _ := countsTestApp(t)
	h := app.Handler()
	body := countsTestRequest(h, "GET", "/Items/Counts", "fixture-local-token")
	req := httptest.NewRequest("HEAD", "/emby/Items/Counts", nil)
	req.Header.Set("X-Emby-Token", "fixture-local-token")
	req.Header.Set("Accept-Encoding", "gzip")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != 200 || rr.Body.Len() != 0 || rr.Header().Get("Content-Length") != strconv.Itoa(body.Body.Len()) || rr.Header().Get("Content-Encoding") != "" {
		t.Fatalf("counts HEAD framing: %d %v", rr.Code, rr.Header())
	}
}

func TestWave3UpstreamJSONGzipAndLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream" {
			if got := r.Header.Get("Accept-Encoding"); got != "" {
				t.Errorf("stream advertises %q", got)
			}
			w.Header().Set("Content-Length", "3")
			_, _ = io.WriteString(w, "raw")
			return
		}
		if got := r.Header.Get("Accept-Encoding"); got != "gzip" {
			t.Errorf("JSON advertises %q", got)
		}
		w.Header().Set("Content-Encoding", "gzip")
		if r.URL.Path == "/error" {
			w.WriteHeader(400)
		}
		gz, err := gzip.NewWriterLevel(w, gzip.BestSpeed)
		if err != nil {
			t.Error(err)
			return
		}
		defer gz.Close()
		switch r.URL.Path {
		case "/large", "/error":
			_, _ = io.WriteString(gz, "\"")
			block := strings.Repeat("x", 1<<20)
			for range 64 {
				_, _ = io.WriteString(gz, block)
			}
			_, _ = io.WriteString(gz, "\"")
		default:
			_, _ = io.WriteString(gz, "{\"Ticks\":9007199254740993}")
		}
	}))
	defer srv.Close()
	client := streamClientForBases(t, srv.URL)
	ctx := context.Background()
	data, err := client.RequestJSON(ctx, nil, nil, "GET", "/json", nil, nil)
	if err != nil {
		t.Errorf("gzip JSON: %v", err)
	} else if data.(map[string]any)["Ticks"] != json.Number("9007199254740993") {
		t.Fatalf("lost numeric precision: %v", data)
	}
	if _, err := client.RequestJSON(ctx, nil, nil, "GET", "/large", nil, nil); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Errorf("oversized decompressed JSON accepted: %v", err)
	}
	_, err = client.RequestJSON(ctx, nil, nil, "GET", "/error", nil, nil)
	var statusErr *upstreamHTTPStatusError
	if !errors.As(err, &statusErr) || len(statusErr.Body) != 1<<20 || !strings.HasPrefix(statusErr.Body, "\"xxx") {
		t.Error("upstream error body was not decompressed and capped")
	}
	resp, err := client.Stream(ctx, nil, nil, "/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, err := io.ReadAll(resp.Body); err != nil || string(body) != "raw" || resp.ContentLength != 3 {
		t.Fatalf("raw stream: %q %v length=%d", body, err, resp.ContentLength)
	}
}

func TestWave3GzipWriterPreservesCORSAndFlushesSSE(t *testing.T) {
	app := &App{}
	for _, tc := range []struct {
		kind         string
		size         int
		flush        bool
		status       int
		wantEncoding string
	}{
		{"text/event-stream", 12, true, 200, ""},
		{"application/json", 512, false, 200, ""},
		{"application/vnd.emby+json", 2048, false, 202, "gzip"},
		{"application/octet-stream", 2048, false, 200, ""},
		{"text/plain", 2048, false, 206, ""},
	} {
		rr := httptest.NewRecorder()
		endpoint := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", tc.kind)
			w.Header().Set("ETag", "\"fixture-strong\"")
			w.Header().Set("Content-Length", strconv.Itoa(tc.size))
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, strings.Repeat("a", tc.size))
			if tc.flush {
				if rr.Body.Len() != tc.size {
					t.Error("SSE write was buffered")
				}
				w.(http.Flusher).Flush()
				if !rr.Flushed {
					t.Error("SSE flush did not reach the client")
				}
			}
		})
		req := httptest.NewRequest("GET", "http://emby.test/admin/api/settings", nil)
		req.Header.Set("Origin", "http://emby.test")
		req.Header.Set("Accept-Encoding", "br, GZIP;q=0.5")
		app.corsMiddleware(app.gzipResponseMiddleware(endpoint)).ServeHTTP(rr, req)
		if rr.Code != tc.status || rr.Header().Get("Content-Encoding") != tc.wantEncoding {
			t.Errorf("%s: %d %v", tc.kind, rr.Code, rr.Header())
		}
		if tc.wantEncoding == "gzip" {
			if rr.Header().Get("Vary") != "Origin, Accept-Encoding" || rr.Header().Get("ETag") != "W/\"fixture-strong\"" {
				t.Errorf("CORS or gzip validator changed: %v", rr.Header())
			}
		} else if rr.Header().Get("Content-Length") != strconv.Itoa(tc.size) || rr.Body.Len() != tc.size {
			t.Errorf("passthrough framing changed: %v, len=%d", rr.Header(), rr.Body.Len())
		}
	}
}
