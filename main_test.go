package main

import "testing"

func TestPreferredRequestLocale(t *testing.T) {
	tests := []struct {
		langs    []string
		fallback string
		want     string
	}{
		{[]string{"fr-FR", "ALL"}, "en-US", "fr-FR"},
		{[]string{"ALL", "fr-FR"}, "en-US", "fr-FR"},
		{[]string{"all"}, "ja-JP", "ja-JP"},
		{nil, "en-US", "en-US"},
	}
	for _, tc := range tests {
		if got := preferredRequestLocale(tc.langs, tc.fallback); got != tc.want {
			t.Errorf("preferredRequestLocale(%v, %q) = %q, want %q", tc.langs, tc.fallback, got, tc.want)
		}
	}
}

func TestParseUrl(t *testing.T) {
	tests := []struct {
		name            string
		url             string
		wantContentType string
		wantContentId   string
	}{
		{
			name:            "series without locale",
			url:             "https://www.crunchyroll.com/series/G0XHWM0D3/some-slug",
			wantContentType: "series",
			wantContentId:   "G0XHWM0D3",
		},
		{
			name:            "series with locale prefix",
			url:             "https://www.crunchyroll.com/fr/series/G0XHWM0D3/trapped-in-a-dating-sim-the-world-of-otome-games-is-tough-for-mobs",
			wantContentType: "series",
			wantContentId:   "G0XHWM0D3",
		},
		{
			name:            "watch with locale prefix",
			url:             "https://www.crunchyroll.com/fr/watch/G0XHWM0D3/episode-slug",
			wantContentType: "watch",
			wantContentId:   "G0XHWM0D3",
		},
		{
			name:            "trailing slash",
			url:             "https://www.crunchyroll.com/series/G0XHWM0D3/",
			wantContentType: "series",
			wantContentId:   "G0XHWM0D3",
		},
		{
			name:            "no content type",
			url:             "https://www.crunchyroll.com/",
			wantContentType: "",
			wantContentId:   "",
		},
		{
			name:            "content type at end without id",
			url:             "https://www.crunchyroll.com/series",
			wantContentType: "",
			wantContentId:   "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			contentType, contentId := parseUrl(tc.url)
			if contentType != tc.wantContentType || contentId != tc.wantContentId {
				t.Errorf("parseUrl(%q) = (%q, %q), want (%q, %q)",
					tc.url, contentType, contentId, tc.wantContentType, tc.wantContentId)
			}
		})
	}
}

func episodeNumbers(episodes []SeasonEpisode) []int {
	out := []int{}
	for _, e := range episodes {
		out = append(out, e.EpisodeNumber)
	}
	return out
}

func makeEpisodes(numbers ...int) []SeasonEpisode {
	var out []SeasonEpisode
	for _, n := range numbers {
		out = append(out, SeasonEpisode{EpisodeNumber: n})
	}
	return out
}

func TestEpisodesFrom(t *testing.T) {
	check := func(name string, got []SeasonEpisode, want ...int) {
		t.Helper()
		g := episodeNumbers(got)
		if len(g) != len(want) {
			t.Fatalf("%s: got %v, want %v", name, g, want)
		}
		for i := range g {
			if g[i] != want[i] {
				t.Fatalf("%s: got %v, want %v", name, g, want)
			}
		}
	}

	// Disabled: everything is kept.
	started := false
	check("disabled", episodesFrom(makeEpisodes(1, 2, 3), 0, &started), 1, 2, 3)

	// Continuous numbering across seasons: earlier seasons are skipped whole.
	started = false
	check("continuous s1", episodesFrom(makeEpisodes(1, 2, 3), 5, &started))
	check("continuous s2", episodesFrom(makeEpisodes(4, 5, 6), 5, &started), 5, 6)
	check("continuous s3", episodesFrom(makeEpisodes(7, 8), 5, &started), 7, 8)

	// Per-season numbering: later seasons are kept whole once started.
	started = false
	check("per-season s1", episodesFrom(makeEpisodes(1, 2, 3), 2, &started), 2, 3)
	check("per-season s2", episodesFrom(makeEpisodes(1, 2, 3), 2, &started), 1, 2, 3)

	// The exact number is missing: start at the next one.
	started = false
	check("gap", episodesFrom(makeEpisodes(1, 2, 6, 7), 4, &started), 6, 7)

	// Nothing reaches the number.
	started = false
	check("none", episodesFrom(makeEpisodes(1, 2), 9, &started))
	if started {
		t.Fatal("none: started should stay false")
	}
}
