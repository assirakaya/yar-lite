package radiko

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestExtractPartialKey(t *testing.T) {
	if len(fullKeyBytes) != 125779 {
		t.Fatalf("unexpected embedded key length: got %d, want 125779", len(fullKeyBytes))
	}

	pk, err := ExtractPartialKey(100, 16)
	if err != nil {
		t.Fatalf("ExtractPartialKey failed: %v", err)
	}
	decoded, err := base64.StdEncoding.DecodeString(pk)
	if err != nil {
		t.Fatalf("invalid base64 output: %v", err)
	}
	if len(decoded) != 16 {
		t.Fatalf("decoded partial key len = %d, want 16", len(decoded))
	}

	if _, err := ExtractPartialKey(-1, 16); err == nil {
		t.Fatal("expected error for negative offset")
	}
	if _, err := ExtractPartialKey(len(fullKeyBytes), 1); err == nil {
		t.Fatal("expected error for out-of-bounds slice")
	}
}

func TestParseStationsXML(t *testing.T) {
	sample := `<?xml version="1.0" encoding="UTF-8"?>
<region>
  <stations region_id="JP13" region_name="関東">
    <station>
      <id>TBS</id>
      <name>TBSラジオ</name>
      <ascii_name>TBS RADIO</ascii_name>
      <area_id>JP13</area_id>
      <href>https://www.tbsradio.jp/</href>
    </station>
    <station>
      <id>FMT</id>
      <name>TOKYO FM</name>
      <ascii_name>TOKYO FM</ascii_name>
      <area_id>JP13</area_id>
    </station>
  </stations>
</region>`

	regions, err := ParseStationsXML(strings.NewReader(sample))
	if err != nil {
		t.Fatalf("ParseStationsXML error: %v", err)
	}
	if len(regions) != 1 {
		t.Fatalf("got %d regions, want 1", len(regions))
	}
	if len(regions[0].Stations) != 2 {
		t.Fatalf("got %d stations, want 2", len(regions[0].Stations))
	}
	if regions[0].Stations[0].ID != "TBS" || regions[0].Stations[0].AreaID != "JP13" {
		t.Fatalf("unexpected first station: %+v", regions[0].Stations[0])
	}
}

func TestFindLivePlaylistCreateURL(t *testing.T) {
	sample := `<?xml version="1.0" encoding="UTF-8"?>
<urls>
  <url areafree="0" timefree="1">
    <playlist_create_url>https://tf-f-rpaa-radiko.smartstream.ne.jp/tf/playlist.m3u8</playlist_create_url>
  </url>
  <url areafree="1" timefree="0">
    <playlist_create_url>https://c-radiko.smartstream.ne.jp/areafree/playlist.m3u8</playlist_create_url>
  </url>
  <url areafree="0" timefree="0">
    <playlist_create_url>https://f-radiko.smartstream.ne.jp/TBS/_definst_/simul-stream.stream/playlist.m3u8</playlist_create_url>
  </url>
</urls>`

	got, err := FindLivePlaylistCreateURL(strings.NewReader(sample))
	if err != nil {
		t.Fatalf("FindLivePlaylistCreateURL error: %v", err)
	}
	want := "https://f-radiko.smartstream.ne.jp/TBS/_definst_/simul-stream.stream/playlist.m3u8"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestGetAuthHandshakeAndCache(t *testing.T) {
	var auth1Count atomic.Int32
	var auth2Count atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/api/auth1":
			auth1Count.Add(1)
			if r.Header.Get("X-Radiko-App") != "aSmartPhone8" {
				http.Error(w, "bad app", http.StatusForbidden)
				return
			}
			w.Header().Set("X-Radiko-AuthToken", "tok-12345")
			w.Header().Set("X-Radiko-KeyLength", "16")
			w.Header().Set("X-Radiko-KeyOffset", "1000")
			w.WriteHeader(http.StatusOK)
		case "/v2/api/auth2":
			auth2Count.Add(1)
			if r.Header.Get("X-Radiko-AuthToken") != "tok-12345" {
				http.Error(w, "bad token", http.StatusForbidden)
				return
			}
			if r.Header.Get("X-Radiko-Partialkey") == "" {
				http.Error(w, "missing partial key", http.StatusForbidden)
				return
			}
			if !strings.HasSuffix(r.Header.Get("X-Radiko-Location"), ",gps") {
				http.Error(w, "missing gps", http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte("JP13,東京都,tokyo Japan\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	c := NewClient()
	c.BaseURL = ts.URL

	res1, err := c.GetAuth(context.Background(), "JP13")
	if err != nil {
		t.Fatalf("GetAuth failed: %v", err)
	}
	if res1.Token != "tok-12345" || res1.AreaID != "JP13" {
		t.Fatalf("unexpected auth result: %+v", res1)
	}

	// Second call should hit cache.
	_, err = c.GetAuth(context.Background(), "JP13")
	if err != nil {
		t.Fatalf("second GetAuth failed: %v", err)
	}
	if auth1Count.Load() != 1 || auth2Count.Load() != 1 {
		t.Fatalf("expected cached auth, got auth1=%d auth2=%d", auth1Count.Load(), auth2Count.Load())
	}

	// After invalidation, should re-authenticate.
	c.InvalidateAuth("JP13")
	_, err = c.GetAuth(context.Background(), "JP13")
	if err != nil {
		t.Fatalf("post-invalidate GetAuth failed: %v", err)
	}
	if auth1Count.Load() != 2 || auth2Count.Load() != 2 {
		t.Fatalf("expected fresh auth after invalidate, got auth1=%d auth2=%d", auth1Count.Load(), auth2Count.Load())
	}
}
