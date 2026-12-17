package main

import "testing"

func TestNormalizeQuality(t *testing.T) {
	tests := []struct {
		input string
		want  string
		valid bool
	}{
		{input: "", want: "standard", valid: true},
		{input: " LOW ", want: "low", valid: true},
		{input: "standard", want: "standard", valid: true},
		{input: "high", want: "high", valid: true},
		{input: "lossless", valid: false},
	}

	for _, tt := range tests {
		got, valid := normalizeQuality(tt.input)
		if got != tt.want || valid != tt.valid {
			t.Errorf("normalizeQuality(%q) = (%q, %t), want (%q, %t)", tt.input, got, valid, tt.want, tt.valid)
		}
	}
}

func TestFormatForQuality(t *testing.T) {
	tests := []struct {
		quality string
		want    string
	}{
		{quality: "low", want: "bestaudio[abr<=64]/bestaudio[abr<=96]/bestaudio"},
		{quality: "standard", want: "bestaudio[ext=m4a][abr<=128]/bestaudio[abr<=128]/bestaudio"},
		{quality: "high", want: "bestaudio[ext=m4a]/bestaudio"},
	}

	for _, tt := range tests {
		if got := formatForQuality(tt.quality); got != tt.want {
			t.Errorf("formatForQuality(%q) = %q, want %q", tt.quality, got, tt.want)
		}
	}
}

func TestStreamCacheKeyIncludesQuality(t *testing.T) {
	if streamCacheKey("  Artist - Song ", "low") != "artist - song|low" {
		t.Fatal("stream cache key should normalize the query and include quality")
	}
	if streamCacheKey("Artist - Song", "low") == streamCacheKey("Artist - Song", "high") {
		t.Fatal("different quality levels must use separate cache keys")
	}
}

func TestStreamTargetUsesVideoIDDirectly(t *testing.T) {
	identity, target := streamTarget("Artist - Song", "video_id")
	if identity != "video:video_id" {
		t.Fatalf("streamTarget identity = %q, want %q", identity, "video:video_id")
	}
	if target != "https://www.youtube.com/watch?v=video_id" {
		t.Fatalf("streamTarget target = %q, want direct YouTube URL", target)
	}
}

func TestStreamTargetFallsBackToSearch(t *testing.T) {
	identity, target := streamTarget("Artist - Song", "")
	if identity != "Artist - Song" {
		t.Fatalf("streamTarget identity = %q, want original query", identity)
	}
	if target != "ytsearch1:Artist - Song audio" {
		t.Fatalf("streamTarget target = %q, want yt-dlp search target", target)
	}
}
