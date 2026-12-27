package main

import (
	"fmt"
	"os"
	"path/filepath"
)

const iconIdleSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64">
  <rect x="8" y="20" width="48" height="34" rx="7" fill="none" stroke="#d8dee9" stroke-width="5"/>
  <line x1="18" y1="20" x2="46" y2="8" stroke="#d8dee9" stroke-width="5" stroke-linecap="round"/>
  <circle cx="24" cy="37" r="8" fill="none" stroke="#d8dee9" stroke-width="4.5"/>
  <line x1="39" y1="31" x2="48" y2="31" stroke="#d8dee9" stroke-width="4" stroke-linecap="round"/>
  <line x1="39" y1="39" x2="48" y2="39" stroke="#d8dee9" stroke-width="4" stroke-linecap="round"/>
  <line x1="39" y1="47" x2="48" y2="47" stroke="#d8dee9" stroke-width="4" stroke-linecap="round"/>
</svg>`

const iconPlayingSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64">
  <rect x="8" y="20" width="48" height="34" rx="7" fill="none" stroke="#a6e3a1" stroke-width="5"/>
  <line x1="18" y1="20" x2="46" y2="8" stroke="#a6e3a1" stroke-width="5" stroke-linecap="round"/>
  <circle cx="24" cy="37" r="8" fill="#a6e3a1"/>
  <line x1="39" y1="31" x2="48" y2="31" stroke="#a6e3a1" stroke-width="4" stroke-linecap="round"/>
  <line x1="39" y1="39" x2="48" y2="39" stroke="#a6e3a1" stroke-width="4" stroke-linecap="round"/>
  <line x1="39" y1="47" x2="48" y2="47" stroke="#a6e3a1" stroke-width="4" stroke-linecap="round"/>
</svg>`

const iconPausedSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64">
  <rect x="8" y="20" width="48" height="34" rx="7" fill="none" stroke="#f9e2af" stroke-width="5"/>
  <line x1="18" y1="20" x2="46" y2="8" stroke="#f9e2af" stroke-width="5" stroke-linecap="round"/>
  <rect x="19" y="30" width="4" height="14" rx="1.5" fill="#f9e2af"/>
  <rect x="26" y="30" width="4" height="14" rx="1.5" fill="#f9e2af"/>
  <line x1="39" y1="31" x2="48" y2="31" stroke="#f9e2af" stroke-width="4" stroke-linecap="round"/>
  <line x1="39" y1="39" x2="48" y2="39" stroke="#f9e2af" stroke-width="4" stroke-linecap="round"/>
  <line x1="39" y1="47" x2="48" y2="47" stroke="#f9e2af" stroke-width="4" stroke-linecap="round"/>
</svg>`

func ensureTrayIcons() (string, error) {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, fmt.Sprintf("yar-lite-icons-%d", os.Getuid()))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}

	files := map[string]string{
		"yar-radio.svg":         iconIdleSVG,
		"yar-radio-playing.svg": iconPlayingSVG,
		"yar-radio-paused.svg":  iconPausedSVG,
	}
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return "", err
		}
	}
	return dir, nil
}
