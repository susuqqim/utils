package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeviceIDPersistenceRoundTrip(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "workbuddy-u1.json")
	orig := &Auth{
		AccessToken:  "at-1",
		RefreshToken: "rt-1",
		ExpiresAt:    1890000000,
		UID:          "u1",
		DeviceID:     "11111111-2222-4333-8444-555555555555",
		DeviceName:   "Windows%20PC",
		DeviceToken:  "v3:demo-token",
		FilePath:     fp,
	}
	if err := orig.SaveAtomic(); err != nil {
		t.Fatalf("SaveAtomic: %v", err)
	}
	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if loaded.DeviceIDValue() != orig.DeviceID || loaded.DeviceNameValue() != orig.DeviceName || loaded.DeviceTokenValue() != orig.DeviceToken {
		t.Fatalf("got id=%q name=%q tok=%q", loaded.DeviceIDValue(), loaded.DeviceNameValue(), loaded.DeviceTokenValue())
	}
}

func TestLegacyAuthFileOmitsEmptyDeviceIDs(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "workbuddy-legacy.json")
	orig := &Auth{AccessToken: "at-1", RefreshToken: "rt-1", ExpiresAt: 1890000000, UID: "legacy", FilePath: fp}
	if err := orig.SaveAtomic(); err != nil {
		t.Fatalf("SaveAtomic: %v", err)
	}
	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "device_id") || strings.Contains(string(raw), "device_name") {
		t.Fatalf("empty device fields should not be serialized: %s", raw)
	}
}
