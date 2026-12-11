package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/iyear/gowidevine"
	"github.com/iyear/gowidevine/widevinepb"
)

// deviceSecurityLabel renders a Widevine security level the way people talk
// about it: L1 is hardware-backed, L3 is the software-only tier Crunchyroll
// accepts.
func deviceSecurityLabel(level uint8) string {
	switch level {
	case 1:
		return "L1"
	case 2:
		return "L2"
	case 3:
		return "L3"
	default:
		return fmt.Sprintf("L%d", level)
	}
}

// deviceTypeLabel renders the WVD type byte.
func deviceTypeLabel(t uint8) string {
	switch t {
	case 1:
		return "CHROME"
	case 2:
		return "ANDROID"
	default:
		return fmt.Sprintf("type%d", t)
	}
}

// wvdHeader is the fixed prefix of a WVD version 2 container:
//
//	signature(3) "WVD"  version(1)  type(1)  security_level(1)  flags(1)
//	private_key_len(2)  private_key  client_id_len(2)  client_id
type wvdHeader struct {
	Version       uint8
	Type          uint8
	SecurityLevel uint8
	PrivateKeyLen int
	ClientIDLen   int
	StructOK      bool
}

// parseWVDHeader validates the container layout without touching any crypto, so
// a truncated or non-v2 file is reported before an expensive license round-trip.
func parseWVDHeader(raw []byte) wvdHeader {
	var h wvdHeader
	if len(raw) < 9 || string(raw[0:3]) != "WVD" {
		return h
	}
	h.Version = raw[3]
	h.Type = raw[4]
	h.SecurityLevel = raw[5]
	if h.Version != 2 {
		return h
	}

	h.PrivateKeyLen = int(raw[7])<<8 | int(raw[8])
	keyEnd := 9 + h.PrivateKeyLen
	if keyEnd+2 > len(raw) {
		return h
	}
	h.ClientIDLen = int(raw[keyEnd])<<8 | int(raw[keyEnd+1])
	if keyEnd+2+h.ClientIDLen != len(raw) {
		return h
	}

	h.StructOK = true
	return h
}

// checkResult is one machine-readable verdict line produced by -check.
type checkResult struct {
	Check  string         `json:"check"`
	OK     bool           `json:"ok"`
	Detail string         `json:"detail,omitempty"`
	Error  string         `json:"error,omitempty"`
	Fields map[string]any `json:"fields,omitempty"`
}

// emitCheck prints a check result as JSON when -json-progress is set, and as a
// human-readable line otherwise.
func emitCheck(r checkResult) {
	if jsonProgress {
		fields := map[string]any{
			"check": r.Check,
			"ok":    r.OK,
		}
		if r.Detail != "" {
			fields["detail"] = r.Detail
		}
		if r.Error != "" {
			fields["error"] = r.Error
		}
		for key, value := range r.Fields {
			fields[key] = value
		}
		emit("check", fields)
		return
	}

	mark := "OK  "
	if !r.OK {
		mark = "FAIL"
	}
	line := fmt.Sprintf("[%s] %s", mark, r.Check)
	if r.Detail != "" {
		line += ": " + r.Detail
	}
	if r.Error != "" {
		line += " -- " + r.Error
	}
	fmt.Println(line)
	for _, key := range sortedKeys(r.Fields) {
		fmt.Printf("       %s = %v\n", key, r.Fields[key])
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// checkDevice reports what can be learned about the Widevine device without
// contacting any server: container layout, declared security level, certificate
// serial, and whether the private key actually parses. The device path must come
// from -wvd so the check never silently inspects an unexpected file.
func checkDevice() (ok bool) {
	if devicePathOverride == "" {
		emitCheck(checkResult{
			Check:  "device",
			OK:     false,
			Error:  "no device path given",
			Detail: "pass -wvd <path to .wvd or client_id.bin>",
		})
		return false
	}

	path := devicePathOverride
	info, err := os.Stat(path)
	if err != nil {
		emitCheck(checkResult{
			Check:  "device",
			OK:     false,
			Error:  err.Error(),
			Detail: "check the path passed to -wvd",
		})
		return false
	}
	if info.IsDir() {
		emitCheck(checkResult{
			Check:  "device",
			OK:     false,
			Error:  path + " is a directory",
			Detail: "point -wvd at the device file itself",
		})
		return false
	}

	// The container layout can only be validated for .wvd; the client_id.bin
	// pair is opaque until gowidevine parses it.
	if !strings.EqualFold(filepath.Ext(path), ".wvd") {
		emitCheck(checkResult{
			Check:  "device",
			OK:     true,
			Detail: "key pair file (layout checked on load)",
			Fields: map[string]any{"file": path, "size_bytes": info.Size()},
		})
		return true
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		emitCheck(checkResult{Check: "device", OK: false, Error: err.Error()})
		return false
	}

	sum := sha256.Sum256(raw)
	header := parseWVDHeader(raw)
	fields := map[string]any{
		"file":           path,
		"size_bytes":     info.Size(),
		"sha256":         hex.EncodeToString(sum[:]),
		"wvd_version":    header.Version,
		"device_type":    deviceTypeLabel(header.Type),
		"security_level": deviceSecurityLabel(header.SecurityLevel),
		"private_key_b":  header.PrivateKeyLen,
		"client_id_b":    header.ClientIDLen,
		"struct_ok":      header.StructOK,
	}

	if !header.StructOK {
		emitCheck(checkResult{
			Check:  "device",
			OK:     false,
			Error:  "container layout is invalid (truncated, or not WVD v2)",
			Fields: fields,
		})
		return false
	}

	// A name that advertises L3 while the header says L1 has burned people
	// before: the security level that matters is the one inside the file.
	if strings.Contains(strings.ToLower(path), "l3") && header.SecurityLevel == 1 {
		fields["warning"] = "filename says l3 but header declares L1"
	}

	emitCheck(checkResult{
		Check:  "device",
		OK:     true,
		Detail: fmt.Sprintf("%s, %s, %d bytes", deviceTypeLabel(header.Type), deviceSecurityLabel(header.SecurityLevel), info.Size()),
		Fields: fields,
	})
	return true
}

// describeDevice returns identifying fields from a loaded device: system ID,
// declared certificate security level, certificate creation time, and any
// client info the provisioning blob carries.
func describeDevice(device *widevine.Device) map[string]any {
	fields := map[string]any{}

	cert := device.DrmCertificate()
	if cert != nil {
		if cert.SystemId != nil {
			fields["system_id"] = *cert.SystemId
		}
		if cert.SerialNumber != nil {
			fields["cert_serial"] = hex.EncodeToString(cert.SerialNumber)
		}
		if cert.CreationTimeSeconds != nil {
			created := time.Unix(int64(*cert.CreationTimeSeconds), 0).UTC()
			fields["cert_created"] = created.Format("2006-01-02")
			fields["cert_age_days"] = int(time.Since(created).Hours() / 24)
		}
		if cert.ExpirationTimeSeconds != nil && *cert.ExpirationTimeSeconds > 0 {
			fields["cert_expires"] = time.Unix(int64(*cert.ExpirationTimeSeconds), 0).UTC().Format("2006-01-02")
		}
		if cert.Algorithm != nil {
			fields["cert_algorithm"] = cert.Algorithm.String()
		}
	}

	if clientID := device.ClientID(); clientID != nil {
		for _, kv := range clientID.ClientInfo {
			if kv == nil {
				continue
			}
			name, value := kv.GetName(), kv.GetValue()
			switch name {
			case "company_name":
				fields["company"] = value
			case "model_name":
				fields["model"] = value
			case "build_info":
				fields["build"] = value
			}
		}
		if len(clientID.VmpData) == 0 {
			fields["vmp"] = "absent"
		} else {
			fields["vmp"] = fmt.Sprintf("%d bytes", len(clientID.VmpData))
		}
	}

	return fields
}

// checkDeviceLoadable loads the device through gowidevine, which catches a
// corrupt private key or an unparsable client ID that the header alone cannot.
func checkDeviceLoadable() bool {
	device, err := getWidevineDevice()
	if err != nil {
		emitCheck(checkResult{Check: "device_load", OK: false, Error: err.Error()})
		return false
	}
	if device == nil {
		emitCheck(checkResult{Check: "device_load", OK: false, Error: "no device files found"})
		return false
	}

	fields := describeDevice(device)
	detail := "loaded"
	if level, ok := fields["system_id"]; ok {
		detail = fmt.Sprintf("system_id %v", level)
	}
	emitCheck(checkResult{Check: "device_load", OK: true, Detail: detail, Fields: fields})
	return true
}

// postChallenge sends a license challenge to an arbitrary endpoint. It is kept
// separate from sendChallenge (which is Crunchyroll-specific and needs a content
// ID and video token) so the device can be validated without a subscription.
func postChallenge(endpoint string, challenge []byte) ([]byte, error) {
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(challenge))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64; rv:147.0) Gecko/20100101 Firefox/147.0")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("license endpoint returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if len(body) == 0 {
		return nil, errors.New("license endpoint returned an empty body")
	}
	return body, nil
}

// mustBase64 decodes a constant base64 string, panicking only on a programming
// error (the value is a literal checked into this file).
func mustBase64(s string) []byte {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		panic("invalid base64 literal: " + err.Error())
	}
	return raw
}

// runChecks executes the requested device checks in order and reports whether
// all of them passed. Checks stop at the first failure so a broken container
// doesn't also produce a misleading license error. A device path is mandatory:
// -check never guesses which file to inspect.
func runChecks(withLicense bool) bool {
	if devicePathOverride == "" {
		emitCheck(checkResult{
			Check:  "device",
			OK:     false,
			Error:  "-check requires -wvd <path>",
			Detail: "name the device file explicitly, e.g. -wvd D:\\h\\device.wvd",
		})
		return false
	}
	if !checkDevice() {
		return false
	}
	if !checkDeviceLoadable() {
		return false
	}
	if withLicense && !checkLicense() {
		return false
	}
	return true
}

// tokenClaims is the subset of an access token's JWT payload that says who the
// cookie belongs to and what it is entitled to. The GUI shows these so a user
// learns about a missing premium entitlement before queueing a long season.
type tokenClaims struct {
	Exp         int64    `json:"exp"`
	Benefits    []string `json:"benefits"`
	Country     string   `json:"country"`
	ProfileType string   `json:"profile_type"`
	UserID      string   `json:"etp_user_id"`
}

// decodeTokenClaims reads an access token's payload without verifying the
// signature. Displaying claims is safe; the server is what actually enforces
// them, and a forged token would fail on the first API call anyway.
func decodeTokenClaims(tok string) (*tokenClaims, error) {
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		return nil, errors.New("token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, err
	}
	var claims tokenClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, err
	}
	return &claims, nil
}

// checkAuth reports what the already-issued access token says about the account.
// main() performs the cookie exchange once and stores the result in the package
// token, so this neither re-authenticates nor downloads anything.
func checkAuth() bool {
	if token == "" {
		emitCheck(checkResult{
			Check:  "auth",
			OK:     false,
			Error:  "no access token available",
			Detail: "the cookie exchange did not produce a token",
		})
		return false
	}

	fields := map[string]any{"token_len": len(token)}
	detail := "cookie accepted"
	if claims, err := decodeTokenClaims(token); err == nil {
		if claims.Country != "" {
			fields["country"] = claims.Country
		}
		if claims.ProfileType != "" {
			fields["profile_type"] = claims.ProfileType
		}
		if claims.UserID != "" {
			fields["user_id"] = claims.UserID
		}
		// No benefits means the account is not entitled to premium content,
		// which is what every Crunchyroll playback call requires.
		premium := len(claims.Benefits) > 0
		fields["premium"] = premium
		if premium {
			fields["benefits"] = strings.Join(claims.Benefits, ", ")
			detail = "cookie accepted, premium account"
		} else {
			detail = "cookie accepted, but the token lists no premium benefits"
		}
		if claims.Exp > 0 {
			expires := time.Unix(claims.Exp, 0)
			fields["access_expires"] = expires.UTC().Format(time.RFC3339)
			fields["access_expires_in_s"] = int(time.Until(expires).Seconds())
		}
	}

	emitCheck(checkResult{Check: "auth", OK: true, Detail: detail, Fields: fields})
	return true
}

// sniffErrors maps a licence failure onto a verdict the user can act on, since
// the raw messages from the CDM and the HTTP layer are not self-explanatory.
func sniffErrors(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	switch {
	case errors.Is(err, errFFmpegNotFound):
		return "ffmpeg missing"
	case strings.Contains(msg, "invalid signature"):
		return "device rejected: license response signature did not verify (wrong or rotated key)"
	case strings.Contains(msg, "decrypt session key"):
		return "device rejected: server would not encrypt a session key for it (likely revoked)"
	case strings.Contains(msg, "no license key found"):
		return "device works but the license carried no matching content key"
	default:
		return msg
	}
}

// testPSSH is the well-known Widevine test asset (Big Buck Bunny) used by
// public license endpoints. It only ever validates the device against a
// throwaway key, never against real content.
const testPSSH = "AAAAW3Bzc2gAAAAA7e+LqXnWSs6jyCfc1R0h7QAAADsIARIQ62dqu8s0Xpa7z2FmMPGj2hoNd2lkZXZpbmVfdGVzdCIQZmtqM2xqYVNkZmFsa3IzaioCSEQyAA=="

// testLicenseURL is a public endpoint that issues keys for testPSSH without
// authentication. It exists to prove a CDM can complete a challenge/response
// round trip; it says nothing about whether a given provider accepts the device.
var testLicenseURL = "https://cwip-shaka-proxy.appspot.com/no_auth"

// checkLicense challenges a public Widevine license server with the loaded
// device. A full round trip (challenge signed, response parsed, content key
// recovered) is the only proof that the private key in the device still works.
func checkLicense() bool {
	device, err := getWidevineDevice()
	if err != nil {
		emitCheck(checkResult{Check: "license", OK: false, Error: err.Error()})
		return false
	}
	if device == nil {
		emitCheck(checkResult{Check: "license", OK: false, Error: "no device files found"})
		return false
	}

	pssh, err := widevine.NewPSSH(mustBase64(testPSSH))
	if err != nil {
		emitCheck(checkResult{Check: "license", OK: false, Error: "build PSSH: " + err.Error()})
		return false
	}

	cdm := widevine.NewCDM(device)
	challenge, parseLicense, err := cdm.GetLicenseChallenge(pssh, widevinepb.LicenseType_STREAMING, false)
	if err != nil {
		emitCheck(checkResult{
			Check:  "license",
			OK:     false,
			Error:  "build challenge: " + err.Error(),
			Detail: sniffErrors(err),
		})
		return false
	}

	started := time.Now()
	response, err := postChallenge(testLicenseURL, challenge)
	elapsed := time.Since(started)
	if err != nil {
		emitCheck(checkResult{
			Check:  "license",
			OK:     false,
			Error:  err.Error(),
			Detail: sniffErrors(err),
			Fields: map[string]any{"endpoint": testLicenseURL},
		})
		return false
	}

	keys, err := parseLicense(response)
	if err != nil {
		emitCheck(checkResult{
			Check:  "license",
			OK:     false,
			Error:  err.Error(),
			Detail: sniffErrors(err),
			Fields: map[string]any{"endpoint": testLicenseURL, "response_bytes": len(response)},
		})
		return false
	}

	contentKeys := 0
	for _, key := range keys {
		if key.Type == widevinepb.License_KeyContainer_CONTENT {
			contentKeys++
		}
	}
	emitCheck(checkResult{
		Check:  "license",
		OK:     true,
		Detail: fmt.Sprintf("%d keys (%d content) in %dms", len(keys), contentKeys, elapsed.Milliseconds()),
		Fields: map[string]any{
			"endpoint":       testLicenseURL,
			"response_bytes": len(response),
			"elapsed_ms":     elapsed.Milliseconds(),
			"content_keys":   contentKeys,
		},
	})
	return true
}
