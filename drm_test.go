package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/iyear/gowidevine"
	"github.com/iyear/gowidevine/widevinepb"
	gompd "github.com/unki2aut/go-mpd"
)

var playReadySystemID = mp4.UUID{0x9a, 0x04, 0xf0, 0x79, 0x98, 0x40, 0x42, 0x86, 0xab, 0x92, 0xe6, 0x5b, 0xe0, 0x88, 0x5f, 0x95}

func buildPssh(t *testing.T, systemID mp4.UUID, data []byte) []byte {
	t.Helper()
	box := &mp4.PsshBox{SystemID: systemID, Data: data}
	var buf bytes.Buffer
	if err := box.Encode(&buf); err != nil {
		t.Fatalf("encode PSSH box: %v", err)
	}
	return buf.Bytes()
}

func TestToWidevinePssh(t *testing.T) {
	payload := []byte{0x08, 0x01, 0x12, 0x10, 0xaa, 0xbb, 0xcc, 0xdd}

	t.Run("widevine system id is unchanged", func(t *testing.T) {
		original := buildPssh(t, widevineSystemID, payload)
		got, err := toWidevinePssh(original)
		if err != nil {
			t.Fatalf("toWidevinePssh returned error: %v", err)
		}
		if !bytes.Equal(got, original) {
			t.Fatal("toWidevinePssh altered an already-widevine PSSH")
		}
	})

	t.Run("playready system id is rewritten", func(t *testing.T) {
		in := buildPssh(t, playReadySystemID, payload)
		got, err := toWidevinePssh(in)
		if err != nil {
			t.Fatalf("toWidevinePssh returned error: %v", err)
		}

		box, err := mp4.DecodeBox(0, bytes.NewReader(got))
		if err != nil {
			t.Fatalf("decode result: %v", err)
		}
		pssh, ok := box.(*mp4.PsshBox)
		if !ok {
			t.Fatalf("result is %T, want *mp4.PsshBox", box)
		}
		if !bytes.Equal(pssh.SystemID, widevineSystemID) {
			t.Fatalf("system id = %s, want widevine", pssh.SystemID)
		}
		if !bytes.Equal(pssh.Data, payload) {
			t.Fatalf("payload changed: got %x, want %x", pssh.Data, payload)
		}
	})
}

func TestGetPsshPrefersWidevine(t *testing.T) {
	widevineURI := "urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"
	playReadyURI := "urn:uuid:9a04f079-9840-4286-ab92-e65be0885f95"
	widevinePssh := "widevine-pssh"
	playReadyPssh := "playready-pssh"

	t.Run("widevine preferred over playready", func(t *testing.T) {
		m := &gompd.MPD{
			Period: []*gompd.Period{
				{AdaptationSets: []*gompd.AdaptationSet{
					{ContentProtections: []gompd.Descriptor{
						{SchemeIDURI: &playReadyURI, CencPSSH: &playReadyPssh},
						{SchemeIDURI: &widevineURI, CencPSSH: &widevinePssh},
					}},
				}},
			},
		}
		if got := getPssh(m); got == nil || *got != widevinePssh {
			t.Fatalf("getPssh() = %v, want the widevine PSSH", got)
		}
	})

	t.Run("falls back when no widevine scheme", func(t *testing.T) {
		m := &gompd.MPD{
			Period: []*gompd.Period{
				{AdaptationSets: []*gompd.AdaptationSet{
					{ContentProtections: []gompd.Descriptor{
						{SchemeIDURI: &playReadyURI, CencPSSH: &playReadyPssh},
					}},
				}},
			},
		}
		if got := getPssh(m); got == nil || *got != playReadyPssh {
			t.Fatalf("getPssh() = %v, want the fallback PSSH", got)
		}
	})

	t.Run("nil when no pssh", func(t *testing.T) {
		m := &gompd.MPD{
			Period: []*gompd.Period{
				{AdaptationSets: []*gompd.AdaptationSet{
					{ContentProtections: []gompd.Descriptor{
						{SchemeIDURI: &widevineURI},
					}},
				}},
			},
		}
		if got := getPssh(m); got != nil {
			t.Fatalf("getPssh() = %v, want nil", got)
		}
	})

	t.Run("representation level widevine pssh", func(t *testing.T) {
		m := &gompd.MPD{
			Period: []*gompd.Period{
				{AdaptationSets: []*gompd.AdaptationSet{
					{Representations: []gompd.Representation{
						{ContentProtections: []gompd.Descriptor{
							{SchemeIDURI: &playReadyURI, CencPSSH: &playReadyPssh},
							{SchemeIDURI: &widevineURI, CencPSSH: &widevinePssh},
						}},
					}},
				}},
			},
		}
		if got := getPssh(m); got == nil || *got != widevinePssh {
			t.Fatalf("getPssh() = %v, want the widevine PSSH", got)
		}
	})
}

func gowidevineModDir(tb testing.TB) string {
	tb.Helper()
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/iyear/gowidevine").Output()
	if err != nil {
		tb.Fatalf("locate gowidevine module dir: %v", err)
	}
	dir := strings.TrimSpace(string(out))
	if dir == "" {
		tb.Fatal("gowidevine module dir is empty")
	}
	return dir
}

func mustDecodeHex(tb testing.TB, s string) []byte {
	tb.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		tb.Fatalf("decode hex %q: %v", s, err)
	}
	return b
}

// splitInitAndFragments splits a fragmented MP4 byte slice into its initial
// boxes up through moov (initBytes) and the remaining top-level boxes
// (moof+mdat fragments, skipping sidx/free/etc.).
func splitInitAndFragments(tb testing.TB, raw []byte) (initBytes []byte, moofMdatBytes []byte, kid []byte) {
	tb.Helper()
	r := bytes.NewReader(raw)
	var (
		initBuf bytes.Buffer
		fragBuf bytes.Buffer
		pos     uint64
		gotMoov bool
	)
	for {
		hdr, err := mp4.DecodeHeader(r)
		if err == io.EOF {
			break
		}
		if err != nil {
			tb.Fatalf("decode header at %d: %v", pos, err)
		}
		boxBytes := raw[pos : pos+hdr.Size]
		payloadLen := int64(hdr.Size) - int64(hdr.Hdrlen)
		if _, err := io.CopyN(io.Discard, r, payloadLen); err != nil {
			tb.Fatalf("skip %s at %d: %v", hdr.Name, pos, err)
		}
		switch hdr.Name {
		case "ftyp":
			if !gotMoov {
				initBuf.Write(boxBytes)
			}
		case "moov":
			if !gotMoov {
				initBuf.Write(boxBytes)
				gotMoov = true
			}
		case "moof", "mdat":
			fragBuf.Write(boxBytes)
		}
		pos += hdr.Size
	}

	initFile, err := mp4.DecodeFile(bytes.NewReader(initBuf.Bytes()))
	if err != nil {
		tb.Fatalf("decode init segment: %v", err)
	}
	di, err := mp4.DecryptInit(initFile.Init)
	if err != nil {
		tb.Fatalf("decrypt init info: %v", err)
	}
	for _, ti := range di.TrackInfos {
		if ti.Sinf != nil && ti.Sinf.Schi != nil && ti.Sinf.Schi.Tenc != nil {
			kid = ti.Sinf.Schi.Tenc.DefaultKID
			break
		}
	}
	return initBuf.Bytes(), fragBuf.Bytes(), kid
}

type fixtureCase struct {
	name    string
	encFile string
	decFile string
	keyHex  string
}

var mp4DecryptFixtures = []fixtureCase{
	{name: "cenc_video", encFile: "cenc_enc.mp4", decFile: "cenc_dec.mp4", keyHex: "63cb5f7184dd4b689a5c5ff11ee6a328"},
	{name: "cbcs_video", encFile: "cbcs_enc.mp4", decFile: "cbcs_dec.mp4", keyHex: "22bdb0063805260307ee5045c0f3835a"},
	{name: "cenc_audio_mixed_unencrypted", encFile: "audio_enc.mp4", decFile: "audio_dec.mp4", keyHex: "20be4041a33c7a081e43b2b4378d6d5c"},
	{name: "cbcs_audio", encFile: "cbcs_audio_enc.mp4", decFile: "cbcs_audio_dec.mp4", keyHex: "5ffd93861fa776e96cccd934898fc1c8"},
}

func TestDecryptMP4StreamMatchesGoldenAndGowidevine(t *testing.T) {
	testdataDir := filepath.Join(gowidevineModDir(t), "testdata", "mp4")

	for _, tc := range mp4DecryptFixtures {
		t.Run(tc.name, func(t *testing.T) {
			encBytes, err := os.ReadFile(filepath.Join(testdataDir, tc.encFile))
			if err != nil {
				t.Fatalf("read %s: %v", tc.encFile, err)
			}
			goldenDec, err := os.ReadFile(filepath.Join(testdataDir, tc.decFile))
			if err != nil {
				t.Fatalf("read %s: %v", tc.decFile, err)
			}
			key := mustDecodeHex(t, tc.keyHex)

			// 1. Direct streaming decryptor matches golden fixture byte-for-byte.
			var streamOut bytes.Buffer
			if err := decryptMP4Stream(bytes.NewReader(encBytes), key, &streamOut); err != nil {
				t.Fatalf("decryptMP4Stream failed: %v", err)
			}
			if !bytes.Equal(streamOut.Bytes(), goldenDec) {
				t.Fatalf("decryptMP4Stream output differs from golden %s (got %d bytes, want %d bytes)",
					tc.decFile, streamOut.Len(), len(goldenDec))
			}

			// 2. Output matches widevine.DecryptMP4 byte-for-byte.
			var refOut bytes.Buffer
			if err := widevine.DecryptMP4(bytes.NewReader(encBytes), key, &refOut); err != nil {
				t.Fatalf("widevine.DecryptMP4 failed: %v", err)
			}
			if !bytes.Equal(streamOut.Bytes(), refOut.Bytes()) {
				t.Fatalf("decryptMP4Stream output differs from widevine.DecryptMP4")
			}

			// 3. Full decryptMP4 (with KID matching among multiple keys) produces identical output.
			initBytes, _, kid := splitInitAndFragments(t, encBytes)
			if len(kid) == 0 {
				t.Fatal("failed to extract KID from init segment")
			}
			wrongKID := make([]byte, len(kid))
			copy(wrongKID, kid)
			wrongKID[0] ^= 0xff

			licenseKeys := []*widevine.Key{
				{Type: widevinepb.License_KeyContainer_SIGNING, ID: kid, Key: bytes.Repeat([]byte{0x11}, 16)},
				{Type: widevinepb.License_KeyContainer_CONTENT, ID: wrongKID, Key: bytes.Repeat([]byte{0x22}, 16)},
				{Type: widevinepb.License_KeyContainer_CONTENT, ID: kid, Key: key},
			}
			var fullOut bytes.Buffer
			if err := decryptMP4(initBytes, bytes.NewReader(encBytes), licenseKeys, &fullOut); err != nil {
				t.Fatalf("decryptMP4 failed: %v", err)
			}
			if !bytes.Equal(fullOut.Bytes(), goldenDec) {
				t.Fatalf("decryptMP4 output differs from golden %s", tc.decFile)
			}
		})
	}
}

func TestDecryptMP4StreamExtraTopLevelBoxes(t *testing.T) {
	testdataDir := filepath.Join(gowidevineModDir(t), "testdata", "mp4")
	encBytes, err := os.ReadFile(filepath.Join(testdataDir, "cenc_enc.mp4"))
	if err != nil {
		t.Fatalf("read cenc_enc.mp4: %v", err)
	}
	key := mustDecodeHex(t, "63cb5f7184dd4b689a5c5ff11ee6a328")

	initBytes, fragBytes, _ := splitInitAndFragments(t, encBytes)

	// Build styp, emsg, free, and sidx boxes to wrap around the fragments.
	var stypBuf, emsgBuf, freeBuf, sidxBuf bytes.Buffer
	if err := mp4.CreateStyp().Encode(&stypBuf); err != nil {
		t.Fatalf("encode styp: %v", err)
	}
	emsg := &mp4.EmsgBox{
		Version:          1,
		TimeScale:        90000,
		PresentationTime: 180000,
		EventDuration:    90000,
		ID:               42,
		SchemeIDURI:      "urn:example:event",
		Value:            "1",
		MessageData:      []byte("hello-emsg"),
	}
	if err := emsg.Encode(&emsgBuf); err != nil {
		t.Fatalf("encode emsg: %v", err)
	}
	freeBox := mp4.NewFreeBox([]byte("padding-bytes-0123456789"))
	if err := freeBox.Encode(&freeBuf); err != nil {
		t.Fatalf("encode free: %v", err)
	}
	sidx := &mp4.SidxBox{
		Version:     0,
		ReferenceID: 1,
		Timescale:   90000,
		SidxRefs: []mp4.SidxRef{
			{ReferencedSize: uint32(len(fragBytes)), SubSegmentDuration: 90000},
		},
	}
	if err := sidx.Encode(&sidxBuf); err != nil {
		t.Fatalf("encode sidx: %v", err)
	}

	var wrapped bytes.Buffer
	wrapped.Write(initBytes)
	wrapped.Write(freeBuf.Bytes())
	wrapped.Write(stypBuf.Bytes())
	wrapped.Write(sidxBuf.Bytes())
	wrapped.Write(emsgBuf.Bytes())
	wrapped.Write(fragBytes)
	wrapped.Write(freeBuf.Bytes())

	var streamOut, refOut bytes.Buffer
	if err := decryptMP4Stream(bytes.NewReader(wrapped.Bytes()), key, &streamOut); err != nil {
		t.Fatalf("decryptMP4Stream failed: %v", err)
	}
	if err := widevine.DecryptMP4(bytes.NewReader(wrapped.Bytes()), key, &refOut); err != nil {
		t.Fatalf("widevine.DecryptMP4 failed: %v", err)
	}
	if !bytes.Equal(streamOut.Bytes(), refOut.Bytes()) {
		t.Fatalf("extra boxes output mismatch: got %d bytes, want %d bytes", streamOut.Len(), refOut.Len())
	}
}

func TestDecryptMP4StreamLargeSizeMdat(t *testing.T) {
	testdataDir := filepath.Join(gowidevineModDir(t), "testdata", "mp4")
	encBytes, err := os.ReadFile(filepath.Join(testdataDir, "cenc_enc.mp4"))
	if err != nil {
		t.Fatalf("read cenc_enc.mp4: %v", err)
	}
	key := mustDecodeHex(t, "63cb5f7184dd4b689a5c5ff11ee6a328")

	parsed, err := mp4.DecodeFile(bytes.NewReader(encBytes))
	if err != nil {
		t.Fatalf("decode cenc_enc.mp4: %v", err)
	}
	frag := parsed.Segments[0].Fragments[0]
	frag.Mdat.LargeSize = true
	for _, traf := range frag.Moof.Trafs {
		for _, trun := range traf.Truns {
			trun.DataOffset += 8
		}
	}

	var largeEnc bytes.Buffer
	if err := parsed.Init.Encode(&largeEnc); err != nil {
		t.Fatalf("encode init: %v", err)
	}
	if err := frag.Moof.Encode(&largeEnc); err != nil {
		t.Fatalf("encode moof: %v", err)
	}
	if err := frag.Mdat.Encode(&largeEnc); err != nil {
		t.Fatalf("encode large mdat: %v", err)
	}

	var streamOut, refOut bytes.Buffer
	if err := decryptMP4Stream(bytes.NewReader(largeEnc.Bytes()), key, &streamOut); err != nil {
		t.Fatalf("decryptMP4Stream failed: %v", err)
	}
	if err := widevine.DecryptMP4(bytes.NewReader(largeEnc.Bytes()), key, &refOut); err != nil {
		t.Fatalf("widevine.DecryptMP4 failed: %v", err)
	}
	if !bytes.Equal(streamOut.Bytes(), refOut.Bytes()) {
		t.Fatalf("64-bit LargeSize mdat output mismatch: got %d bytes, want %d bytes", streamOut.Len(), refOut.Len())
	}
}

func TestDecryptMP4StreamMixedUnencryptedWithoutSidx(t *testing.T) {
	// audio_enc.mp4 starts with an unencrypted fragment followed by encrypted
	// fragments. Stripping its top-level sidx forces all fragments into one
	// continuous stream with no segment markers between them; every fragment
	// must still match audio_dec.mp4.
	testdataDir := filepath.Join(gowidevineModDir(t), "testdata", "mp4")
	encBytes, err := os.ReadFile(filepath.Join(testdataDir, "audio_enc.mp4"))
	if err != nil {
		t.Fatalf("read audio_enc.mp4: %v", err)
	}
	goldenDec, err := os.ReadFile(filepath.Join(testdataDir, "audio_dec.mp4"))
	if err != nil {
		t.Fatalf("read audio_dec.mp4: %v", err)
	}
	key := mustDecodeHex(t, "20be4041a33c7a081e43b2b4378d6d5c")

	initBytes, fragBytes, _ := splitInitAndFragments(t, encBytes)
	var noSidx bytes.Buffer
	noSidx.Write(initBytes)
	noSidx.Write(fragBytes)

	var streamOut bytes.Buffer
	if err := decryptMP4Stream(bytes.NewReader(noSidx.Bytes()), key, &streamOut); err != nil {
		t.Fatalf("decryptMP4Stream failed: %v", err)
	}
	if !bytes.Equal(streamOut.Bytes(), goldenDec) {
		t.Fatalf("mixed unencrypted+encrypted stream without sidx differs from audio_dec.mp4 (got %d, want %d)",
			streamOut.Len(), len(goldenDec))
	}
}

func TestDecryptMP4Errors(t *testing.T) {
	testdataDir := filepath.Join(gowidevineModDir(t), "testdata", "mp4")
	encBytes, err := os.ReadFile(filepath.Join(testdataDir, "cenc_enc.mp4"))
	if err != nil {
		t.Fatalf("read cenc_enc.mp4: %v", err)
	}
	decBytes, err := os.ReadFile(filepath.Join(testdataDir, "cenc_dec.mp4"))
	if err != nil {
		t.Fatalf("read cenc_dec.mp4: %v", err)
	}
	encInit, _, kid := splitInitAndFragments(t, encBytes)
	decInit, _, _ := splitInitAndFragments(t, decBytes)
	key := mustDecodeHex(t, "63cb5f7184dd4b689a5c5ff11ee6a328")

	t.Run("no matching key for KID", func(t *testing.T) {
		wrongKID := make([]byte, len(kid))
		copy(wrongKID, kid)
		wrongKID[0] ^= 0x01
		err := decryptMP4(encInit, bytes.NewReader(encBytes), []*widevine.Key{
			{Type: widevinepb.License_KeyContainer_CONTENT, ID: wrongKID, Key: key},
		}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "no license key found") {
			t.Fatalf("got err=%v, want 'no license key found'", err)
		}
	})

	t.Run("unencrypted init has no encrypted tracks", func(t *testing.T) {
		err := decryptMP4(decInit, bytes.NewReader(decBytes), []*widevine.Key{
			{Type: widevinepb.License_KeyContainer_CONTENT, ID: kid, Key: key},
		}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "MP4 has no encrypted tracks") {
			t.Fatalf("got err=%v, want 'MP4 has no encrypted tracks'", err)
		}
	})

	t.Run("empty media stream", func(t *testing.T) {
		err := decryptMP4Stream(bytes.NewReader(nil), key, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "no init part of file") {
			t.Fatalf("got err=%v, want 'no init part of file'", err)
		}
	})

	t.Run("box between moof and mdat", func(t *testing.T) {
		var bad bytes.Buffer
		bad.Write(encInit)
		// Extract first moof from encBytes.
		_, frags, _ := splitInitAndFragments(t, encBytes)
		hdr, err := mp4.DecodeHeader(bytes.NewReader(frags))
		if err != nil || hdr.Name != "moof" {
			t.Fatalf("expected leading moof: %v %+v", err, hdr)
		}
		bad.Write(frags[:hdr.Size])
		freeBox := mp4.NewFreeBox([]byte("1234"))
		_ = freeBox.Encode(&bad)
		bad.Write(frags[hdr.Size:])

		err = decryptMP4Stream(bytes.NewReader(bad.Bytes()), key, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "between moof and mdat") {
			t.Fatalf("got err=%v, want 'between moof and mdat'", err)
		}
	})

	t.Run("dangling moof without mdat", func(t *testing.T) {
		_, frags, _ := splitInitAndFragments(t, encBytes)
		hdr, err := mp4.DecodeHeader(bytes.NewReader(frags))
		if err != nil || hdr.Name != "moof" {
			t.Fatalf("expected leading moof: %v %+v", err, hdr)
		}
		var bad bytes.Buffer
		bad.Write(encInit)
		bad.Write(frags[:hdr.Size])

		err = decryptMP4Stream(bytes.NewReader(bad.Bytes()), key, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "mdat not set in fragment") {
			t.Fatalf("got err=%v, want 'mdat not set in fragment'", err)
		}
	})

	t.Run("truncated mdat", func(t *testing.T) {
		_, frags, _ := splitInitAndFragments(t, encBytes)
		var bad bytes.Buffer
		bad.Write(encInit)
		bad.Write(frags[:len(frags)-10])

		err := decryptMP4Stream(bytes.NewReader(bad.Bytes()), key, io.Discard)
		if err == nil {
			t.Fatal("expected error for truncated mdat, got nil")
		}
	})

	t.Run("non-fragmented progressive MP4", func(t *testing.T) {
		initSeg := mp4.CreateEmptyInit()
		initSeg.AddEmptyTrack(90000, "video", "eng")
		stts := initSeg.Moov.Trak.Mdia.Minf.Stbl.Stts
		stts.SampleCount = []uint32{1}
		stts.SampleTimeDelta = []uint32{3000}

		var prog bytes.Buffer
		if err := initSeg.Encode(&prog); err != nil {
			t.Fatalf("encode progressive init: %v", err)
		}
		mdat := &mp4.MdatBox{Data: []byte{1, 2, 3, 4}}
		if err := mdat.Encode(&prog); err != nil {
			t.Fatalf("encode mdat: %v", err)
		}

		err := decryptMP4Stream(bytes.NewReader(prog.Bytes()), key, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "file is not fragmented") {
			t.Fatalf("got err=%v, want 'file is not fragmented'", err)
		}
	})
}

// repeatingFragmentReader streams initBytes once followed by repeatCount copies
// of fragBytes without materializing the full stream in memory.
type repeatingFragmentReader struct {
	initBytes   []byte
	fragBytes   []byte
	repeatCount int
	sentInit    bool
	remaining   int
	cur         []byte
}

func newRepeatingFragmentReader(initBytes, fragBytes []byte, repeatCount int) *repeatingFragmentReader {
	return &repeatingFragmentReader{
		initBytes:   initBytes,
		fragBytes:   fragBytes,
		repeatCount: repeatCount,
		remaining:   repeatCount,
		cur:         initBytes,
	}
}

func (r *repeatingFragmentReader) Read(p []byte) (int, error) {
	for len(r.cur) == 0 {
		if !r.sentInit {
			r.sentInit = true
		}
		if r.remaining <= 0 {
			return 0, io.EOF
		}
		r.remaining--
		r.cur = r.fragBytes
	}
	n := copy(p, r.cur)
	r.cur = r.cur[n:]
	return n, nil
}

// memTrackingWriter hashes everything written to it while periodically sampling
// runtime.MemStats.HeapAlloc without forcing GC, proving Go's normal GC keeps
// memory bounded during streaming decryption.
type memTrackingWriter struct {
	hash         io.Writer
	written      int64
	nextSampleAt int64
	sampleStep   int64
	peakHeap     uint64
}

func (w *memTrackingWriter) Write(p []byte) (int, error) {
	n, err := w.hash.Write(p)
	w.written += int64(n)
	if w.written >= w.nextSampleAt {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		if ms.HeapAlloc > w.peakHeap {
			w.peakHeap = ms.HeapAlloc
		}
		w.nextSampleAt += w.sampleStep
	}
	return n, err
}

func TestDecryptMP4StreamBoundedMemory(t *testing.T) {
	testdataDir := filepath.Join(gowidevineModDir(t), "testdata", "mp4")
	encBytes, err := os.ReadFile(filepath.Join(testdataDir, "cenc_enc.mp4"))
	if err != nil {
		t.Fatalf("read cenc_enc.mp4: %v", err)
	}
	decBytes, err := os.ReadFile(filepath.Join(testdataDir, "cenc_dec.mp4"))
	if err != nil {
		t.Fatalf("read cenc_dec.mp4: %v", err)
	}
	key := mustDecodeHex(t, "63cb5f7184dd4b689a5c5ff11ee6a328")

	encInit, encFrags, kid := splitInitAndFragments(t, encBytes)
	decInit, decFrags, _ := splitInitAndFragments(t, decBytes)

	// Repeat real encrypted fragments to stream >= 100 MiB through decryptMP4.
	const targetInputBytes = 100 * 1024 * 1024
	repeats := targetInputBytes/len(encFrags) + 1
	totalInputBytes := int64(len(encInit)) + int64(repeats)*int64(len(encFrags))

	// Compute expected SHA-256 of the full decrypted stream without buffering it.
	expectedHash := sha256.New()
	expectedHash.Write(decInit)
	for i := 0; i < repeats; i++ {
		expectedHash.Write(decFrags)
	}
	wantSum := expectedHash.Sum(nil)

	// Establish baseline heap before streaming.
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	actualHash := sha256.New()
	tracker := &memTrackingWriter{
		hash:         actualHash,
		nextSampleAt: 5 * 1024 * 1024,
		sampleStep:   5 * 1024 * 1024,
	}

	reader := newRepeatingFragmentReader(encInit, encFrags, repeats)
	keys := []*widevine.Key{
		{Type: widevinepb.License_KeyContainer_CONTENT, ID: kid, Key: key},
	}
	if err := decryptMP4(encInit, reader, keys, tracker); err != nil {
		t.Fatalf("decryptMP4 on %d MiB stream failed: %v", totalInputBytes/(1024*1024), err)
	}

	gotSum := actualHash.Sum(nil)
	if !bytes.Equal(gotSum, wantSum) {
		t.Fatalf("streamed 100MiB decryption SHA-256 mismatch: got %x, want %x", gotSum, wantSum)
	}

	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	var peakDelta uint64
	if tracker.peakHeap > before.HeapAlloc {
		peakDelta = tracker.peakHeap - before.HeapAlloc
	}
	t.Logf("streamed input=%d MiB output=%d MiB baselineHeap=%.2f MiB peakUnforcedHeap=%.2f MiB peakDelta=%.2f MiB afterGCHeap=%.2f MiB",
		totalInputBytes/(1024*1024),
		tracker.written/(1024*1024),
		float64(before.HeapAlloc)/(1024*1024),
		float64(tracker.peakHeap)/(1024*1024),
		float64(peakDelta)/(1024*1024),
		float64(after.HeapAlloc)/(1024*1024),
	)

	// Even without forcing GC during streaming, peak HeapAlloc delta for a
	// 100+ MiB stream must stay small (not proportional to stream size).
	const maxAllowedDelta = 24 * 1024 * 1024
	if peakDelta > maxAllowedDelta {
		t.Fatalf("peak HeapAlloc delta %.2f MiB exceeded limit %.2f MiB for %d MiB stream",
			float64(peakDelta)/(1024*1024), float64(maxAllowedDelta)/(1024*1024), totalInputBytes/(1024*1024))
	}
}

func TestGetWidevineDeviceClosesWVDFile(t *testing.T) {
	wvdSrc := filepath.Join(gowidevineModDir(t), "testdata", "device", "test.wvd")
	raw, err := os.ReadFile(wvdSrc)
	if err != nil {
		t.Fatalf("read test.wvd: %v", err)
	}

	dir := t.TempDir()
	wvdPath := filepath.Join(dir, "device.wvd")
	if err := os.WriteFile(wvdPath, raw, 0o600); err != nil {
		t.Fatalf("write temp wvd: %v", err)
	}

	t.Chdir(dir)

	dev, err := getWidevineDevice()
	if err != nil {
		t.Fatalf("getWidevineDevice failed: %v", err)
	}
	if dev == nil {
		t.Fatal("getWidevineDevice returned nil device")
	}

	// On Windows, removing the file fails with a sharing violation if
	// getWidevineDevice leaked the open *os.File handle.
	if err := os.Remove(wvdPath); err != nil {
		t.Fatalf("remove device.wvd after getWidevineDevice (leaked file handle?): %v", err)
	}
}

func BenchmarkDecryptMP4Stream(b *testing.B) {
	testdataDir := filepath.Join(gowidevineModDir(b), "testdata", "mp4")
	encBytes, err := os.ReadFile(filepath.Join(testdataDir, "cenc_enc.mp4"))
	if err != nil {
		b.Fatalf("read cenc_enc.mp4: %v", err)
	}
	key := mustDecodeHex(b, "63cb5f7184dd4b689a5c5ff11ee6a328")
	encInit, encFrags, _ := splitInitAndFragments(b, encBytes)

	// ~20 MiB per iteration.
	repeats := (20*1024*1024)/len(encFrags) + 1
	totalBytes := int64(len(encInit)) + int64(repeats)*int64(len(encFrags))

	b.SetBytes(totalBytes)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := newRepeatingFragmentReader(encInit, encFrags, repeats)
		if err := decryptMP4Stream(r, key, io.Discard); err != nil {
			b.Fatalf("decryptMP4Stream: %v", err)
		}
	}
}
