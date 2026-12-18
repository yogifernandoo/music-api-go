package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/cors"
)

type Song struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Artist    string `json:"artist"`
	CoverURL  string `json:"cover_url"`
	StreamURL string `json:"stream_url"`
	Duration  string `json:"duration"`
	Mood      string `json:"mood"`
	Source    string `json:"source,omitempty"`
}

// SearchResult is the common shape returned by the hybrid search sources.
type SearchResult struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Artist    string `json:"artist"`
	Thumbnail string `json:"thumbnail"`
	Duration  string `json:"duration"`
	Type      string `json:"type"`
	Source    string `json:"source,omitempty"`
	StreamURL string `json:"stream_url,omitempty"`
}

type SearchResponse struct {
	Query     string         `json:"query"`
	TopResult SearchResult   `json:"top_result"`
	Songs     []SearchResult `json:"songs"`
	Videos    []SearchResult `json:"videos"`
	Playlists []SearchResult `json:"playlists"`
}

type ytmSearchItem struct {
	VideoID    string `json:"videoId"`
	PlaylistID string `json:"playlistId"`
	BrowseID   string `json:"browseId"`
	Title      string `json:"title"`
	Artists    []struct {
		Name string `json:"name"`
	} `json:"artists"`
	Artist     string `json:"artist"`
	Duration   string `json:"duration"`
	DurationS  int    `json:"duration_seconds"`
	ResultType string `json:"resultType"`
	Type       string `json:"type"`
	Thumbnails []struct {
		URL string `json:"url"`
	} `json:"thumbnails"`
}

type ytDLPPlaylist struct {
	Entries []ytDLPEntry `json:"entries"`
}

type ytDLPEntry struct {
	ID         string  `json:"id"`
	Title      string  `json:"title"`
	Channel    string  `json:"channel"`
	Uploader   string  `json:"uploader"`
	Duration   float64 `json:"duration"`
	Thumbnail  string  `json:"thumbnail"`
	Thumbnails []struct {
		URL string `json:"url"`
	} `json:"thumbnails"`
}

type DeezerSearchResponse struct {
	Data []struct {
		ID       int    `json:"id"`
		Title    string `json:"title"`
		Duration int    `json:"duration"`
		Artist   struct {
			Name string `json:"name"`
		} `json:"artist"`
		Album struct {
			CoverXL  string `json:"cover_xl"`
			CoverBig string `json:"cover_big"`
		} `json:"album"`
	} `json:"data"`
}

type SearchCacheItem struct {
	Songs     []Song
	ExpiresAt time.Time
}

type StreamCacheItem struct {
	DirectURL string
	ExpiresAt time.Time
}

var (
	httpClient     = &http.Client{Timeout: 15 * time.Second}
	searchCache    = make(map[string]SearchCacheItem)
	streamCache    = make(map[string]StreamCacheItem)
	streamCacheMu  sync.Mutex
	cacheMutex     sync.RWMutex
	resolveFlights sync.Map
	ytDlpCommand   = getYtDlpBinary()
)

const maxStreamCacheEntries = 256

type streamFlight struct{ done chan struct{} }

var audioURLResolver = resolveWithYTDLP

func getYtDlpBinary() string {
	if runtime.GOOS == "windows" {
		return "./yt-dlp.exe"
	}
	return "yt-dlp"
}

func formatDuration(seconds int) string {
	return fmt.Sprintf("%02d:%02d", seconds/60, seconds%60)
}

func normalizeQuality(quality string) (string, bool) {
	quality = strings.ToLower(strings.TrimSpace(quality))
	if quality == "" {
		return "standard", true
	}
	switch quality {
	case "low", "standard", "high":
		return quality, true
	default:
		return "", false
	}
}

func formatForQuality(quality string) string {
	switch quality {
	case "low":
		return "bestaudio[abr<=64]/bestaudio[abr<=96]/bestaudio"
	case "high":
		return "bestaudio[ext=m4a]/bestaudio"
	default:
		return "bestaudio[ext=m4a][abr<=128]/bestaudio[abr<=128]/bestaudio"
	}
}

func streamCacheKey(trackQuery, quality string) string {
	return fmt.Sprintf("%s|%s", strings.ToLower(strings.TrimSpace(trackQuery)), quality)
}

func streamTarget(query, videoID string) (string, string) {
	if videoID != "" {
		return "video:" + videoID, "https://www.youtube.com/watch?v=" + url.QueryEscape(videoID)
	}
	return query, "ytsearch1:" + query + " audio"
}

func getBaseURL(c *fiber.Ctx) string {
	proto := c.Get("X-Forwarded-Proto")
	if proto == "" {
		proto = c.Protocol()
	}
	host := c.Get("X-Forwarded-Host")
	if host == "" {
		host = c.Hostname()
	}
	if strings.Contains(host, "trycloudflare.com") {
		proto = "https"
	}
	return fmt.Sprintf("%s://%s", proto, host)
}

func fetchFromDeezer(c *fiber.Ctx, query string, moodLabel string) ([]Song, error) {
	cacheKey := strings.ToLower(strings.TrimSpace(query))
	baseURL := getBaseURL(c)

	cacheMutex.RLock()
	if item, found := searchCache[cacheKey]; found && time.Now().Before(item.ExpiresAt) {
		cacheMutex.RUnlock()
		songs := make([]Song, len(item.Songs))
		copy(songs, item.Songs)
		for i := range songs {
			q := url.QueryEscape(fmt.Sprintf("%s - %s", songs[i].Artist, songs[i].Title))
			songs[i].StreamURL = fmt.Sprintf("%s/api/stream?q=%s", baseURL, q)
		}
		return songs, nil
	}
	cacheMutex.RUnlock()

	endpoint := fmt.Sprintf("https://api.deezer.com/search?q=%s&limit=15", url.QueryEscape(query))
	resp, err := httpClient.Get(endpoint)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var dzResp DeezerSearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&dzResp); err != nil {
		return nil, err
	}

	var songs []Song
	for _, item := range dzResp.Data {
		cover := item.Album.CoverXL
		if cover == "" {
			cover = item.Album.CoverBig
		}

		q := url.QueryEscape(fmt.Sprintf("%s - %s", item.Artist.Name, item.Title))
		songs = append(songs, Song{
			ID:        strconv.Itoa(item.ID),
			Title:     item.Title,
			Artist:    item.Artist.Name,
			CoverURL:  cover,
			StreamURL: fmt.Sprintf("%s/api/stream?q=%s", baseURL, q),
			Duration:  formatDuration(item.Duration),
			Mood:      moodLabel,
		})
	}

	if songs == nil {
		songs = []Song{}
	}

	cacheMutex.Lock()
	searchCache[cacheKey] = SearchCacheItem{
		Songs:     songs,
		ExpiresAt: time.Now().Add(30 * time.Minute),
	}
	cacheMutex.Unlock()

	return songs, nil
}

func resolveFullAudioURL(trackQuery, quality string) (string, error) {
	cacheIdentity, target := streamTarget(trackQuery, "")
	return resolveAudioURL(cacheIdentity, target, quality)
}

func resolveAudioURL(cacheIdentity, target, quality string) (string, error) {
	return resolveAudioURLContext(context.Background(), cacheIdentity, target, quality)
}

func streamIdentityHash(identity string) string {
	sum := sha256.Sum256([]byte(identity))
	return fmt.Sprintf("%x", sum[:6])
}

func streamCacheGet(key string) (string, bool) {
	streamCacheMu.Lock()
	defer streamCacheMu.Unlock()
	item, found := streamCache[key]
	if !found {
		return "", false
	}
	if time.Now().After(item.ExpiresAt) {
		delete(streamCache, key)
		return "", false
	}
	return item.DirectURL, true
}

func streamCacheDelete(key string) {
	streamCacheMu.Lock()
	delete(streamCache, key)
	streamCacheMu.Unlock()
}

func streamCachePut(key, directURL string, expiresAt time.Time) {
	if directURL == "" || !expiresAt.After(time.Now()) {
		return
	}
	streamCacheMu.Lock()
	defer streamCacheMu.Unlock()
	if len(streamCache) >= maxStreamCacheEntries {
		for oldKey := range streamCache {
			delete(streamCache, oldKey)
			break
		}
	}
	streamCache[key] = StreamCacheItem{DirectURL: directURL, ExpiresAt: expiresAt}
}

func streamURLExpiry(directURL string) time.Time {
	// yt-dlp commonly exposes the signed URL expiry as `expire` (Unix seconds).
	// Use a conservative local TTL and never cache past the source expiry.
	expiresAt := time.Now().Add(30 * time.Minute)
	parsed, err := url.Parse(directURL)
	if err == nil {
		if raw := parsed.Query().Get("expire"); raw != "" {
			if seconds, parseErr := strconv.ParseInt(raw, 10, 64); parseErr == nil {
				sourceExpiry := time.Unix(seconds, 0).Add(-30 * time.Second)
				if sourceExpiry.Before(expiresAt) {
					expiresAt = sourceExpiry
				}
			}
		}
	}
	return expiresAt
}

func logStreamMetric(event, identity, quality, cacheState string, started time.Time, err error) {
	fields := fmt.Sprintf(`{"event":%q,"identity_hash":%q,"quality":%q,"cache":%q,"elapsed_ms":%d`, event, streamIdentityHash(identity), quality, cacheState, time.Since(started).Milliseconds())
	if err != nil {
		fields += fmt.Sprintf(`,"error":%q`, err.Error())
	}
	log.Printf("%s}", fields)
}

func resolveAudioURLContext(ctx context.Context, cacheIdentity, target, quality string) (string, error) {
	started := time.Now()
	quality, valid := normalizeQuality(quality)
	if !valid {
		return "", fmt.Errorf("kualitas stream tidak valid")
	}
	key := streamCacheKey(cacheIdentity, quality)

	if directURL, found := streamCacheGet(key); found {
		logStreamMetric("stream_resolve", cacheIdentity, quality, "hit", started, nil)
		return directURL, nil
	}

	flight := &streamFlight{done: make(chan struct{})}
	actual, loaded := resolveFlights.LoadOrStore(key, flight)
	if loaded {
		logStreamMetric("stream_resolve_wait", cacheIdentity, quality, "inflight", started, nil)
		select {
		case <-actual.(*streamFlight).done:
			return resolveAudioURLContext(ctx, cacheIdentity, target, quality)
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	defer func() {
		resolveFlights.Delete(key)
		close(flight.done)
	}()

	// The shared resolver is independent from an individual request. A client
	// disconnect must not cancel other clients waiting for the same URL.
	resolveCtx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	directURL, err := audioURLResolver(resolveCtx, target, quality)
	if err != nil {
		logStreamMetric("stream_resolve", cacheIdentity, quality, "miss", started, err)
		return "", err
	}
	streamCachePut(key, directURL, streamURLExpiry(directURL))
	logStreamMetric("stream_resolve", cacheIdentity, quality, "miss_store", started, nil)
	return directURL, nil
}

func resolveWithYTDLP(ctx context.Context, target, quality string) (string, error) {

	args := []string{
		"-f", formatForQuality(quality),
		"-g",
		"--no-playlist",
		"--no-warnings",
		"--no-check-certificates",
		"--geo-bypass",
	}
	if _, err := os.Stat("/root/cookies.txt"); err == nil {
		args = append(args, "--cookies", "/root/cookies.txt", "--extractor-args", "youtube:player_client=web,default")
	}
	args = append(args, target)

	cmd := exec.CommandContext(ctx, ytDlpCommand, args...)

	var out bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("yt-dlp gagal: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	directURL := strings.TrimSpace(lines[0])
	if directURL == "" {
		return "", fmt.Errorf("stream url kosong")
	}

	return directURL, nil
}

func prefetchSongsInBackground(songs []Song, limit int) {
	limit = 1
	for i := 0; i < len(songs) && i < limit; i++ {
		song := songs[i]
		_, _ = resolveFullAudioURL(fmt.Sprintf("%s - %s", song.Artist, song.Title), "standard")
	}
}

func proxyYTM(c *fiber.Ctx, path string, params url.Values) error {
	endpoint := "http://127.0.0.1:8081/" + path + "?" + params.Encode()
	resp, err := httpClient.Get(endpoint)
	if err != nil {
		log.Printf("[ytmusicapi ERROR] endpoint=%s err=%v", path, err)
		return c.Status(http.StatusBadGateway).JSON(fiber.Map{"error": "ytmusicapi service unavailable"})
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Printf("[ytmusicapi ERROR] endpoint=%s read err=%v", path, err)
		return c.Status(http.StatusBadGateway).JSON(fiber.Map{"error": "failed to read ytmusicapi response"})
	}
	return c.Status(resp.StatusCode).Type("json").Send(body)
}

func firstThumbnail(item ytmSearchItem) string {
	if len(item.Thumbnails) == 0 {
		return ""
	}
	return item.Thumbnails[len(item.Thumbnails)-1].URL
}

func ytmArtist(item ytmSearchItem) string {
	if len(item.Artists) > 0 {
		names := make([]string, 0, len(item.Artists))
		for _, artist := range item.Artists {
			if strings.TrimSpace(artist.Name) != "" {
				names = append(names, artist.Name)
			}
		}
		if len(names) > 0 {
			return strings.Join(names, ", ")
		}
	}
	return item.Artist
}

func normalizeYTMResults(raw []byte, baseURL string) ([]SearchResult, error) {
	var items []ytmSearchItem
	if err := json.Unmarshal(raw, &items); err != nil {
		var envelope struct {
			Items     []ytmSearchItem `json:"items"`
			Results   []ytmSearchItem `json:"results"`
			Songs     []ytmSearchItem `json:"songs"`
			Videos    []ytmSearchItem `json:"videos"`
			Playlists []ytmSearchItem `json:"playlists"`
		}
		if envelopeErr := json.Unmarshal(raw, &envelope); envelopeErr != nil {
			return nil, err
		}
		items = envelope.Items
		if len(items) == 0 {
			items = envelope.Results
		}
		for _, item := range envelope.Songs {
			item.ResultType = "song"
			items = append(items, item)
		}
		for _, item := range envelope.Videos {
			item.ResultType = "video"
			items = append(items, item)
		}
		for _, item := range envelope.Playlists {
			item.ResultType = "playlist"
			items = append(items, item)
		}
	}

	results := make([]SearchResult, 0, len(items))
	for _, item := range items {
		id := item.VideoID
		if id == "" {
			id = item.PlaylistID
		}
		if id == "" {
			id = item.BrowseID
		}
		resultType := strings.ToLower(item.ResultType)
		if resultType == "" {
			resultType = strings.ToLower(item.Type)
		}
		if item.VideoID == "" && id != "" {
			resultType = "playlist"
		}
		if id == "" || strings.TrimSpace(item.Title) == "" {
			continue
		}
		if resultType == "" {
			resultType = "song"
		}
		if resultType != "song" && resultType != "video" && resultType != "playlist" {
			resultType = "song"
		}
		duration := item.Duration
		if duration == "" && item.DurationS > 0 {
			duration = formatDuration(item.DurationS)
		}
		results = append(results, SearchResult{
			ID: id, Title: item.Title, Artist: ytmArtist(item),
			Thumbnail: firstThumbnail(item), Duration: duration, Type: resultType,
			StreamURL: fmt.Sprintf("%s/api/stream?id=%s", baseURL, url.QueryEscape(id)),
		})
	}
	return results, nil
}

func searchYouTubeMusic(ctx context.Context, query, resultType, baseURL string) ([]SearchResult, error) {
	params := url.Values{}
	params.Set("q", query)
	params.Set("limit", "20")
	if resultType == "songs" {
		params.Set("filter", "songs")
	} else if resultType == "videos" {
		params.Set("filter", "videos")
	} else if resultType == "playlists" {
		params.Set("filter", "playlists")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:8081/search?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("ytmusicapi status %s", resp.Status)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return normalizeYTMResults(raw, baseURL)
}

func searchYouTube(ctx context.Context, query, baseURL string) ([]SearchResult, error) {
	commandCtx, cancel := context.WithTimeout(ctx, 9*time.Second)
	defer cancel()
	cmd := exec.CommandContext(commandCtx, ytDlpCommand,
		"--flat-playlist", "--dump-single-json", "--no-warnings", "--skip-download",
		"ytsearch20:"+query)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("yt-dlp search gagal: %v (%s)", err, strings.TrimSpace(stderr.String()))
	}
	var data ytDLPPlaylist
	if err := json.Unmarshal(stdout.Bytes(), &data); err != nil {
		return nil, err
	}
	results := make([]SearchResult, 0, len(data.Entries))
	for _, item := range data.Entries {
		if item.ID == "" || strings.TrimSpace(item.Title) == "" {
			continue
		}
		duration := ""
		if item.Duration > 0 {
			duration = formatDuration(int(item.Duration))
		}
		artist := item.Channel
		if artist == "" {
			artist = item.Uploader
		}
		results = append(results, SearchResult{
			ID: item.ID, Title: item.Title, Artist: artist, Thumbnail: item.Thumbnail,
			Duration: duration, Type: "video",
			StreamURL: fmt.Sprintf("%s/api/stream?id=%s", baseURL, url.QueryEscape(item.ID)),
		})
	}
	return results, nil
}

func hybridSearch(ctx context.Context, query, searchType, baseURL string) SearchResponse {
	response := SearchResponse{
		Query: query, Songs: []SearchResult{}, Videos: []SearchResult{}, Playlists: []SearchResult{},
	}
	var ytmResults, youtubeResults []SearchResult
	var wg sync.WaitGroup
	var mu sync.Mutex
	searchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if searchType == "all" || searchType == "songs" || searchType == "playlists" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results, err := searchYouTubeMusic(searchCtx, query, searchType, baseURL)
			if err == nil {
				mu.Lock()
				ytmResults = results
				mu.Unlock()
			}
		}()
	}
	if searchType == "all" || searchType == "videos" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results, err := searchYouTube(searchCtx, query, baseURL)
			if err == nil {
				mu.Lock()
				youtubeResults = results
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	// YTM is merged first so its richer official metadata wins on duplicate IDs.
	seen := make(map[string]bool)
	merged := append(append([]SearchResult{}, ytmResults...), youtubeResults...)
	for _, result := range merged {
		if result.ID == "" || seen[result.ID] {
			continue
		}
		seen[result.ID] = true
		switch result.Type {
		case "playlist":
			response.Playlists = append(response.Playlists, result)
		case "video":
			response.Videos = append(response.Videos, result)
		default:
			response.Songs = append(response.Songs, result)
		}
	}
	if len(response.Songs) > 0 {
		response.TopResult = response.Songs[0]
	} else if len(response.Videos) > 0 {
		response.TopResult = response.Videos[0]
	} else if len(response.Playlists) > 0 {
		response.TopResult = response.Playlists[0]
	}
	return response
}

func main() {
	app := fiber.New(fiber.Config{
		StreamRequestBody: true,
	})
	app.Use(cors.New())

	app.Get("/api/ytm/search", func(c *fiber.Ctx) error {
		query := strings.TrimSpace(c.Query("q"))
		if query == "" {
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "Parameter q wajib diisi"})
		}
		params := url.Values{}
		params.Set("q", query)
		params.Set("limit", c.Query("limit", "15"))
		return proxyYTM(c, "search", params)
	})

	app.Get("/api/ytm/upnext", func(c *fiber.Ctx) error {
		videoID := strings.TrimSpace(c.Query("id"))
		if videoID == "" {
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "Parameter id wajib diisi"})
		}
		params := url.Values{}
		params.Set("videoId", videoID)
		params.Set("limit", c.Query("limit", "10"))
		return proxyYTM(c, "upnext", params)
	})

	app.Get("/api/ytm/lyrics", func(c *fiber.Ctx) error {
		videoID := strings.TrimSpace(c.Query("id"))
		if videoID == "" {
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"error": "Parameter id wajib diisi"})
		}
		params := url.Values{}
		params.Set("videoId", videoID)
		return proxyYTM(c, "lyrics", params)
	})

	app.Get("/", func(c *fiber.Ctx) error {
		return c.JSON(fiber.Map{
			"status":  "online",
			"service": "Sonaryss Full-Track Music API (Go + Deezer + yt-dlp)",
			"ytdlp":   ytDlpCommand,
		})
	})

	app.Get("/api/songs", func(c *fiber.Ctx) error {
		mood := c.Query("mood", "All")
		searchQuery := "top hits 2026"

		switch strings.ToLower(mood) {
		case "chill vibes":
			searchQuery = "lofi chill beats"
		case "late night coding":
			searchQuery = "ambient electronic coding"
		case "synthwave":
			searchQuery = "synthwave retrowave"
		case "focus":
			searchQuery = "deep focus instrumental"
		}

		songs, err := fetchFromDeezer(c, searchQuery, mood)
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"status": "error", "message": "Gagal memuat lagu"})
		}
		go prefetchSongsInBackground(songs, 4)
		return c.JSON(fiber.Map{"status": "success", "mood": mood, "data": songs})
	})

	searchHandler := func(c *fiber.Ctx) error {
		if !allowSearchRequest(c) {
			return c.Status(http.StatusTooManyRequests).JSON(fiber.Map{"status": "error", "message": "Terlalu banyak permintaan pencarian", "data": []Song{}})
		}
		query := strings.TrimSpace(c.Query("q"))
		if query == "" {
			return c.JSON(fiber.Map{"status": "success", "query": "", "data": []Song{}})
		}
		limit := parseSearchLimit(c.Query("limit"), 30)
		_, ranked, err := searchCatalog(c.Context(), query, limit, getBaseURL(c))
		if err != nil && len(ranked) == 0 {
			return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"status": "error", "message": "Pencarian sementara tidak tersedia", "data": []Song{}})
		}
		return c.JSON(fiber.Map{"status": "success", "query": query, "data": legacySongs(ranked, getBaseURL(c))})
	}
	app.Get("/api/search", searchHandler)

	allSearchHandler := func(c *fiber.Ctx) error {
		if !allowSearchRequest(c) {
			return c.Status(http.StatusTooManyRequests).JSON(fiber.Map{"status": "error", "message": "Terlalu banyak permintaan pencarian", "data": []CatalogItem{}})
		}
		query := strings.TrimSpace(c.Query("q"))
		if query == "" {
			return c.Status(http.StatusBadRequest).JSON(fiber.Map{"status": "error", "message": "Parameter q wajib diisi", "data": []CatalogItem{}})
		}
		limit := parseSearchLimit(c.Query("limit"), 30)
		catalog, ranked, err := searchCatalog(c.Context(), query, limit, getBaseURL(c))
		if err != nil && len(ranked) == 0 {
			return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"status": "error", "message": "Pencarian sementara tidak tersedia", "data": []CatalogItem{}})
		}
		return c.JSON(universalSearchResponse(query, catalog, getBaseURL(c), limit))
	}
	app.Get("/api/search/all", allSearchHandler)
	app.Get("/search", allSearchHandler)

	app.Get("/api/search/suggestions", func(c *fiber.Ctx) error {
		if !allowSearchRequest(c) {
			return c.Status(http.StatusTooManyRequests).JSON(fiber.Map{"status": "error", "message": "Terlalu banyak permintaan pencarian", "data": []string{}})
		}
		query := strings.TrimSpace(c.Query("q"))
		return c.JSON(fiber.Map{"status": "success", "data": suggestionsForQuery(query)})
	})

	discoveryHandler := func(c *fiber.Ctx) error {
		name := strings.TrimSpace(c.Query("name"))
		if name == "" {
			name = strings.TrimSpace(c.Query("q"))
		}
		if name == "" {
			name = "musik Indonesia"
		}
		if c.Path() == "/api/trending" || c.Path() == "/api/charts" || c.Path() == "/api/new-releases" || c.Path() == "/api/home" {
			name = "musik Indonesia " + strings.TrimSpace(strings.TrimPrefix(c.Path(), "/api/"))
		}
		limit := parseSearchLimit(c.Query("limit"), 20)
		_, ranked, err := searchCatalog(c.Context(), name, limit, getBaseURL(c))
		if err != nil && len(ranked) == 0 {
			return c.Status(http.StatusServiceUnavailable).JSON(fiber.Map{"status": "error", "message": "Discovery sementara tidak tersedia", "data": []Song{}})
		}
		return c.JSON(fiber.Map{"status": "success", "query": name, "official": false, "data": legacySongs(ranked, getBaseURL(c))})
	}
	app.Get("/api/home", discoveryHandler)
	app.Get("/api/trending", discoveryHandler)
	app.Get("/api/charts", discoveryHandler)
	app.Get("/api/new-releases", discoveryHandler)
	app.Get("/api/genre", discoveryHandler)
	app.Get("/api/mood", discoveryHandler)
	app.Get("/api/artist", discoveryHandler)
	app.Get("/api/album", discoveryHandler)
	app.Get("/api/playlist", discoveryHandler)

	app.Get("/api/radio", func(c *fiber.Ctx) error {
		artist := strings.TrimSpace(c.Query("artist"))
		if artist == "" {
			artist = "chill electronic"
		}
		songs, err := fetchFromDeezer(c, artist+" mix", "Radio")
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"status": "error", "message": "Gagal memuat radio"})
		}
		go prefetchSongsInBackground(songs, 4)
		return c.JSON(fiber.Map{"status": "success", "seed_artist": artist, "data": songs})
	})

	app.Get("/api/prefetch", func(c *fiber.Ctx) error {
		query := strings.TrimSpace(c.Query("q"))
		if query == "" {
			return c.Status(400).JSON(fiber.Map{"error": "Parameter q wajib diisi"})
		}
		quality, valid := normalizeQuality(c.Query("quality"))
		if !valid {
			return c.Status(400).JSON(fiber.Map{"error": "Parameter quality harus low, standard, atau high"})
		}

		go func() {
			_, _ = resolveFullAudioURL(query, quality)
		}()
		return c.Status(202).JSON(fiber.Map{"status": "prefetching", "query": query})
	})

	streamHandler := func(c *fiber.Ctx) error {
		started := time.Now()
		query := strings.TrimSpace(c.Query("q"))
		videoID := strings.TrimSpace(c.Query("id"))
		if query == "" && videoID == "" {
			return c.Status(http.StatusBadRequest).SendString("Parameter id atau q wajib diisi")
		}
		quality, valid := normalizeQuality(c.Query("quality"))
		if !valid {
			return c.Status(http.StatusBadRequest).SendString("Parameter quality harus low, standard, atau high")
		}

		cacheIdentity, target := streamTarget(query, videoID)
		if strings.EqualFold(strings.TrimSpace(c.Query("refresh")), "1") || strings.EqualFold(strings.TrimSpace(c.Query("refresh")), "true") {
			streamCacheDelete(streamCacheKey(cacheIdentity, quality))
		}
		directURL, err := resolveAudioURLContext(c.Context(), cacheIdentity, target, quality)
		if err != nil {
			logStreamMetric("stream_redirect", cacheIdentity, quality, "error", started, err)
			return c.Status(http.StatusBadGateway).SendString("Gagal mengambil stream lagu: " + err.Error())
		}
		logStreamMetric("stream_redirect", cacheIdentity, quality, "ready", started, nil)
		return c.Redirect(directURL, fiber.StatusFound)
	}
	app.Get("/api/stream", streamHandler)
	app.Get("/api/play", streamHandler)
	app.Get("/stream", streamHandler)
	app.Get("/play", streamHandler)

	app.Get("/api/lyrics", func(c *fiber.Ctx) error {
		rawArtist := strings.TrimSpace(c.Query("artist"))
		rawTitle := strings.TrimSpace(c.Query("title"))
		if rawArtist == "" || rawTitle == "" {
			return c.Status(400).JSON(fiber.Map{"error": "artist dan title wajib diisi"})
		}

		cleanTitle := rawTitle
		if idx := strings.Index(cleanTitle, "("); idx != -1 {
			cleanTitle = strings.TrimSpace(cleanTitle[:idx])
		}
		if idx := strings.Index(cleanTitle, " - "); idx != -1 {
			cleanTitle = strings.TrimSpace(cleanTitle[:idx])
		}

		lrcURL := fmt.Sprintf(
			"https://lrclib.net/api/get?artist_name=%s&track_name=%s",
			url.QueryEscape(rawArtist),
			url.QueryEscape(cleanTitle),
		)
		if resp, err := httpClient.Get(lrcURL); err == nil && resp.StatusCode == 200 {
			defer resp.Body.Close()
			var lrcData struct {
				PlainLyrics  string `json:"plainLyrics"`
				SyncedLyrics string `json:"syncedLyrics"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&lrcData); err == nil {
				if lrcData.SyncedLyrics != "" || lrcData.PlainLyrics != "" {
					lyricsText := lrcData.SyncedLyrics
					if lyricsText == "" {
						lyricsText = lrcData.PlainLyrics
					}
					return c.JSON(fiber.Map{
						"status":        "success",
						"source":        "lrclib",
						"synced_lyrics": lrcData.SyncedLyrics,
						"plain_lyrics":  lrcData.PlainLyrics,
						"lyrics":        lyricsText,
					})
				}
			}
		}

		ovhURL := fmt.Sprintf("https://api.lyrics.ovh/v1/%s/%s", url.PathEscape(rawArtist), url.PathEscape(cleanTitle))
		if resp, err := httpClient.Get(ovhURL); err == nil && resp.StatusCode == 200 {
			defer resp.Body.Close()
			var ovhData struct {
				Lyrics string `json:"lyrics"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&ovhData); err == nil && strings.TrimSpace(ovhData.Lyrics) != "" {
				return c.JSON(fiber.Map{
					"status":        "success",
					"source":        "lyrics.ovh",
					"synced_lyrics": "",
					"plain_lyrics":  ovhData.Lyrics,
					"lyrics":        ovhData.Lyrics,
				})
			}
		}

		return c.Status(404).JSON(fiber.Map{
			"status": "not_found",
			"lyrics": "Lirik tidak tersedia untuk lagu ini.",
		})
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	log.Fatal(app.Listen(":" + port))
}
