package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	runtimedebug "runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/iyear/gowidevine"
	"github.com/unki2aut/go-mpd"
)

const (
	maxWorkers = 8
	// maxBufferedSegments bounds how many segments may be resident in memory at
	// once, counting both in-flight downloads and payloads still waiting to be
	// written. Without it the workers race arbitrarily far ahead of the sequential
	// writer whenever an early segment is slow, which is what exhausted memory on
	// movie-length titles.
	maxBufferedSegments = maxWorkers + 4
	// maxConcurrentTracks caps how many media tracks (video + audio dubs) download
	// and decrypt simultaneously so multi-dub (--audio-lang ALL) episodes do not
	// multiply worker pools, segment buffers, and parsed manifests by every dub.
	maxConcurrentTracks = 3
	// ioBufferSize sizes the bufio.Writer wrappers around temporary .enc and
	// decrypted output files.
	ioBufferSize = 256 * 1024
	// maxBodyPrealloc caps pre-allocation from untrusted Content-Length headers.
	maxBodyPrealloc = 32 << 20
)

// partRetryDelay is the base sleep multiplier between downloadPart retries.
var partRetryDelay = 2 * time.Second

// readResponseBody reads r to EOF like io.ReadAll, but pre-sizes the buffer
// from contentLength when known so segment downloads avoid repeated 2x slice
// doubling allocations and oversized backing arrays.
func readResponseBody(r io.Reader, contentLength int64) ([]byte, error) {
	if contentLength <= 0 {
		return io.ReadAll(r)
	}
	hint := contentLength
	if hint > maxBodyPrealloc {
		hint = maxBodyPrealloc
	}
	buf := make([]byte, 0, hint)
	for {
		if len(buf) == cap(buf) {
			// Probe for EOF before growing buf so an exact Content-Length
			// response remains a single exact-sized allocation.
			var probe [1]byte
			n, err := r.Read(probe[:])
			if n > 0 {
				buf = append(buf, probe[:n]...)
			}
			if err != nil {
				if err == io.EOF {
					err = nil
				}
				return buf, err
			}
			continue
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return buf, err
		}
	}
}

func buildUrl(base, representationId, file string, partNum *int64) string {
	if partNum != nil {
		file = strings.ReplaceAll(file, "$Number$", fmt.Sprintf("%05d", *partNum))
		file = strings.ReplaceAll(file, "$Number%05d$", fmt.Sprintf("%05d", *partNum))
	}
	return base + strings.ReplaceAll(file, "$RepresentationID$", representationId)
}

func downloadPart(url string) ([]byte, error) {
	maxRetries := 5
	for attempt := 0; attempt < maxRetries; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * partRetryDelay)
		}

		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Origin", "https://static.crunchyroll.com")
		req.Header.Set("Referer", "https://static.crunchyroll.com/")
		req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64; rv:147.0) Gecko/20100101 Firefox/147.0")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			if attempt < maxRetries-1 {
				continue
			}
			return nil, fmt.Errorf("failed after %d retries: %w", maxRetries, err)
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			if attempt < maxRetries-1 {
				continue
			}
			return nil, fmt.Errorf("failed after %d retries, status: %d", maxRetries, resp.StatusCode)
		}

		body, err := readResponseBody(resp.Body, resp.ContentLength)
		resp.Body.Close()
		if err != nil {
			if attempt < maxRetries-1 {
				continue
			}
			return nil, fmt.Errorf("failed reading body after %d retries: %w", maxRetries, err)
		}
		return body, nil
	}
	return nil, fmt.Errorf("failed after %d retries", maxRetries)
}

// createTempFilename creates a unique temporary file matching pattern, closes
// its handle immediately so handles are not leaked (which blocks deletion on
// Windows), and returns the file path.
func createTempFilename(pattern string) string {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return ""
	}
	name := f.Name()
	_ = f.Close()
	return name
}

func getFilename(set *mpd.AdaptationSet, subExt string) string {
	if set == nil {
		if subExt == "" {
			subExt = "ass"
		}
		return createTempFilename("crdl-subs-*." + subExt)
	}
	for _, representation := range set.Representations {
		if representation.Height != nil {
			return createTempFilename("crdl-video-*.mp4")
		} else if representation.Bandwidth != nil {
			return createTempFilename("crdl-audio-*.mp3")
		}
	}
	return ""
}

// streamSegments fetches every url concurrently but writes the payloads to w
// strictly in index order, releasing each one as soon as it has been written.
// Peak memory is therefore bounded by maxBufferedSegments rather than growing
// with the length of the media.
//
// onProgress, if non-nil, is called with the running count of fetched segments.
func streamSegments(w io.Writer, urls []string, fetch func(string) ([]byte, error), onProgress func(fetched int64)) error {
	total := len(urls)
	if total == 0 {
		return nil
	}

	var (
		mu      sync.Mutex
		cond    = sync.NewCond(&mu)
		payload = make([][]byte, total)
		ready   = make([]bool, total)
		failure error
	)

	abort := make(chan struct{})
	var abortOnce sync.Once
	fail := func(err error) {
		mu.Lock()
		if failure == nil {
			failure = err
		}
		mu.Unlock()
		cond.Broadcast()
		abortOnce.Do(func() { close(abort) })
	}

	// A worker claims a slot before claiming an index, so the indices held at
	// any moment are always the lowest outstanding ones. That ordering is what
	// guarantees the writer's next index is always held by a live worker and
	// can never be starved by later segments hogging every slot.
	slots := make(chan struct{}, maxBufferedSegments)
	var next atomic.Int64
	var fetched atomic.Int64

	workers := min(maxWorkers, total)
	var wg sync.WaitGroup
	for n := 0; n < workers; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-abort:
					return
				default:
				}
				select {
				case slots <- struct{}{}:
				case <-abort:
					return
				}

				i := int(next.Add(1) - 1)
				if i >= total {
					<-slots
					return
				}

				data, err := fetch(urls[i])
				if err != nil {
					fail(err)
					return
				}

				mu.Lock()
				if failure != nil {
					mu.Unlock()
					return
				}
				payload[i] = data
				ready[i] = true
				mu.Unlock()
				cond.Broadcast()

				if onProgress != nil {
					onProgress(fetched.Add(1))
				}
			}
		}()
	}

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for i := 0; i < total; i++ {
			mu.Lock()
			for !ready[i] && failure == nil {
				cond.Wait()
			}
			if failure != nil {
				clear(payload)
				mu.Unlock()
				return
			}
			data := payload[i]
			payload[i] = nil
			mu.Unlock()

			_, err := w.Write(data)
			data = nil
			<-slots
			if err != nil {
				fail(fmt.Errorf("writing segment %d: %w", i, err))
				return
			}
		}
	}()

	wg.Wait()
	<-writerDone

	mu.Lock()
	defer mu.Unlock()
	return failure
}

func downloadParts(title string, baseUrl, representationId *string, set *mpd.AdaptationSet, keys []*widevine.Key) (string, error) {
	initUrl := buildUrl(*baseUrl, *representationId, *set.SegmentTemplate.Initialization, nil)
	initData, err := downloadPart(initUrl)
	if err != nil {
		return "", err
	}

	timeline := expandTimeline(set.SegmentTemplate.SegmentTimeline.S, 1)
	total := len(timeline)
	urls := make([]string, total)
	for i, item := range timeline {
		urls[i] = buildUrl(*baseUrl, *representationId, *set.SegmentTemplate.Media, &item)
	}
	timeline = nil

	filename := getFilename(set, "")
	if filename == "" {
		return "", errors.New("failed to create temporary media file")
	}
	keepOutput := false
	defer func() {
		if !keepOutput {
			_ = os.Remove(filename)
		}
	}()

	encPath := filename + ".enc"
	encFile, err := os.Create(encPath)
	if err != nil {
		return "", err
	}
	encCleaned := false
	cleanupEnc := func() {
		if encCleaned {
			return
		}
		encCleaned = true
		_ = encFile.Close()
		_ = os.Remove(encPath)
	}
	defer cleanupEnc()

	encBuf := bufio.NewWriterSize(encFile, ioBufferSize)
	if _, err = encBuf.Write(initData); err != nil {
		return "", fmt.Errorf("writing init segment: %w", err)
	}

	bar := newProgressBar(title, int64(total), "segments")
	var totalBytes atomic.Int64
	fetch := func(url string) ([]byte, error) {
		data, err := downloadPart(url)
		if err == nil {
			totalBytes.Add(int64(len(data)))
		}
		return data, err
	}
	err = streamSegments(encBuf, urls, fetch, func(fetched int64) {
		bar.update(fetched, totalBytes.Load())
	})
	bar.finish()
	urls = nil
	if err != nil {
		return "", err
	}
	if err = encBuf.Flush(); err != nil {
		return "", fmt.Errorf("flushing %s: %w", encPath, err)
	}
	encBuf = nil

	if _, err = encFile.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("rewinding %s: %w", encPath, err)
	}

	file, err := os.Create(filename)
	if err != nil {
		return "", err
	}
	fileClosed := false
	defer func() {
		if !fileClosed {
			_ = file.Close()
		}
	}()

	outBuf := bufio.NewWriterSize(file, ioBufferSize)
	decryptErr := decryptMP4(initData, encFile, keys, outBuf)
	initData = nil
	cleanupEnc()
	if decryptErr != nil {
		return "", fmt.Errorf("decryptMP4: %w", decryptErr)
	}
	if err = outBuf.Flush(); err != nil {
		return "", fmt.Errorf("flushing %s: %w", filename, err)
	}
	outBuf = nil
	fileClosed = true
	if err = file.Close(); err != nil {
		return "", fmt.Errorf("closing %s: %w", filename, err)
	}

	keepOutput = true
	return filename, nil
}

// downloadAudioTrack downloads a version's audio representation into a temporary
// file. sets is non-nil only for on-demand manifests.
func downloadAudioTrack(manifest *mpd.MPD, sets []onDemandAdaptationSet, locale, quality string, keys []*widevine.Key) (string, error) {
	title := "Downloading " + trackTitle(locale) + " audio"
	if sets != nil || (manifest != nil && isOnDemand(manifest)) {
		return downloadOnDemandAdaptation(title, sets, false, quality, keys)
	}
	audioSet := manifest.Period[0].AdaptationSets[1]
	audioBaseUrl, audioRepresentationId := getBaseUrl(audioSet, false, quality)
	if audioBaseUrl == nil {
		return "", fmt.Errorf("failed to get the audio base URL for %s, maybe the audio quality you entered is wrong?", locale)
	}
	return downloadParts(title, audioBaseUrl, audioRepresentationId, audioSet, keys)
}

// downloadVideoTrack downloads the video representation into a temporary file.
// The video track is identical across dubs, so it is downloaded only once.
func downloadVideoTrack(manifest *mpd.MPD, sets []onDemandAdaptationSet, quality string, keys []*widevine.Key) (string, error) {
	if sets != nil || (manifest != nil && isOnDemand(manifest)) {
		return downloadOnDemandAdaptation("Downloading video", sets, true, quality, keys)
	}
	videoSet := manifest.Period[0].AdaptationSets[0]
	baseUrl, representationId := getBaseUrl(videoSet, true, quality)
	if baseUrl == nil {
		return "", fmt.Errorf("failed to get the video base URL, maybe the video quality you entered is wrong?")
	}
	return downloadParts("Downloading video", baseUrl, representationId, videoSet, keys)
}

func downloadSubs(url, format string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Origin", "https://static.crunchyroll.com")
	req.Header.Set("Referer", "https://static.crunchyroll.com/")
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64; rv:147.0) Gecko/20100101 Firefox/147.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	filename := getFilename(nil, format)
	if filename == "" {
		return "", errors.New("failed to create temporary subtitle file")
	}
	file, err := os.Create(filename)
	if err != nil {
		_ = os.Remove(filename)
		return "", err
	}
	if _, err = io.Copy(file, resp.Body); err != nil {
		_ = file.Close()
		_ = os.Remove(filename)
		return "", err
	}
	if err = file.Close(); err != nil {
		_ = os.Remove(filename)
		return "", err
	}

	return filename, nil
}

// buildGuidByLocale maps each available audio locale to its playback GUID. The
// episode's "versions" list is authoritative; the episode's own content ID is
// only a fallback for single-audio content where the API lists no versions.
// Crunchyroll sets "audio_locale" to the preferred language (which may be a dub)
// while the episode ID still points at the original, so mapping audio_locale to
// the content ID directly would resolve the dub to the wrong (original) stream.
func buildGuidByLocale(info EpisodeInfo, baseContentId string) map[string]string {
	guidByLocale := map[string]string{}
	for _, v := range info.EpisodeMetadata.Versions {
		guidByLocale[v.AudioLocale] = v.GUID
	}
	if len(guidByLocale) == 0 && info.EpisodeMetadata.AudioLocale != "" {
		guidByLocale[info.EpisodeMetadata.AudioLocale] = baseContentId
	}
	return guidByLocale
}

// mergeSubtitleAndCaptions combines the subtitles and captions offered by every
// audio version of an episode. Subtitles (translation scripts) are usually
// identical across versions, but captions (closed captions) transcribe a
// specific dub and only appear on that version's playback. Taking the first
// downloadable entry per locale preserves the union without duplication.
func mergeSubtitleAndCaptions(episodes []Episode) (subtitles, captions map[string]*Subtitle) {
	subtitles = map[string]*Subtitle{}
	captions = map[string]*Subtitle{}
	for _, ep := range episodes {
		for locale, sub := range ep.Subtitles {
			if sub != nil && (subtitles[locale] == nil || subtitles[locale].URL == "") {
				subtitles[locale] = sub
			}
		}
		for locale, cc := range ep.Captions {
			if cc != nil && (captions[locale] == nil || captions[locale].URL == "") {
				captions[locale] = cc
			}
		}
	}
	return subtitles, captions
}

// filterAvailableLangs drops subtitle/caption locales that the episode does not
// offer, warning about each one instead of aborting the whole download. Subtitles
// are optional, so a missing locale (e.g. the default "en-US" on a movie) should
// not prevent the video and audio from being saved.
func filterAvailableLangs(langs []string, available map[string]*Subtitle, kind string, episode int) []string {
	var filtered []string
	for _, locale := range langs {
		if available[locale] == nil {
			fmt.Printf("! %s locale %s is not available for episode %v, skipping it.\n", kind, locale, episode)
			continue
		}
		filtered = append(filtered, locale)
	}
	return filtered
}

func requestsAll(langs []string) bool {
	for _, locale := range langs {
		if strings.EqualFold(locale, "all") {
			return true
		}
	}
	return false
}

// expandLangs keeps explicitly requested locales first, then adds available
// locales in stable order. With ALL alone, the usual default locale leads when
// offered. Lists without ALL are returned unchanged, including duplicates and
// missing locales, so their existing handling remains intact.
func expandLangs(requested, available []string, preferred string) []string {
	if !requestsAll(requested) {
		return requested
	}

	selected := make([]string, 0, len(requested)+len(available))
	seen := make(map[string]bool, len(requested)+len(available))
	for _, locale := range requested {
		if strings.EqualFold(locale, "all") || seen[locale] {
			continue
		}
		selected = append(selected, locale)
		seen[locale] = true
	}
	if len(selected) == 0 {
		for _, locale := range available {
			if locale == preferred {
				selected = append(selected, locale)
				seen[locale] = true
				break
			}
		}
	}
	sort.Strings(available)
	for _, locale := range available {
		if !seen[locale] {
			selected = append(selected, locale)
			seen[locale] = true
		}
	}
	return selected
}

// additionalVersionGUIDs finds unselected dubs whose playback may offer other
// subtitles or captions. Sorting by locale keeps the first merged track for a
// repeated language stable across runs.
func additionalVersionGUIDs(guidByLocale map[string]string, selected []string) []string {
	seen := make(map[string]bool, len(selected))
	for _, guid := range selected {
		seen[guid] = true
	}
	locales := make([]string, 0, len(guidByLocale))
	for locale := range guidByLocale {
		if locale != "" {
			locales = append(locales, locale)
		}
	}
	sort.Strings(locales)
	var guids []string
	for _, locale := range locales {
		guid := guidByLocale[locale]
		if guid != "" && !seen[guid] {
			guids = append(guids, guid)
			seen[guid] = true
		}
	}
	return guids
}

// availableSubtitleLangs excludes entries with no downloadable file from ALL.
// Explicit requests still use filterAvailableLangs and retain their old rules.
func availableSubtitleLangs(tracks map[string]*Subtitle) []string {
	available := make([]string, 0, len(tracks))
	for locale, track := range tracks {
		if locale != "" && track != nil && track.URL != "" {
			available = append(available, locale)
		}
	}
	return available
}

func downloadEpisode(baseContentId string, info EpisodeInfo, audioLangs, subsLangs, ccLangs []string, videoQuality, audioQuality *string, baseDirectory string) (err error) {
	cleanSeriesTitle := sanitizeFilename(info.EpisodeMetadata.SeriesTitle)
	cleanEpisodeTitle := sanitizeFilename(info.Title)

	if _, err := os.Stat(filepath.Join(baseDirectory, cleanSeriesTitle)); err != nil {
		_ = os.MkdirAll(filepath.Join(baseDirectory, cleanSeriesTitle), 0777)
	}

	outputFile := filepath.Join(baseDirectory, cleanSeriesTitle, fmt.Sprintf("%s S%02dE%02d - %s [%s].mkv",
		cleanSeriesTitle,
		info.EpisodeMetadata.SeasonNumber,
		info.EpisodeMetadata.EpisodeNumber,
		cleanEpisodeTitle,
		*videoQuality,
	))

	if _, statErr := os.Stat(outputFile); statErr == nil {
		fmt.Printf("Episode %v is already downloaded, skipping...\n", info.EpisodeMetadata.EpisodeNumber)
		return
	}

	// Resolve each requested audio locale to its version GUID. Each dub is a
	// separate playback stream with its own manifest, token and Widevine keys.
	guidByLocale := buildGuidByLocale(info, baseContentId)

	availableAudio := make([]string, 0, len(guidByLocale))
	for locale, guid := range guidByLocale {
		if locale != "" && guid != "" {
			availableAudio = append(availableAudio, locale)
		}
	}
	audioLangs = expandLangs(audioLangs, availableAudio, "ja-JP")

	type audioVersion struct {
		locale    string
		contentId string
	}
	var versions []audioVersion
	for _, locale := range audioLangs {
		guid, ok := guidByLocale[locale]
		if !ok {
			fmt.Printf("! Audio locale %s is not available for episode %v, skipping it.\n", locale, info.EpisodeMetadata.EpisodeNumber)
			continue
		}
		versions = append(versions, audioVersion{locale: locale, contentId: guid})
	}
	if len(versions) == 0 {
		fmt.Printf("! None of the requested audio locales are available for episode %v, aborting this episode.\n", info.EpisodeMetadata.EpisodeNumber)
		return
	}

	fmt.Printf("Downloading: %s (S%02vE%02v) from %s\n", info.Title, info.EpisodeMetadata.SeasonNumber, info.EpisodeMetadata.EpisodeNumber, info.EpisodeMetadata.SeriesTitle)

	// Space this download out from the previous one, if a delay is configured.
	// Applied here rather than around the whole function so that episodes
	// already on disk (returned above) don't burn the wait for nothing.
	backoff.wait()

	// activeStreams tracks every playback token we open so we can release them
	// all if anything fails partway through.
	var (
		streamsMu     sync.Mutex
		activeStreams = map[string]string{}
	)
	defer func() {
		// Start the backoff clock as soon as this download is over, success or
		// not, so a failed/rate-limited attempt doesn't get retried immediately.
		backoff.done()

		print("Cleaning up...\n")

		streamsMu.Lock()
		streams := activeStreams
		activeStreams = map[string]string{}
		streamsMu.Unlock()

		for id, sToken := range streams {
			if err := deleteStream(id, sToken); err != nil {
				fmt.Printf("Failed to remove the player stream for %s: %v\n", id, err)
			}
		}
		if r := recover(); r != nil {
			if e, ok := r.(error); ok {
				err = e
			} else {
				err = fmt.Errorf("%v", r)
			}
			if *debug {
				fmt.Printf("Recovered from error: %v\n%s\n", r, runtimedebug.Stack())
			} else {
				fmt.Printf("Recovered from error: %v\n", r)
			}
		}

		// Drop idle HTTP connection buffers and return unused heap pages to
		// the OS so Task Manager RSS stays low across multi-episode runs.
		http.DefaultClient.CloseIdleConnections()
		runtimedebug.FreeOSMemory()
	}()

	// Fetch selected dubs' playback up front. Captions are per-audio-locale,
	// and the first version alone may not contain the requested captions.
	episodes := make([]Episode, len(versions))
	selectedGUIDs := make([]string, 0, len(versions))
	for i, version := range versions {
		ep, err := getEpisode(version.contentId)
		if err != nil {
			panic(err)
		}
		episodes[i] = ep
		selectedGUIDs = append(selectedGUIDs, version.contentId)
		streamsMu.Lock()
		activeStreams[version.contentId] = ep.Token
		streamsMu.Unlock()
	}
	if requestsAll(subsLangs) || requestsAll(ccLangs) {
		// ALL covers the episode, including captions attached to dubs whose
		// audio was not selected. Keep these playback tokens until the tracks
		// have downloaded, but do not download their audio streams.
		for _, guid := range additionalVersionGUIDs(guidByLocale, selectedGUIDs) {
			ep, fetchErr := getEpisode(guid)
			if fetchErr != nil {
				if errors.Is(fetchErr, ErrRateLimited) {
					panic(fetchErr)
				}
				fmt.Printf("! Playback %s is unavailable; skipping its subtitles and captions: %v\n", guid, fetchErr)
				continue
			}
			episodes = append(episodes, ep)
			streamsMu.Lock()
			activeStreams[guid] = ep.Token
			streamsMu.Unlock()
		}
	}

	// Merge subtitles and captions across versions. Subtitles (translation
	// scripts) are usually identical across versions, while captions are the
	// per-dub transcriptions that only exist on their own version.
	subtitles, captions := mergeSubtitleAndCaptions(episodes)

	subsLangs = expandLangs(subsLangs, availableSubtitleLangs(subtitles), "en-US")
	ccLangs = expandLangs(ccLangs, availableSubtitleLangs(captions), "")

	fmt.Printf("Audio locales: %s | Subtitle locales: %s | CC locales: %s\n",
		strings.Join(audioLangs, ", "), strings.Join(subsLangs, ", "), strings.Join(ccLangs, ", "))

	subsLangs = filterAvailableLangs(subsLangs, subtitles, "Subtitle", info.EpisodeMetadata.EpisodeNumber)
	ccLangs = filterAvailableLangs(ccLangs, captions, "Closed caption", info.EpisodeMetadata.EpisodeNumber)

	// Build the list of subtitle and caption downloads.
	type subJob struct {
		url    string
		format string
		locale string
		isCC   bool
	}
	var subJobs []subJob
	for _, locale := range subsLangs {
		sub := subtitles[locale]
		subJobs = append(subJobs, subJob{url: sub.URL, format: sub.Format, locale: locale})
	}
	for _, locale := range ccLangs {
		cc := captions[locale]
		subJobs = append(subJobs, subJob{url: cc.URL, format: cc.Format, locale: locale, isCC: true})
	}

	// Download every subtitle, every audio dub and the video track concurrently.
	// Each dub has its own playback token and license keys, so they no longer
	// need to be serialized behind a single global key set.
	subTracks := make([]mediaTrack, len(subJobs))
	audioTracks := make([]mediaTrack, len(versions))
	var videoFile string

	var (
		wg        sync.WaitGroup
		errMu     sync.Mutex
		firstErr  error
		abortOnce sync.Once
	)
	abortEpisode := make(chan struct{})
	fail := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
		abortOnce.Do(func() { close(abortEpisode) })
	}

	trackSem := make(chan struct{}, maxConcurrentTracks)
	acquireTrackSlot := func() bool {
		select {
		case <-abortEpisode:
			return false
		default:
		}
		select {
		case trackSem <- struct{}{}:
			return true
		case <-abortEpisode:
			return false
		}
	}

	for j, job := range subJobs {
		wg.Add(1)
		go func(j int, job subJob) {
			defer wg.Done()
			select {
			case <-abortEpisode:
				return
			default:
			}
			file, err := downloadSubs(job.url, job.format)
			if err != nil {
				fail(fmt.Errorf("downloading subtitles for %s: %w", trackTitle(job.locale), err))
				return
			}
			subTracks[j] = mediaTrack{file: file, locale: job.locale, format: job.format, isCC: job.isCC}
		}(j, job)
	}

	for i, version := range versions {
		episode := episodes[i]
		wg.Add(1)
		go func(i int, version audioVersion, episode Episode) {
			defer wg.Done()

			if i > 0 {
				if !acquireTrackSlot() {
					return
				}
				defer func() { <-trackSem }()
			}

			manifest, body, err := parseManifest(episode.ManifestURL)
			if err != nil {
				fail(fmt.Errorf("parsing manifest for %s: %w", version.locale, err))
				return
			}
			pssh := getPssh(manifest)
			if pssh == nil {
				fail(fmt.Errorf("PSSH not found for %s", version.locale))
				return
			}
			keys, err := getLicense(*pssh, version.contentId, episode.Token)
			if err != nil {
				fail(fmt.Errorf("getLicense for %s: %w", version.locale, err))
				return
			}

			var sets []onDemandAdaptationSet
			if isOnDemand(manifest) {
				var err error
				sets, err = parseOnDemand(body)
				if err != nil {
					fail(err)
					return
				}
				manifest = nil
			}
			// Raw manifest XML is no longer needed once on-demand ranges are parsed.
			body = nil

			if i == 0 {
				// The video and the first audio track share this version's keys,
				// so they download concurrently with each other and everything
				// else.
				type trackResult struct {
					file string
					err  error
				}
				videoCh := make(chan trackResult, 1)
				go func() {
					if !acquireTrackSlot() {
						videoCh <- trackResult{}
						return
					}
					defer func() { <-trackSem }()
					file, err := downloadVideoTrack(manifest, sets, *videoQuality, keys)
					videoCh <- trackResult{file, err}
				}()

				var audioFile string
				audioAcquired := acquireTrackSlot()
				if audioAcquired {
					audioFile, err = downloadAudioTrack(manifest, sets, version.locale, *audioQuality, keys)
					<-trackSem
				}
				if !audioAcquired || err != nil {
					if err != nil {
						fail(err)
					}
					// Join the video download before unwinding so its progress
					// bar can't race the deferred cleanup, and remove its temp file.
					video := <-videoCh
					if video.file != "" {
						_ = os.Remove(video.file)
					}
					return
				}
				audioTracks[i] = mediaTrack{file: audioFile, locale: version.locale}

				video := <-videoCh
				if video.err != nil {
					fail(video.err)
					return
				}
				videoFile = video.file
			} else {
				audioFile, err := downloadAudioTrack(manifest, sets, version.locale, *audioQuality, keys)
				if err != nil {
					fail(err)
					return
				}
				audioTracks[i] = mediaTrack{file: audioFile, locale: version.locale}
			}

			manifest = nil
			sets = nil
			keys = nil

			if err := deleteStream(version.contentId, episode.Token); err != nil {
				fmt.Printf("Failed to remove the player stream for %s: %v\n", version.locale, err)
			}
			streamsMu.Lock()
			delete(activeStreams, version.contentId)
			streamsMu.Unlock()
		}(i, version, episode)
	}

	// Release playback metadata maps while tracks download and mux.
	episodes = nil
	subtitles = nil
	captions = nil
	subJobs = nil

	wg.Wait()
	// Ensure downloaded temp tracks are cleaned up if any track failed or ffmpeg panics.
	defer func() {
		if videoFile != "" {
			_ = os.Remove(videoFile)
		}
		for _, audio := range audioTracks {
			if audio.file != "" {
				_ = os.Remove(audio.file)
			}
		}
		for _, sub := range subTracks {
			if sub.file != "" {
				_ = os.Remove(sub.file)
			}
		}
	}()
	if firstErr != nil {
		panic(firstErr)
	}
	if len(subTracks) > 0 {
		fmt.Println("Downloaded subtitles!")
	}

	// Reclaim segment/decryption heap before spawning ffmpeg for muxing.
	runtimedebug.FreeOSMemory()
	mergeEverything(videoFile, audioTracks, subTracks, outputFile, info)
	return nil
}

// downloadEpisodeWithRetry runs downloadEpisode, retrying the same episode
// with a growing delay whenever Crunchyroll rate-limits the account, instead
// of moving on to the next episode and immediately tripping the same rate
// limit again.
func downloadEpisodeWithRetry(baseContentId string, info EpisodeInfo, audioLangs, subsLangs, ccLangs []string, videoQuality, audioQuality *string, baseDirectory string) {
	for {
		err := downloadEpisode(baseContentId, info, audioLangs, subsLangs, ccLangs, videoQuality, audioQuality, baseDirectory)
		if err == nil {
			backoff.resetRateLimit()
			return
		}
		if !errors.Is(err, ErrRateLimited) {
			return
		}

		wait := backoff.rateLimitWait()
		retryAt := time.Now().Add(wait)
		fmt.Printf("Retrying this episode in %s [%s]...\n", wait.Round(time.Second), retryAt.Local().Format(time.Kitchen))
		time.Sleep(wait)
	}
}

func downloadSeason(videoQuality, audioQuality *string, audioLangs, subsLangs, ccLangs []string, episodes []SeasonEpisode, baseDirectory string) {
	fmt.Printf("Downloading season %v of %s (%v episodes)\n\n", episodes[0].SeasonNumber, episodes[0].SeriesTitle, len(episodes))

	for _, episode := range episodes {
		info := EpisodeInfo{
			EpisodeMetadata: EpisodeMetadata{
				SeriesTitle:        episode.SeriesTitle,
				SeasonNumber:       episode.SeasonNumber,
				EpisodeNumber:      episode.EpisodeNumber,
				AudioLocale:        episode.AudioLocale,
				Versions:           episode.Versions,
				AvailabilityStarts: episode.AvailabilityStarts,
			},
			Title: episode.Title,
		}

		downloadEpisodeWithRetry(episode.ID, info, audioLangs, subsLangs, ccLangs, videoQuality, audioQuality, baseDirectory)
	}
}
