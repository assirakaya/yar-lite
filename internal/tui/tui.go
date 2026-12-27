package tui

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"

	"yar-lite/internal/config"
	"yar-lite/internal/player"
	"yar-lite/internal/radiko"
)

type winsize struct {
	Row    uint16
	Col    uint16
	Xpixel uint16
	Ypixel uint16
}

// App is a zero-dependency Linux ANSI TUI for browsing and playing Radiko live streams.
type App struct {
	client     *radiko.Client
	proxyBase  string
	proxyLabel string
	mpv        *player.MPV

	mu            sync.Mutex
	allStations   []radiko.Station
	filtered      []radiko.Station
	favorites     map[string]bool
	onlyFavorites bool
	cursor        int
	offset        int
	searchMode    bool
	searchQuery   string

	playingStation *radiko.Station
	nowPlaying     string
	statusMsg      string
	width          int
	height         int

	redrawCh chan struct{}
	noaStop  chan struct{}
}

// Run starts the interactive TUI and blocks until the user exits.
func Run(client *radiko.Client, proxyBase, proxyLabel string) error {
	cfg := config.Load()
	app := &App{
		client:     client,
		proxyBase:  strings.TrimRight(proxyBase, "/"),
		proxyLabel: proxyLabel,
		mpv:        player.NewMPV(cfg.Volume),
		favorites:  make(map[string]bool),
		width:      80,
		height:     24,
		redrawCh:   make(chan struct{}, 1),
	}
	for _, id := range cfg.Favorites {
		app.favorites[radiko.NormalizeStationID(id)] = true
	}

	app.mpv.SetOnExit(func(err error) {
		app.mu.Lock()
		if err != nil {
			app.statusMsg = fmt.Sprintf("mpv durdu: %v", err)
		} else {
			app.statusMsg = "Yayın durduruldu"
		}
		app.playingStation = nil
		app.nowPlaying = ""
		app.mu.Unlock()
		app.triggerRedraw()
	})
	defer app.mpv.Stop()

	fd := int(os.Stdin.Fd())
	origTerm, err := enableRawMode(fd)
	if err != nil {
		return fmt.Errorf("terminal raw modu açılamadı (gerçek bir terminalde çalıştırın): %w", err)
	}
	defer func() {
		restoreTerm(fd, origTerm)
		fmt.Print("\x1b[?25h\x1b[?1049l")
	}()

	// Enter alternate screen buffer and hide cursor.
	fmt.Print("\x1b[?1049h\x1b[?25l")
	app.updateSize(fd)

	// Handle terminal resize and termination signals.
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGWINCH, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	// Load station list asynchronously so TUI opens instantly.
	app.setStatus("İstasyonlar yükleniyor...")
	go app.loadStations(false)

	// Start input reader goroutine.
	keyCh := make(chan []byte, 16)
	go func() {
		buf := make([]byte, 32)
		for {
			n, err := os.Stdin.Read(buf)
			if err != nil || n == 0 {
				close(keyCh)
				return
			}
			cp := make([]byte, n)
			copy(cp, buf[:n])
			keyCh <- cp
		}
	}()

	app.render()

	for {
		select {
		case sig := <-sigCh:
			if sig == syscall.SIGWINCH {
				app.updateSize(fd)
				app.render()
				continue
			}
			return nil
		case <-app.redrawCh:
			app.render()
		case raw, ok := <-keyCh:
			if !ok {
				return nil
			}
			if quit := app.handleInput(raw); quit {
				return nil
			}
			app.render()
		}
	}
}

func (a *App) loadStations(force bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	regions, err := a.client.GetRegions(ctx, force)
	a.mu.Lock()
	if err != nil {
		a.statusMsg = fmt.Sprintf("Hata: %v (r ile tekrar deneyin)", err)
		a.mu.Unlock()
		a.triggerRedraw()
		return
	}

	var list []radiko.Station
	for _, r := range regions {
		list = append(list, r.Stations...)
	}
	a.allStations = list
	a.applyFilterLocked()
	a.statusMsg = fmt.Sprintf("%d istasyon yüklendi", len(list))
	a.mu.Unlock()
	a.triggerRedraw()
}

func (a *App) applyFilterLocked() {
	q := strings.ToLower(strings.TrimSpace(a.searchQuery))
	var favs, rest []radiko.Station

	for _, st := range a.allStations {
		isFav := a.favorites[st.ID]
		if a.onlyFavorites && !isFav {
			continue
		}
		if q != "" {
			haystack := strings.ToLower(st.ID + " " + st.Name + " " + st.ASCIIName + " " + st.RegionName + " " + st.AreaID)
			if !strings.Contains(haystack, q) {
				continue
			}
		}
		if isFav {
			favs = append(favs, st)
		} else {
			rest = append(rest, st)
		}
	}

	a.filtered = append(favs, rest...)
	if len(a.filtered) == 0 {
		a.cursor = 0
		a.offset = 0
		return
	}
	if a.cursor >= len(a.filtered) {
		a.cursor = len(a.filtered) - 1
	}
	if a.cursor < 0 {
		a.cursor = 0
	}
}

func (a *App) handleInput(raw []byte) bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.searchMode {
		return a.handleSearchInputLocked(raw)
	}

	// Escape sequences (arrow keys, page up/down, home/end).
	if len(raw) >= 3 && raw[0] == 0x1b && raw[1] == '[' {
		switch raw[2] {
		case 'A':
			a.moveCursorLocked(-1)
		case 'B':
			a.moveCursorLocked(1)
		case '5':
			a.moveCursorLocked(-a.listHeightLocked())
		case '6':
			a.moveCursorLocked(a.listHeightLocked())
		case 'H':
			a.cursor = 0
			a.offset = 0
		case 'F':
			if len(a.filtered) > 0 {
				a.cursor = len(a.filtered) - 1
			}
		}
		return false
	}

	switch raw[0] {
	case 3, 'q', 'Q': // Ctrl+C or q
		return true
	case 'j':
		a.moveCursorLocked(1)
	case 'k':
		a.moveCursorLocked(-1)
	case 'g':
		a.cursor = 0
		a.offset = 0
	case 'G':
		if len(a.filtered) > 0 {
			a.cursor = len(a.filtered) - 1
		}
	case '/':
		a.searchMode = true
	case 27: // Esc clears active search
		if a.searchQuery != "" || a.onlyFavorites {
			a.searchQuery = ""
			a.onlyFavorites = false
			a.applyFilterLocked()
		}
	case '\r', '\n':
		a.playSelectedLocked()
	case ' ':
		paused, err := a.mpv.TogglePause()
		if err != nil {
			a.statusMsg = err.Error()
		} else if paused {
			a.statusMsg = "Duraklatıldı"
		} else {
			a.statusMsg = "Devam ediyor"
		}
	case 's', 'S':
		a.stopPlaybackLocked()
	case '+', '=', ']':
		vol := a.mpv.ChangeVolume(5)
		a.statusMsg = fmt.Sprintf("Ses: %%%d", vol)
		a.saveConfigLocked()
	case '-', '_', '[':
		vol := a.mpv.ChangeVolume(-5)
		a.statusMsg = fmt.Sprintf("Ses: %%%d", vol)
		a.saveConfigLocked()
	case 'f':
		if len(a.filtered) > 0 {
			st := a.filtered[a.cursor]
			if a.favorites[st.ID] {
				delete(a.favorites, st.ID)
				a.statusMsg = fmt.Sprintf("%s favorilerden çıkarıldı", st.ID)
			} else {
				a.favorites[st.ID] = true
				a.statusMsg = fmt.Sprintf("%s favorilere eklendi", st.ID)
			}
			a.saveConfigLocked()
			a.applyFilterLocked()
		}
	case 'F':
		a.onlyFavorites = !a.onlyFavorites
		a.applyFilterLocked()
	case 'r', 'R':
		a.statusMsg = "İstasyon listesi yenileniyor..."
		go a.loadStations(true)
	}
	return false
}

func (a *App) handleSearchInputLocked(raw []byte) bool {
	if raw[0] == 3 { // Ctrl+C
		return true
	}
	if raw[0] == 27 { // Esc: exit search and clear
		a.searchMode = false
		a.searchQuery = ""
		a.applyFilterLocked()
		return false
	}
	if raw[0] == '\r' || raw[0] == '\n' {
		a.searchMode = false
		return false
	}
	if raw[0] == 127 || raw[0] == 8 { // Backspace
		if len(a.searchQuery) > 0 {
			_, size := utf8.DecodeLastRuneInString(a.searchQuery)
			a.searchQuery = a.searchQuery[:len(a.searchQuery)-size]
			a.applyFilterLocked()
		}
		return false
	}
	if raw[0] >= 32 {
		s := string(raw)
		if utf8.ValidString(s) {
			a.searchQuery += s
			a.applyFilterLocked()
		}
	}
	return false
}

func (a *App) moveCursorLocked(delta int) {
	if len(a.filtered) == 0 {
		return
	}
	a.cursor += delta
	if a.cursor < 0 {
		a.cursor = 0
	}
	if a.cursor >= len(a.filtered) {
		a.cursor = len(a.filtered) - 1
	}
}

func (a *App) playSelectedLocked() {
	if len(a.filtered) == 0 {
		return
	}
	st := a.filtered[a.cursor]
	streamURL := fmt.Sprintf("%s/live/%s.m3u8", a.proxyBase, st.ID)
	title := st.Name
	if st.ASCIIName != "" {
		title = fmt.Sprintf("%s (%s)", st.Name, st.ASCIIName)
	}

	if err := a.mpv.Play(streamURL, title); err != nil {
		a.statusMsg = fmt.Sprintf("Oynatma hatası: %v", err)
		return
	}

	cp := st
	a.playingStation = &cp
	a.nowPlaying = ""
	a.statusMsg = fmt.Sprintf("Çalıyor: %s [%s]", st.Name, st.ID)

	a.startNOAPollerLocked(st.ID)
}

func (a *App) stopPlaybackLocked() {
	if a.noaStop != nil {
		close(a.noaStop)
		a.noaStop = nil
	}
	a.mpv.Stop()
	a.playingStation = nil
	a.nowPlaying = ""
	a.statusMsg = "Yayın durduruldu"
}

func (a *App) startNOAPollerLocked(stationID string) {
	if a.noaStop != nil {
		close(a.noaStop)
	}
	stopCh := make(chan struct{})
	a.noaStop = stopCh

	go func() {
		fetch := func() {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			noa, err := a.client.GetNowPlaying(ctx, stationID)
			cancel()
			if err != nil || noa == nil {
				return
			}
			label := noa.Title
			if noa.Artist != "" && noa.Title != "" {
				label = noa.Artist + " - " + noa.Title
			} else if noa.Artist != "" {
				label = noa.Artist
			}
			a.mu.Lock()
			if a.playingStation != nil && a.playingStation.ID == stationID {
				a.nowPlaying = label
			}
			a.mu.Unlock()
			a.triggerRedraw()
		}

		fetch()
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				fetch()
			}
		}
	}()
}

func (a *App) listHeightLocked() int {
	h := a.height - 8
	if h < 3 {
		return 3
	}
	return h
}

func (a *App) render() {
	a.mu.Lock()
	defer a.mu.Unlock()

	w := a.width
	if w < 40 {
		w = 40
	}
	listH := a.listHeightLocked()

	// Keep cursor within visible window.
	if a.cursor < a.offset {
		a.offset = a.cursor
	}
	if a.cursor >= a.offset+listH {
		a.offset = a.cursor - listH + 1
	}
	if a.offset < 0 {
		a.offset = 0
	}

	playing, paused := a.mpv.State()
	vol := a.mpv.Volume()

	var sb strings.Builder
	sb.WriteString("\x1b[H") // Move cursor to top-left

	// Line 1: Header
	favBadge := ""
	if a.onlyFavorites {
		favBadge = " [Sadece Favoriler]"
	}
	header := fmt.Sprintf(" yar-lite | Proxy: %s | %d/%d istasyon%s",
		a.proxyLabel, len(a.filtered), len(a.allStations), favBadge)
	sb.WriteString("\x1b[1;37;44m")
	sb.WriteString(padRightWidth(header, w))
	sb.WriteString("\x1b[0m\r\n")

	// Line 2: Now Playing status
	var npLine string
	if a.playingStation != nil && playing {
		icon := "▶"
		if paused {
			icon = "⏸"
		}
		npLine = fmt.Sprintf(" %s %s [%s - %s] | Ses: %%%d",
			icon, a.playingStation.Name, a.playingStation.ID, a.playingStation.RegionName, vol)
		if a.nowPlaying != "" {
			npLine += " | ♪ " + a.nowPlaying
		}
	} else {
		npLine = fmt.Sprintf(" ■ Çalan yok | Ses: %%%d | %s", vol, a.statusMsg)
	}
	sb.WriteString("\x1b[1;32m")
	sb.WriteString(padRightWidth(npLine, w))
	sb.WriteString("\x1b[0m\r\n")

	// Line 3: Direct single URL for highlighted/playing station
	var urlLine string
	if len(a.filtered) > 0 {
		st := a.filtered[a.cursor]
		urlLine = fmt.Sprintf(" URL (%s): %s/live/%s.m3u8", st.ID, a.proxyBase, st.ID)
	} else {
		urlLine = " URL: -"
	}
	sb.WriteString("\x1b[36m")
	sb.WriteString(padRightWidth(urlLine, w))
	sb.WriteString("\x1b[0m\r\n")

	// Line 4: Search bar or divider
	if a.searchMode {
		sb.WriteString("\x1b[1;33m")
		sb.WriteString(padRightWidth(" Ara: "+a.searchQuery+"_", w))
		sb.WriteString("\x1b[0m\r\n")
	} else if a.searchQuery != "" {
		sb.WriteString("\x1b[33m")
		sb.WriteString(padRightWidth(" Filtre: "+a.searchQuery+" (Esc ile temizle)", w))
		sb.WriteString("\x1b[0m\r\n")
	} else {
		sb.WriteString("\x1b[90m")
		sb.WriteString(strings.Repeat("─", w))
		sb.WriteString("\x1b[0m\r\n")
	}

	// Station rows
	for i := 0; i < listH; i++ {
		idx := a.offset + i
		if idx >= len(a.filtered) {
			sb.WriteString(strings.Repeat(" ", w))
			sb.WriteString("\r\n")
			continue
		}
		st := a.filtered[idx]
		favMark := " "
		if a.favorites[st.ID] {
			favMark = "★"
		}
		playMark := " "
		if a.playingStation != nil && a.playingStation.ID == st.ID && playing {
			if paused {
				playMark = "⏸"
			} else {
				playMark = "▶"
			}
		}

		asciiPart := ""
		if st.ASCIIName != "" && st.ASCIIName != st.Name {
			asciiPart = " (" + st.ASCIIName + ")"
		}
		row := fmt.Sprintf(" %s%s %-10s %s%s  [%s]", favMark, playMark, st.ID, st.Name, asciiPart, st.RegionName)

		if idx == a.cursor {
			sb.WriteString("\x1b[7m")
			sb.WriteString(padRightWidth(row, w))
			sb.WriteString("\x1b[0m\r\n")
		} else {
			sb.WriteString(padRightWidth(row, w))
			sb.WriteString("\r\n")
		}
	}

	// Bottom divider + status + keybindings
	sb.WriteString("\x1b[90m")
	sb.WriteString(strings.Repeat("─", w))
	sb.WriteString("\x1b[0m\r\n")

	statusLine := " " + a.statusMsg
	sb.WriteString("\x1b[37m")
	sb.WriteString(padRightWidth(statusLine, w))
	sb.WriteString("\x1b[0m\r\n")

	help := " ↑↓/jk:Gez  Enter:Çal  Space:Duraklat  s:Durdur  +/-:Ses  /:Ara  f:Favori  F:FavFiltre  r:Yenile  q:Çık"
	sb.WriteString("\x1b[30;47m")
	sb.WriteString(padRightWidth(help, w))
	sb.WriteString("\x1b[0m")

	_, _ = os.Stdout.WriteString(sb.String())
}

func (a *App) triggerRedraw() {
	select {
	case a.redrawCh <- struct{}{}:
	default:
	}
}

func (a *App) setStatus(msg string) {
	a.mu.Lock()
	a.statusMsg = msg
	a.mu.Unlock()
}

func (a *App) updateSize(fd int) {
	var ws winsize
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&ws)))
	if errno == 0 && ws.Col > 0 && ws.Row > 0 {
		a.mu.Lock()
		a.width = int(ws.Col)
		a.height = int(ws.Row)
		a.mu.Unlock()
	}
}

func enableRawMode(fd int) (*syscall.Termios, error) {
	var orig syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TCGETS, uintptr(unsafe.Pointer(&orig))); errno != 0 {
		return nil, errno
	}
	raw := orig
	raw.Lflag &^= syscall.ECHO | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	raw.Iflag &^= syscall.IXON | syscall.ICRNL
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TCSETS, uintptr(unsafe.Pointer(&raw))); errno != 0 {
		return nil, errno
	}
	return &orig, nil
}

func restoreTerm(fd int, orig *syscall.Termios) {
	if orig == nil {
		return
	}
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TCSETS, uintptr(unsafe.Pointer(orig)))
}

func (a *App) saveConfigLocked() {
	_ = config.Save(a.favorites, a.mpv.Volume())
}

func runeDisplayWidth(r rune) int {
	switch {
	case r < 0x20:
		return 0
	case (r >= 0x1100 && r <= 0x115f) ||
		(r >= 0x2e80 && r <= 0xa4cf) ||
		(r >= 0xac00 && r <= 0xd7a3) ||
		(r >= 0xf900 && r <= 0xfaff) ||
		(r >= 0xfe10 && r <= 0xfe6f) ||
		(r >= 0xff00 && r <= 0xff60) ||
		(r >= 0xffe0 && r <= 0xffe6) ||
		(r >= 0x20000 && r <= 0x2fffd):
		return 2
	default:
		return 1
	}
}

func padRightWidth(s string, maxWidth int) string {
	var out strings.Builder
	cur := 0
	for _, r := range s {
		rw := runeDisplayWidth(r)
		if cur+rw > maxWidth {
			break
		}
		out.WriteRune(r)
		cur += rw
	}
	if cur < maxWidth {
		out.WriteString(strings.Repeat(" ", maxWidth-cur))
	}
	return out.String()
}
