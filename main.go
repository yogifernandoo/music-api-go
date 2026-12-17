package main

import (
	"bytes"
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
	httpClient   = &http.Client{Timeout: 15 * time.Second}
	searchCache  = make(map[string]SearchCacheItem)
	streamCache  sync.Map
	cacheMutex   sync.RWMutex
	resolveLocks sync.Map
	ytDlpCommand = getYtDlpBinary()
)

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
	quality, valid := normalizeQuality(quality)
	if !valid {
		return "", fmt.Errorf("kualitas stream tidak valid")
	}
	key := streamCacheKey(cacheIdentity, quality)

	if cached, found := streamCache.Load(key); found {
		item := cached.(StreamCacheItem)
		if time.Now().Before(item.ExpiresAt) {
			return item.DirectURL, nil
		}
		streamCache.Delete(key)
	}

	// Lock per track prevents simultaneous requests from rerunning yt-dlp.
	lockVal, _ := resolveLocks.LoadOrStore(key, &sync.Mutex{})
	mu := lockVal.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()

	// Cek ulang cache setelah mendapat giliran lock
	if cached, found := streamCache.Load(key); found {
		item := cached.(StreamCacheItem)
		if time.Now().Before(item.ExpiresAt) {
			return item.DirectURL, nil
		}
	}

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

	cmd := exec.Command(ytDlpCommand, args...)

	var out bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		log.Printf("[yt-dlp ERROR] bin=%s target=%q err=%v stderr=%s\n", ytDlpCommand, target, err, stderr.String())
		return "", fmt.Errorf("yt-dlp gagal: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	directURL := strings.TrimSpace(lines[0])
	if directURL == "" {
		return "", fmt.Errorf("stream url kosong")
	}

	streamCache.Store(key, StreamCacheItem{
		DirectURL: directURL,
		ExpiresAt: time.Now().Add(2 * time.Hour),
	})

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

	app.Get("/api/search", func(c *fiber.Ctx) error {
		query := strings.TrimSpace(c.Query("q"))
		if query == "" {
			return c.JSON(fiber.Map{"status": "success", "data": []Song{}})
		}
		songs, err := fetchFromDeezer(c, query, "Search")
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"status": "error", "message": "Pencarian gagal"})
		}
		go prefetchSongsInBackground(songs, 4)
		return c.JSON(fiber.Map{"status": "success", "query": query, "data": songs})
	})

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
		directURL, err := resolveAudioURL(cacheIdentity, target, quality)
		if err != nil {
			return c.Status(http.StatusBadGateway).SendString("Gagal mengambil stream lagu: " + err.Error())
		}
		return c.Redirect(directURL, fiber.StatusFound)
	}
	app.Get("/api/stream", streamHandler)
	app.Get("/api/play", streamHandler)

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
