package backend

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestFormatMediaSourceDisplayName_RealSamples(t *testing.T) {
	cases := []struct {
		name                   string
		width, height, bitrate int
		metadata               map[string]any
		server, want           string
	}{
		{"cropped HDR10", 3840, 1608, 8202665, map[string]any{"VideoRange": "HDR10"}, "UHD", "4K HDR 8.2M [UHD]"},
		{"spaced HDR10", 3840, 1608, 15294277, map[string]any{"VideoRange": "HDR 10"}, "SNTP", "4K HDR 15.3M [SNTP]"},
		{"cropped SDR", 1920, 800, 1737220, map[string]any{"VideoRange": "SDR"}, "终点站", "1080p SDR 1.7M [终点站]"},
		{"mislabeled SDR", 3840, 1608, 8728440, map[string]any{"VideoRange": "SDR", "ColorTransfer": "smpte2084"}, "终点站", "4K HDR 8.7M [终点站]"},
		{"Dolby Vision", 3840, 2160, 74816746, map[string]any{"ExtendedVideoType": "DolbyVision", "VideoRange": "DolbyVision"}, "予初emby", "4K DV 74.8M [予初emby]"},
		{"Dolby Vision subtype only", 3840, 2160, 52587516, map[string]any{"ExtendedVideoSubType": "DoviProfile81"}, "SNTP", "4K DV 52.6M [SNTP]"},
		{"HDR10 plus", 3840, 2160, 25000000, map[string]any{"ExtendedVideoType": "Hdr10Plus"}, "A", "4K HDR10+ 25.0M [A]"},
		{"HDR 10 Plus spaced", 3840, 2160, 25000000, map[string]any{"VideoRangeType": "HDR 10 Plus"}, "A", "4K HDR10+ 25.0M [A]"},
		{"HLG transfer", 1920, 1080, 950000, map[string]any{"ColorTransfer": "arib-std-b67"}, "A", "1080p HLG 950K [A]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := displayNameFixtureSource("fixture", tc.width, tc.height, tc.bitrate, tc.metadata)
			if got := formatMediaSourceDisplayName(source, tc.server); got != tc.want {
				t.Errorf("display name = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFormatMediaSourceDisplayName_NoFilenameKeywordParsing(t *testing.T) {
	const name = "Movie 2160p HDR DV 20Mbps.mkv"
	source := map[string]any{"Name": name, "Path": "/media/" + name, "MediaStreams": []any{}, "Bitrate": 0}
	if got := formatMediaSourceDisplayName(source, "UHD"); got != name+" [UHD]" {
		t.Errorf("metadata absent: display name = %q, want original name and source", got)
	}
	source["Bitrate"] = 950000
	if got := formatMediaSourceDisplayName(source, "UHD"); got != "950K [UHD]" {
		t.Errorf("metadata partial: display name = %q, want %q", got, "950K [UHD]")
	}
}

func TestFormatMediaSourceDisplayName_FallbacksAndEdgeCases(t *testing.T) {
	cases := []struct {
		name         string
		source       map[string]any
		server, want string
	}{
		{"ISO", map[string]any{"Container": "iso", "Bitrate": 154124792}, "Nya", "154.1M [Nya]"},
		{"audio-only", map[string]any{"MediaStreams": []any{map[string]any{"Type": "Audio", "BitRate": 950000}}}, "A", "Version [A]"},
		{"stream bitrate", map[string]any{"Bitrate": -1, "MediaStreams": []any{
			map[string]any{"Type": "Video", "BitRate": json.Number("849500")},
		}}, "A", "SDR 850K [A]"},
		{"estimated bitrate", map[string]any{"Size": int64(10000000), "RunTimeTicks": json.Number("100000000")}, "A", "8.0M [A]"},
		{"preferred video and bitrate", map[string]any{"Width": 7680, "Height": 4320, "Bitrate": 1000000, "MediaStreams": []any{
			map[string]any{"Type": "Audio", "IsDefault": true},
			map[string]any{"Type": "Video", "Width": 3840, "Height": 2160, "ExtendedVideoType": "DolbyVision"},
			map[string]any{"Type": "vIdEo", "Width": 2560, "Height": 1080, "IsDefault": true, "BitRate": 950000},
			map[string]any{"Type": "Video", "Width": 1920, "Height": 1080, "IsDefault": true},
		}}, "A", "1440p SDR 1.0M [A]"},
		{"first video without default", map[string]any{"MediaStreams": []any{
			map[string]any{"Type": "Video", "Width": 1280, "Height": 544},
			map[string]any{"Type": "Video", "Width": 1920, "Height": 1080},
		}}, "A", "720p SDR [A]"},
		{"source dimensions", map[string]any{"Height": json.Number("4000"), "VideoRange": "DolbyVision"}, "A", "8K SDR [A]"},
		{"missing stream dimensions", map[string]any{"Width": 720, "MediaStreams": []any{
			map[string]any{"Type": "Video", "Height": 400},
		}}, "A", "480p SDR [A]"},
		{"custom resolution", map[string]any{"Height": 360}, "A", "360p SDR [A]"},
		{"DV dominates across fields", map[string]any{"MediaStreams": []any{
			map[string]any{"Type": "Video", "ExtendedVideoType": "HDR 10+", "VideoRangeType": "DoVi", "ColorTransfer": "arib-std-b67"},
		}}, "A", "DV [A]"},
		{"HDR10+ dominates HLG", map[string]any{"MediaStreams": []any{
			map[string]any{"Type": "Video", "VideoRangeType": "HLG", "VideoRange": "HDR10+"},
		}}, "A", "HDR10+ [A]"},
		{"HLG dominates HDR", map[string]any{"MediaStreams": []any{
			map[string]any{"Type": "Video", "VideoRange": "HDR", "ColorTransfer": "ARIB-STD-B67"},
		}}, "A", "HLG [A]"},
		{"video without dimensions", map[string]any{"MediaStreams": []any{map[string]any{"Type": "Video"}}}, "", "SDR"},
		{"missing metadata", nil, "A", "Version [A]"},
		{"existing tag", map[string]any{"Name": "Higher Quality Cut [A]"}, "A", "Higher Quality Cut [A]"},
		{"too small", map[string]any{"Name": "Cut", "Bitrate": 500, "Size": 10000000, "RunTimeTicks": 100000000}, "A", "Cut [A]"},
		{"negative", map[string]any{"Bitrate": -1}, "", "Version"},
		{"blank server name", map[string]any{"Bitrate": 1000}, " \t", "1K"},
		{"typed map slice streams", map[string]any{"Bitrate": 8202665, "MediaStreams": []map[string]any{
			{"Type": "Video", "Width": 3840, "Height": 1608, "VideoRange": "HDR10"},
		}}, "UHD", "4K HDR 8.2M [UHD]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatMediaSourceDisplayName(tc.source, tc.server); got != tc.want {
				t.Errorf("display name = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUnifiedMediaSourceName_DetailPlaybackAndListConsistency(t *testing.T) {
	uhd := newTask6HTTPUpstream(t, "a", []map[string]any{
		task6HTTPMovie("item-uhd", displayNameFixtureSource("source-uhd", 3840, 1608, 8202665, map[string]any{"VideoRange": "HDR10"})),
	})
	terminal := newTask6HTTPUpstream(t, "b", []map[string]any{
		task6HTTPMovie("item-terminal", displayNameFixtureSource("source-terminal", 3840, 1608, 8728440, map[string]any{"VideoRange": "SDR", "ColorTransfer": "smpte2084"})),
	})
	sntp := newTask6HTTPUpstream(t, "c", []map[string]any{
		task6HTTPMovie("item-sntp", displayNameFixtureSource("source-sntp", 3840, 2160, 74816746, map[string]any{"ExtendedVideoType": "DolbyVision"})),
	})
	config := strings.NewReplacer(`name: "A"`, `name: "UHD"`, `name: "B"`, `name: "终点站"`).Replace(
		phase1EDualPlaybackConfig(uhd.server.URL, terminal.server.URL),
	) + fmt.Sprintf(`  - id: "server-c"
    name: "SNTP"
    url: %q
    username: "fixture"
    password: "fixture"
`, sntp.server.URL)
	assertMediaSourceNameRoutes(t, config, []expectedSourceName{
		{serverName: "UHD", itemID: "item-uhd", sourceID: "source-uhd", wantName: "4K HDR 8.2M [UHD]"},
		{serverName: "终点站", itemID: "item-terminal", sourceID: "source-terminal", wantName: "4K HDR 8.7M [终点站]"},
		{serverName: "SNTP", itemID: "item-sntp", sourceID: "source-sntp", wantName: "4K DV 74.8M [SNTP]"},
	})
}

func TestUnifiedMediaSourceName_SingleUpstreamIncludesSourceTag(t *testing.T) {
	upstream := newTask6HTTPUpstream(t, "a", []map[string]any{
		task6HTTPMovie("item-single", displayNameFixtureSource("source-single", 1920, 800, 1737220, nil)),
	})
	assertMediaSourceNameRoutes(t, phase2SNTPFixtureConfig(upstream.server.URL), []expectedSourceName{
		{serverName: "SNTP Test Fixture", itemID: "item-single", sourceID: "source-single", wantName: "1080p SDR 1.7M [SNTP Test Fixture]"},
	})
}

func TestUnifiedMediaSourceName_ParentResumeAndPassthroughRoutes(t *testing.T) {
	resumeSource := displayNameFixtureSource("resume-src", 3840, 1608, 8202665, map[string]any{"VideoRange": "HDR10"})
	themeVideoSource := displayNameFixtureSource("theme-video-src", 1920, 1080, 4040713, map[string]any{"VideoRange": "SDR"})
	fallbackSource := displayNameFixtureSource("fallback-src", 3840, 2160, 74816746, map[string]any{"ExtendedVideoType": "DolbyVision"})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "fixture", "User": map[string]any{"Id": "fixture-user"}})
		case r.URL.Path == "/System/Info/Public":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "fixture"})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/fixture-user/Items/Resume":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []any{map[string]any{
					"Id": "ep-1", "Type": "Episode", "SeriesId": "series-1", "Name": "Ep 1",
					"MediaSources": []any{resumeSource},
				}},
				"TotalRecordCount": 1,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Items/movie-1/ThemeMedia":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ThemeVideosResult": map[string]any{
					"Items": []any{map[string]any{
						"Id": "theme-1", "Type": "Video", "Name": "Theme Clip",
						"MediaSources": []any{themeVideoSource},
					}},
					"TotalRecordCount": 1,
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/Custom/MediaSources/movie-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":           "movie-1",
				"MediaSources": []any{fallbackSource},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	withTempAppConfig(t, phase2SNTPFixtureConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		serverID := app.Upstream.Clients()[0].ID
		virtualSeries := app.IDStore.GetOrCreateVirtualID("series-1", serverID)
		virtualMovie := app.IDStore.GetOrCreateVirtualID("movie-1", serverID)

		t.Run("admin resume with ParentId", func(t *testing.T) {
			path := "/Users/" + app.Auth.ProxyUserID() + "/Items/Resume?ParentId=" + virtualSeries
			body := task6HTTPJSON(t, doJSONRequest(t, handler, http.MethodGet, path, nil, token))
			items := asItems(body)
			if len(items) != 1 {
				t.Fatalf("resume items = %d, want 1", len(items))
			}
			assertProjectedMediaSourceNames(t, items[0], []string{"4K HDR 8.2M [SNTP Test Fixture]"})
		})

		t.Run("ThemeMedia video item", func(t *testing.T) {
			body := task6HTTPJSON(t, doJSONRequest(t, handler, http.MethodGet, "/Items/"+virtualMovie+"/ThemeMedia", nil, token))
			videos, _ := body["ThemeVideosResult"].(map[string]any)
			items := asItems(videos)
			if len(items) != 1 {
				t.Fatalf("theme videos = %d, want 1", len(items))
			}
			sources := asItems(items[0]["MediaSources"])
			if len(sources) != 1 || sources[0]["Id"] == "theme-video-src" {
				t.Fatalf("theme media source ID not rewritten: %#v", sources)
			}
			assertProjectedMediaSourceNames(t, items[0], []string{"1080p SDR 4.0M [SNTP Test Fixture]"})
		})

		t.Run("fallback proxy direct MediaSources", func(t *testing.T) {
			body := task6HTTPJSON(t, doJSONRequest(t, handler, http.MethodGet, "/Custom/MediaSources/"+virtualMovie, nil, token))
			sources := asItems(body["MediaSources"])
			if len(sources) != 1 || sources[0]["Id"] == "fallback-src" {
				t.Fatalf("fallback media source ID not rewritten: %#v", sources)
			}
			assertProjectedMediaSourceNames(t, body, []string{"4K DV 74.8M [SNTP Test Fixture]"})
		})
	})
}

func TestMergeSourceDisplayMetadata_RejectsNonStringRangeFields(t *testing.T) {
	sanitized := mergeSourceDisplayMetadata(map[string]any{
		"Id": "s1",
		"MediaStreams": []any{map[string]any{
			"Type":              "Video",
			"VideoRange":        map[string]any{"nested": "bad"},
			"ExtendedVideoType": []any{"bad"},
			"ColorTransfer":     "smpte2084",
		}},
	})
	streams := asItems(sanitized["MediaStreams"])
	if len(streams) != 1 {
		t.Fatalf("streams = %d, want 1", len(streams))
	}
	if _, exists := streams[0]["VideoRange"]; exists {
		t.Errorf("non-string VideoRange should be dropped, got %#v", streams[0]["VideoRange"])
	}
	if _, exists := streams[0]["ExtendedVideoType"]; exists {
		t.Errorf("non-string ExtendedVideoType should be dropped, got %#v", streams[0]["ExtendedVideoType"])
	}
	if streams[0]["ColorTransfer"] != "smpte2084" {
		t.Errorf("ColorTransfer = %v, want smpte2084", streams[0]["ColorTransfer"])
	}
}

func TestUnifiedMediaSourceName_HydratedVersionsPreserveDynamicRange(t *testing.T) {
	const itemID = "item-hydrated"
	base := displayNameFixtureSource("base", 1920, 1080, 1737220, nil)
	dvMetadata := map[string]any{
		"VideoRange": "HDR", "VideoRangeType": "HDR10", "ExtendedVideoType": "DolbyVision",
		"ExtendedVideoSubType": "DoviProfile81", "ExtendedVideoSubTypeDescription": "Dolby Vision Profile 8.1",
		"ColorTransfer": "smpte2084", "ColorPrimaries": "bt2020", "ColorSpace": "bt2020nc",
	}
	dv := displayNameFixtureSource("hydrated-dv", 3840, 2160, 25000000, dvMetadata)
	hdr := displayNameFixtureSource("hydrated-hdr", 3840, 1608, 8728440, map[string]any{"VideoRange": "SDR", "ColorTransfer": "smpte2084"})
	partial := task6HTTPMovie(itemID, base)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": "fixture", "User": map[string]any{"Id": "fixture-user"}})
		case r.URL.Path == "/System/Info/Public":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "fixture"})
		case r.Method == http.MethodGet && r.URL.Path == "/Users/fixture-user/Items/"+itemID:
			_ = json.NewEncoder(w).Encode(partial)
		case r.Method == http.MethodPost && r.URL.Path == "/Items/"+itemID+"/PlaybackInfo":
			_ = json.NewEncoder(w).Encode(map[string]any{"MediaSources": []any{base, dv, hdr}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	withTempAppConfig(t, phase2SNTPFixtureConfig(upstream.URL), func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		client := app.Upstream.Clients()[0]
		id, err := app.IDStore.RegisterMergeItem(newMergeCandidate(client.ID, partial, nil, false), "")
		if err != nil {
			t.Fatal(err)
		}
		path := "/Users/" + app.Auth.ProxyUserID() + "/Items/" + id
		detail := task6HTTPJSON(t, doJSONRequest(t, handler, http.MethodGet, path, nil, token))
		assertProjectedMediaSourceNames(t, detail, []string{"1080p SDR 1.7M [SNTP Test Fixture]", "4K DV 25.0M [SNTP Test Fixture]", "4K HDR 8.7M [SNTP Test Fixture]"})
		dvID, err := app.IDStore.GetMergeMediaSourceID(client.ID, itemID, "hydrated-dv")
		if err != nil {
			t.Fatal(err)
		}
		for _, source := range asItems(detail["MediaSources"]) {
			if source["Id"] != dvID {
				continue
			}
			streams := asItems(source["MediaStreams"])
			if len(streams) != 1 {
				t.Fatalf("hydrated DV source has %d streams, want 1", len(streams))
			}
			for key, want := range dvMetadata {
				if got := streams[0][key]; got != want {
					t.Errorf("hydrated DV stream %s = %v, want %v", key, got, want)
				}
			}
			return
		}
		t.Fatal("hydrated DV source missing from detail")
	})
}

func displayNameFixtureSource(id string, width, height, bitrate int, metadata map[string]any) map[string]any {
	source := task6HTTPSource(id, 1000)
	source["Name"] = "Original " + id
	source["Bitrate"] = bitrate
	stream := map[string]any{"Type": "Video", "Width": width, "Height": height}
	for key, value := range metadata {
		stream[key] = value
	}
	source["MediaStreams"] = []any{stream}
	return source
}

type expectedSourceName struct {
	serverName, itemID, sourceID, wantName string
}

func assertMediaSourceNameRoutes(t *testing.T, config string, want []expectedSourceName) {
	t.Helper()
	withTempAppConfig(t, config, func(app *App, handler http.Handler) {
		token := loginToken(t, handler, "secret")
		itemsPath := "/Users/" + app.Auth.ProxyUserID() + "/Items"
		list := task6HTTPJSON(t, doJSONRequest(t, handler, http.MethodGet, itemsPath+"?Fields=MediaSources", nil, token))
		items := asItems(list)
		if len(items) != 1 || itemID(items[0]) == "" {
			t.Fatalf("list must return one item with an ID, got %v", items)
		}
		id := itemID(items[0])
		t.Run("list", func(t *testing.T) {
			assertMappedMediaSourceNames(t, app, items[0], want)
		})
		t.Run("detail", func(t *testing.T) {
			detail := task6HTTPJSON(t, doJSONRequest(t, handler, http.MethodGet, itemsPath+"/"+id, nil, token))
			assertMappedMediaSourceNames(t, app, detail, want)
		})
		t.Run("playback", func(t *testing.T) {
			playback := task6HTTPJSON(t, doJSONRequest(t, handler, http.MethodPost, "/Items/"+id+"/PlaybackInfo", map[string]any{}, token))
			assertMappedMediaSourceNames(t, app, playback, want)
		})
	})
}

func assertMappedMediaSourceNames(t *testing.T, app *App, payload map[string]any, want []expectedSourceName) {
	t.Helper()
	sources := asItems(payload["MediaSources"])
	if len(sources) != len(want) {
		t.Fatalf("MediaSources count = %d, want %d", len(sources), len(want))
	}
	serverIDs := map[string]string{}
	for _, client := range app.Upstream.Clients() {
		serverIDs[client.Name] = client.ID
	}
	byVirtualID := map[string]string{}
	for _, source := range sources {
		byVirtualID[itemText(source, "Id")] = itemText(source, "Name")
	}
	for _, exp := range want {
		serverID := serverIDs[exp.serverName]
		if serverID == "" {
			t.Fatalf("unknown upstream server %q", exp.serverName)
		}
		virtualID, err := app.IDStore.GetMergeMediaSourceID(serverID, exp.itemID, exp.sourceID)
		if err != nil {
			t.Fatalf("virtual source id for %+v: %v", exp, err)
		}
		route := app.IDStore.ResolveVirtualID(virtualID)
		if route == nil || route.ServerID != serverID || route.OriginalID != exp.sourceID {
			t.Fatalf("resolved route for %s = %+v, want server=%s source=%s", virtualID, route, serverID, exp.sourceID)
		}
		if got := byVirtualID[virtualID]; got != exp.wantName {
			t.Errorf("MediaSource[%s] (%s/%s) Name = %q, want %q", virtualID, exp.serverName, exp.sourceID, got, exp.wantName)
		}
	}
}

func assertProjectedMediaSourceNames(t *testing.T, payload map[string]any, want []string) {
	t.Helper()
	var got []string
	for _, source := range asItems(payload["MediaSources"]) {
		got = append(got, itemText(source, "Name"))
	}
	if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
		t.Errorf("MediaSources names = %q, want %q", got, want)
	}
}
