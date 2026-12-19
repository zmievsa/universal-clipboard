package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danielpaulus/go-ios/ios"
)

func TestRemoteMuxOverrideIgnored(t *testing.T) {
	t.Setenv("USBMUXD_SOCKET_ADDRESS", "tcp://example.invalid:27015")
	_ = run(t.Context(), nil)
	if ios.GetUsbmuxdSocket() != "unix:///var/run/usbmuxd" {
		t.Fatal("remote usbmuxd override active")
	}
}

func TestPrintStatus_WhenUnpairedAndPaired_ShouldReportConfigState(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	if err := printStatus(t.Context(), dir, &buf); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "paired: no") || !strings.Contains(out, "wifi_enrolled: no") {
		t.Fatalf("unexpected unpaired status:\n%s", out)
	}

	if err := os.WriteFile(filepath.Join(dir, "device"), []byte("00008140-0011223344556677"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wireless.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	if err := printStatus(t.Context(), dir, &buf); err != nil {
		t.Fatal(err)
	}
	out = buf.String()
	if !strings.Contains(out, "paired: yes (00008140-0011223344556677)") || !strings.Contains(out, "wifi_enrolled: yes") {
		t.Fatalf("unexpected paired status:\n%s", out)
	}
}
