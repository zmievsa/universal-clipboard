package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielpaulus/go-ios/ios"
	"github.com/zmievsa/universal-clipboard/internal/desktop"
	"github.com/zmievsa/universal-clipboard/internal/hub"
)

func TestRemoteMuxOverrideIgnored(t *testing.T) {
	t.Setenv("USBMUXD_SOCKET_ADDRESS", "tcp://example.invalid:27015")
	_ = run(t.Context(), nil, nil, io.Discard)
	if ios.GetUsbmuxdSocket() != "unix:///var/run/usbmuxd" {
		t.Fatal("remote usbmuxd override active")
	}
}

func TestMigrateLegacy_WhenOldConfigsExist_ShouldCopyWithoutDeletingOriginals(t *testing.T) {
	cfgRoot := t.TempDir()
	paths := pathsFromRoot(cfgRoot, t.TempDir())

	if err := os.MkdirAll(paths.legacyPhone, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.legacyPhone, "device"), []byte("00008140-0011223344556677"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.legacyPhone, "wireless.json"), []byte(`{"host":"abc"}`), 0600); err != nil {
		t.Fatal(err)
	}

	peerDir := filepath.Join(t.TempDir(), "peer")
	if err := desktop.InitIdentity(peerDir, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := desktop.InitIdentity(paths.legacyDesktop, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := desktop.PairPeer(paths.legacyDesktop, hub.RoleListen, filepath.Join(peerDir, "cert.pem"), ":47158", nil, nil); err != nil {
		t.Fatal(err)
	}

	migrated, err := migrateLegacy(paths)
	if err != nil || !migrated {
		t.Fatalf("migrateLegacy = (%v, %v), want (true, nil)", migrated, err)
	}
	migratedAgain, err := migrateLegacy(paths)
	if err != nil || migratedAgain {
		t.Fatalf("second migrateLegacy = (%v, %v), want (false, nil)", migratedAgain, err)
	}

	if !fileExists(filepath.Join(paths.legacyPhone, "device")) || !fileExists(filepath.Join(paths.legacyDesktop, "key.pem")) {
		t.Fatal("legacy credentials were removed during migration")
	}
	wirelessInfo, err := os.Stat(filepath.Join(paths.iphoneDir, "wireless.json"))
	if err != nil || wirelessInfo.Mode().Perm() != 0600 {
		t.Fatalf("migrated wireless.json stat=%v perm=%o", err, wirelessInfo.Mode().Perm())
	}
	if _, err := desktop.LoadConfig(paths.desktopDir); err != nil {
		t.Fatalf("migrated desktop config invalid: %v", err)
	}
}

func TestRunStatus_WhenLiveSnapshotExists_ShouldReportBridgeAndTransportStates(t *testing.T) {
	cfgRoot := t.TempDir()
	runtimeDir := t.TempDir()
	paths := pathsFromRoot(cfgRoot, runtimeDir)

	if err := os.MkdirAll(paths.iphoneDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.iphoneDir, "device"), []byte("00008140-0011223344556677"), 0600); err != nil {
		t.Fatal(err)
	}
	peerDir := filepath.Join(t.TempDir(), "peer")
	if err := desktop.InitIdentity(peerDir, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := desktop.InitIdentity(paths.desktopDir, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := desktop.PairPeer(paths.desktopDir, hub.RoleListen, filepath.Join(peerDir, "cert.pem"), ":47158", nil, nil); err != nil {
		t.Fatal(err)
	}

	writeStatusSnapshot(paths.statusFile, hub.Snapshot{
		PID:         os.Getpid(),
		PhoneBridge: "local",
		IPhone:      hub.TransportSnapshot{State: "connected"},
		Desktop:     hub.TransportSnapshot{State: "connected", Protocol: desktop.ProtoV2, PeerAddr: "192.168.1.149:4444"},
	})

	var out bytes.Buffer
	if err := runStatus(t.Context(), paths, &out); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		"daemon: running",
		"phone_bridge: local",
		"iphone: connected (device=00008140-0011223344556677 wifi_enrolled=false)",
		"desktop: connected, uclip/2, 192.168.1.149:4444",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("status missing %q:\n%s", want, text)
		}
	}
}

func TestIPhoneSupervisor_WhenPeerTakesOverAndDrops_ShouldStandDownAndResume(t *testing.T) {
	h := hub.New(nil, hub.Config{PhoneConfigured: true, DesktopRole: hub.RoleConnect}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var active atomic.Int32
	started := make(chan struct{}, 4)
	stopped := make(chan struct{}, 4)

	done := make(chan struct{})
	go func() {
		defer close(done)
		runIPhoneSupervisor(ctx, h, func(sessionCtx context.Context) error {
			active.Add(1)
			started <- struct{}{}
			<-sessionCtx.Done()
			active.Add(-1)
			stopped <- struct{}{}
			return sessionCtx.Err()
		})
	}()
	defer func() {
		cancel()
		<-done
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("iPhone supervisor did not start initial session")
	}

	h.SetDesktopConnected(true, true, "192.168.1.112:47158", "connected", "")
	h.SetPeerPhoneReady(true)

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("iPhone supervisor did not stand down when peer took bridge")
	}
	if active.Load() != 0 {
		t.Fatalf("active sessions = %d, want 0", active.Load())
	}

	h.SetPeerPhoneReady(false)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("iPhone supervisor did not resume after peer lost bridge")
	}
}
