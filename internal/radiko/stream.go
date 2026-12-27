package radiko

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type xmlStreamURL struct {
	Timefree          string `xml:"timefree,attr"`
	Areafree          string `xml:"areafree,attr"`
	PlaylistCreateURL string `xml:"playlist_create_url"`
}

// FindLivePlaylistCreateURL extracts the live non-areafree playlist_create_url from pc_html5 XML.
func FindLivePlaylistCreateURL(r io.Reader) (string, error) {
	dec := xml.NewDecoder(r)
	foundAny := false

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("parse stream xml: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "url" {
			continue
		}
		foundAny = true

		var u xmlStreamURL
		if err := dec.DecodeElement(&u, &se); err != nil {
			return "", fmt.Errorf("decode stream url element: %w", err)
		}
		if u.Timefree == "0" && u.Areafree == "0" {
			playlistURL := strings.TrimSpace(u.PlaylistCreateURL)
			if playlistURL != "" {
				return playlistURL, nil
			}
		}
	}

	if !foundAny {
		return "", fmt.Errorf("no stream URLs found in XML")
	}
	return "", fmt.Errorf("no matching live stream URL found")
}

// GetLivePlaylistURL builds a fresh live HLS playlist URL for stationID.
func (c *Client) GetLivePlaylistURL(ctx context.Context, stationID string) (string, error) {
	id := NormalizeStationID(stationID)
	if !IsValidStationID(id) {
		return "", fmt.Errorf("invalid stationId: %s", stationID)
	}

	baseURL, err := c.getLivePlaylistBaseURL(ctx, id)
	if err != nil {
		return "", err
	}

	lsid := genRandomHex(16)
	return fmt.Sprintf("%s?station_id=%s&l=15&lsid=%s&type=b", baseURL, id, lsid), nil
}

func (c *Client) getLivePlaylistBaseURL(ctx context.Context, stationID string) (string, error) {
	c.streamMu.RLock()
	if cached, ok := c.streamCache[stationID]; ok && time.Since(cached.fetchedAt) < streamCacheTTL {
		c.streamMu.RUnlock()
		return cached.url, nil
	}
	c.streamMu.RUnlock()

	url := fmt.Sprintf("%s/v3/station/stream/pc_html5/%s.xml", c.BaseURL, stationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", browserUserAgent)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("stream info fetch failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("stream info fetch failed: HTTP %d", resp.StatusCode)
	}

	playlistBase, err := FindLivePlaylistCreateURL(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}

	c.streamMu.Lock()
	c.streamCache[stationID] = cachedStreamBase{url: playlistBase, fetchedAt: time.Now()}
	c.streamMu.Unlock()

	return playlistBase, nil
}
