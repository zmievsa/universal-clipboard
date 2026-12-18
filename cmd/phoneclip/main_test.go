package main

import (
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
