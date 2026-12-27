package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"

	"yar-lite/internal/radiko"
)

// State stores user preferences shared between yar-lite TUI and yar-tray.
type State struct {
	Favorites []string `json:"favorites"`
	Volume    int      `json:"volume"`
}

// Path returns ~/.config/yar-lite/config.json.
func Path() string {
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		dir = filepath.Join(os.Getenv("HOME"), ".config")
	}
	return filepath.Join(dir, "yar-lite", "config.json")
}

// Load reads saved favorites and volume (falling back to sensible defaults).
func Load() State {
	st := State{Volume: 80}
	data, err := os.ReadFile(Path())
	if err != nil {
		return st
	}
	_ = json.Unmarshal(data, &st)
	if st.Volume < 0 || st.Volume > 130 {
		st.Volume = 80
	}
	return st
}

// Save writes favorites (sorted, deduplicated) and volume to disk.
func Save(favorites map[string]bool, volume int) error {
	favs := make([]string, 0, len(favorites))
	for id, ok := range favorites {
		if ok {
			favs = append(favs, radiko.NormalizeStationID(id))
		}
	}
	sort.Strings(favs)

	if volume < 0 {
		volume = 0
	}
	if volume > 130 {
		volume = 130
	}

	p := Path()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(State{Favorites: favs, Volume: volume}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, data, 0o644)
}
