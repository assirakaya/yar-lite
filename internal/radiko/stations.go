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

// Station represents a single Radiko radio station.
type Station struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ASCIIName  string `json:"asciiName"`
	AreaID     string `json:"areaId"`
	RegionID   string `json:"regionId"`
	RegionName string `json:"regionName"`
	Href       string `json:"href,omitempty"`
}

// Region groups stations by Japanese broadcast region.
type Region struct {
	RegionID   string    `json:"regionId"`
	RegionName string    `json:"regionName"`
	Stations   []Station `json:"stations"`
}

type xmlStationsGroup struct {
	RegionID   string       `xml:"region_id,attr"`
	RegionName string       `xml:"region_name,attr"`
	Stations   []xmlStation `xml:"station"`
}

type xmlStation struct {
	ID        string `xml:"id"`
	Name      string `xml:"name"`
	ASCIIName string `xml:"ascii_name"`
	AreaID    string `xml:"area_id"`
	Href      string `xml:"href"`
}

// ParseStationsXML parses Radiko's region/full.xml into grouped regions.
func ParseStationsXML(r io.Reader) ([]Region, error) {
	dec := xml.NewDecoder(r)
	var regions []Region

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse stations xml: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "stations" {
			continue
		}

		var grp xmlStationsGroup
		if err := dec.DecodeElement(&grp, &se); err != nil {
			return nil, fmt.Errorf("decode stations block: %w", err)
		}

		region := Region{
			RegionID:   strings.TrimSpace(grp.RegionID),
			RegionName: strings.TrimSpace(grp.RegionName),
			Stations:   make([]Station, 0, len(grp.Stations)),
		}
		for _, s := range grp.Stations {
			id := NormalizeStationID(s.ID)
			if id == "" {
				continue
			}
			region.Stations = append(region.Stations, Station{
				ID:         id,
				Name:       strings.TrimSpace(s.Name),
				ASCIIName:  strings.TrimSpace(s.ASCIIName),
				AreaID:     strings.TrimSpace(s.AreaID),
				RegionID:   region.RegionID,
				RegionName: region.RegionName,
				Href:       strings.TrimSpace(s.Href),
			})
		}
		regions = append(regions, region)
	}

	return regions, nil
}

// GetRegions returns all nationwide stations grouped by region (cached for 1 hour).
func (c *Client) GetRegions(ctx context.Context, forceRefresh bool) ([]Region, error) {
	if !forceRefresh {
		c.stationMu.RLock()
		if len(c.regions) > 0 && time.Since(c.stationFetchedAt) < stationCacheTTL {
			out := c.regions
			c.stationMu.RUnlock()
			return out, nil
		}
		c.stationMu.RUnlock()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/v3/station/region/full.xml", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUserAgent)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch station list: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("station list fetch failed: HTTP %d", resp.StatusCode)
	}

	regions, err := ParseStationsXML(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}

	areaMap := make(map[string]string, 128)
	for _, region := range regions {
		for _, st := range region.Stations {
			if st.AreaID != "" {
				areaMap[st.ID] = st.AreaID
			}
		}
	}

	c.stationMu.Lock()
	c.regions = regions
	c.stationAreaMap = areaMap
	c.stationFetchedAt = time.Now()
	c.stationMu.Unlock()

	return regions, nil
}

// GetAreaIDForStation resolves a station's broadcast areaId (e.g. TBS -> JP13).
func (c *Client) GetAreaIDForStation(ctx context.Context, stationID string) (string, error) {
	id := NormalizeStationID(stationID)
	if !IsValidStationID(id) {
		return "", fmt.Errorf("invalid stationId: %s", stationID)
	}

	c.stationMu.RLock()
	if c.stationAreaMap != nil && time.Since(c.stationFetchedAt) < stationCacheTTL {
		if areaID, ok := c.stationAreaMap[id]; ok {
			c.stationMu.RUnlock()
			return areaID, nil
		}
	}
	c.stationMu.RUnlock()

	if _, err := c.GetRegions(ctx, false); err != nil {
		return "", err
	}

	c.stationMu.RLock()
	areaID, ok := c.stationAreaMap[id]
	c.stationMu.RUnlock()
	if !ok {
		return "", fmt.Errorf("unknown station: %s", id)
	}
	return areaID, nil
}
