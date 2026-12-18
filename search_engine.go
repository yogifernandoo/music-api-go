package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gofiber/fiber/v2"
)

// SearchProvider is the stable boundary for adding or replacing metadata providers.
type SearchProvider interface {
	Name() string
	Search(context.Context, string, int) ([]CatalogItem, error)
}

type CatalogItem struct {
	ID, Title, Artist, Album, Thumbnail, Duration, Source, Type string
	Popularity                                                  float64
	Language                                                    string
	Region                                                      string
}

type SearchCatalog struct {
	Songs, Artists, Albums, Playlists, Videos []CatalogItem
}

type searchCacheEntry struct {
	Catalog   SearchCatalog
	Legacy    []Song
	ExpiresAt time.Time
}

var (
	searchProviderHTTP = &http.Client{Timeout: 5 * time.Second}
	searchCatalogCache = make(map[string]searchCacheEntry)
	searchFlight       = make(map[string]chan struct{})
	searchEngineMu     sync.Mutex
	searchRateMu       sync.Mutex
	searchRate         = make(map[string]rateEntry)
)

type rateEntry struct {
	Window time.Time
	Count  int
}

func parseSearchLimit(raw string, fallback int) int {
	limit, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || limit < 1 {
		return fallback
	}
	if limit > 50 {
		return 50
	}
	return limit
}

func allowSearchRequest(c *fiber.Ctx) bool {
	now := time.Now()
	key := c.IP()
	searchRateMu.Lock()
	defer searchRateMu.Unlock()
	entry := searchRate[key]
	if entry.Window.IsZero() || now.Sub(entry.Window) >= time.Minute {
		entry = rateEntry{Window: now}
	}
	entry.Count++
	searchRate[key] = entry
	if len(searchRate) > 2048 {
		for oldKey := range searchRate {
			delete(searchRate, oldKey)
			break
		}
	}
	return entry.Count <= 60
}

func normalizeSearchText(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var b strings.Builder
	lastSpace := false
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func searchTokens(value string) []string {
	parts := strings.Fields(normalizeSearchText(value))
	seen := make(map[string]bool, len(parts))
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if len([]rune(part)) < 2 || seen[part] {
			continue
		}
		seen[part] = true
		result = append(result, part)
	}
	return result
}

func levenshtein(a, b string) int {
	ar, br := []rune(a), []rune(b)
	prev := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i, x := range ar {
		cur := make([]int, len(br)+1)
		cur[0] = i + 1
		for j, y := range br {
			cost := 0
			if x != y {
				cost = 1
			}
			cur[j+1] = minInt(minInt(cur[j]+1, prev[j+1]+1), prev[j]+cost)
		}
		prev = cur
	}
	return prev[len(br)]
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func queryVariants(query string) []string {
	base := strings.TrimSpace(query)
	variants := []string{base}
	n := normalizeSearchText(base)
	add := func(v string) {
		if len(variants) < 4 && v != "" && normalizeSearchText(v) != n {
			variants = append(variants, v)
		}
	}
	switch {
	case strings.Contains(n, "dj") && strings.Contains(n, "jawa"):
		add(base + " fvnky")
		add(base + " remix")
		add("dj dangdut jawa")
	case strings.Contains(n, "lagu") && strings.Contains(n, "galau"):
		add("pop indonesia galau")
		add("lagu sedih indonesia")
	case strings.Contains(n, "koplo"):
		add("dangdut koplo")
		add("koplo jawa")
	case strings.Contains(n, "dj"):
		add(base + " remix")
		add(base + " viral")
	}
	return variants
}

func (p ytmSearchProvider) Name() string { return "youtube_music" }

type ytmSearchProvider struct{ baseURL string }

func (p ytmSearchProvider) Search(ctx context.Context, query string, limit int) ([]CatalogItem, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://127.0.0.1:8081/search?"+url.Values{"q": {query}, "limit": {strconv.Itoa(limit)}}.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := searchProviderHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("youtube music status %s", resp.Status)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	items, err := normalizeYTMResults(raw, p.baseURL)
	if err != nil {
		return nil, err
	}
	result := make([]CatalogItem, 0, len(items))
	for _, item := range items {
		typ := item.Type
		if typ == "" {
			typ = "song"
		}
		result = append(result, CatalogItem{ID: item.ID, Title: item.Title, Artist: item.Artist, Thumbnail: item.Thumbnail, Duration: item.Duration, Type: typ, Source: p.Name(), Language: "id", Region: "ID"})
	}
	return result, nil
}

type ytDLPProvider struct{}

func (ytDLPProvider) Name() string { return "youtube" }
func (ytDLPProvider) Search(ctx context.Context, query string, limit int) ([]CatalogItem, error) {
	commandCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(commandCtx, ytDlpCommand, "--flat-playlist", "--dump-single-json", "--no-warnings", "--skip-download", fmt.Sprintf("ytsearch%d:%s", limit, query))
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var data ytDLPPlaylist
	if err := json.Unmarshal(out, &data); err != nil {
		return nil, err
	}
	items := make([]CatalogItem, 0, len(data.Entries))
	for _, item := range data.Entries {
		if item.ID == "" || item.Title == "" {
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
		thumbnail := item.Thumbnail
		if thumbnail == "" && len(item.Thumbnails) > 0 {
			thumbnail = item.Thumbnails[len(item.Thumbnails)-1].URL
		}
		items = append(items, CatalogItem{ID: item.ID, Title: item.Title, Artist: artist, Thumbnail: thumbnail, Duration: duration, Type: "video", Source: "youtube"})
	}
	return items, nil
}

type deezerSearchProvider struct{}

func (deezerSearchProvider) Name() string { return "deezer" }
func (deezerSearchProvider) Search(ctx context.Context, query string, limit int) ([]CatalogItem, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.deezer.com/search?"+url.Values{"q": {query}, "limit": {strconv.Itoa(limit)}}.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := searchProviderHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("deezer status %s", resp.Status)
	}
	var data DeezerSearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, err
	}
	items := make([]CatalogItem, 0, len(data.Data))
	for _, item := range data.Data {
		cover := item.Album.CoverXL
		if cover == "" {
			cover = item.Album.CoverBig
		}
		items = append(items, CatalogItem{ID: strconv.Itoa(item.ID), Title: item.Title, Artist: item.Artist.Name, Thumbnail: cover, Duration: formatDuration(item.Duration), Type: "song", Source: "deezer", Language: "id"})
	}
	return items, nil
}

type youtubeAPIProvider struct{ APIKey string }

func (p youtubeAPIProvider) Name() string { return "youtube_api" }
func (p youtubeAPIProvider) Search(ctx context.Context, query string, limit int) ([]CatalogItem, error) {
	params := url.Values{"part": {"snippet"}, "q": {query}, "type": {"video"}, "maxResults": {strconv.Itoa(limit)}, "key": {p.APIKey}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.googleapis.com/youtube/v3/search?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := searchProviderHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("youtube api status %s", resp.Status)
	}
	var data struct {
		Items []struct {
			ID struct {
				VideoID string `json:"videoId"`
			} `json:"id"`
			Snippet struct {
				Title     string `json:"title"`
				Channel   string `json:"channelTitle"`
				Thumbnail struct {
					URL string `json:"url"`
				} `json:"thumbnails"`
			} `json:"snippet"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, err
	}
	items := make([]CatalogItem, 0, len(data.Items))
	for _, item := range data.Items {
		if item.ID.VideoID == "" {
			continue
		}
		items = append(items, CatalogItem{ID: item.ID.VideoID, Title: item.Snippet.Title, Artist: item.Snippet.Channel, Thumbnail: item.Snippet.Thumbnail.URL, Type: "video", Source: p.Name()})
	}
	return items, nil
}

func defaultSearchProviders(baseURL string) []SearchProvider {
	providers := []SearchProvider{ytmSearchProvider{baseURL: baseURL}, ytDLPProvider{}, deezerSearchProvider{}}
	if key := strings.TrimSpace(os.Getenv("YOUTUBE_API_KEY")); key != "" {
		providers = append(providers, youtubeAPIProvider{APIKey: key})
	}
	return providers
}

func itemScore(query string, item CatalogItem) float64 {
	q := normalizeSearchText(query)
	tokens := searchTokens(query)
	title, artist := normalizeSearchText(item.Title), normalizeSearchText(item.Artist)
	score := 0.0
	if title == q {
		score += 80
	}
	if artist == q {
		score += 75
	}
	if strings.Contains(title, q) {
		score += 35
	}
	if strings.Contains(artist, q) {
		score += 45
	}
	matched := 0
	for _, token := range tokens {
		if strings.Contains(title, token) || strings.Contains(artist, token) {
			score += 12
			matched++
			continue
		}
		best := 99
		for _, word := range strings.Fields(title + " " + artist) {
			if d := levenshtein(token, word); d < best {
				best = d
			}
		}
		if best == 1 && len([]rune(token)) >= 4 {
			score += 2
		}
	}
	if len(tokens) > 0 && matched == len(tokens) {
		score += 28
	}
	if strings.Contains(q, "dj") && (strings.Contains(title, "remix") || strings.Contains(title, "mix") || strings.Contains(title, "fvnky") || strings.Contains(title, "koplo")) {
		score += 10
	}
	if strings.Contains(q, "jawa") && (strings.Contains(title, "jawa") || strings.Contains(artist, "jawa") || strings.Contains(title, "koplo")) {
		score += 18
	}
	if item.Language == "id" || item.Region == "ID" {
		score += 3
	}
	if item.Title == "" || item.Artist == "" {
		score -= 8
	}
	if strings.Contains(title, "official audio") {
		score += 2
	}
	return score
}

func catalogKey(item CatalogItem) string {
	return strings.ToLower(item.Source + "|" + item.ID + "|" + normalizeSearchText(item.Title) + "|" + normalizeSearchText(item.Artist) + "|" + item.Duration)
}

func mergeAndRank(query string, all []CatalogItem) []CatalogItem {
	seenID, seenMeta := map[string]bool{}, map[string]bool{}
	unique := make([]CatalogItem, 0, len(all))
	for _, item := range all {
		if item.ID == "" || item.Title == "" {
			continue
		}
		providerID := item.Source + "|" + item.ID
		meta := normalizeSearchText(item.Title) + "|" + normalizeSearchText(item.Artist) + "|" + item.Duration
		if seenID[providerID] || seenMeta[meta] {
			continue
		}
		seenID[providerID], seenMeta[meta] = true, true
		unique = append(unique, item)
	}
	sort.SliceStable(unique, func(i, j int) bool { return itemScore(query, unique[i]) > itemScore(query, unique[j]) })
	return unique
}

func catalogFromItems(items []CatalogItem) SearchCatalog {
	c := SearchCatalog{Songs: []CatalogItem{}, Artists: []CatalogItem{}, Albums: []CatalogItem{}, Playlists: []CatalogItem{}, Videos: []CatalogItem{}}
	artistSeen, albumSeen := map[string]bool{}, map[string]bool{}
	for _, item := range items {
		switch item.Type {
		case "video":
			c.Videos = append(c.Videos, item)
		case "playlist":
			c.Playlists = append(c.Playlists, item)
		default:
			c.Songs = append(c.Songs, item)
		}
		if item.Artist != "" && !artistSeen[normalizeSearchText(item.Artist)] {
			artistSeen[normalizeSearchText(item.Artist)] = true
			c.Artists = append(c.Artists, CatalogItem{ID: item.Artist, Title: item.Artist, Artist: item.Artist, Type: "artist", Source: item.Source})
		}
		if item.Album != "" && !albumSeen[normalizeSearchText(item.Album)] {
			albumSeen[normalizeSearchText(item.Album)] = true
			c.Albums = append(c.Albums, CatalogItem{ID: item.Album, Title: item.Album, Artist: item.Artist, Type: "album", Source: item.Source})
		}
	}
	return c
}

func collectProviderResults(ctx context.Context, providers []SearchProvider, variants []string, limit int) ([]CatalogItem, int) {
	all := make([]CatalogItem, 0, limit*len(providers))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 3)
	var mu sync.Mutex
	successes := 0
	for _, provider := range providers {
		provider := provider
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			var providerItems []CatalogItem
			providerOK := false
			items, err := provider.Search(ctx, variants[0], limit)
			if err == nil {
				providerOK = true
				providerItems = append(providerItems, items...)
			}
			// Expansions are fallback-only: do not add latency when the base query
			// already has a meaningful match. This keeps normal searches fast.
			best := 0.0
			for _, item := range items {
				if score := itemScore(variants[0], item); score > best {
					best = score
				}
			}
			if len(items) == 0 || best < 55 {
				for _, variant := range variants[1:] {
					items, err := provider.Search(ctx, variant, limit)
					if err == nil {
						providerOK = true
						providerItems = append(providerItems, items...)
					}
				}
			}
			if providerOK {
				mu.Lock()
				successes++
				all = append(all, providerItems...)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return all, successes
}

func searchCatalog(ctx context.Context, query string, limit int, baseURL string) (SearchCatalog, []CatalogItem, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return catalogFromItems(nil), nil, nil
	}
	key := normalizeSearchText(query) + "|" + strconv.Itoa(limit)
	searchEngineMu.Lock()
	if cached, ok := searchCatalogCache[key]; ok && time.Now().Before(cached.ExpiresAt) {
		searchEngineMu.Unlock()
		return cached.Catalog, flattenCatalog(cached.Catalog), nil
	}
	if flight, ok := searchFlight[key]; ok {
		searchEngineMu.Unlock()
		select {
		case <-flight:
			return searchCatalog(ctx, query, limit, baseURL)
		case <-ctx.Done():
			return SearchCatalog{}, nil, ctx.Err()
		}
	}
	flight := make(chan struct{})
	searchFlight[key] = flight
	searchEngineMu.Unlock()
	defer func() { searchEngineMu.Lock(); delete(searchFlight, key); close(flight); searchEngineMu.Unlock() }()

	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	providers := defaultSearchProviders(baseURL)
	variants := queryVariants(query)
	all, successes := collectProviderResults(ctx, providers, variants, limit)
	ranked := mergeAndRank(query, all)
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	catalog := catalogFromItems(ranked)
	searchEngineMu.Lock()
	if len(searchCatalogCache) >= 128 {
		for oldKey := range searchCatalogCache {
			delete(searchCatalogCache, oldKey)
			break
		}
	}
	searchCatalogCache[key] = searchCacheEntry{Catalog: catalog, ExpiresAt: time.Now().Add(10 * time.Minute)}
	searchEngineMu.Unlock()
	if successes == 0 {
		return catalog, ranked, fmt.Errorf("all search providers unavailable")
	}
	return catalog, ranked, nil
}

func flattenCatalog(c SearchCatalog) []CatalogItem {
	return append(append(append(append([]CatalogItem{}, c.Songs...), c.Videos...), c.Playlists...), c.Artists...)
}

func catalogResult(item CatalogItem, baseURL string) SearchResult {
	id := item.ID
	return SearchResult{ID: id, Title: item.Title, Artist: item.Artist, Thumbnail: item.Thumbnail, Duration: item.Duration, Type: item.Type, Source: item.Source, StreamURL: fmt.Sprintf("%s/api/stream?id=%s", baseURL, url.QueryEscape(id))}
}

func universalSearchResponse(query string, catalog SearchCatalog, baseURL string, limit int) fiberSearchResponse {
	response := fiberSearchResponse{Status: "success", Query: query, Data: fiberSearchData{Songs: []SearchResult{}, Artists: []SearchResult{}, Albums: []SearchResult{}, Playlists: []SearchResult{}, Videos: []SearchResult{}}, Pagination: fiberSearchPagination{Limit: limit, HasMore: false, NextCursor: nil}}
	for _, item := range catalog.Songs {
		response.Data.Songs = append(response.Data.Songs, catalogResult(item, baseURL))
	}
	for _, item := range catalog.Artists {
		response.Data.Artists = append(response.Data.Artists, catalogResult(item, baseURL))
	}
	for _, item := range catalog.Albums {
		response.Data.Albums = append(response.Data.Albums, catalogResult(item, baseURL))
	}
	for _, item := range catalog.Playlists {
		response.Data.Playlists = append(response.Data.Playlists, catalogResult(item, baseURL))
	}
	for _, item := range catalog.Videos {
		response.Data.Videos = append(response.Data.Videos, catalogResult(item, baseURL))
	}
	if len(response.Data.Songs) > 0 {
		response.Data.TopResult = response.Data.Songs[0]
	} else if len(response.Data.Videos) > 0 {
		response.Data.TopResult = response.Data.Videos[0]
	}
	return response
}

type fiberSearchResponse struct {
	Status     string                `json:"status"`
	Query      string                `json:"query"`
	Data       fiberSearchData       `json:"data"`
	Pagination fiberSearchPagination `json:"pagination"`
}
type fiberSearchData struct {
	TopResult SearchResult   `json:"top_result"`
	Songs     []SearchResult `json:"songs"`
	Artists   []SearchResult `json:"artists"`
	Albums    []SearchResult `json:"albums"`
	Playlists []SearchResult `json:"playlists"`
	Videos    []SearchResult `json:"videos"`
}
type fiberSearchPagination struct {
	Limit      int  `json:"limit"`
	HasMore    bool `json:"has_more"`
	NextCursor any  `json:"next_cursor"`
}

func legacySongs(items []CatalogItem, baseURL string) []Song {
	result := make([]Song, 0, len(items))
	for _, item := range items {
		if item.Type == "playlist" || item.Type == "artist" || item.Type == "album" {
			continue
		}
		stream := fmt.Sprintf("%s/api/stream?q=%s", baseURL, url.QueryEscape(strings.TrimSpace(item.Artist+" - "+item.Title)))
		result = append(result, Song{ID: item.ID, Title: item.Title, Artist: item.Artist, CoverURL: item.Thumbnail, StreamURL: stream, Duration: item.Duration, Mood: "Search", Source: item.Source})
	}
	return result
}

func suggestionsForQuery(query string) []string {
	if strings.TrimSpace(query) == "" {
		return []string{}
	}
	result := queryVariants(query)
	seen := make(map[string]bool)
	for _, value := range result {
		seen[normalizeSearchText(value)] = true
	}
	for _, suffix := range []string{"viral", "remix", "indonesia"} {
		value := strings.TrimSpace(query) + " " + suffix
		if len(result) < 8 && !seen[normalizeSearchText(value)] {
			result = append(result, value)
			seen[normalizeSearchText(value)] = true
		}
	}
	return result
}
