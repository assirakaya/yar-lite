package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"yar-lite/internal/player"
	"yar-lite/internal/proxy"
	"yar-lite/internal/radiko"
	"yar-lite/internal/tui"
)

const defaultAddr = "127.0.0.1:8787"

func main() {
	// Keep Go runtime heap tightly bounded for ultra-low background RAM usage.
	debug.SetGCPercent(50)
	debug.SetMemoryLimit(16 << 20) // 16 MiB soft memory limit

	if len(os.Args) < 2 {
		if err := runTUI(nil); err != nil {
			fmt.Fprintf(os.Stderr, "hata: %v\n", err)
			os.Exit(1)
		}
		return
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "tui":
		err = runTUI(args)
	case "serve":
		err = runServe(args)
	case "play":
		err = runPlay(args)
	case "list":
		err = runList(args)
	case "export-links":
		err = runExportLinks(args)
	case "export-m3u":
		err = runExportM3U(args)
	case "help", "-h", "--help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "bilinmeyen komut: %s\n\n", cmd)
		printUsage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "hata: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Printf(`yar-lite - Radiko için ultra hafif tek binary canlı radyo oynatıcı ve yerel HLS proxy

Kullanım:
  yar-lite                                  Etkileşimli TUI oynatıcıyı başlat (Mod A)
  yar-lite tui [--addr 127.0.0.1:8787]      TUI oynatıcı (çalışan serve varsa onu kullanır)
  yar-lite serve [--addr 127.0.0.1:8787]    Arka plan yerel HLS proxy servisi (Mod B)
  yar-lite play <ID> [--volume 80]          Tek bir istasyonu doğrudan mpv ile çal (ör: TBS)
  yar-lite list [--search <metin>]          Tüm istasyonları ve tekil URL'lerini listele
  yar-lite export-links [--out link.md]     Tüm istasyonlar için tekil linkleri link.md'ye yaz
  yar-lite export-m3u [--out radiko.m3u]    Tüm istasyonları standart M3U listesi olarak dışa aktar

Serve Modu Endpoint'leri (varsayılan http://%s):
  GET /live/<STATION_ID>.m3u8   Her istasyon için kalıcı, tekil HLS akış URL'si
  GET /playlist.m3u             Tüm istasyonlar için M3U çalma listesi
  GET /links.md                 Markdown formatında tüm istasyonların tekil link listesi
  GET /stations.json            JSON formatında istasyon listesi
  GET /health                   Servis durum kontrolü
`, defaultAddr)
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", defaultAddr, "Dinlenecek yerel adres")
	_ = fs.Parse(args)

	client := radiko.NewClient()
	srvProxy := proxy.NewServer(client)
	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srvProxy.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	errCh := make(chan error, 1)
	go func() {
		fmt.Printf("yar-lite proxy dinliyor: http://%s\n", *addr)
		fmt.Printf("  Tekil istasyon URL örneği : http://%s/live/TBS.m3u8\n", *addr)
		fmt.Printf("  M3U çalma listesi         : http://%s/playlist.m3u\n", *addr)
		fmt.Printf("  Markdown link listesi     : http://%s/links.md\n", *addr)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-sigCh:
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return httpSrv.Shutdown(ctx)
	}
}

func resolveProxy(client *radiko.Client, preferredAddr string) (baseURL, label string, cleanup func(), err error) {
	candidate := "http://" + strings.TrimPrefix(strings.TrimPrefix(preferredAddr, "http://"), "https://")
	if proxy.IsHealthy(candidate) {
		return candidate, preferredAddr + " (serve)", func() {}, nil
	}

	srvProxy := proxy.NewServer(client)
	ephemeralBase, closeFn, err := srvProxy.StartEphemeral()
	if err != nil {
		return "", "", nil, err
	}
	return ephemeralBase, strings.TrimPrefix(ephemeralBase, "http://") + " (dahili)", closeFn, nil
}

func runTUI(args []string) error {
	fs := flag.NewFlagSet("tui", flag.ExitOnError)
	addr := fs.String("addr", defaultAddr, "Varsa kullanılacak serve adresi")
	_ = fs.Parse(args)

	client := radiko.NewClient()
	baseURL, label, cleanup, err := resolveProxy(client, *addr)
	if err != nil {
		return err
	}
	defer cleanup()

	return tui.Run(client, baseURL, label)
}

func runPlay(args []string) error {
	fs := flag.NewFlagSet("play", flag.ExitOnError)
	addr := fs.String("addr", defaultAddr, "Varsa kullanılacak serve adresi")
	volume := fs.Int("volume", 80, "Ses seviyesi (0-130)")
	_ = fs.Parse(args)

	if fs.NArg() < 1 {
		return fmt.Errorf("istasyon ID belirtin (ör: yar-lite play TBS)")
	}
	stationID := radiko.NormalizeStationID(fs.Arg(0))
	if !radiko.IsValidStationID(stationID) {
		return fmt.Errorf("geçersiz istasyon ID: %s", stationID)
	}

	client := radiko.NewClient()
	baseURL, label, cleanup, err := resolveProxy(client, *addr)
	if err != nil {
		return err
	}
	defer cleanup()

	streamURL := fmt.Sprintf("%s/live/%s.m3u8", baseURL, stationID)
	mpv := player.NewMPV(*volume)
	doneCh := make(chan error, 1)
	mpv.SetOnExit(func(err error) {
		doneCh <- err
	})

	fmt.Printf("Çalıyor: %s (Proxy: %s)\n", stationID, label)
	fmt.Printf("Stream URL: %s\n", streamURL)
	fmt.Println("Durdurmak için Ctrl+C'ye basın.")

	if err := mpv.Play(streamURL, "Radiko "+stationID); err != nil {
		return err
	}
	defer mpv.Stop()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	select {
	case <-sigCh:
		return nil
	case err := <-doneCh:
		return err
	}
}

func runList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ExitOnError)
	search := fs.String("search", "", "İstasyon adı, ID veya bölge filtresi")
	base := fs.String("base", "http://"+defaultAddr, "Linkler için yerel proxy taban adresi")
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	client := radiko.NewClient()
	regions, err := client.GetRegions(ctx, false)
	if err != nil {
		return err
	}

	q := strings.ToLower(strings.TrimSpace(*search))
	baseTrimmed := strings.TrimRight(*base, "/")
	count := 0

	for _, reg := range regions {
		for _, st := range reg.Stations {
			if q != "" {
				hay := strings.ToLower(st.ID + " " + st.Name + " " + st.ASCIIName + " " + reg.RegionName + " " + st.AreaID)
				if !strings.Contains(hay, q) {
					continue
				}
			}
			fmt.Printf("%-10s  %-24s  %-14s  %s/live/%s.m3u8\n",
				st.ID, st.Name, reg.RegionName, baseTrimmed, st.ID)
			count++
		}
	}
	fmt.Fprintf(os.Stderr, "\nToplam %d istasyon listelendi.\n", count)
	return nil
}

func runExportLinks(args []string) error {
	fs := flag.NewFlagSet("export-links", flag.ExitOnError)
	out := fs.String("out", "link.md", "Çıktı Markdown dosya yolu")
	base := fs.String("base", "http://"+defaultAddr, "Linkler için yerel proxy taban adresi")
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	client := radiko.NewClient()
	regions, err := client.GetRegions(ctx, false)
	if err != nil {
		return err
	}

	md := proxy.FormatLinksMarkdown(regions, *base)
	if err := os.WriteFile(*out, []byte(md), 0o644); err != nil {
		return err
	}
	fmt.Printf("Kaydedildi: %s\n", *out)
	return nil
}

func runExportM3U(args []string) error {
	fs := flag.NewFlagSet("export-m3u", flag.ExitOnError)
	out := fs.String("out", "radiko.m3u", "Çıktı M3U dosya yolu")
	base := fs.String("base", "http://"+defaultAddr, "Linkler için yerel proxy taban adresi")
	_ = fs.Parse(args)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	client := radiko.NewClient()
	regions, err := client.GetRegions(ctx, false)
	if err != nil {
		return err
	}

	m3u := proxy.FormatPlaylistM3U(regions, *base)
	if err := os.WriteFile(*out, []byte(m3u), 0o644); err != nil {
		return err
	}
	fmt.Printf("Kaydedildi: %s\n", *out)
	return nil
}
