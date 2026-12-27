# yar-lite
(Yet Another Radiko)[https://github.com/hldh214/yar] projesinin Antigravity ile, düşük kaynak/yerel kullanım hedefi gözetilerek düzenlenmiş halidir. 

Orijinal proje web üzerinden Japonya'daki radyoları dinlemek için geliştirilmiştir. 
yar-lite ise terminal (TUI) ve system tray (Linux) üzerinde çalışacak şekilde düzenlenmiştir. 


**NOT:** Orijinal projenin sahibi uygulamanın yalnızca kişisel kullanım için olduğunu belirtmektedir. Esas kodlar değişmediği için yar-lite'ı da yalnızca kişisel kullanım için tercih etmenizi rica ederiz.


Radiko canlı radyo yayınları için **sıfır dış bağımlılıklı, tek Go binary** (~7,7 MB) yerel HLS proxy (Mod B) ve terminal oynatıcı (Mod A).

- **Arka plan proxy RAM tüketimi:** ~12,5 MB RSS (`16 MiB` Go bellek limiti)
- **Canlı yayın dinlerken toplam RAM (`yar-lite` + `mpv`):** ~35–45 MB
- **Her istasyon için kalıcı tekil URL:** `http://127.0.0.1:8787/live/<ISTASYON_ID>.m3u8`  // .m3u8 url'leri yerel kullanım içindir. 'yar-lite serve' arka planda çalışmazken linkler de yayına bağlanamayacaktır.
- **Otomatik token yenileme:** Radiko'nun 90 dakikalık `X-Radiko-AuthToken` oturumunu arka planda kesintisiz yeniler.

## Kurulum

Derlenmiş iki ayrı binary bu klasörde hazırdır:
- `yar-lite` — Saf Go (CGo/GTK yok): TUI oynatıcı (**Mod A**) + arka plan yerel HLS proxy (**Mod B**)
- `yar-tray` — Ayrı System Tray uygulaması (**Mod C**): İstediğinizde başlatıp Hyprland/Waybar sistem tepsisinden kullanabilirsiniz

Yeniden derlemek isterseniz:

```bash
cd yar-lite
CGO_ENABLED=0 go build -ldflags="-s -w" -o yar-lite .
CGO_ENABLED=1 go build -ldflags="-s -w" -o yar-tray ./cmd/yar-tray
```

Sisteme kurmak için:

```bash
mkdir -p ~/.local/bin
cp yar-lite yar-tray ~/.local/bin/

# İsteğe bağlı: Uygulama başlatıcıdan (fuzzel) da açabilmek için .desktop dosyası
mkdir -p ~/.local/share/applications
cp yar-tray.desktop ~/.local/share/applications/
```

## Mod B: Arka Plan Proxy + Tekil İstasyon Linkleri

Arka plan servisini elle başlatmak için:

```bash
yar-lite serve
```

Bilgisayar açıldığında otomatik başlaması için `systemd --user` servisini etkinleştirin:

```bash
mkdir -p ~/.config/systemd/user
cp yar-lite.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now yar-lite.service
```

### Tüm İstasyonlar İçin Tekil Link Dosyası (`link.md` ve `radiko.m3u`) Oluşturma

```bash
# Tüm istasyonların adını, bölgesini ve tekil stream URL'sini link.md'ye yazar:
yar-lite export-links --out link.md

# İsterseniz tüm istasyonları tek M3U çalma listesi olarak da alabilirsiniz:
yar-lite export-m3u --out radiko.m3u

# Terminalde hızlı arama:
yar-lite list --search tokyo
```

`yar-lite serve` çalışırken şu adresler doğrudan tarayıcı veya oynatıcılardan da açılabilir:
- Tekil istasyon akışı: `http://127.0.0.1:8787/live/TBS.m3u8` (her istasyonun kendi ID'si ile)
- M3U çalma listesi: `http://127.0.0.1:8787/playlist.m3u`
- Markdown link listesi: `http://127.0.0.1:8787/links.md`

Oluşan tekil linkleri `mpv`, `Shortwave`, `Audacious`, `DeaDBeeF`, `VLC`, `MPD` gibi herhangi bir hafif oynatıcıya doğrudan yapıştırabilirsiniz.

## Mod A: Etkileşimli Terminal Oynatıcı (TUI)

```bash
yar-lite
```

Arka planda `yar-lite serve` çalışıyorsa TUI otomatik olarak onu kullanır; çalışmıyorsa kendisi geçici bir yerel proxy başlatır ve kapatıldığında sonlandırır.

**Kısayollar:**
- `↑` / `↓` veya `j` / `k`: İstasyonlar arasında gezin
- `Enter`: Seçili istasyonu `mpv` ile çal
- `Space`: Duraklat / Devam et
- `s`: Durdur
- `+` / `-` (veya `]` / `[`): Sesi %5 artır / azalt
- `/`: Canlı arama (ID, Japonca ad, İngilizce ad veya bölge)
- `f`: Favorilere ekle / çıkar (`~/.config/yar-lite/config.json`)
- `F`: Sadece favorileri göster
- `r`: İstasyon listesini yenile
- `q` / `Ctrl+C`: Çık

**Tek komutla doğrudan çalma (TUI bile açmadan):**

```bash
yar-lite play TBS
```

## Mod C: Ayrı System Tray Uygulaması (`yar-tray`)

`yar-tray`, `yar-lite`'tan tamamen ayrı bir binary'dir. İstediğiniz zaman başlatıp Hyprland / Waybar sistem tepsisinden kullanabilir, kapatınca sıfır RAM tüketimiyle çıkabilirsiniz.

```bash
# Doğrudan başlatma:
yar-tray

# Masaüstü bildirimlerini kapatmak isterseniz:
yar-tray --notify=false
```

**Özellikler:**
- `yar-lite serve` arka planda çalışıyorsa otomatik olarak onu kullanır; çalışmıyorsa kendi geçici yerel proxy'sini başlatır ve kapanınca sonlandırır.
- TUI ile aynı favori ve ses ayar dosyasını (`~/.config/yar-lite/config.json`) iki yönlü paylaşır.
- Tepsi menüsünde: çalan istasyon ve canlı şarkı bilgisi, Duraklat / Durdur, ses seviyesi ön ayarları, Favoriler, tüm Japonya Bölgeleri alt menüleri ve Hyprland üzerinde `fuzzel` ile anında klavyeden istasyon arama (`🔍 İstasyon Ara (fuzzel)...`).
- Çalma durumuna göre dinamik SVG tepsi ikonu (boşta gri, çalarken yeşil, duraklatıldığında sarı).

