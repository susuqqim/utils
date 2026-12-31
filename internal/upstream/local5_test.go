package upstream

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"workbuddy2api/internal/auth"
)

func TestLocal5DeviceBounds(t *testing.T) {
	f := filepath.Join(t.TempDir(), "credential")
	c := &Client{DeviceTokenFile: f}
	a := &auth.Auth{}
	restore := resetDeviceTokenFileCache(f)
	defer restore()
	if c.DeviceStatus(a) != "文件 · 待读取" {
		t.Fatal("panel read attempted IO")
	}
	for _, size := range []int{2048, 128 << 10, (128 << 10) + 1} {
		tmp := filepath.Join(t.TempDir(), "credential")
		c.DeviceTokenFile = tmp
		v := strings.Repeat("X", size)
		if err := os.WriteFile(tmp, []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
		got := c.resolveDeviceToken(a)
		if (size <= 128<<10 && got != v) || (size > 128<<10 && got != "") {
			t.Fatalf("bound %d got length %d", size, len(got))
		}
		if strings.Contains(c.DeviceStatus(a), "XXXXX") {
			t.Fatal("credential in UI")
		}
	}
	c.DeviceToken = "fallback"
	for _, invalid := range []string{"x\r\nOther: y", "x\x00", strings.Repeat("Z", (128<<10)+1)} {
		a.DeviceToken = invalid
		r := httptest.NewRequest("GET", "http://localhost", nil)
		c.injectDeviceToken(r, a)
		if r.Header.Get("X-Device-Token") != "" {
			t.Fatal("unsafe or different device credential")
		}
	}
}
