package radiko

import (
	"context"
	crand "crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed authkey.bin
var fullKeyBytes []byte

const (
	defaultBaseURL    = "https://radiko.jp"
	defaultAPIBaseURL = "https://api.radiko.jp"
	browserUserAgent  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36"
	authCacheTTL      = 70 * time.Minute
	stationCacheTTL   = 60 * time.Minute
	streamCacheTTL    = 60 * time.Minute
)

var (
	areaIDRe    = regexp.MustCompile(`^JP([1-9]|[1-3]\d|4[0-7])$`)
	stationIDRe = regexp.MustCompile(`^[A-Z0-9_\-]{1,32}$`)
)

// GPS coordinates for all 47 Japanese prefectures (JP1 ~ JP47).
var areaGPS = map[string][2]float64{
	"JP1":  {43.064615, 141.346807},
	"JP2":  {40.824308, 140.739998},
	"JP3":  {39.703619, 141.152684},
	"JP4":  {38.268837, 140.8721},
	"JP5":  {39.718614, 140.102364},
	"JP6":  {38.240436, 140.363633},
	"JP7":  {37.750299, 140.467551},
	"JP8":  {36.341811, 140.446793},
	"JP9":  {36.565725, 139.883565},
	"JP10": {36.390668, 139.060406},
	"JP11": {35.856999, 139.648849},
	"JP12": {35.605057, 140.123306},
	"JP13": {35.689488, 139.691706},
	"JP14": {35.447507, 139.642345},
	"JP15": {37.902552, 139.023095},
	"JP16": {36.695291, 137.211338},
	"JP17": {36.594682, 136.625573},
	"JP18": {36.065178, 136.221527},
	"JP19": {35.664158, 138.568449},
	"JP20": {36.651299, 138.180956},
	"JP21": {35.391227, 136.722291},
	"JP22": {34.97712, 138.383084},
	"JP23": {35.180188, 136.906565},
	"JP24": {34.730283, 136.508588},
	"JP25": {35.004531, 135.86859},
	"JP26": {35.021247, 135.755597},
	"JP27": {34.686297, 135.519661},
	"JP28": {34.691269, 135.183071},
	"JP29": {34.685334, 135.832742},
	"JP30": {34.225987, 135.167509},
	"JP31": {35.503891, 134.237736},
	"JP32": {35.472295, 133.0505},
	"JP33": {34.661751, 133.934406},
	"JP34": {34.39656, 132.459622},
	"JP35": {34.185956, 131.470649},
	"JP36": {34.065718, 134.55936},
	"JP37": {34.340149, 134.043444},
	"JP38": {33.841624, 132.765681},
	"JP39": {33.559706, 133.531079},
	"JP40": {33.606576, 130.418297},
	"JP41": {33.249442, 130.299794},
	"JP42": {32.744839, 129.873756},
	"JP43": {32.789827, 130.741667},
	"JP44": {33.238172, 131.612619},
	"JP45": {31.911096, 131.423893},
	"JP46": {31.560146, 130.557978},
	"JP47": {26.2124, 127.680932},
}

var appVersions = []string{
	"8.2.4", "8.2.2", "8.2.1", "8.2.0",
	"8.1.11", "8.1.8", "8.1.7", "8.1.6", "8.1.5", "8.1.4", "8.1.2", "8.1.1", "8.1.0",
	"8.0.16", "8.0.15", "8.0.14", "8.0.12", "8.0.11", "8.0.10", "8.0.9", "8.0.7", "8.0.6", "8.0.5", "8.0.4", "8.0.3", "8.0.2",
}

type versionInfo struct {
	sdk     string
	android string
	builds  []string
}

var versionBuilds = map[string]versionInfo{
	"8.0.0":  {sdk: "26", android: "8.0.0", builds: []string{"5650811", "5796467", "5948681", "6107732", "6127070"}},
	"8.1.0":  {sdk: "27", android: "8.1.0", builds: []string{"5794017", "6107733", "6037697"}},
	"14.0.0": {sdk: "34", android: "14", builds: []string{"AP2A.240805.005.S4", "AD1A.240905.004", "AP2A.240905.003", "AD1A.240530.047"}},
	"15.0.0": {sdk: "35", android: "15", builds: []string{"AP4A.250105.002.B1", "AP4A.250105.002.A1", "AP4A.241205.013", "AP3A.241005.015"}},
}

var modelList = []string{
	"SC-02H", "SC-02J", "SC-03J", "SM-G950F", "SM-G955F", "SM-G960F", "SM-G965F",
	"SC-01K", "SM-N950F", "SO-01H", "SO-02H", "SO-01J", "SO-01K",
	"SOV32", "SOV34", "SOV36",
	"Pixel 6", "Pixel 7", "Pixel 8", "G9FPL", "GWKK3", "GQML3", "GX7AS", "GB7N6",
}

// AuthResult holds a Radiko authentication token and its resolved area.
type AuthResult struct {
	Token  string
	AreaID string
}

type cachedAuth struct {
	result    AuthResult
	fetchedAt time.Time
}

type cachedStreamBase struct {
	url       string
	fetchedAt time.Time
}

// Client handles Radiko authentication, station metadata, and stream lookup.
type Client struct {
	HTTP       *http.Client
	BaseURL    string
	APIBaseURL string

	authMu    sync.Mutex
	authCache map[string]cachedAuth

	stationMu        sync.RWMutex
	regions          []Region
	stationAreaMap   map[string]string
	stationFetchedAt time.Time

	streamMu    sync.RWMutex
	streamCache map[string]cachedStreamBase
}

// NewClient constructs a memory-efficient Radiko client.
func NewClient() *Client {
	transport := &http.Transport{
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
	}
	return &Client{
		HTTP: &http.Client{
			Transport: transport,
			Timeout:   20 * time.Second,
		},
		BaseURL:     defaultBaseURL,
		APIBaseURL:  defaultAPIBaseURL,
		authCache:   make(map[string]cachedAuth),
		streamCache: make(map[string]cachedStreamBase),
	}
}

// IsValidAreaID validates JP1..JP47.
func IsValidAreaID(areaID string) bool {
	return areaIDRe.MatchString(areaID)
}

// NormalizeStationID trims and uppercases a station identifier.
func NormalizeStationID(stationID string) string {
	return strings.ToUpper(strings.TrimSpace(stationID))
}

// IsValidStationID validates a normalized station ID.
func IsValidStationID(stationID string) bool {
	return stationIDRe.MatchString(stationID)
}

// ExtractPartialKey slices the embedded Android auth key and encodes it in base64.
func ExtractPartialKey(offset, length int) (string, error) {
	if offset < 0 || length <= 0 || offset+length > len(fullKeyBytes) {
		return "", fmt.Errorf("invalid partial key range: offset=%d length=%d total=%d", offset, length, len(fullKeyBytes))
	}
	return base64.StdEncoding.EncodeToString(fullKeyBytes[offset : offset+length]), nil
}

func genGPS(areaID string) string {
	coords, ok := areaGPS[areaID]
	if !ok {
		coords = areaGPS["JP13"]
	}
	jitterLat := (rand.Float64() / 40.0)
	if rand.IntN(2) == 0 {
		jitterLat = -jitterLat
	}
	jitterLng := (rand.Float64() / 40.0)
	if rand.IntN(2) == 0 {
		jitterLng = -jitterLng
	}
	return fmt.Sprintf("%.6f,%.6f,gps", coords[0]+jitterLat, coords[1]+jitterLng)
}

func genRandomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = crand.Read(b)
	return hex.EncodeToString(b)
}

func genDevice() (appVersion, device, userAgent string) {
	appVersion = appVersions[rand.IntN(len(appVersions))]
	release := "14.0.0"
	switch {
	case strings.HasPrefix(appVersion, "8.0."):
		release = "8.0.0"
	case strings.HasPrefix(appVersion, "8.1."):
		release = "8.1.0"
	case strings.HasPrefix(appVersion, "8.2."):
		release = "15.0.0"
	}
	vi := versionBuilds[release]
	model := modelList[rand.IntN(len(modelList))]
	build := vi.builds[rand.IntN(len(vi.builds))]
	device = vi.sdk + "." + model
	userAgent = fmt.Sprintf("Dalvik/2.1.0 (Linux; U; Android %s; %s Build/%s)", vi.android, model, build)
	return appVersion, device, userAgent
}

// GetAuth returns a cached or freshly negotiated Radiko token for targetAreaID.
func (c *Client) GetAuth(ctx context.Context, targetAreaID string) (AuthResult, error) {
	areaID := targetAreaID
	if areaID == "" {
		areaID = "JP13"
	}
	if !IsValidAreaID(areaID) {
		return AuthResult{}, fmt.Errorf("invalid areaId: %s", areaID)
	}

	c.authMu.Lock()
	if cached, ok := c.authCache[areaID]; ok && time.Since(cached.fetchedAt) < authCacheTTL {
		c.authMu.Unlock()
		return cached.result, nil
	}
	c.authMu.Unlock()

	userID := genRandomHex(16)
	appVersion, device, userAgent := genDevice()
	const appName = "aSmartPhone8"

	// Step 1: auth1
	req1, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/v2/api/auth1", nil)
	if err != nil {
		return AuthResult{}, err
	}
	req1.Header.Set("X-Radiko-App", appName)
	req1.Header.Set("X-Radiko-App-Version", appVersion)
	req1.Header.Set("X-Radiko-Device", device)
	req1.Header.Set("X-Radiko-User", userID)
	req1.Header.Set("User-Agent", userAgent)

	resp1, err := c.HTTP.Do(req1)
	if err != nil {
		return AuthResult{}, fmt.Errorf("auth1 request failed: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp1.Body, 1<<16))
	resp1.Body.Close()

	if resp1.StatusCode != http.StatusOK {
		return AuthResult{}, fmt.Errorf("auth1 failed: HTTP %d", resp1.StatusCode)
	}

	token := resp1.Header.Get("X-Radiko-AuthToken")
	keyLength, err := strconv.Atoi(resp1.Header.Get("X-Radiko-KeyLength"))
	if err != nil {
		return AuthResult{}, fmt.Errorf("auth1 invalid keylength: %w", err)
	}
	keyOffset, err := strconv.Atoi(resp1.Header.Get("X-Radiko-KeyOffset"))
	if err != nil {
		return AuthResult{}, fmt.Errorf("auth1 invalid keyoffset: %w", err)
	}
	if token == "" {
		return AuthResult{}, fmt.Errorf("auth1 did not return a token")
	}

	partialKey, err := ExtractPartialKey(keyOffset, keyLength)
	if err != nil {
		return AuthResult{}, err
	}

	// Step 2: auth2 with fake GPS for the target area
	req2, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/v2/api/auth2", nil)
	if err != nil {
		return AuthResult{}, err
	}
	req2.Header.Set("X-Radiko-App", appName)
	req2.Header.Set("X-Radiko-App-Version", appVersion)
	req2.Header.Set("X-Radiko-Device", device)
	req2.Header.Set("X-Radiko-User", userID)
	req2.Header.Set("X-Radiko-AuthToken", token)
	req2.Header.Set("X-Radiko-Partialkey", partialKey)
	req2.Header.Set("X-Radiko-Location", genGPS(areaID))
	req2.Header.Set("X-Radiko-Connection", "wifi")
	req2.Header.Set("User-Agent", userAgent)

	resp2, err := c.HTTP.Do(req2)
	if err != nil {
		return AuthResult{}, fmt.Errorf("auth2 request failed: %w", err)
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(resp2.Body, 1<<16))
	resp2.Body.Close()
	if err != nil {
		return AuthResult{}, fmt.Errorf("auth2 read failed: %w", err)
	}
	if resp2.StatusCode != http.StatusOK {
		return AuthResult{}, fmt.Errorf("auth2 failed: HTTP %d - %s", resp2.StatusCode, strings.TrimSpace(string(bodyBytes)))
	}

	parts := strings.Split(strings.TrimSpace(string(bodyBytes)), ",")
	returnedAreaID := areaID
	if len(parts) > 0 && strings.TrimSpace(parts[0]) != "" {
		returnedAreaID = strings.TrimSpace(parts[0])
	}

	res := AuthResult{Token: token, AreaID: returnedAreaID}
	c.authMu.Lock()
	c.authCache[areaID] = cachedAuth{result: res, fetchedAt: time.Now()}
	c.authMu.Unlock()

	return res, nil
}

// InvalidateAuth evicts a single area's token (or all tokens if areaID is empty).
func (c *Client) InvalidateAuth(areaID string) {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	if areaID == "" {
		clear(c.authCache)
		return
	}
	delete(c.authCache, areaID)
}
