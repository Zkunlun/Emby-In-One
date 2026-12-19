package backend

import (
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const minGzipBytes = 1024

var responseGzipPool = sync.Pool{New: func() any { return gzip.NewWriter(io.Discard) }}

func (a *App) gzipResponseMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead || r.Method == http.MethodOptions ||
			r.Header.Get("Range") != "" || r.Header.Get("Upgrade") != "" ||
			r.URL.Path == adminLogsStreamPath ||
			isCountsRoutePath(r.URL.Path) || strings.HasPrefix(r.URL.Path, "/Videos/") ||
			strings.HasPrefix(r.URL.Path, "/Audio/") ||
			!acceptsGzipEncoding(r.Header.Values("Accept-Encoding")) {
			next.ServeHTTP(w, r)
			return
		}
		writer := &gzipResponseWriter{ResponseWriter: w}
		defer writer.Close()
		next.ServeHTTP(writer, r)
		if !writer.committed && writer.status != 0 {
			_ = writer.commit(false)
		}
	})
}

func acceptsGzipEncoding(values []string) bool {
	wildcard := false
	gzipAccepted, gzipSpecified := false, false
	for _, value := range values {
		for _, field := range strings.Split(value, ",") {
			coding, params, _ := strings.Cut(field, ";")
			coding = strings.ToLower(strings.TrimSpace(coding))
			if coding != "gzip" && coding != "*" {
				continue
			}
			accepted := true
			if params != "" {
				key, q, ok := strings.Cut(params, "=")
				weight, err := strconv.ParseFloat(strings.TrimSpace(q), 64)
				accepted = ok && strings.EqualFold(strings.TrimSpace(key), "q") && err == nil && weight > 0 && weight <= 1
			}
			if coding == "gzip" {
				if gzipSpecified {
					gzipAccepted = gzipAccepted && accepted
				} else {
					gzipAccepted, gzipSpecified = accepted, true
				}
			} else {
				wildcard = accepted
			}
		}
	}
	if gzipSpecified {
		return gzipAccepted
	}
	return wildcard
}

func compressibleContentType(value string) bool {
	contentType, _, err := mime.ParseMediaType(strings.TrimSpace(value))
	if err != nil {
		return false
	}
	switch contentType {
	case "application/json", "text/html", "text/css", "text/plain", "text/javascript",
		"application/javascript", "application/x-javascript", "text/xml", "application/xml", "image/svg+xml":
		return true
	}
	return strings.HasSuffix(contentType, "+json")
}

func addVaryHeader(header http.Header, token string) {
	values := header.Values("Vary")
	for _, value := range values {
		for _, existing := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(existing), token) {
				return
			}
		}
	}
	header.Set("Vary", strings.Join(append(values, token), ", "))
}

type gzipResponseWriter struct {
	http.ResponseWriter
	status    int
	committed bool
	buffer    [minGzipBytes]byte
	buffered  int
	gzip      *gzip.Writer
}

func (w *gzipResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *gzipResponseWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	if status < 200 && status != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.status = status
	header := w.Header()
	if contentType := header.Get("Content-Type"); contentType != "" && !compressibleContentType(contentType) {
		_ = w.commit(false)
		return
	}
	switch status {
	case http.StatusSwitchingProtocols, http.StatusNoContent, http.StatusResetContent, http.StatusPartialContent, http.StatusNotModified:
		_ = w.commit(false)
	default:
		if header.Get("Content-Encoding") != "" || header.Get("Content-Range") != "" {
			_ = w.commit(false)
		}
	}
}

func (w *gzipResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if !w.committed {
		if w.Header().Get("Content-Type") == "" || !compressibleContentType(w.Header().Get("Content-Type")) {
			if err := w.commit(false); err != nil {
				return 0, err
			}
		} else if w.buffered+len(p) < minGzipBytes {
			w.buffered += copy(w.buffer[w.buffered:], p)
			return len(p), nil
		} else if err := w.commit(true); err != nil {
			return 0, err
		}
	}
	if w.gzip != nil {
		return w.gzip.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

func (w *gzipResponseWriter) commit(compress bool) error {
	if w.committed {
		return nil
	}
	w.committed = true
	header := w.Header()
	if compressibleContentType(header.Get("Content-Type")) {
		addVaryHeader(header, "Accept-Encoding")
	}
	if compress && header.Get("Content-Encoding") == "" && header.Get("Content-Range") == "" {
		header.Del("Content-Length")
		header.Set("Content-Encoding", "gzip")
		if tag := header.Get("ETag"); strings.HasPrefix(tag, "\"") && strings.HasSuffix(tag, "\"") {
			header.Set("ETag", "W/"+tag)
		}
		w.gzip = responseGzipPool.Get().(*gzip.Writer)
		w.gzip.Reset(w.ResponseWriter)
	}
	if w.status != 0 {
		w.ResponseWriter.WriteHeader(w.status)
	}
	if w.buffered > 0 {
		_, err := w.Write(w.buffer[:w.buffered])
		w.buffered = 0
		return err
	}
	return nil
}

func (w *gzipResponseWriter) Flush() {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	_ = w.commit(false)
	if w.gzip != nil {
		_ = w.gzip.Flush()
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *gzipResponseWriter) Close() {
	if w.gzip != nil {
		_ = w.gzip.Close()
		w.gzip.Reset(io.Discard)
		responseGzipPool.Put(w.gzip)
		w.gzip = nil
	}
}
