package proxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"yar-lite/internal/radiko"
)

const (
	proxyUserAgent   = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36"
	maxRedirects     = 3
	maxPlaylistBytes = 2 << 20 // 2 MiB safety cap for m3u8 playlists
)

var uriAttrRe = regexp.MustCompile(`URI="([^"]+)"`)

// Server is a lightweight local HLS proxy that exposes permanent per-station URLs.
type Server struct {
	Client *radiko.Client
	HTTP   *http.Client

	// AllowUnsafeTargetForTest disables the Radiko HTTPS host allowlist in unit tests.
	AllowUnsafeTargetForTest bool
}

// NewServer creates a proxy server with a dedicated non-redirecting streaming HTTP client.
func NewServer(client *radiko.Client) *Server {
	transport := &http.Transport{
		MaxIdleConns:          24,
		MaxIdleConnsPerHost:   6,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
	}
	return &Server{
		Client: client,
		HTTP: &http.Client{
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// IsAllowedProxyHost enforces Radiko-owned upstream hosts.
func IsAllowedProxyHost(hostname string) bool {
	h := strings.ToLower(strings.TrimSpace(hostname))
	return h == "radiko.jp" ||
		strings.HasSuffix(h, ".radiko.jp") ||
		strings.HasSuffix(h, ".radiko-cf.com") ||
		strings.HasSuffix(h, ".smartstream.ne.jp")
}

func (s *Server) validateTargetURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("invalid target url")
	}
	if s.AllowUnsafeTargetForTest {
		if u.Scheme != "http" && u.Scheme != "https" {
			return nil, fmt.Errorf("unsupported target protocol")
		}
		return u, nil
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported target protocol")
	}
	if !IsAllowedProxyHost(u.Hostname()) {
		return nil, fmt.Errorf("unsupported target host: %s", u.Hostname())
	}
	return u, nil
}

// Handler returns the HTTP mux for the local proxy.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/live/", s.handleLive)
	mux.HandleFunc("/proxy", s.handleProxy)
	mux.HandleFunc("/playlist.m3u", s.handlePlaylistM3U)
	mux.HandleFunc("/links.md", s.handleLinksMarkdown)
	mux.HandleFunc("/stations.json", s.handleStationsJSON)
	return mux
}

func (s *Server) requestBaseURL(r *http.Request) string {
	host := r.Host
	if host == "" {
		host = "127.0.0.1:8787"
	}
	return "http://" + host
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// handleLive serves GET /live/{stationId}.m3u8 as a permanent per-station HLS URL.
func (s *Server) handleLive(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	raw := strings.TrimPrefix(r.URL.Path, "/live/")
	raw = strings.TrimSuffix(raw, ".m3u8")
	stationID := radiko.NormalizeStationID(raw)
	if !radiko.IsValidStationID(stationID) {
		http.Error(w, "invalid stationId", http.StatusBadRequest)
		return
	}

	areaID, err := s.Client.GetAreaIDForStation(r.Context(), stationID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	playlistURL, err := s.Client.GetLivePlaylistURL(r.Context(), stationID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	targetURL, err := s.validateTargetURL(playlistURL)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	s.proxyTarget(w, r, targetURL, areaID)
}

// handleProxy proxies sub-playlists and audio segments with X-Radiko-AuthToken.
func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	q := r.URL.Query()
	uParam := q.Get("u")
	if uParam == "" {
		http.Error(w, "u is required", http.StatusBadRequest)
		return
	}
	areaID := q.Get("area")
	if areaID != "" && !radiko.IsValidAreaID(areaID) {
		http.Error(w, "invalid area", http.StatusBadRequest)
		return
	}

	decoded, err := decodeTargetParam(uParam)
	if err != nil {
		http.Error(w, "invalid u encoding", http.StatusBadRequest)
		return
	}

	targetURL, err := s.validateTargetURL(decoded)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	s.proxyTarget(w, r, targetURL, areaID)
}

func (s *Server) proxyTarget(w http.ResponseWriter, r *http.Request, targetURL *url.URL, areaID string) {
	auth, err := s.Client.GetAuth(r.Context(), areaID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	resp, finalURL, err := s.fetchWithAuth(r.Context(), targetURL, auth.Token, 0)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	// Token expired or rejected: invalidate cache and retry once transparently.
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()

		s.Client.InvalidateAuth(areaID)
		auth, err = s.Client.GetAuth(r.Context(), areaID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		resp, finalURL, err = s.fetchWithAuth(r.Context(), targetURL, auth.Token, 0)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		http.Error(w, fmt.Sprintf("upstream returned HTTP %d", resp.StatusCode), resp.StatusCode)
		return
	}

	contentType := resp.Header.Get("Content-Type")
	if isPlaylistResponse(contentType, finalURL) {
		bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxPlaylistBytes))
		if err != nil {
			http.Error(w, "failed reading playlist", http.StatusBadGateway)
			return
		}

		rewritten, err := s.RewritePlaylist(string(bodyBytes), finalURL, s.requestBaseURL(r), auth.AreaID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}

		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "no-cache")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = io.WriteString(w, rewritten)
		return
	}

	// Stream media segments directly without buffering them in memory.
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache")
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		w.Header().Set("Content-Length", cl)
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(w, resp.Body)
}

func (s *Server) fetchWithAuth(ctx context.Context, targetURL *url.URL, token string, redirects int) (*http.Response, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL.String(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("X-Radiko-AuthToken", token)
	req.Header.Set("User-Agent", proxyUserAgent)

	resp, err := s.HTTP.Do(req)
	if err != nil {
		return nil, "", err
	}

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := resp.Header.Get("Location")
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()

		if redirects >= maxRedirects {
			return nil, "", fmt.Errorf("too many upstream redirects")
		}
		if loc == "" {
			return nil, "", fmt.Errorf("missing redirect location")
		}
		ref, err := url.Parse(loc)
		if err != nil {
			return nil, "", fmt.Errorf("invalid redirect location")
		}
		nextURL := targetURL.ResolveReference(ref)
		validated, err := s.validateTargetURL(nextURL.String())
		if err != nil {
			return nil, "", err
		}
		return s.fetchWithAuth(ctx, validated, token, redirects+1)
	}

	return resp, targetURL.String(), nil
}

// RewritePlaylist rewrites all playlist URIs so media players route every segment through this proxy.
func (s *Server) RewritePlaylist(body, baseURL, proxyBase, areaID string) (string, error) {
	parsedBase, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("invalid playlist base url: %w", err)
	}

	rewriteURI := func(raw string) (string, error) {
		ref, err := url.Parse(strings.TrimSpace(raw))
		if err != nil {
			return "", fmt.Errorf("invalid playlist uri: %w", err)
		}
		resolved := parsedBase.ResolveReference(ref).String()
		if _, err := s.validateTargetURL(resolved); err != nil {
			return "", err
		}
		return buildProxyURL(proxyBase, resolved, areaID), nil
	}

	lines := strings.Split(body, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			if strings.Contains(line, `URI="`) {
				var replaceErr error
				lines[i] = uriAttrRe.ReplaceAllStringFunc(line, func(match string) string {
					if replaceErr != nil {
						return match
					}
					sub := uriAttrRe.FindStringSubmatch(match)
					if len(sub) < 2 || sub[1] == "" {
						return match
					}
					rewritten, err := rewriteURI(sub[1])
					if err != nil {
						replaceErr = err
						return match
					}
					return `URI="` + rewritten + `"`
				})
				if replaceErr != nil {
					return "", replaceErr
				}
			}
			continue
		}

		rewritten, err := rewriteURI(trimmed)
		if err != nil {
			return "", err
		}
		lines[i] = rewritten
	}

	return strings.Join(lines, "\n"), nil
}

func buildProxyURL(proxyBase, targetURL, areaID string) string {
	encoded := base64.RawURLEncoding.EncodeToString([]byte(targetURL))
	if areaID != "" {
		return fmt.Sprintf("%s/proxy?area=%s&u=%s", proxyBase, url.QueryEscape(areaID), encoded)
	}
	return fmt.Sprintf("%s/proxy?u=%s", proxyBase, encoded)
}

func decodeTargetParam(v string) (string, error) {
	if b, err := base64.RawURLEncoding.DecodeString(v); err == nil {
		return string(b), nil
	}
	if b, err := base64.URLEncoding.DecodeString(v); err == nil {
		return string(b), nil
	}
	b, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func isPlaylistResponse(contentType, targetURL string) bool {
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "mpegurl") {
		return true
	}
	u, err := url.Parse(targetURL)
	if err == nil && strings.HasSuffix(strings.ToLower(u.Path), ".m3u8") {
		return true
	}
	return strings.HasSuffix(strings.ToLower(targetURL), ".m3u8")
}

// FormatPlaylistM3U builds a standard M3U playlist with individual URLs per station.
func FormatPlaylistM3U(regions []radiko.Region, baseURL string) string {
	base := strings.TrimRight(baseURL, "/")
	var sb strings.Builder
	sb.WriteString("#EXTM3U\n")
	for _, region := range regions {
		for _, st := range region.Stations {
			label := st.Name
			if st.ASCIIName != "" && st.ASCIIName != st.Name {
				label = fmt.Sprintf("%s (%s)", st.Name, st.ASCIIName)
			}
			fmt.Fprintf(&sb, "#EXTINF:-1 tvg-id=\"%s\" group-title=\"%s\",%s\n", st.ID, region.RegionName, label)
			fmt.Fprintf(&sb, "%s/live/%s.m3u8\n", base, st.ID)
		}
	}
	return sb.String()
}

// FormatLinksMarkdown builds a link.md document with every station's individual local stream URL.
func FormatLinksMarkdown(regions []radiko.Region, baseURL string) string {
	base := strings.TrimRight(baseURL, "/")
	var sb strings.Builder
	sb.WriteString("# Radiko İstasyon Linkleri (yar-lite)\n\n")
	fmt.Fprintf(&sb, "> Bu linklerin çalışması için arka planda `yar-lite serve` servisinin (`%s`) çalışıyor olması gerekir.\n", base)
	sb.WriteString("> Her istasyonun kendi tekil linkini doğrudan `mpv`, `VLC`, `Shortwave`, `Audacious`, `DeaDBeeF` gibi herhangi bir hafif oynatıcıya yapıştırabilirsiniz.\n\n")

	total := 0
	for _, r := range regions {
		total += len(r.Stations)
	}
	fmt.Fprintf(&sb, "Toplam **%d** istasyon (%d bölge).\n\n", total, len(regions))

	for _, region := range regions {
		fmt.Fprintf(&sb, "## %s (%s)\n\n", region.RegionName, region.RegionID)
		sb.WriteString("| ID | İstasyon | İngilizce / ASCII | Bölge | Stream URL |\n")
		sb.WriteString("|---|---|---|---|---|\n")
		for _, st := range region.Stations {
			streamURL := fmt.Sprintf("%s/live/%s.m3u8", base, st.ID)
			fmt.Fprintf(&sb, "| `%s` | %s | %s | %s | `%s` |\n",
				st.ID,
				escapeMD(st.Name),
				escapeMD(st.ASCIIName),
				st.AreaID,
				streamURL,
			)
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

func escapeMD(s string) string {
	return strings.ReplaceAll(s, "|", `\|`)
}

func (s *Server) handlePlaylistM3U(w http.ResponseWriter, r *http.Request) {
	regions, err := s.Client.GetRegions(r.Context(), false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "audio/x-mpegurl; charset=utf-8")
	_, _ = io.WriteString(w, FormatPlaylistM3U(regions, s.requestBaseURL(r)))
}

func (s *Server) handleLinksMarkdown(w http.ResponseWriter, r *http.Request) {
	regions, err := s.Client.GetRegions(r.Context(), false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	_, _ = io.WriteString(w, FormatLinksMarkdown(regions, s.requestBaseURL(r)))
}

func (s *Server) handleStationsJSON(w http.ResponseWriter, r *http.Request) {
	regions, err := s.Client.GetRegions(r.Context(), false)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	base := s.requestBaseURL(r)

	type stationOut struct {
		radiko.Station
		StreamURL string `json:"streamUrl"`
	}
	type regionOut struct {
		RegionID   string       `json:"regionId"`
		RegionName string       `json:"regionName"`
		Stations   []stationOut `json:"stations"`
	}

	out := make([]regionOut, 0, len(regions))
	for _, reg := range regions {
		ro := regionOut{
			RegionID:   reg.RegionID,
			RegionName: reg.RegionName,
			Stations:   make([]stationOut, 0, len(reg.Stations)),
		}
		for _, st := range reg.Stations {
			ro.Stations = append(ro.Stations, stationOut{
				Station:   st,
				StreamURL: fmt.Sprintf("%s/live/%s.m3u8", base, st.ID),
			})
		}
		out = append(out, ro)
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{"regions": out})
}

// StartEphemeral launches the proxy on 127.0.0.1:0 and returns its base URL and shutdown func.
func (s *Server) StartEphemeral() (baseURL string, closeFn func(), err error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	return "http://" + ln.Addr().String(), func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}, nil
}

// IsHealthy checks if an existing yar-lite proxy is already listening at baseURL.
func IsHealthy(baseURL string) bool {
	c := &http.Client{Timeout: 600 * time.Millisecond}
	resp, err := c.Get(strings.TrimRight(baseURL, "/") + "/health")
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 256))
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
