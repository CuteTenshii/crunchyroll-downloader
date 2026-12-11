package main

import (
	"bufio"
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestParseByteRange(t *testing.T) {
	tests := []struct {
		in        string
		wantStart int64
		wantEnd   int64
		wantErr   bool
	}{
		{"0-1837", 0, 1837, false},
		{"1838-6129", 1838, 6129, false},
		{"1708-6011", 1708, 6011, false},
		{"12345-", 0, 0, true},
		{"", 0, 0, true},
		{"abc-def", 0, 0, true},
	}

	for _, tc := range tests {
		start, end, err := parseByteRange(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseByteRange(%q) = %d,%d, nil; want error", tc.in, start, end)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseByteRange(%q) returned error: %v", tc.in, err)
			continue
		}
		if start != tc.wantStart || end != tc.wantEnd {
			t.Errorf("parseByteRange(%q) = %d,%d; want %d,%d", tc.in, start, end, tc.wantStart, tc.wantEnd)
		}
	}
}

func TestParseOnDemand(t *testing.T) {
	body := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" profiles="urn:mpeg:dash:profile:isoff-on-demand:2011" type="static">
  <Period>
    <AdaptationSet contentType="video" mimeType="video/mp4" segmentAlignment="true">
      <Representation id="84df326d" bandwidth="4386044" width="1280" height="720" codecs="avc1.64001F">
        <BaseURL>https://example.com/video.mp4</BaseURL>
        <SegmentBase indexRange="1838-6129">
          <Initialization range="0-1837"/>
        </SegmentBase>
      </Representation>
      <Representation id="b32ce5ea" bandwidth="16481538" width="1920" height="1080" codecs="avc1.640028">
        <BaseURL>https://example.com/video-1080.mp4</BaseURL>
        <SegmentBase indexRange="1839-6130">
          <Initialization range="0-1838"/>
        </SegmentBase>
      </Representation>
    </AdaptationSet>
    <AdaptationSet contentType="audio" mimeType="audio/mp4" segmentAlignment="true">
      <Representation id="433db54e" bandwidth="199094" codecs="mp4a.40.2" audioSamplingRate="48000">
        <BaseURL>https://example.com/audio.mp4</BaseURL>
        <SegmentBase indexRange="1708-6011">
          <Initialization range="0-1707"/>
        </SegmentBase>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`)

	sets, err := parseOnDemand(body)
	if err != nil {
		t.Fatalf("parseOnDemand returned error: %v", err)
	}
	if len(sets) != 2 {
		t.Fatalf("got %d adaptation sets, want 2", len(sets))
	}

	if !sets[0].IsVideo || sets[1].IsVideo {
		t.Fatalf("adaptation set video flags = %v,%v; want true,false", sets[0].IsVideo, sets[1].IsVideo)
	}

	if len(sets[0].Representations) != 2 {
		t.Fatalf("video has %d representations, want 2", len(sets[0].Representations))
	}
	rep := sets[0].Representations[1]
	if rep.Height != 1080 || rep.InitRange != "0-1838" || rep.IndexRange != "1839-6130" {
		t.Fatalf("video 1080p representation = %+v", rep)
	}

	audio := sets[1].Representations[0]
	if audio.Bandwidth != 199094 || audio.InitRange != "0-1707" || audio.IndexRange != "1708-6011" {
		t.Fatalf("audio representation = %+v", audio)
	}
}

func TestResponseRange(t *testing.T) {
	tests := []struct {
		name      string
		header    string
		length    int64
		wantTotal int64
		wantStart int64
		wantOK    bool
	}{
		{"206 with content-range", "bytes 123456-999999/1000000", 0, 1000000, 123456, true},
		{"206 zero start", "bytes 0-999/1000", 0, 1000, 0, true},
		{"no content-range, known length", "", 5000, 5000, 0, true},
		{"no length info", "", -1, 0, 0, false},
		{"malformed content-range", "bytes foo-bar/baz", 0, 0, 0, false},
		{"missing bytes prefix", "0-999/1000", 0, 0, 0, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{Header: http.Header{}, ContentLength: tc.length}
			if tc.header != "" {
				resp.Header.Set("Content-Range", tc.header)
			}
			total, start, ok := responseRange(resp)
			if ok != tc.wantOK {
				t.Fatalf("responseRange() ok = %v, want %v", ok, tc.wantOK)
			}
			if total != tc.wantTotal || start != tc.wantStart {
				t.Fatalf("responseRange() = %d,%d; want %d,%d", total, start, tc.wantTotal, tc.wantStart)
			}
		})
	}
}

func TestSelectOnDemandRepresentation(t *testing.T) {
	video := onDemandAdaptationSet{
		IsVideo: true,
		Representations: []onDemandRepresentation{
			{ID: "720p", Height: 720},
			{ID: "1080p", Height: 1080},
		},
	}
	if rep, ok := selectOnDemandRepresentation(video, "1080p", true); !ok || rep.ID != "1080p" {
		t.Fatalf("selectOnDemandRepresentation(video, 1080p) = %+v, %v", rep, ok)
	}

	audio := onDemandAdaptationSet{
		Representations: []onDemandRepresentation{
			{ID: "128k", Bandwidth: 135875},
			{ID: "192k", Bandwidth: 200315},
		},
	}
	if rep, ok := selectOnDemandRepresentation(audio, "192k", false); !ok || rep.ID != "192k" {
		t.Fatalf("selectOnDemandRepresentation(audio, 192k) = %+v, %v", rep, ok)
	}
}

func TestTempMediaFileClosesHandle(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("TMP", tmpDir)
	t.Setenv("TEMP", tmpDir)
	t.Setenv("TMPDIR", tmpDir)

	for _, tc := range []struct {
		isVideo bool
		wantExt string
	}{
		{true, ".mp4"},
		{false, ".mp3"},
	} {
		path := tempMediaFile(tc.isVideo)
		if path == "" || !strings.HasSuffix(path, tc.wantExt) {
			t.Fatalf("tempMediaFile(%v) = %q, want suffix %q", tc.isVideo, path, tc.wantExt)
		}
		if err := os.Remove(path); err != nil {
			t.Fatalf("os.Remove(%q) failed: %v", path, err)
		}
	}
}

func TestDownloadRangeAndStreamRange(t *testing.T) {
	full := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KiB
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		if !strings.HasPrefix(rng, "bytes=") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		spec := strings.TrimPrefix(rng, "bytes=")
		parts := strings.SplitN(spec, "-", 2)
		start, _ := strconv.Atoi(parts[0])
		end := len(full) - 1
		if parts[1] != "" {
			end, _ = strconv.Atoi(parts[1])
		}
		slice := full[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(full)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(slice)
	}))
	defer srv.Close()

	got, err := downloadRange(srv.URL, 0, 1023)
	if err != nil {
		t.Fatalf("downloadRange() error = %v", err)
	}
	if !bytes.Equal(got, full[:1024]) {
		t.Fatalf("downloadRange() mismatch: got %d bytes", len(got))
	}
	if cap(got) != 1024 {
		t.Fatalf("downloadRange() cap = %d, want exact 1024", cap(got))
	}

	var out bytes.Buffer
	bw := bufio.NewWriterSize(&out, 8192)
	var lastCur, lastTotal int64
	if err := streamRange(bw, srv.URL, 1024, func(current, total int64) {
		if current < lastCur {
			t.Errorf("progress went backwards: %d < %d", current, lastCur)
		}
		lastCur, lastTotal = current, total
	}); err != nil {
		t.Fatalf("streamRange() error = %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	if !bytes.Equal(out.Bytes(), full[1024:]) {
		t.Fatalf("streamRange() body mismatch: got %d bytes, want %d", out.Len(), len(full)-1024)
	}
	if lastCur != int64(len(full)) || lastTotal != int64(len(full)) {
		t.Fatalf("final progress = (%d, %d), want (%d, %d)", lastCur, lastTotal, len(full), len(full))
	}
}

func TestDownloadOnDemandPartsCleansUpTempFilesOnError(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("TMP", tmpDir)
	t.Setenv("TEMP", tmpDir)
	t.Setenv("TMPDIR", tmpDir)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail-stream" && r.Header.Get("Range") == "bytes=16-" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("invalid-mp4-data"))
	}))
	defer srv.Close()

	rep := onDemandRepresentation{
		ID:         "1080p",
		BaseURL:    srv.URL + "/bad-mp4",
		InitRange:  "0-15",
		IndexRange: "16-31",
	}
	if _, err := downloadOnDemandParts("od-decrypt-fail", rep, true, nil); err == nil {
		t.Fatal("downloadOnDemandParts(invalid mp4) returned nil, want error")
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("leftover temp files after on-demand decrypt failure: %v", entries)
	}

	rep.BaseURL = srv.URL + "/fail-stream"
	if _, err := downloadOnDemandParts("od-stream-fail", rep, false, nil); err == nil {
		t.Fatal("downloadOnDemandParts(stream fail) returned nil, want error")
	}
	entries, err = os.ReadDir(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("leftover temp files after on-demand stream failure: %v", entries)
	}
}
