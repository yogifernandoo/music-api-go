package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type fakeSearchProvider struct {
	items []CatalogItem
	err   error
}

func (p fakeSearchProvider) Name() string { return "fake" }
func (p fakeSearchProvider) Search(context.Context, string, int) ([]CatalogItem, error) {
	return p.items, p.err
}

func TestNormalizeSearchTextUnicodeAndPunctuation(t *testing.T) {
	got := normalizeSearchText("  DJ-JAWA  Remix! ")
	if got != "dj jawa remix" {
		t.Fatalf("normalizeSearchText() = %q", got)
	}
	if normalizeSearchText("BÉRNADYA") != "bérnadya" {
		t.Fatalf("Unicode letters should be preserved")
	}
}

func TestQueryVariantsSelective(t *testing.T) {
	variants := queryVariants("dj jawa")
	if len(variants) < 3 || variants[0] != "dj jawa" {
		t.Fatalf("unexpected variants: %#v", variants)
	}
	if len(queryVariants("tulus")) != 1 {
		t.Fatalf("generic artist query should not be expanded")
	}
}

func TestMergeAndRankPrioritizesExactArtistAndTitle(t *testing.T) {
	items := mergeAndRank("tulus", []CatalogItem{
		{ID: "1", Title: "Lagu Random", Artist: "Tulus Cover", Source: "youtube"},
		{ID: "2", Title: "Monokrom", Artist: "Tulus", Source: "youtube_music", Language: "id"},
	})
	if len(items) != 2 || items[0].ID != "2" {
		t.Fatalf("ranking order = %#v", items)
	}
}

func TestMergeAndRankDeduplicatesMetadataButKeepsRemix(t *testing.T) {
	items := mergeAndRank("dj jawa", []CatalogItem{
		{ID: "ytm-1", Title: "Negoro Angin", Artist: "Muslih Fvnky", Duration: "03:00", Source: "youtube_music"},
		{ID: "yt-1", Title: "Negoro Angin", Artist: "Muslih Fvnky", Duration: "03:00", Source: "youtube"},
		{ID: "yt-2", Title: "Negoro Angin Remix", Artist: "Muslih Fvnky", Duration: "03:30", Source: "youtube"},
	})
	if len(items) != 2 {
		t.Fatalf("dedup removed a distinct remix: %#v", items)
	}
}

func TestLegacySearchResponseShapeRemainsCompatible(t *testing.T) {
	body, err := json.Marshal(fiberMapForTest("dj jawa", legacySongs([]CatalogItem{{ID: "x", Title: "Song", Artist: "Artist", Duration: "03:00", Source: "youtube"}}, "https://example.test")))
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	for _, field := range []string{"\"status\":\"success\"", "\"data\"", "\"cover_url\"", "\"stream_url\"", "\"mood\":\"Search\"", "\"source\":\"youtube\""} {
		if !strings.Contains(text, field) {
			t.Fatalf("legacy response missing %s: %s", field, text)
		}
	}
}

func TestCollectProviderResultsFallsBackAfterProviderFailure(t *testing.T) {
	items, successes := collectProviderResults(context.Background(), []SearchProvider{
		fakeSearchProvider{err: errors.New("timeout")},
		fakeSearchProvider{items: []CatalogItem{{ID: "ok", Title: "Fallback", Source: "fake"}}},
	}, []string{"query"}, 10)
	if successes != 1 || len(items) != 1 || items[0].ID != "ok" {
		t.Fatalf("fallback results = %#v, successes=%d", items, successes)
	}
}

func fiberMapForTest(query string, data []Song) map[string]any {
	return map[string]any{"status": "success", "query": query, "data": data}
}
