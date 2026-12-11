package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/iyear/gowidevine"
	"github.com/iyear/gowidevine/widevinepb"
	"github.com/unki2aut/go-mpd"
)

// widevineSystemID is the Widevine DRM system ID, used to tag PSSH boxes.
var widevineSystemID = mp4.UUID{0xed, 0xef, 0x8b, 0xa9, 0x79, 0xd6, 0x4a, 0xce, 0xa3, 0xc8, 0x27, 0xdc, 0xd5, 0x1d, 0x21, 0xed}

// widevineSchemeSuffix identifies the Widevine ContentProtection element in an
// MPD by its schemeIdUri.
const widevineSchemeSuffix = "edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"

// psshFromProtections returns the Widevine PSSH carried by a list of
// ContentProtection elements, falling back to the first PSSH if none of them is
// explicitly Widevine. Crunchyroll also lists a PlayReady/common system ID
// (9a04f079-9840-4286-ab92-e65be0885f95) alongside Widevine, so the first PSSH
// is not always the right one.
func psshFromProtections(protections []mpd.Descriptor) *string {
	var fallback *string
	for _, contentProtection := range protections {
		if contentProtection.CencPSSH == nil {
			continue
		}
		if contentProtection.SchemeIDURI != nil && strings.Contains(*contentProtection.SchemeIDURI, widevineSchemeSuffix) {
			return contentProtection.CencPSSH
		}
		if fallback == nil {
			fallback = contentProtection.CencPSSH
		}
	}
	return fallback
}

// getPssh finds the PSSH in the MPD manifest. Crunchyroll serves two manifest
// shapes: one puts ContentProtection on the AdaptationSet, the other on each
// Representation, so both are searched. The Widevine PSSH is preferred.
func getPssh(m *mpd.MPD) *string {
	if len(m.Period) == 0 {
		return nil
	}
	for _, set := range m.Period[0].AdaptationSets {
		if set == nil {
			continue
		}
		if pssh := psshFromProtections(set.ContentProtections); pssh != nil {
			return pssh
		}
		for _, representation := range set.Representations {
			if pssh := psshFromProtections(representation.ContentProtections); pssh != nil {
				return pssh
			}
		}
	}
	return nil
}

// toWidevinePssh rewrites a PSSH box so its system ID is Widevine's. Crunchyroll
// now serves the Widevine PSSH data inside a box tagged with the PlayReady/common
// system ID, which gowidevine's NewPSSH rejects. The payload itself is left
// untouched; only the system ID field is normalized.
func toWidevinePssh(pssh []byte) ([]byte, error) {
	box, err := mp4.DecodeBox(0, bytes.NewReader(pssh))
	if err != nil {
		return nil, fmt.Errorf("decode PSSH box: %w", err)
	}
	psshBox, ok := box.(*mp4.PsshBox)
	if !ok {
		return nil, fmt.Errorf("box is a %s instead of a PSSH", box.Type())
	}
	if bytes.Equal(psshBox.SystemID, widevineSystemID) {
		return pssh, nil
	}

	psshBox.SystemID = widevineSystemID
	var buf bytes.Buffer
	if err := psshBox.Encode(&buf); err != nil {
		return nil, fmt.Errorf("encode PSSH box: %w", err)
	}
	return buf.Bytes(), nil
}

type CrunchyrollWidevineLicenseResponse struct {
	License string `json:"license"`
}

func sendChallenge(contentId, videoToken string, challenge []byte) ([]byte, error) {
	req, err := http.NewRequest(http.MethodPost, "https://www.crunchyroll.com/license/v1/license/widevine", bytes.NewReader(challenge))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Cr-Content-Id", contentId)
	req.Header.Set("X-Cr-Video-Token", videoToken)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Origin", "https://static.crunchyroll.com")
	req.Header.Set("Referer", "https://static.crunchyroll.com/")
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64; rv:147.0) Gecko/20100101 Firefox/147.0")
	resp, err := DoRequest(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// Parse JSON response
	res, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var result CrunchyrollWidevineLicenseResponse
	if err = json.Unmarshal(res, &result); err != nil {
		return nil, err
	}

	decoded, err := base64.StdEncoding.DecodeString(result.License)
	if err != nil {
		return nil, err
	}

	return decoded, nil
}

func getWidevineDevice() (*widevine.Device, error) {
	var clientID []byte
	var privateKey []byte
	files, _ := os.ReadDir(".")
	for _, file := range files {
		if strings.HasSuffix(file.Name(), ".wvd") {
			wvd, err := os.Open(file.Name())
			if err != nil {
				return nil, err
			}
			defer wvd.Close()

			return widevine.NewDevice(widevine.FromWVD(wvd))
		} else if file.Name() == "client_id.bin" {
			f, err := os.Open("client_id.bin")
			if err != nil {
				return nil, err
			}
			defer f.Close()

			clientID, err = io.ReadAll(f)
		} else if file.Name() == "private_key.pem" {
			f, err := os.Open("private_key.pem")
			if err != nil {
				return nil, err
			}
			defer f.Close()

			privateKey, err = io.ReadAll(f)
			break
		}
	}

	if len(clientID) > 0 && len(privateKey) > 0 {
		return widevine.NewDevice(widevine.FromRaw(clientID, privateKey))
	}

	return nil, nil
}

func getLicense(psshData, contentId, videoToken string) ([]*widevine.Key, error) {
	device, err := getWidevineDevice()
	if err != nil {
		return nil, err
	}
	if device == nil {
		return nil, errors.New("no widevine device provided. You either need:\n- a \".wvd\" file,\n- or \"client_id.bin\" and \"private_key.pem\" files.\nI'm not sharing links for obvious reasons, but search \"ready to use cdms\" on Google :)\n")
	}
	cdm := widevine.NewCDM(device)
	decodedPssh, err := base64.StdEncoding.DecodeString(psshData)
	if err != nil {
		return nil, err
	}
	normalizedPssh, err := toWidevinePssh(decodedPssh)
	if err != nil {
		return nil, err
	}
	pssh, err := widevine.NewPSSH(normalizedPssh)
	if err != nil {
		return nil, err
	}

	challenge, parseLicense, err := cdm.GetLicenseChallenge(pssh, widevinepb.LicenseType_AUTOMATIC, false)
	if err != nil {
		return nil, err
	}
	resp, err := sendChallenge(contentId, videoToken, challenge)
	if err != nil {
		return nil, err
	}
	keys, err := parseLicense(resp)
	if err != nil {
		return nil, err
	}

	return keys, nil
}

// decryptStreamBufSize is the buffered I/O size used while streaming fragmented
// MP4 boxes during decryption.
const decryptStreamBufSize = 64 * 1024

// selectContentKey parses initData and returns the Widevine content key whose
// ID matches an encrypted track's default KID.
func selectContentKey(initData []byte, licenseKeys []*widevine.Key) ([]byte, error) {
	init, err := mp4.DecodeFile(bytes.NewReader(initData))
	if err != nil {
		return nil, fmt.Errorf("decode MP4 init segment: %w", err)
	}
	if init.Init == nil {
		return nil, errors.New("MP4 has no initialization segment")
	}

	decryptInfo, err := mp4.DecryptInit(init.Init)
	if err != nil {
		return nil, fmt.Errorf("read MP4 encryption info: %w", err)
	}

	var unmatched []string
	for _, track := range decryptInfo.TrackInfos {
		if track.Sinf == nil || track.Sinf.Schi == nil || track.Sinf.Schi.Tenc == nil {
			continue
		}
		kid := track.Sinf.Schi.Tenc.DefaultKID
		// Match this track's KID with a content key returned by the license.
		for _, key := range licenseKeys {
			if key.Type == widevinepb.License_KeyContainer_CONTENT && bytes.Equal(key.ID, kid) {
				return key.Key, nil
			}
		}
		// Keep looking: a later track may still match a key in the license.
		unmatched = append(unmatched, fmt.Sprintf("%x", kid))
	}

	if len(unmatched) > 0 {
		return nil, fmt.Errorf("no license key found for MP4 KID(s) %s", strings.Join(unmatched, ", "))
	}
	return nil, errors.New("MP4 has no encrypted tracks")
}

func isFragmentedMoov(moov *mp4.MoovBox) bool {
	if moov == nil || moov.Trak == nil ||
		moov.Trak.Mdia == nil || moov.Trak.Mdia.Minf == nil ||
		moov.Trak.Mdia.Minf.Stbl == nil || moov.Trak.Mdia.Minf.Stbl.Stts == nil {
		return false
	}
	return len(moov.Trak.Mdia.Minf.Stbl.Stts.SampleCount) == 0
}

// decryptMP4Stream decrypts a fragmented MP4 box-by-box from r to w without
// loading the whole file into memory. Peak heap stays O(single fragment)
// regardless of total media length, supporting CENC, CBCS, and unencrypted
// fragments (no senc box in traf).
func decryptMP4Stream(r io.Reader, key []byte, w io.Writer) error {
	br := bufio.NewReaderSize(r, decryptStreamBufSize)
	bw := bufio.NewWriterSize(w, decryptStreamBufSize)

	var (
		boxStartPos    uint64
		ftyp           *mp4.FtypBox
		initDone       bool
		sawNonFragMoov bool
		decryptInfo    mp4.DecryptInfo
		pendingMoof    *mp4.MoofBox
		mdatBuf        []byte
	)

	for {
		hdr, err := mp4.DecodeHeader(br)
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("decode box header at pos %d: %w", boxStartPos, err)
		}

		payloadLen := hdr.Size - uint64(hdr.Hdrlen)

		if pendingMoof != nil && hdr.Name != "mdat" {
			return fmt.Errorf("does not support %s between moof and mdat", hdr.Name)
		}

		switch hdr.Name {
		case "ftyp":
			box, err := mp4.DecodeFtyp(hdr, boxStartPos, br)
			if err != nil {
				return fmt.Errorf("decode ftyp at pos %d: %w", boxStartPos, err)
			}
			if !initDone {
				ftyp = box.(*mp4.FtypBox)
			}

		case "moov":
			box, err := mp4.DecodeMoov(hdr, boxStartPos, br)
			if err != nil {
				return fmt.Errorf("decode moov at pos %d: %w", boxStartPos, err)
			}
			if initDone {
				break
			}
			moov := box.(*mp4.MoovBox)
			if !isFragmentedMoov(moov) {
				sawNonFragMoov = true
				break
			}
			if moov.Mvex == nil {
				return errors.New("moov box has no mvex box")
			}

			initSeg := mp4.NewMP4Init()
			if ftyp != nil {
				initSeg.AddChild(ftyp)
				ftyp = nil
			}
			initSeg.AddChild(moov)

			decryptInfo, err = mp4.DecryptInit(initSeg)
			if err != nil {
				return fmt.Errorf("failed to decrypt init: %w", err)
			}
			if err = initSeg.Encode(bw); err != nil {
				return fmt.Errorf("failed to write init: %w", err)
			}
			initDone = true

		case "styp":
			if !initDone {
				return errors.New("no init part of file")
			}
			box, err := mp4.DecodeStyp(hdr, boxStartPos, br)
			if err != nil {
				return fmt.Errorf("decode styp at pos %d: %w", boxStartPos, err)
			}
			if err = box.Encode(bw); err != nil {
				return fmt.Errorf("failed to encode styp: %w", err)
			}

		case "emsg":
			if !initDone {
				return errors.New("no init part of file")
			}
			box, err := mp4.DecodeEmsg(hdr, boxStartPos, br)
			if err != nil {
				return fmt.Errorf("decode emsg at pos %d: %w", boxStartPos, err)
			}
			if err = box.Encode(bw); err != nil {
				return fmt.Errorf("failed to encode emsg: %w", err)
			}

		case "moof":
			if !initDone {
				return errors.New("no init part of file")
			}
			box, err := mp4.DecodeMoof(hdr, boxStartPos, br)
			if err != nil {
				return fmt.Errorf("decode moof at pos %d: %w", boxStartPos, err)
			}
			moof := box.(*mp4.MoofBox)
			if moof.Traf == nil {
				return fmt.Errorf("moof at pos %d has no traf box", boxStartPos)
			}
			for _, traf := range moof.Trafs {
				if traf.Tfhd == nil {
					return fmt.Errorf("traf in moof at pos %d has no tfhd box", boxStartPos)
				}
			}
			pendingMoof = moof

		case "mdat":
			if !initDone {
				if sawNonFragMoov {
					return errors.New("file is not fragmented")
				}
				return errors.New("no init part of file")
			}
			if pendingMoof == nil {
				return fmt.Errorf("unexpected mdat without preceding moof at pos %d", boxStartPos)
			}
			if payloadLen > uint64(math.MaxInt) {
				return fmt.Errorf("mdat payload too large (%d bytes) at pos %d", payloadLen, boxStartPos)
			}
			n := int(payloadLen)
			if cap(mdatBuf) < n {
				mdatBuf = make([]byte, n)
			} else {
				mdatBuf = mdatBuf[:n]
			}
			if _, err := io.ReadFull(br, mdatBuf); err != nil {
				return fmt.Errorf("decode mdat at pos %d: %w", boxStartPos, err)
			}

			mdat := &mp4.MdatBox{
				StartPos:  boxStartPos,
				Data:      mdatBuf,
				LargeSize: hdr.Hdrlen > 8,
			}
			frag := &mp4.Fragment{StartPos: pendingMoof.StartPos}
			frag.AddChild(pendingMoof)
			frag.AddChild(mdat)
			pendingMoof = nil

			if err := mp4.DecryptFragment(frag, decryptInfo, key); err != nil {
				if err.Error() != "no senc box in traf" {
					return fmt.Errorf("failed to decrypt fragment: %w", err)
				}
			}
			if err := frag.Encode(bw); err != nil {
				return fmt.Errorf("failed to encode fragment: %w", err)
			}

		default:
			// Drop top-level boxes not emitted in decrypted fragmented output
			// (such as sidx whose byte offsets are invalidated after moof
			// shrinks, free/skip padding, mfra, or prft) without allocating.
			if payloadLen > math.MaxInt64 {
				return fmt.Errorf("skip %s box at pos %d: payload too large (%d bytes)", hdr.Name, boxStartPos, payloadLen)
			}
			if payloadLen > 0 {
				if _, err := io.CopyN(io.Discard, br, int64(payloadLen)); err != nil {
					return fmt.Errorf("skip %s box at pos %d: %w", hdr.Name, boxStartPos, err)
				}
			}
		}

		boxStartPos += hdr.Size
	}

	if pendingMoof != nil {
		return errors.New("mdat not set in fragment")
	}
	if !initDone {
		if sawNonFragMoov {
			return errors.New("file is not fragmented")
		}
		return errors.New("no init part of file")
	}

	if err := bw.Flush(); err != nil {
		return fmt.Errorf("flush output: %w", err)
	}
	return nil
}

// decryptMP4 decrypts a fragmented MP4 read from media, choosing the content
// key whose ID matches the track's KID. gowidevine's DecryptMP4Auto instead
// uses the first content key in the license, which decrypts to garbage when the
// license carries a separate key per track.
//
// initData is the initialization segment on its own. The KID lives there, so
// the key can be selected without reading the media.
func decryptMP4(initData []byte, media io.Reader, licenseKeys []*widevine.Key, output io.Writer) error {
	key, err := selectContentKey(initData, licenseKeys)
	if err != nil {
		return err
	}
	return decryptMP4Stream(media, key, output)
}
