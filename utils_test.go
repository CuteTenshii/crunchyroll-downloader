package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSanitizeFilename(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"empty falls back", "", "Unknown"},
		{"plain title untouched", "Frieren Beyond Journey's End", "Frieren Beyond Journey_s End"},
		{"path separators", "a/b\\c", "a_b_c"},
		{"windows reserved chars", `a:b*c?d"e<f>g|h`, "a_b_c_d_e_f_g_h"},
		{"typographic quotes", "“Hello” ‘s ’t", "_Hello_ ‘s _t"},
		{"backtick", "a`b", "a_b"},
		{"runs collapse to one", "a///b", "a_b"},
		{"pre-existing runs collapse", "a___b", "a_b"},
		{"trailing dots trimmed", "Episode 1...", "Episode 1"},
		{"trailing spaces trimmed", "Episode 1   ", "Episode 1"},
		{"trailing mix trimmed", "Episode 1. . ", "Episode 1"},
		{"leading space kept", " Episode", " Episode"},
		{"non-latin preserved", "進撃の巨人", "進撃の巨人"},
		{"all illegal collapses", "///", "_"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeFilename(tc.in); got != tc.want {
				t.Errorf("sanitizeFilename(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestEpisodeFilename(t *testing.T) {
	t.Run("short name untouched", func(t *testing.T) {
		got := episodeFilename("Frieren", 1, 8, "Frieren the Slayer", "1080p")
		if want := "Frieren S01E08 - Frieren the Slayer [1080p].mkv"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("long title is cut at a word", func(t *testing.T) {
		series := sanitizeFilename("The Laid-Off Cheat-Granting Mage Enjoys a Second Lease on Life")
		title := sanitizeFilename("That's opium! Nobody's going to argue with you, and I'm sure you feel like you've gotten stronger! But that's not steroids... You're not actually the slightest bit stronger!")
		got := episodeFilename(series, 1, 8, title, "1080p")
		if len(got) > maxFilenameBytes {
			t.Fatalf("len = %d, want <= %d: %q", len(got), maxFilenameBytes, got)
		}
		want := series + " S01E08 - That_s opium! Nobody_s going to argue with you, and I_m sure you feel like you_ve gotten stronger! But that_s not steroids... You_re not actually the slightest bit" + truncationMark + " [1080p].mkv"
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("multi-byte title stays valid UTF-8", func(t *testing.T) {
		got := episodeFilename("Series", 1, 1, strings.Repeat("進撃の巨人", 30), "1080p")
		if len(got) > maxFilenameBytes || !utf8.ValidString(got) {
			t.Errorf("got %q (len %d), want valid UTF-8 within %d bytes", got, len(got), maxFilenameBytes)
		}
	})

	t.Run("title dropped when series leaves no room", func(t *testing.T) {
		series := strings.Repeat("Long Series Name ", 14)[:230]
		got := episodeFilename(series, 2, 13, "Some Episode Title", "1080p")
		if want := series + " S02E13 [1080p].mkv"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("series cut as a last resort", func(t *testing.T) {
		series := strings.Repeat("Word ", 80)
		got := episodeFilename(series, 1, 1, "Title", "1080p")
		if len(got) > maxFilenameBytes {
			t.Fatalf("len = %d, want <= %d", len(got), maxFilenameBytes)
		}
		if !strings.HasSuffix(got, "Word S01E01 [1080p].mkv") {
			t.Errorf("got %q, want a trimmed series followed by the episode tag", got)
		}
	})
}

func TestTruncateFilename(t *testing.T) {
	tests := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{"fits", "short", 10, "short"},
		{"cuts back to a word", "hello brave new world", 14, "hello brave"},
		{"cut landing on a space", "hello brave new world", 11, "hello brave"},
		{"no nearby space cuts mid-word", "a supercalifragilistic", 12, "a supercalif"},
		{"trailing punctuation trimmed", "one, two... three", 12, "one, two"},
		{"never splits a rune", "ab進撃", 4, "ab"},
		{"zero budget", "anything", 0, ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := truncateFilename(tc.in, tc.n); got != tc.want {
				t.Errorf("truncateFilename(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
			}
		})
	}
}
