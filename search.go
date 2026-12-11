package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// SearchHit is one series returned by -search, in the shape the GUI consumes.
// Dub and subtitle availability are not part of the search payload for series
// entries, so they are pointers: absent means unknown, which is different from
// false and must not be rendered as "no dubs".
type SearchHit struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	SlugTitle string `json:"slug_title"`
	URL       string `json:"url"`
	Poster    string `json:"poster,omitempty"`
	IsDubbed  *bool  `json:"is_dubbed,omitempty"`
	IsSubbed  *bool  `json:"is_subbed,omitempty"`
}

// searchResponse is the discover/search envelope. Crunchyroll groups results by
// the requested type, and top_results usually repeats the first series entry, so
// callers must dedupe on the content ID.
type searchResponse struct {
	Data []struct {
		Type  string            `json:"type"`
		Items []json.RawMessage `json:"items"`
	} `json:"data"`
}

// seriesHit is the subset of a search item that describes a series.
type seriesHit struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Title     string `json:"title"`
	SlugTitle string `json:"slug_title"`
	IsDubbed  *bool  `json:"is_dubbed"`
	IsSubbed  *bool  `json:"is_subbed"`
	Images    struct {
		PosterTall [][]struct {
			Source string `json:"source"`
		} `json:"poster_tall"`
	} `json:"images"`
}

// searchSeries queries the discover endpoint and returns series matches in
// ranking order. The access token in the package-level token variable is
// required: the endpoint answers 401 without it.
func searchSeries(query string, limit int) ([]SearchHit, error) {
	if limit <= 0 {
		limit = 20
	}

	endpoint := fmt.Sprintf(
		"https://www.crunchyroll.com/content/v2/discover/search?q=%s&n=%d&type=series,top_results&ratings=true&preferred_audio_language=en-US&locale=en-US",
		url.QueryEscape(query), limit,
	)

	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64; rv:147.0) Gecko/20100101 Firefox/147.0")

	resp, err := DoRequest(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("search failed: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed searchResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("parse search response: %w", err)
	}

	seen := map[string]bool{}
	hits := make([]SearchHit, 0, limit)
	for _, group := range parsed.Data {
		for _, raw := range group.Items {
			var item seriesHit
			if err := json.Unmarshal(raw, &item); err != nil {
				continue
			}
			// Episodes, music and movie listings share the envelope but are not
			// series links.
			if item.Type != "series" || item.ID == "" || seen[item.ID] {
				continue
			}
			seen[item.ID] = true

			hit := SearchHit{
				ID:        item.ID,
				Title:     item.Title,
				SlugTitle: item.SlugTitle,
				URL:       seriesURL(item.ID, item.SlugTitle),
				IsDubbed:  item.IsDubbed,
				IsSubbed:  item.IsSubbed,
			}
			if len(item.Images.PosterTall) > 0 && len(item.Images.PosterTall[0]) > 0 {
				hit.Poster = item.Images.PosterTall[0][0].Source
			}
			hits = append(hits, hit)
		}
	}

	return hits, nil
}

// seriesURL builds the canonical series URL. The slug is cosmetic to
// Crunchyroll — the ID is what resolves — but keeping the real slug makes the
// link look right when copied out.
func seriesURL(id, slug string) string {
	if slug == "" {
		return "https://www.crunchyroll.com/series/" + id
	}
	return fmt.Sprintf("https://www.crunchyroll.com/series/%s/%s", id, slug)
}

// watchURL builds the canonical episode URL the same way.
func watchURL(id, slug string) string {
	if slug == "" {
		return "https://www.crunchyroll.com/watch/" + id
	}
	return fmt.Sprintf("https://www.crunchyroll.com/watch/%s/%s", id, slug)
}

// runSearch executes -search and prints the hits as one JSON object per line in
// JSON mode, or a readable table otherwise.
func runSearch(query string, limit int) bool {
	hits, err := searchSeries(query, limit)
	if err != nil {
		emitCheck(checkResult{Check: "search", OK: false, Error: err.Error()})
		return false
	}

	if jsonProgress {
		for _, hit := range hits {
			fields := map[string]any{
				"id":     hit.ID,
				"title":  hit.Title,
				"slug":   hit.SlugTitle,
				"url":    hit.URL,
				"poster": hit.Poster,
			}
			if hit.IsDubbed != nil {
				fields["is_dubbed"] = *hit.IsDubbed
			}
			if hit.IsSubbed != nil {
				fields["is_subbed"] = *hit.IsSubbed
			}
			emit("search_result", fields)
		}
		if len(hits) == 0 {
			emit("search_result", map[string]any{})
		}
		return true
	}

	if len(hits) == 0 {
		fmt.Printf("No series matched %q\n", query)
		return true
	}
	fmt.Printf("%d result(s) for %q\n\n", len(hits), query)
	for i, hit := range hits {
		fmt.Printf("%2d. %s\n", i+1, hit.Title)
		fmt.Printf("    id  : %s\n", hit.ID)
		fmt.Printf("    url : %s\n", hit.URL)
	}
	return true
}
