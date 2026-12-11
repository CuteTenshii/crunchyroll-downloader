package main

import (
	"os"
	"path/filepath"
	"testing"
)

// buildWVD assembles a minimal but structurally valid WVD v2 container.
func buildWVD(version, devType, seclevel byte, key, clientID []byte) []byte {
	out := []byte{'W', 'V', 'D', version, devType, seclevel, 0x00}
	out = append(out, byte(len(key)>>8), byte(len(key)))
	out = append(out, key...)
	out = append(out, byte(len(clientID)>>8), byte(len(clientID)))
	out = append(out, clientID...)
	return out
}

func TestParseWVDHeaderValid(t *testing.T) {
	raw := buildWVD(2, 2, 1, []byte("0123456789"), []byte("clientid"))
	h := parseWVDHeader(raw)

	if !h.StructOK {
		t.Fatal("StructOK = false, want true")
	}
	if h.Version != 2 || h.Type != 2 || h.SecurityLevel != 1 {
		t.Errorf("header = v%d t%d sl%d, want v2 t2 sl1", h.Version, h.Type, h.SecurityLevel)
	}
	if h.PrivateKeyLen != 10 {
		t.Errorf("PrivateKeyLen = %d, want 10", h.PrivateKeyLen)
	}
	if h.ClientIDLen != 8 {
		t.Errorf("ClientIDLen = %d, want 8", h.ClientIDLen)
	}
}

func TestParseWVDHeaderRejects(t *testing.T) {
	valid := buildWVD(2, 2, 3, []byte("keykeykey"), []byte("cid"))

	tests := []struct {
		name string
		raw  []byte
	}{
		{"empty", nil},
		{"too short", []byte{'W', 'V', 'D', 2}},
		{"bad magic", append([]byte("XYZ"), valid[3:]...)},
		{"version 1", buildWVD(1, 2, 3, []byte("k"), []byte("c"))},
		{"truncated key", valid[:len(valid)-12]},
		{"trailing bytes", append(append([]byte{}, valid...), 0xFF)},
	}
	for _, tc := range tests {
		if h := parseWVDHeader(tc.raw); h.StructOK {
			t.Errorf("%s: StructOK = true, want false", tc.name)
		}
	}
}

func TestDeviceLabels(t *testing.T) {
	if got := deviceSecurityLabel(1); got != "L1" {
		t.Errorf("deviceSecurityLabel(1) = %q", got)
	}
	if got := deviceSecurityLabel(3); got != "L3" {
		t.Errorf("deviceSecurityLabel(3) = %q", got)
	}
	if got := deviceTypeLabel(2); got != "ANDROID" {
		t.Errorf("deviceTypeLabel(2) = %q", got)
	}
	if got := deviceTypeLabel(1); got != "CHROME" {
		t.Errorf("deviceTypeLabel(1) = %q", got)
	}
}

func TestFindWidevineFilesPrefersWVD(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.wvd", "client_id.bin", "private_key.pem"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)

	wvd, clientID, privateKey := findWidevineFiles()
	if wvd != "a.wvd" {
		t.Errorf("wvd = %q, want a.wvd", wvd)
	}
	if clientID != "client_id.bin" || privateKey != "private_key.pem" {
		t.Errorf("pair = %q/%q", clientID, privateKey)
	}
}

func TestFindWidevineFilesEmpty(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	wvd, clientID, privateKey := findWidevineFiles()
	if wvd != "" || clientID != "" || privateKey != "" {
		t.Errorf("got %q/%q/%q, want all empty", wvd, clientID, privateKey)
	}
}
