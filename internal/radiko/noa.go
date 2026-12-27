package radiko

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// NowPlaying holds the currently playing track metadata from Radiko's Music API.
type NowPlaying struct {
	Title  string `json:"title"`
	Artist string `json:"artist"`
	Stamp  string `json:"stamp"`
}

type noaResponse struct {
	Data []struct {
		Title               string `json:"title"`
		ArtistName          string `json:"artist_name"`
		DisplayedStartTime  string `json:"displayed_start_time"`
		Artist              *struct {
			Name string `json:"name"`
		} `json:"artist"`
	} `json:"data"`
}

// GetNowPlaying fetches the latest played song for stationID (live mode).
// Returns (nil, nil) if the station does not publish NOA metadata.
func (c *Client) GetNowPlaying(ctx context.Context, stationID string) (*NowPlaying, error) {
	id := NormalizeStationID(stationID)
	if !IsValidStationID(id) {
		return nil, fmt.Errorf("invalid stationId: %s", stationID)
	}

	url := fmt.Sprintf("%s/music/api/v1/noas/%s/latest?size=1", c.APIBaseURL, id)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUserAgent)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("noa fetch failed: HTTP %d", resp.StatusCode)
	}

	var parsed noaResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&parsed); err != nil {
		return nil, err
	}
	if len(parsed.Data) == 0 {
		return nil, nil
	}

	item := parsed.Data[0]
	artist := strings.TrimSpace(item.ArtistName)
	if artist == "" && item.Artist != nil {
		artist = strings.TrimSpace(item.Artist.Name)
	}
	title := strings.TrimSpace(item.Title)
	if title == "" && artist == "" {
		return nil, nil
	}

	return &NowPlaying{
		Title:  title,
		Artist: artist,
		Stamp:  strings.TrimSpace(item.DisplayedStartTime),
	}, nil
}
