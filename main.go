package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/cors"
)

// Format JSON bersih yang dikirim ke aplikasi Flutter
type Song struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Artist    string `json:"artist"`
	CoverURL  string `json:"cover_url"`
	StreamURL string `json:"stream_url"`
	Duration  string `json:"duration"`
	Mood      string `json:"mood"`
}

// Struct untuk memetakan respon mentah dari Deezer API
type DeezerSearchResponse struct {
	Data []struct {
		ID       int    `json:"id"`
		Title    string `json:"title"`
		Duration int    `json:"duration"`
		Preview  string `json:"preview"`
		Artist   struct {
			Name string `json:"name"`
		} `json:"artist"`
		Album struct {
			CoverXL  string `json:"cover_xl"`
			CoverBig string `json:"cover_big"`
		} `json:"album"`
	} `json:"data"`
}

var httpClient = &http.Client{Timeout: 10 * time.Second}

// Helper untuk format detik menjadi "MM:SS"
func formatDuration(seconds int) string {
	mins := seconds / 60
	secs := seconds % 60
	return fmt.Sprintf("%02d:%02d", mins, secs)
}

// Helper mengambil lagu dari Deezer API berdasarkan kata kunci
func fetchFromDeezer(query string, moodLabel string) ([]Song, error) {
	endpoint := fmt.Sprintf("https://api.deezer.com/search?q=%s&limit=20", url.QueryEscape(query))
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
		// Lewati jika lagu tidak memiliki link preview audio
		if item.Preview == "" {
			continue
		}

		cover := item.Album.CoverXL
		if cover == "" {
			cover = item.Album.CoverBig
		}

		songs = append(songs, Song{
			ID:        strconv.Itoa(item.ID),
			Title:     item.Title,
			Artist:    item.Artist.Name,
			CoverURL:  cover,
			StreamURL: item.Preview,
			Duration:  formatDuration(item.Duration),
			Mood:      moodLabel,
		})
	}

	if songs == nil {
		songs = []Song{}
	}
	return songs, nil
}

func main() {
	app := fiber.New()
	app.Use(cors.New())

	// 1. Cek status server
	app.Get("/", func(c *fiber.Ctx) error {
		return c.JSON(fiber.Map{
			"status":  "online",
			"service": "Aurallys Music API (Go + Deezer)",
		})
	})

	// 2. Ambil daftar lagu beranda (mendukung filter ?mood=...)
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

		songs, err := fetchFromDeezer(searchQuery, mood)
		if err != nil {
			return c.Status(500).JSON(fiber.Map{
				"status":  "error",
				"message": "Gagal mengambil data lagu dari katalog",
			})
		}

		return c.JSON(fiber.Map{
			"status": "success",
			"mood":   mood,
			"data":   songs,
		})
	})

	// 3. Pencarian lagu & artis asli
	app.Get("/api/search", func(c *fiber.Ctx) error {
		query := strings.TrimSpace(c.Query("q"))
		if query == "" {
			return c.JSON(fiber.Map{
				"status": "success",
				"query":  "",
				"data":   []Song{},
			})
		}

		songs, err := fetchFromDeezer(query, "Search")
		if err != nil {
			return c.Status(500).JSON(fiber.Map{
				"status":  "error",
				"message": "Pencarian gagal",
			})
		}

		return c.JSON(fiber.Map{
			"status": "success",
			"query":  query,
			"data":   songs,
		})
	})

	// 4. Bonus: Ambil lirik lagu otomatis (GET /api/lyrics?artist=...&title=...)
	app.Get("/api/lyrics", func(c *fiber.Ctx) error {
		artist := url.PathEscape(c.Query("artist"))
		title := url.PathEscape(c.Query("title"))
		if artist == "" || title == "" {
			return c.Status(400).JSON(fiber.Map{"error": "Parameter artist dan title wajib diisi"})
		}

		resp, err := httpClient.Get(fmt.Sprintf("https://api.lyrics.ovh/v1/%s/%s", artist, title))
		if err != nil || resp.StatusCode != 200 {
			return c.Status(404).JSON(fiber.Map{"lyrics": "Lirik tidak ditemukan untuk lagu ini."})
		}
		defer resp.Body.Close()

		var lyricData map[string]interface{}
		json.NewDecoder(resp.Body).Decode(&lyricData)
		return c.JSON(lyricData)
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	app.Listen(":" + port)
}