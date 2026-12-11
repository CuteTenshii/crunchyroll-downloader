package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unki2aut/go-mpd"
)

// segmentURLs builds n placeholder urls whose index is recoverable by indexOf.
func segmentURLs(n int) []string {
	urls := make([]string, n)
	for i := range urls {
		urls[i] = fmt.Sprintf("seg-%d", i)
	}
	return urls
}

func indexOf(t *testing.T, url string) int {
	t.Helper()
	i, err := strconv.Atoi(strings.TrimPrefix(url, "seg-"))
	if err != nil {
		t.Fatalf("unparsable url %q: %v", url, err)
	}
	return i
}

// segmentBody makes each segment a distinct, variable-length payload so that a
// misordered or truncated write cannot coincidentally produce the right bytes.
func segmentBody(i int) []byte {
	return bytes.Repeat([]byte{byte('a' + i%26)}, 1+i%7)
}

func wantConcatenated(n int) []byte {
	var want []byte
	for i := 0; i < n; i++ {
		want = append(want, segmentBody(i)...)
	}
	return want
}

// runStream fails the test rather than hanging forever if streamSegments
// deadlocks, which is the failure mode these tests exist to catch.
func runStream(t *testing.T, w *lockedBuffer, urls []string, fetch func(string) ([]byte, error)) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- streamSegments(w, urls, fetch, nil) }()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("streamSegments deadlocked")
		return nil
	}
}

// lockedBuffer serialises writes only for race-detector cleanliness; the writer
// goroutine is the sole caller.
type lockedBuffer struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	onWrite  func()
	failFrom int
	writes   int
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.onWrite != nil {
		b.onWrite()
	}
	b.writes++
	if b.failFrom > 0 && b.writes >= b.failFrom {
		return 0, errors.New("disk full")
	}
	return b.buf.Write(p)
}

func (b *lockedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

func TestStreamSegmentsWritesInIndexOrder(t *testing.T) {
	const total = 200
	var w lockedBuffer

	// Jittered latencies make segments finish out of order, so a writer that
	// merely appends completions would produce scrambled output.
	fetch := func(url string) ([]byte, error) {
		i := indexOf(t, url)
		time.Sleep(time.Duration((total-i)%13) * time.Millisecond)
		return segmentBody(i), nil
	}

	if err := runStream(t, &w, segmentURLs(total), fetch); err != nil {
		t.Fatalf("streamSegments returned %v, want nil", err)
	}
	if got, want := w.Bytes(), wantConcatenated(total); !bytes.Equal(got, want) {
		t.Fatalf("output is not the segments concatenated in index order (got %d bytes, want %d)", len(got), len(want))
	}
}

// TestStreamSegmentsSurvivesSlowLeadSegment reproduces the deadlock that a
// naive semaphore introduces: if later segments can take every slot while
// segment 0 is still downloading, the writer waits on 0 forever and segment 0's
// worker waits on a slot forever.
func TestStreamSegmentsSurvivesSlowLeadSegment(t *testing.T) {
	total := maxBufferedSegments * 4
	var w lockedBuffer

	fetch := func(url string) ([]byte, error) {
		if indexOf(t, url) == 0 {
			time.Sleep(500 * time.Millisecond)
		}
		return segmentBody(indexOf(t, url)), nil
	}

	if err := runStream(t, &w, segmentURLs(total), fetch); err != nil {
		t.Fatalf("streamSegments returned %v, want nil", err)
	}
	if got, want := w.Bytes(), wantConcatenated(total); !bytes.Equal(got, want) {
		t.Fatalf("output mismatch: got %d bytes, want %d", len(got), len(want))
	}
}

// TestStreamSegmentsBoundsResidentSegments is the regression test for the OOM
// itself: the number of payloads held in memory must not scale with the number
// of segments.
func TestStreamSegmentsBoundsResidentSegments(t *testing.T) {
	total := maxBufferedSegments * 20
	var resident, peak atomic.Int64

	bump := func() {
		cur := resident.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
	}

	w := lockedBuffer{onWrite: func() { resident.Add(-1) }}

	fetch := func(url string) ([]byte, error) {
		i := indexOf(t, url)
		// Stall the lead segment so the workers have every chance to run ahead.
		if i == 0 {
			time.Sleep(300 * time.Millisecond)
		}
		bump()
		return segmentBody(i), nil
	}

	if err := runStream(t, &w, segmentURLs(total), fetch); err != nil {
		t.Fatalf("streamSegments returned %v, want nil", err)
	}
	if got := peak.Load(); got > maxBufferedSegments {
		t.Fatalf("held %d segments in memory at once, want at most %d", got, maxBufferedSegments)
	}
	if got, want := w.Bytes(), wantConcatenated(total); !bytes.Equal(got, want) {
		t.Fatalf("output mismatch: got %d bytes, want %d", len(got), len(want))
	}
}

func TestStreamSegmentsPropagatesFetchError(t *testing.T) {
	sentinel := errors.New("segment 7 is gone")
	var w lockedBuffer

	fetch := func(url string) ([]byte, error) {
		i := indexOf(t, url)
		if i == 7 {
			return nil, sentinel
		}
		return segmentBody(i), nil
	}

	err := runStream(t, &w, segmentURLs(maxBufferedSegments*4), fetch)
	if !errors.Is(err, sentinel) {
		t.Fatalf("streamSegments returned %v, want %v", err, sentinel)
	}
}

// A failing writer must abort the download rather than let the workers keep
// buffering segments that will never be drained.
func TestStreamSegmentsPropagatesWriteError(t *testing.T) {
	w := lockedBuffer{failFrom: 3}

	fetch := func(url string) ([]byte, error) {
		return segmentBody(indexOf(t, url)), nil
	}

	err := runStream(t, &w, segmentURLs(maxBufferedSegments*4), fetch)
	if err == nil {
		t.Fatal("streamSegments returned nil, want the writer's error")
	}
	if !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("streamSegments returned %v, want it to wrap \"disk full\"", err)
	}
}

func TestStreamSegmentsNoURLs(t *testing.T) {
	var w lockedBuffer
	if err := runStream(t, &w, nil, func(string) ([]byte, error) {
		t.Fatal("fetch called with no urls")
		return nil, nil
	}); err != nil {
		t.Fatalf("streamSegments returned %v, want nil", err)
	}
	if len(w.Bytes()) != 0 {
		t.Fatalf("wrote %d bytes for an empty url list", len(w.Bytes()))
	}
}

func TestStreamSegmentsReportsProgress(t *testing.T) {
	const total = 50
	var w lockedBuffer
	var mu sync.Mutex
	var seen []int64

	err := streamSegments(&w, segmentURLs(total),
		func(url string) ([]byte, error) { return segmentBody(indexOf(t, url)), nil },
		func(fetched int64) {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, fetched)
		})
	if err != nil {
		t.Fatalf("streamSegments returned %v, want nil", err)
	}
	if len(seen) != total {
		t.Fatalf("progress reported %d times, want %d", len(seen), total)
	}
	// The counter is shared, so the reported values must be exactly 1..total.
	mu.Lock()
	defer mu.Unlock()
	got := make(map[int64]bool, len(seen))
	for _, v := range seen {
		got[v] = true
	}
	for i := int64(1); i <= total; i++ {
		if !got[i] {
			t.Fatalf("progress never reported %d", i)
		}
	}
}

func TestBuildGuidByLocale(t *testing.T) {
	tests := []struct {
		name   string
		info   EpisodeInfo
		baseID string
		want   map[string]string
	}{
		{
			name: "versions are authoritative",
			info: EpisodeInfo{EpisodeMetadata: EpisodeMetadata{
				AudioLocale: "it-IT",
				Versions: []*DubVersion{
					{AudioLocale: "ja-JP", GUID: "ja-guid"},
					{AudioLocale: "it-IT", GUID: "it-guid"},
				},
			}},
			baseID: "base-id",
			want:   map[string]string{"ja-JP": "ja-guid", "it-IT": "it-guid"},
		},
		{
			name: "preferred dub absent from versions is not mapped",
			info: EpisodeInfo{EpisodeMetadata: EpisodeMetadata{
				AudioLocale: "it-IT",
				Versions: []*DubVersion{
					{AudioLocale: "ja-JP", GUID: "ja-guid"},
				},
			}},
			baseID: "base-id",
			want:   map[string]string{"ja-JP": "ja-guid"},
		},
		{
			name: "falls back to content id when no versions",
			info: EpisodeInfo{EpisodeMetadata: EpisodeMetadata{
				AudioLocale: "ja-JP",
			}},
			baseID: "base-id",
			want:   map[string]string{"ja-JP": "base-id"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := buildGuidByLocale(tc.info, tc.baseID)
			if len(got) != len(tc.want) {
				t.Fatalf("buildGuidByLocale() = %v, want %v", got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Fatalf("buildGuidByLocale()[%q] = %q, want %q", k, got[k], v)
				}
			}
		})
	}
}

func TestMergeSubtitleAndCaptions(t *testing.T) {
	// Reproduces issue #48: en-US closed captions exist only on the English
	// dub (second version), not on the first (zh-CN) version.
	episodes := []Episode{
		{
			Subtitles: map[string]*Subtitle{
				"en-US": {Language: "en-US", Format: "ass", URL: "sub-en"},
				"fr-FR": {Language: "fr-FR", Format: "ass"},
			},
			Captions: map[string]*Subtitle{
				"zh-CN": {Language: "zh-CN", Format: "vtt", URL: "cc-zh"},
				"en-US": {Language: "en-US", Format: "vtt"},
			},
		},
		{
			Subtitles: map[string]*Subtitle{
				"en-US": {Language: "en-US", Format: "ass", URL: "sub-en"},
				"fr-FR": {Language: "fr-FR", Format: "ass", URL: "sub-fr"},
			},
			Captions: map[string]*Subtitle{
				"en-US": {Language: "en-US", Format: "vtt", URL: "cc-en"},
			},
		},
	}

	subtitles, captions := mergeSubtitleAndCaptions(episodes)

	if subtitles["en-US"] == nil {
		t.Fatalf("en-US subtitle missing from merged map")
	}
	if captions["en-US"] == nil {
		t.Fatalf("en-US caption missing from merged map; should be pulled from the second version")
	}
	if captions["zh-CN"] == nil {
		t.Fatalf("zh-CN caption missing from merged map")
	}
	if subtitles["fr-FR"].URL != "sub-fr" || captions["en-US"].URL != "cc-en" {
		t.Fatalf("mergeSubtitleAndCaptions() kept an empty URL: subtitles=%v, captions=%v", subtitles, captions)
	}
}

func TestFilterAvailableLangs(t *testing.T) {
	available := map[string]*Subtitle{
		"en-US":  {},
		"es-419": {},
	}
	got := filterAvailableLangs([]string{"en-US", "hi-IN"}, available, "Subtitle", 0)
	if len(got) != 1 || got[0] != "en-US" {
		t.Fatalf("filterAvailableLangs() = %v, want [en-US]", got)
	}

	if got := filterAvailableLangs(nil, available, "Subtitle", 0); got != nil {
		t.Fatalf("filterAvailableLangs(nil) = %v, want nil", got)
	}
}

func TestExpandLangs(t *testing.T) {
	tests := []struct {
		name      string
		requested []string
		available []string
		preferred string
		want      []string
	}{
		{"explicit before ALL", []string{"fr-FR", "ALL"}, []string{"es-419", "en-US", "fr-FR"}, "en-US", []string{"fr-FR", "en-US", "es-419"}},
		{"explicit after ALL", []string{"ALL", "fr-FR"}, []string{"en-US", "fr-FR"}, "en-US", []string{"fr-FR", "en-US"}},
		{"multiple explicit and duplicate ALL", []string{"fr-FR", "ALL", "en-US", "all", "fr-FR"}, []string{"es-419", "en-US", "fr-FR"}, "en-US", []string{"fr-FR", "en-US", "es-419"}},
		{"audio ALL prefers Japanese", []string{"ALL"}, []string{"it-IT", "ja-JP", "en-US"}, "ja-JP", []string{"ja-JP", "en-US", "it-IT"}},
		{"subtitle ALL prefers English", []string{"all"}, []string{"fr-FR", "en-US", "de-DE"}, "en-US", []string{"en-US", "de-DE", "fr-FR"}},
		{"preferred unavailable", []string{"ALL"}, []string{"fr-FR", "de-DE"}, "en-US", []string{"de-DE", "fr-FR"}},
		{"explicit missing is kept for existing warning", []string{"hi-IN", "ALL"}, []string{"fr-FR"}, "en-US", []string{"hi-IN", "fr-FR"}},
		{"ALL with no available", []string{"ALL"}, nil, "en-US", nil},
		{"explicit list unchanged", []string{"hi-IN", "en-US", "en-US"}, []string{"en-US"}, "en-US", []string{"hi-IN", "en-US", "en-US"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := expandLangs(tc.requested, tc.available, tc.preferred)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("expandLangs() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAvailableSubtitleLangs(t *testing.T) {
	tracks := map[string]*Subtitle{
		"en-US":  {URL: "subtitle-en"},
		"fr-FR":  {URL: "subtitle-fr"},
		"de-DE":  {},
		"es-419": nil,
		"":       {URL: "no-locale"},
	}
	got := expandLangs([]string{"ALL"}, availableSubtitleLangs(tracks), "en-US")
	if want := []string{"en-US", "fr-FR"}; !slices.Equal(got, want) {
		t.Fatalf("available subtitle expansion = %v, want %v", got, want)
	}
}

func TestAdditionalVersionGUIDs(t *testing.T) {
	available := map[string]string{
		"ja-JP": "ja-guid",
		"en-US": "en-guid",
		"fr-FR": "fr-guid",
		"fr-CA": "fr-guid",
		"de-DE": "",
	}
	got := additionalVersionGUIDs(available, []string{"ja-guid"})
	if want := []string{"en-guid", "fr-guid"}; !slices.Equal(got, want) {
		t.Fatalf("additionalVersionGUIDs() = %v, want %v", got, want)
	}
}

func TestGetFilenameClosesHandle(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("TMP", tmpDir)
	t.Setenv("TEMP", tmpDir)
	t.Setenv("TMPDIR", tmpDir)

	height := uint64(1080)
	bw := uint64(192000)

	cases := []struct {
		name      string
		set       *mpd.AdaptationSet
		subExt    string
		wantExt   string
		wantEmpty bool
	}{
		{name: "default sub", set: nil, subExt: "", wantExt: ".ass"},
		{name: "vtt sub", set: nil, subExt: "vtt", wantExt: ".vtt"},
		{
			name: "video",
			set: &mpd.AdaptationSet{
				Representations: []mpd.Representation{{Height: &height}},
			},
			wantExt: ".mp4",
		},
		{
			name: "audio",
			set: &mpd.AdaptationSet{
				Representations: []mpd.Representation{{Bandwidth: &bw}},
			},
			wantExt: ".mp3",
		},
		{
			name:      "empty adaptation set",
			set:       &mpd.AdaptationSet{},
			wantEmpty: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := getFilename(tc.set, tc.subExt)
			if tc.wantEmpty {
				if name != "" {
					_ = os.Remove(name)
					t.Fatalf("getFilename() = %q, want empty", name)
				}
				return
			}
			if name == "" {
				t.Fatal("getFilename() returned empty path")
			}
			if !strings.HasSuffix(name, tc.wantExt) {
				_ = os.Remove(name)
				t.Fatalf("getFilename() = %q, want suffix %q", name, tc.wantExt)
			}
			if _, err := os.Stat(name); err != nil {
				t.Fatalf("temp file %q does not exist: %v", name, err)
			}
			// On Windows, removing a file whose handle was leaked by os.CreateTemp
			// fails with a sharing violation.
			if err := os.Remove(name); err != nil {
				t.Fatalf("os.Remove(%q) failed (leaked open handle?): %v", name, err)
			}
		})
	}
}

type errReader struct {
	data []byte
	pos  int
	err  error
}

func (r *errReader) Read(p []byte) (int, error) {
	if r.pos < len(r.data) {
		n := copy(p, r.data[r.pos:])
		r.pos += n
		return n, nil
	}
	return 0, r.err
}

func TestReadResponseBody(t *testing.T) {
	payload := bytes.Repeat([]byte("abcdefgh"), 16*1024) // 128 KiB

	t.Run("exact content length avoids over-allocation", func(t *testing.T) {
		got, err := readResponseBody(bytes.NewReader(payload), int64(len(payload)))
		if err != nil {
			t.Fatalf("readResponseBody() error = %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("body mismatch: got %d bytes, want %d", len(got), len(payload))
		}
		if cap(got) != len(payload) {
			t.Fatalf("cap(got) = %d, want exact %d (no 2x doubling)", cap(got), len(payload))
		}
	})

	t.Run("unknown content length", func(t *testing.T) {
		got, err := readResponseBody(bytes.NewReader(payload), -1)
		if err != nil {
			t.Fatalf("readResponseBody(-1) error = %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("body mismatch: got %d bytes, want %d", len(got), len(payload))
		}
	})

	t.Run("body larger than hint", func(t *testing.T) {
		got, err := readResponseBody(bytes.NewReader(payload), 1024)
		if err != nil {
			t.Fatalf("readResponseBody(small hint) error = %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("body mismatch: got %d bytes, want %d", len(got), len(payload))
		}
	})

	t.Run("body shorter than hint with EOF", func(t *testing.T) {
		short := []byte("hello world")
		got, err := readResponseBody(bytes.NewReader(short), 4096)
		if err != nil {
			t.Fatalf("readResponseBody(short) error = %v", err)
		}
		if !bytes.Equal(got, short) {
			t.Fatalf("got %q, want %q", got, short)
		}
	})

	t.Run("propagates reader error on truncation", func(t *testing.T) {
		r := &errReader{data: []byte("partial"), err: io.ErrUnexpectedEOF}
		_, err := readResponseBody(r, 1024)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
		}
	})

	t.Run("caps bogus huge content length", func(t *testing.T) {
		small := []byte("tiny")
		got, err := readResponseBody(bytes.NewReader(small), 1<<40)
		if err != nil {
			t.Fatalf("readResponseBody(huge hint) error = %v", err)
		}
		if !bytes.Equal(got, small) {
			t.Fatalf("got %q, want %q", got, small)
		}
		if cap(got) > maxBodyPrealloc {
			t.Fatalf("cap(got) = %d, exceeded maxBodyPrealloc %d", cap(got), maxBodyPrealloc)
		}
	})
}

func TestDownloadPartPreallocAndRetry(t *testing.T) {
	oldDelay := partRetryDelay
	partRetryDelay = time.Millisecond
	t.Cleanup(func() { partRetryDelay = oldDelay })

	want := bytes.Repeat([]byte{0x5A}, 256*1024)
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Length", strconv.Itoa(len(want)))
			_, _ = w.Write(want)
		case "/flaky":
			if attempts.Add(1) < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(want)))
			_, _ = w.Write(want)
		case "/chunked":
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write(want[:1024])
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = w.Write(want[1024:])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	got, err := downloadPart(srv.URL + "/ok")
	if err != nil {
		t.Fatalf("downloadPart(/ok) error = %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("downloadPart(/ok) body mismatch: got %d bytes, want %d", len(got), len(want))
	}
	if cap(got) != len(want) {
		t.Fatalf("downloadPart(/ok) cap = %d, want exact %d", cap(got), len(want))
	}

	got, err = downloadPart(srv.URL + "/flaky")
	if err != nil {
		t.Fatalf("downloadPart(/flaky) error = %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("downloadPart(/flaky) body mismatch")
	}
	if n := attempts.Load(); n != 3 {
		t.Fatalf("flaky attempts = %d, want 3", n)
	}

	got, err = downloadPart(srv.URL + "/chunked")
	if err != nil {
		t.Fatalf("downloadPart(/chunked) error = %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("downloadPart(/chunked) body mismatch")
	}
}

func TestDownloadSubsStreamsToFile(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("TMP", tmpDir)
	t.Setenv("TEMP", tmpDir)
	t.Setenv("TMPDIR", tmpDir)

	const subContent = "WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHello\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, subContent)
	}))
	defer srv.Close()

	path, err := downloadSubs(srv.URL, "vtt")
	if err != nil {
		t.Fatalf("downloadSubs() error = %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", path, err)
	}
	if string(got) != subContent {
		t.Fatalf("subtitle content = %q, want %q", got, subContent)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("os.Remove(%q) failed: %v", path, err)
	}
}

func TestDownloadPartsCleansUpTempFilesOnError(t *testing.T) {
	oldDelay := partRetryDelay
	partRetryDelay = time.Millisecond
	t.Cleanup(func() { partRetryDelay = oldDelay })

	tmpDir := t.TempDir()
	t.Setenv("TMP", tmpDir)
	t.Setenv("TEMP", tmpDir)
	t.Setenv("TMPDIR", tmpDir)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/init.mp4":
			// Deliberately invalid MP4 so decryptMP4 fails after download finishes.
			_, _ = w.Write([]byte("not-a-valid-mp4-init"))
		case "/seg-00001.m4s":
			_, _ = w.Write([]byte("segment-1-bytes"))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	baseURL := srv.URL + "/"
	repID := "v1"
	height := uint64(1080)
	initTpl := "init.mp4"
	mediaOK := "seg-$Number$.m4s"
	mediaFail := "missing-$Number$.m4s"
	rZero := int64(0)

	makeSet := func(mediaTpl string) *mpd.AdaptationSet {
		return &mpd.AdaptationSet{
			Representations: []mpd.Representation{{Height: &height}},
			SegmentTemplate: &mpd.SegmentTemplate{
				Initialization: &initTpl,
				Media:          &mediaTpl,
				SegmentTimeline: &mpd.SegmentTimeline{
					S: []*mpd.SegmentTimelineS{{R: &rZero}},
				},
			},
		}
	}

	if _, err := downloadParts("test-decrypt-fail", &baseURL, &repID, makeSet(mediaOK), nil); err == nil {
		t.Fatal("downloadParts(invalid mp4) returned nil, want decryptMP4 error")
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("leftover temp files after decryptMP4 failure: %v", entries)
	}

	if _, err := downloadParts("test-fetch-fail", &baseURL, &repID, makeSet(mediaFail), nil); err == nil {
		t.Fatal("downloadParts(fetch fail) returned nil, want fetch error")
	}
	entries, err = os.ReadDir(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("leftover temp files after segment fetch failure: %v", entries)
	}
}
