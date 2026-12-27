package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"yar-lite/internal/radiko"
)

func TestIsAllowedProxyHost(t *testing.T) {
	allowed := []string{
		"radiko.jp",
		"f-radiko.smartstream.ne.jp",
		"c-radiko.radiko-cf.com",
		"api.radiko.jp",
	}
	for _, h := range allowed {
		if !IsAllowedProxyHost(h) {
			t.Errorf("expected host %q to be allowed", h)
		}
	}

	blocked := []string{
		"example.com",
		"evilradiko.jp",
		"127.0.0.1",
		"radiko.jp.evil.com",
	}
	for _, h := range blocked {
		if IsAllowedProxyHost(h) {
			t.Errorf("expected host %q to be blocked", h)
		}
	}
}

func TestRewritePlaylist(t *testing.T) {
	s := NewServer(radiko.NewClient())
	playlist := `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-KEY:METHOD=AES-128,URI="key.bin"
#EXTINF:5.0,
chunk_001.aac
https://f-radiko.smartstream.ne.jp/TBS/chunk_002.aac`

	rewritten, err := s.RewritePlaylist(
		playlist,
		"https://f-radiko.smartstream.ne.jp/TBS/chunklist.m3u8",
		"http://127.0.0.1:8787",
		"JP13",
	)
	if err != nil {
		t.Fatalf("RewritePlaylist failed: %v", err)
	}

	if !strings.Contains(rewritten, `URI="http://127.0.0.1:8787/proxy?area=JP13&u=`) {
		t.Fatalf("key URI was not rewritten:\n%s", rewritten)
	}
	if strings.Contains(rewritten, "\nchunk_001.aac") {
		t.Fatalf("relative chunk URL was not rewritten:\n%s", rewritten)
	}
	if strings.Contains(rewritten, "https://f-radiko.smartstream.ne.jp/TBS/chunk_002.aac") {
		t.Fatalf("absolute chunk URL was not rewritten:\n%s", rewritten)
	}
}

func TestEndToEndLiveProxyAndTokenRetry(t *testing.T) {
	var tokenSeq atomic.Int32
	var chunkHits atomic.Int32

	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v3/station/region/full.xml":
			_, _ = w.Write([]byte(`<region><stations region_id="JP13" region_name="関東"><station><id>TBS</id><name>TBSラジオ</name><ascii_name>TBS RADIO</ascii_name><area_id>JP13</area_id></station></stations></region>`))
		case "/v3/station/stream/pc_html5/TBS.xml":
			_, _ = w.Write([]byte(`<urls><url areafree="0" timefree="0"><playlist_create_url>` + upstream.URL + `/hls/playlist.m3u8</playlist_create_url></url></urls>`))
		case "/v2/api/auth1":
			n := tokenSeq.Add(1)
			tok := "token-1"
			if n > 1 {
				tok = "token-2"
			}
			w.Header().Set("X-Radiko-AuthToken", tok)
			w.Header().Set("X-Radiko-KeyLength", "16")
			w.Header().Set("X-Radiko-KeyOffset", "500")
			w.WriteHeader(http.StatusOK)
		case "/v2/api/auth2":
			_, _ = w.Write([]byte("JP13,東京都,tokyo Japan\n"))
		case "/hls/playlist.m3u8":
			if r.Header.Get("X-Radiko-AuthToken") == "" {
				http.Error(w, "no auth", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:5.0,\nseg01.aac\n"))
		case "/hls/seg01.aac":
			hit := chunkHits.Add(1)
			// Simulate token expiration on first segment attempt to test automatic retry.
			if hit == 1 && r.Header.Get("X-Radiko-AuthToken") == "token-1" {
				http.Error(w, "expired", http.StatusForbidden)
				return
			}
			if r.Header.Get("X-Radiko-AuthToken") != "token-2" {
				http.Error(w, "wrong token", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "audio/aac")
			_, _ = w.Write([]byte("AAC-AUDIO-PAYLOAD"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	client := radiko.NewClient()
	client.BaseURL = upstream.URL
	srv := NewServer(client)
	srv.AllowUnsafeTargetForTest = true

	localProxy := httptest.NewServer(srv.Handler())
	defer localProxy.Close()

	// 1. Request single permanent station URL /live/TBS.m3u8
	resp, err := http.Get(localProxy.URL + "/live/TBS.m3u8")
	if err != nil {
		t.Fatalf("GET /live/TBS.m3u8 failed: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(bodyBytes))
	}

	// Extract rewritten segment URL from returned playlist
	var segURL string
	for _, line := range strings.Split(string(bodyBytes), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "http://") {
			segURL = line
			break
		}
	}
	if segURL == "" {
		t.Fatalf("no rewritten segment URL found in playlist:\n%s", string(bodyBytes))
	}

	// 2. Fetch segment URL (triggers 403 -> automatic auth refresh -> 200)
	segResp, err := http.Get(segURL)
	if err != nil {
		t.Fatalf("GET rewritten segment failed: %v", err)
	}
	segBytes, _ := io.ReadAll(segResp.Body)
	segResp.Body.Close()
	if segResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after token retry, got %d", segResp.StatusCode)
	}
	if string(segBytes) != "AAC-AUDIO-PAYLOAD" {
		t.Fatalf("unexpected segment payload: %q", string(segBytes))
	}

	// 3. Verify /links.md and /playlist.m3u endpoints
	mdResp, err := http.Get(localProxy.URL + "/links.md")
	if err != nil {
		t.Fatalf("GET /links.md failed: %v", err)
	}
	mdBytes, _ := io.ReadAll(mdResp.Body)
	mdResp.Body.Close()
	if !strings.Contains(string(mdBytes), localProxy.URL+"/live/TBS.m3u8") {
		t.Fatalf("expected individual station URL in /links.md:\n%s", string(mdBytes))
	}

	m3uResp, err := http.Get(localProxy.URL + "/playlist.m3u")
	if err != nil {
		t.Fatalf("GET /playlist.m3u failed: %v", err)
	}
	m3uBytes, _ := io.ReadAll(m3uResp.Body)
	m3uResp.Body.Close()
	if !strings.Contains(string(m3uBytes), "#EXTM3U") || !strings.Contains(string(m3uBytes), localProxy.URL+"/live/TBS.m3u8") {
		t.Fatalf("unexpected /playlist.m3u:\n%s", string(m3uBytes))
	}
}
