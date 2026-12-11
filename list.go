package main

import (
	"fmt"
	"strings"
)

// SeasonEntry is one season of a series, as emitted by -list series/<id>.
type SeasonEntry struct {
	ID           string `json:"id"`
	SeasonNumber int    `json:"season_number"`
	URL          string `json:"url"`
}

// EpisodeEntry is one episode, as emitted by -list season/<id>. AudioGUID lets
// a caller map a chosen dub locale to the playback GUID that has to be
// downloaded, and Subs lists the translation locales the episode actually
// offers.
type EpisodeEntry struct {
	ID        string            `json:"id"`
	Season    int               `json:"season"`
	Episode   int               `json:"episode"`
	Title     string            `json:"title"`
	Slug      string            `json:"slug"`
	URL       string            `json:"url"`
	SeriesID  string            `json:"series_id"`
	Audio     []string          `json:"audio"`
	AudioGUID map[string]string `json:"audio_guid"`
	Subs      []string          `json:"subs"`
	Captions  bool              `json:"captions"`
}

// listTarget splits a -list argument into its kind and ID. Two forms are
// accepted so a caller can go from a search hit to a season list without
// rewriting the ID: "series/<id>" and "season/<id>".
func listTarget(spec string) (kind, id string, err error) {
	kind, id, ok := strings.Cut(spec, "/")
	if !ok {
		// A bare ID is assumed to be a series, which is the common case.
		return "series", spec, nil
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	id = strings.TrimSpace(id)
	switch kind {
	case "series", "season":
	default:
		return "", "", fmt.Errorf("unknown list target %q: use series/<id> or season/<id>", spec)
	}
	if id == "" {
		return "", "", fmt.Errorf("missing ID in %q", spec)
	}
	return kind, id, nil
}

// listSeasons prints every season of a series.
func listSeasons(seriesID string) bool {
	seasons := getSeasons(seriesID, "ja-JP", "en-US")
	if len(seasons) == 0 {
		emitCheck(checkResult{Check: "list", OK: false, Error: "no seasons returned for " + seriesID})
		return false
	}

	for _, season := range seasons {
		entry := SeasonEntry{
			ID:           season.ID,
			SeasonNumber: season.SeasonNumber,
			URL:          seriesURL(seriesID, ""),
		}
		if jsonProgress {
			emit("season", map[string]any{
				"series_id":     seriesID,
				"id":            entry.ID,
				"season_number": entry.SeasonNumber,
				"url":           entry.URL,
			})
			continue
		}
		fmt.Printf("season %d  id=%s\n", entry.SeasonNumber, entry.ID)
	}
	return true
}

// listEpisodes prints every episode of a season, including the per-episode dub
// and subtitle availability the GUI needs to populate its pickers.
func listEpisodes(seasonID string) bool {
	episodes := getSeasonEpisodes(seasonID, "ja-JP", "en-US")
	if len(episodes) == 0 {
		emitCheck(checkResult{Check: "list", OK: false, Error: "no episodes returned for " + seasonID})
		return false
	}

	for _, episode := range episodes {
		audio := make([]string, 0, len(episode.Versions))
		audioGUID := make(map[string]string, len(episode.Versions))
		for _, version := range episode.Versions {
			if version == nil || version.AudioLocale == "" {
				continue
			}
			audio = append(audio, version.AudioLocale)
			audioGUID[version.AudioLocale] = version.GUID
		}

		entry := EpisodeEntry{
			ID:        episode.ID,
			Season:    episode.SeasonNumber,
			Episode:   episode.EpisodeNumber,
			Title:     episode.Title,
			Slug:      episode.SlugTitle,
			URL:       watchURL(episode.ID, episode.SlugTitle),
			SeriesID:  episode.SeriesID,
			Audio:     audio,
			AudioGUID: audioGUID,
			Subs:      episode.SubtitleLocales,
			Captions:  false,
		}

		if jsonProgress {
			emit("episode", map[string]any{
				"id":         entry.ID,
				"season":     entry.Season,
				"episode":    entry.Episode,
				"title":      entry.Title,
				"slug":       entry.Slug,
				"url":        entry.URL,
				"series_id":  entry.SeriesID,
				"audio":      entry.Audio,
				"audio_guid": entry.AudioGUID,
				"subs":       entry.Subs,
			})
			continue
		}
		fmt.Printf("S%02dE%02d  %s\n", entry.Season, entry.Episode, entry.Title)
		fmt.Printf("        id  : %s\n", entry.ID)
		fmt.Printf("        url : %s\n", entry.URL)
		fmt.Printf("        dub : %s\n", strings.Join(entry.Audio, ", "))
		fmt.Printf("        sub : %s\n", strings.Join(entry.Subs, ", "))
	}
	return true
}

// runList handles -list for either target kind.
func runList(spec string) bool {
	kind, id, err := listTarget(spec)
	if err != nil {
		emitCheck(checkResult{Check: "list", OK: false, Error: err.Error()})
		return false
	}
	if kind == "season" {
		return listEpisodes(id)
	}
	return listSeasons(id)
}
