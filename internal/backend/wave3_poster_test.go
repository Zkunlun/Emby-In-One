package backend

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWave3PosterCompletionAndImageRouting(t *testing.T) {
	var images [4]atomic.Int64
	var servers [4]*httptest.Server
	for i, label := range []string{"a", "b", "c", "d"} {
		source := task6HTTPSource("version-"+label, 9999)
		source["Width"], source["Height"] = 1920, 1080
		item := task6HTTPMovie("movie-"+label, source)
		item["Name"] = "Title " + label
		if i == 0 {
			item["Overview"] = "This is the most complete metadata."
			item["SortName"], item["OriginalTitle"] = "Original sort", "Original title"
			item["ImageTags"] = map[string]any{"Logo": "original-logo"}
			item["ImageBlurHashes"] = map[string]any{"Logo": map[string]any{"original-logo": "logo-hash"}}
		} else {
			tag := "poster-" + label
			item["PrimaryImageTag"] = tag
			item["PrimaryImageAspectRatio"] = 0.67
			item["ImageBlurHashes"] = map[string]any{"Primary": map[string]any{tag: "hash-" + label, "unrelated": "unused"}}
		}
		up := &task6HTTPUpstream{label: label, items: map[string]map[string]any{item["Id"].(string): item}}
		servers[i] = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/Images/Primary") {
				images[i].Add(1)
				if label == "c" && r.URL.Query().Get("fixtureFail") == "1" {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				etag := "\"poster-" + label + "\""
				w.Header().Set("ETag", etag)
				if r.Header.Get("If-None-Match") == etag {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = io.WriteString(w, label)
				return
			}
			// Reverse the detail arrival order of the two authorized donors.
			if i == 2 && strings.HasSuffix(r.URL.Path, "/Items/movie-c") {
				time.Sleep(45 * time.Millisecond)
			}
			up.serve(w, r)
		}))
		defer servers[i].Close()
	}
	cfg := phase1EDualPlaybackConfig(servers[0].URL, servers[1].URL)
	for i, id := range []string{"c", "d"} {
		cfg += fmt.Sprintf("  - id: %q\n    name: %q\n    url: %q\n    username: fixture\n    password: fixture\n", "server-"+id, strings.ToUpper(id), servers[i+2].URL)
	}
	cfg = strings.ReplaceAll(cfg, "maxConcurrent: 1", "maxConcurrent: 0")
	withTempAppConfig(t, cfg, func(app *App, h http.Handler) {
		admin := loginToken(t, h, "secret")
		const target = "/Items?Recursive=true&IncludeItemTypes=Movie"
		adminPath := "/Users/" + app.Auth.ValidateToken(admin).UserID + target
		if items := asItems(task6HTTPJSON(t, doAuthJSON(t, h, "GET", adminPath, nil, admin))); len(items) != 1 {
			t.Fatalf("all copies should belong to a shared group, got %d", len(items))
		}
		token := phase1ECreateAuthorizedUser(t, h, []string{"server-a", "server-c", "server-d"})
		rows := asItems(task6HTTPJSON(t, doAuthJSON(t, h, "GET", "/Users/"+app.Auth.ValidateToken(token).UserID+target, nil, token)))
		if len(rows) != 1 {
			t.Fatalf("regular items: %+v", rows)
		}
		virtualID := rows[0]["Id"].(string)
		for _, result := range []map[string]any{rows[0], task6HTTPJSON(t, doAuthJSON(t, h, "GET", "/Items/"+virtualID, nil, token))} {
			tags, _ := result["ImageTags"].(map[string]any)
			if tags["Primary"] != "poster-c" || tags["Logo"] != "original-logo" || result["PrimaryImageTag"] != "poster-c" || result["PrimaryImageAspectRatio"] != 0.67 {
				t.Errorf("poster fields did not use the lowest-rank authorized donor: %v %v %v", tags, result["PrimaryImageTag"], result["PrimaryImageAspectRatio"])
			}
			hashes, _ := result["ImageBlurHashes"].(map[string]any)
			primary, _ := hashes["Primary"].(map[string]any)
			if len(primary) != 1 || primary["poster-c"] != "hash-c" || hashes["Logo"] == nil {
				t.Errorf("unexpected blurhashes: %v", hashes)
			}
			if result["Id"] != virtualID || result["Name"] != "Title a" || result["Overview"] != "This is the most complete metadata." ||
				result["SortName"] != "Original sort" || result["OriginalTitle"] != "Original title" {
				t.Errorf("poster completion changed metadata winner: %+v", result)
			}
			sources := asItems(result["MediaSources"])
			if len(sources) != 3 {
				t.Fatalf("expected three authorized media sources, got %+v", sources)
			}
			for i, label := range []string{"A", "C", "D"} {
				if sources[i]["Name"] != "1080p SDR ["+label+"]" {
					t.Errorf("source %d name=%q", i, sources[i]["Name"])
				}
			}
		}
		requestImage := func(method, suffix, etag string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(method, "/Items/"+virtualID+"/Images/Primary"+suffix, nil)
			req.Header.Set("X-Emby-Token", token)
			req.Header.Set("If-None-Match", etag)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			return rr
		}
		for _, tc := range []struct {
			method, suffix, etag string
			status               int
			responseTag          string
		}{
			{"GET", "", "", 200, "c"},
			{"GET", "?Tag=poster-d", "", 200, "d"},
			{"HEAD", "/0?tag=poster-d", "", 200, "d"},
			{"GET", "?tag=poster-d", "\"poster-d\"", 304, "d"},
			{"GET", "?tag=poster-b", "", 200, "c"},
			{"GET", "?tag=poster-c&fixtureFail=1", "", 200, "a"},
			{"GET", "/2?tag=poster-d", "", 200, "a"},
		} {
			rr := requestImage(tc.method, tc.suffix, tc.etag)
			if rr.Code != tc.status || rr.Header().Get("ETag") != "\"poster-"+tc.responseTag+"\"" {
				t.Errorf("%s %s: status %d tag %q", tc.method, tc.suffix, rr.Code, rr.Header().Get("ETag"))
			}
		}
		app.Upstream.ClientByID("server-c").setOffline("fixture")
		if rr := requestImage("GET", "?tag=poster-c", ""); rr.Code != 200 || rr.Header().Get("ETag") != "\"poster-d\"" {
			t.Errorf("offline tagged source displaced the accessible poster: %d %v", rr.Code, rr.Header())
		}
		if got := images[1].Load(); got != 0 {
			t.Errorf("unauthorized source received %d image requests", got)
		}
	})
}

func TestWave3PosterRegistryAbsorptionAndSourceRemoval(t *testing.T) {
	store := task6MergeStore(t)
	left := store.GetOrCreateVirtualID("left", "A")
	right := store.GetOrCreateVirtualID("right", "B")
	store.RecordPrimaryPosterTag(left, "A", "")
	store.RecordPrimaryPosterTag(right, "B", "right-tag")
	merged, err := store.AssociateMergePair(task6MergeMovie("A", "left", 100), task6MergeMovie("B", "right", 100), task6Source("left"), task6Source("right"), left)
	if err != nil || merged != left || store.CanonicalMergeID(right) != left {
		t.Fatalf("fixture merge: %s %v", merged, err)
	}
	tags := store.PrimaryPosterTags(right)
	if tag, known := tags["A"]; !known || tag != "" || tags["B"] != "right-tag" {
		t.Fatalf("merged poster hints = %v", tags)
	}
	tags["B"] = "modified snapshot"
	if store.PrimaryPosterTags(left)["B"] != "right-tag" {
		t.Fatal("caller modified the registry through a snapshot")
	}

	done := make(chan struct{})
	store.mu.RLock()
	go func() {
		store.RecordPrimaryPosterTag(left, "B", "right-tag")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Error("unchanged poster observation required the write lock")
	}
	store.mu.RUnlock()
	<-done
	if _, err := store.RemoveByServerIDPreservingInstances("B"); err != nil {
		t.Fatal(err)
	}
	if got := store.PrimaryPosterTags(left); len(got) != 1 || got["A"] != "" {
		t.Fatalf("removed source retained poster hints: %v", got)
	}
}

func TestWave3PosterTagMapShapes(t *testing.T) {
	ratio := 0.74
	winner := map[string]any{
		"ImageTags":               map[string]string{"Backdrop": "keep"},
		"PrimaryImageAspectRatio": ratio,
	}
	donor := map[string]any{
		"ImageTags":               map[string]string{"Primary": "main-tag"},
		"PrimaryImageAspectRatio": 0.91,
		"ImageBlurHashes":         map[string]map[string]string{"Primary": {"main-tag": "main-hash"}},
	}
	tag := primaryImageTag(donor)
	if tag != "main-tag" {
		t.Fatalf("string map primary tag = %q", tag)
	}
	fillPrimaryPoster(winner, donor, tag)
	tags := winner["ImageTags"].(map[string]any)
	if tags["Backdrop"] != "keep" || tags["Primary"] != "main-tag" || winner["PrimaryImageTag"] != nil ||
		winner["PrimaryImageAspectRatio"] != ratio {
		t.Fatalf("poster fields = %+v", winner)
	}
	hashes := winner["ImageBlurHashes"].(map[string]any)
	if hashes["Primary"].(map[string]any)[tag] != "main-hash" {
		t.Fatalf("poster hashes = %+v", hashes)
	}
}
