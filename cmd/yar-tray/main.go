package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"yar-lite/internal/config"
	"yar-lite/internal/player"
	"yar-lite/internal/proxy"
	"yar-lite/internal/radiko"
)

const defaultAddr = "127.0.0.1:8787"

type trayApp struct {
	client     *radiko.Client
	proxyBase  string
	proxyLabel string
	mpv        *player.MPV
	notify     bool
	hasFuzzel  bool

	mu             sync.Mutex
	regions        []radiko.Region
	stationByID    map[string]radiko.Station
	favorites      map[string]bool
	loading        bool
	statusMsg      string
	playingStation *radiko.Station
	nowPlaying     string
	noaStop        chan struct{}
}

func main() {
	// GTK/AppIndicator must run exclusively on the main OS thread.
	runtime.LockOSThread()

	// Keep Go heap compact alongside GTK shared libraries.
	debug.SetGCPercent(50)
	debug.SetMemoryLimit(24 << 20)

	addr := flag.String("addr", defaultAddr, "Varsa kullanılacak yar-lite serve adresi")
	notify := flag.Bool("notify", true, "İstasyon değişiminde masaüstü bildirimi gönder (notify-send)")
	flag.Parse()

	iconDir, err := ensureTrayIcons()
	if err != nil {
		fmt.Fprintf(os.Stderr, "uyarı: ikonlar hazırlanamadı: %v\n", err)
	}

	client := radiko.NewClient()
	baseURL, label, cleanupProxy, err := resolveProxy(client, *addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hata: yerel proxy başlatılamadı: %v\n", err)
		os.Exit(1)
	}
	defer cleanupProxy()

	cfg := config.Load()
	favs := make(map[string]bool, len(cfg.Favorites))
	for _, id := range cfg.Favorites {
		favs[radiko.NormalizeStationID(id)] = true
	}

	_, fuzzelErr := exec.LookPath("fuzzel")

	app := &trayApp{
		client:      client,
		proxyBase:   strings.TrimRight(baseURL, "/"),
		proxyLabel:  label,
		mpv:         player.NewMPV(cfg.Volume),
		notify:      *notify,
		hasFuzzel:   fuzzelErr == nil,
		stationByID: make(map[string]radiko.Station),
		favorites:   favs,
		loading:     true,
		statusMsg:   "İstasyonlar yükleniyor...",
	}

	app.mpv.SetOnExit(func(exitErr error) {
		app.mu.Lock()
		if app.noaStop != nil {
			close(app.noaStop)
			app.noaStop = nil
		}
		app.playingStation = nil
		app.nowPlaying = ""
		if exitErr != nil {
			app.statusMsg = fmt.Sprintf("mpv durdu: %v", exitErr)
		} else {
			app.statusMsg = "Yayın durduruldu"
		}
		app.mu.Unlock()
		trayScheduleRebuild()
	})
	defer app.mpv.Stop()

	if !trayInit(iconDir, "yar-radio") {
		fmt.Fprintln(os.Stderr, "hata: GTK/AppIndicator başlatılamadı (Wayland/X11 oturumunda çalıştırın)")
		os.Exit(1)
	}

	trayRebuild = app.rebuildMenuOnMainThread
	app.rebuildMenuOnMainThread()

	// Fetch stations in background so tray icon appears immediately.
	go app.loadStations(false)

	// Graceful exit on SIGINT / SIGTERM.
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		app.stopPlayback()
		trayScheduleQuit()
	}()

	trayRunLoop()
}

func resolveProxy(client *radiko.Client, preferredAddr string) (baseURL, label string, cleanup func(), err error) {
	candidate := "http://" + strings.TrimPrefix(strings.TrimPrefix(preferredAddr, "http://"), "https://")
	if proxy.IsHealthy(candidate) {
		return candidate, preferredAddr + " (serve)", func() {}, nil
	}
	srv := proxy.NewServer(client)
	ephemeralBase, closeFn, err := srv.StartEphemeral()
	if err != nil {
		return "", "", nil, err
	}
	return ephemeralBase, strings.TrimPrefix(ephemeralBase, "http://") + " (dahili)", closeFn, nil
}

func (a *trayApp) loadStations(force bool) {
	a.mu.Lock()
	a.loading = true
	a.statusMsg = "İstasyonlar yükleniyor..."
	a.mu.Unlock()
	trayScheduleRebuild()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	regions, err := a.client.GetRegions(ctx, force)

	a.mu.Lock()
	a.loading = false
	if err != nil {
		a.statusMsg = fmt.Sprintf("Liste alınamadı: %v", err)
		a.mu.Unlock()
		trayScheduleRebuild()
		return
	}

	byID := make(map[string]radiko.Station, 128)
	total := 0
	for _, r := range regions {
		for _, st := range r.Stations {
			byID[st.ID] = st
			total++
		}
	}
	a.regions = regions
	a.stationByID = byID
	a.statusMsg = fmt.Sprintf("%d istasyon hazır", total)
	a.mu.Unlock()

	trayScheduleRebuild()
}

func (a *trayApp) playStation(st radiko.Station) {
	streamURL := fmt.Sprintf("%s/live/%s.m3u8", a.proxyBase, st.ID)
	title := st.Name
	if st.ASCIIName != "" && st.ASCIIName != st.Name {
		title = fmt.Sprintf("%s (%s)", st.Name, st.ASCIIName)
	}

	if err := a.mpv.Play(streamURL, title); err != nil {
		a.mu.Lock()
		a.statusMsg = fmt.Sprintf("Oynatma hatası: %v", err)
		a.mu.Unlock()
		trayScheduleRebuild()
		return
	}

	cp := st
	a.mu.Lock()
	a.playingStation = &cp
	a.nowPlaying = ""
	a.statusMsg = fmt.Sprintf("Çalıyor: %s", st.Name)
	a.startNOAPollerLocked(st.ID)
	a.mu.Unlock()

	a.sendNotification("yar-tray", fmt.Sprintf("▶ %s [%s]", title, st.RegionName))
	trayScheduleRebuild()
}

func (a *trayApp) stopPlayback() {
	a.mu.Lock()
	if a.noaStop != nil {
		close(a.noaStop)
		a.noaStop = nil
	}
	a.playingStation = nil
	a.nowPlaying = ""
	a.statusMsg = "Yayın durduruldu"
	a.mu.Unlock()

	a.mpv.Stop()
	trayScheduleRebuild()
}

func (a *trayApp) togglePause() {
	paused, err := a.mpv.TogglePause()
	a.mu.Lock()
	if err != nil {
		a.statusMsg = err.Error()
	} else if paused {
		a.statusMsg = "Duraklatıldı"
	} else {
		a.statusMsg = "Devam ediyor"
	}
	a.mu.Unlock()
	trayScheduleRebuild()
}

func (a *trayApp) setVolume(vol int) {
	v := a.mpv.SetVolume(vol)
	a.mu.Lock()
	a.statusMsg = fmt.Sprintf("Ses: %%%d", v)
	_ = config.Save(a.favorites, v)
	a.mu.Unlock()
	trayScheduleRebuild()
}

func (a *trayApp) changeVolume(delta int) {
	v := a.mpv.ChangeVolume(delta)
	a.mu.Lock()
	a.statusMsg = fmt.Sprintf("Ses: %%%d", v)
	_ = config.Save(a.favorites, v)
	a.mu.Unlock()
	trayScheduleRebuild()
}

func (a *trayApp) toggleFavorite(stationID string) {
	id := radiko.NormalizeStationID(stationID)
	a.mu.Lock()
	if a.favorites[id] {
		delete(a.favorites, id)
		a.statusMsg = fmt.Sprintf("%s favorilerden çıkarıldı", id)
	} else {
		a.favorites[id] = true
		a.statusMsg = fmt.Sprintf("%s favorilere eklendi", id)
	}
	_ = config.Save(a.favorites, a.mpv.Volume())
	a.mu.Unlock()
	trayScheduleRebuild()
}

func (a *trayApp) startNOAPollerLocked(stationID string) {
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

			changed := false
			a.mu.Lock()
			if a.playingStation != nil && a.playingStation.ID == stationID && a.nowPlaying != label {
				a.nowPlaying = label
				changed = true
			}
			a.mu.Unlock()

			if changed {
				trayScheduleRebuild()
			}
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

// openFuzzelPicker launches Hyprland-native fuzzel dmenu for fast keyboard station search.
func (a *trayApp) openFuzzelPicker() {
	a.mu.Lock()
	regions := a.regions
	favs := make(map[string]bool, len(a.favorites))
	for k, v := range a.favorites {
		favs[k] = v
	}
	byID := make(map[string]radiko.Station, len(a.stationByID))
	for k, v := range a.stationByID {
		byID[k] = v
	}
	a.mu.Unlock()

	if len(byID) == 0 {
		return
	}

	var favLines, restLines []string
	for _, r := range regions {
		for _, st := range r.Stations {
			ascii := ""
			if st.ASCIIName != "" && st.ASCIIName != st.Name {
				ascii = " (" + st.ASCIIName + ")"
			}
			if favs[st.ID] {
				favLines = append(favLines, fmt.Sprintf("★ %s | %s%s | %s", st.ID, st.Name, ascii, r.RegionName))
			} else {
				restLines = append(restLines, fmt.Sprintf("  %s | %s%s | %s", st.ID, st.Name, ascii, r.RegionName))
			}
		}
	}

	input := strings.Join(append(favLines, restLines...), "\n") + "\n"
	cmd := exec.Command("fuzzel", "--dmenu", "-i", "-p", "Radiko > ")
	cmd.Stdin = strings.NewReader(input)
	var out bytes.Buffer
	cmd.Stdout = &out

	if err := cmd.Run(); err != nil {
		return
	}

	choice := strings.TrimSpace(out.String())
	if choice == "" {
		return
	}
	parts := strings.SplitN(choice, "|", 2)
	idField := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(parts[0]), "★"))
	id := radiko.NormalizeStationID(idField)
	if st, ok := byID[id]; ok {
		a.playStation(st)
	}
}

func (a *trayApp) sendNotification(title, body string) {
	if !a.notify {
		return
	}
	if _, err := exec.LookPath("notify-send"); err != nil {
		return
	}
	_ = exec.Command("notify-send", "-a", "yar-tray", "-t", "3000", title, body).Start()
}

// rebuildMenuOnMainThread MUST only run on the GTK main thread.
func (a *trayApp) rebuildMenuOnMainThread() {
	// Reload favorites from disk so additions/removals in TUI sync automatically.
	diskCfg := config.Load()

	a.mu.Lock()
	syncedFavs := make(map[string]bool, len(diskCfg.Favorites))
	for _, id := range diskCfg.Favorites {
		syncedFavs[radiko.NormalizeStationID(id)] = true
	}
	a.favorites = syncedFavs
	regions := a.regions
	loading := a.loading
	statusMsg := a.statusMsg
	playingStation := a.playingStation
	nowPlaying := a.nowPlaying
	favs := make(map[string]bool, len(a.favorites))
	for k, v := range a.favorites {
		favs[k] = v
	}
	a.mu.Unlock()

	isPlaying, isPaused := a.mpv.State()
	vol := a.mpv.Volume()

	// Update tray icon based on playback state.
	switch {
	case playingStation != nil && isPlaying && isPaused:
		traySetIcon("yar-radio-paused", "Duraklatıldı: "+playingStation.Name)
	case playingStation != nil && isPlaying:
		traySetIcon("yar-radio-playing", "Çalıyor: "+playingStation.Name)
	default:
		traySetIcon("yar-radio", "yar-tray (Radiko)")
	}

	resetTrayActions()
	menu := newTrayMenu()

	// Status header
	if playingStation != nil && isPlaying {
		icon := "▶"
		if isPaused {
			icon = "⏸"
		}
		menu.addLabel(fmt.Sprintf("%s %s [%s]", icon, playingStation.Name, playingStation.ID))
		if nowPlaying != "" {
			menu.addLabel("♪ " + nowPlaying)
		}
	} else if loading {
		menu.addLabel("⏳ " + statusMsg)
	} else {
		menu.addLabel("■ Çalan yok  (" + a.proxyLabel + ")")
	}

	menu.addSeparator()

	// Fast keyboard search via fuzzel if available
	if a.hasFuzzel && len(regions) > 0 {
		menu.addAction("🔍 İstasyon Ara (fuzzel)...", func() {
			a.openFuzzelPicker()
		})
	}

	// Playback controls when active
	if playingStation != nil && isPlaying {
		if isPaused {
			menu.addAction("▶ Devam Et", a.togglePause)
		} else {
			menu.addAction("⏸ Duraklat", a.togglePause)
		}
		menu.addAction("■ Durdur", a.stopPlayback)

		activeID := playingStation.ID
		if favs[activeID] {
			menu.addAction("☆ Favorilerden Çıkar ("+activeID+")", func() {
				a.toggleFavorite(activeID)
			})
		} else {
			menu.addAction("★ Favorilere Ekle ("+activeID+")", func() {
				a.toggleFavorite(activeID)
			})
		}
	}

	// Volume submenu
	volMenu := menu.addSubmenu(fmt.Sprintf("🔊 Ses (%%%d)", vol), true)
	volMenu.addAction("+10%", func() { a.changeVolume(10) })
	volMenu.addAction("-10%", func() { a.changeVolume(-10) })
	volMenu.addSeparator()
	for _, preset := range []int{100, 80, 60, 40, 20, 0} {
		p := preset
		label := fmt.Sprintf("%%%d", p)
		if p == 0 {
			label = "Sessiz (%0)"
		}
		if p == vol {
			label = "● " + label
		}
		volMenu.addAction(label, func() { a.setVolume(p) })
	}

	menu.addSeparator()

	// Favorites submenu
	var favStations []radiko.Station
	for _, r := range regions {
		for _, st := range r.Stations {
			if favs[st.ID] {
				favStations = append(favStations, st)
			}
		}
	}
	favMenu := menu.addSubmenu(fmt.Sprintf("★ Favoriler (%d)", len(favStations)), len(favStations) > 0)
	for _, st := range favStations {
		station := st
		prefix := ""
		if playingStation != nil && playingStation.ID == station.ID && isPlaying {
			prefix = "▶ "
		}
		favMenu.addAction(fmt.Sprintf("%s%s [%s]", prefix, station.Name, station.ID), func() {
			a.playStation(station)
		})
	}

	// Regions -> Stations submenus
	regionsMenu := menu.addSubmenu(fmt.Sprintf("📻 Bölgeler (%d)", len(regions)), len(regions) > 0)
	for _, reg := range regions {
		sub := regionsMenu.addSubmenu(fmt.Sprintf("%s (%d)", reg.RegionName, len(reg.Stations)), len(reg.Stations) > 0)
		for _, st := range reg.Stations {
			station := st
			label := station.Name
			if station.ASCIIName != "" && station.ASCIIName != station.Name {
				label = fmt.Sprintf("%s (%s)", station.Name, station.ASCIIName)
			}
			if playingStation != nil && playingStation.ID == station.ID && isPlaying {
				label = "▶ " + label
			} else if favs[station.ID] {
				label = "★ " + label
			}
			sub.addAction(label, func() {
				a.playStation(station)
			})
		}
	}

	menu.addSeparator()
	menu.addAction("🔄 Listeyi Yenile", func() {
		a.loadStations(true)
	})
	menu.addAction("❌ Çıkış", func() {
		a.stopPlayback()
		trayScheduleQuit()
	})

	menu.apply()
}
