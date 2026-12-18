package iphone

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/zmievsa/universal-clipboard/internal/clipboard"
)

type readyDesktop struct {
	clipboard.Desktop
	ready chan struct{}
}

func (d *readyDesktop) Watch(ctx context.Context) <-chan struct{} {
	changes := d.Desktop.Watch(ctx)
	close(d.ready)
	return changes
}

func TestWirelessPasteboard(t *testing.T) {
	if os.Getenv("PHONECLIP_LIVE") != "1" {
		t.Skip()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	id, err := os.ReadFile(dir + "/phoneclip/device")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := remoteWireless(ctx, string(id))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tun, err := openTunnel(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	ports, err := tun.services(ctx, string(id))
	if err != nil {
		t.Fatal(err)
	}
	if ports.board == 0 || ports.notifications == 0 {
		t.Fatal("pasteboard unavailable")
	}
	if os.Getenv("PHONECLIP_TEST_COPY") != "1" {
		return
	}
	t.Setenv("USBMUXD_SOCKET_ADDRESS", "unix://"+t.TempDir()+"/absent")
	desktop := readyDesktop{ready: make(chan struct{})}
	defer desktop.Close()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, string(id), true, &desktop, 256<<10) }()
	defer func() { cancel(); <-done }()
	select {
	case <-desktop.ready:
	case <-ctx.Done():
		t.Fatal("wireless bridge did not become ready")
	}
	conn2, err := tun.dial(ctx, ports.board)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	client, err := connectXPC(conn2, 3)
	if err != nil {
		t.Fatal(err)
	}
	request := boardClient(conn2, client)
	token := uuid.New().String()
	if err := exec.CommandContext(ctx, "wl-copy", token).Run(); err != nil {
		t.Fatal(err)
	}
	if desktop.Read(ctx, 256<<10) != token {
		t.Fatal("Wayland did not publish test token")
	}
	matched := false
	for range 20 {
		time.Sleep(200 * time.Millisecond)
		result, err := request(pull("allResolved"))
		if err != nil {
			t.Fatal(err)
		}
		if result.text() == token {
			matched = true
			break
		}
	}
	if !matched {
		t.Fatal("desktop to phone failed")
	}
	t.Log("Wayland to iPhone verified")
	token = uuid.New().String()
	if _, err := request(setText(token)); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		time.Sleep(200 * time.Millisecond)
		types, err := exec.CommandContext(ctx, "wl-paste", "--list-types").Output()
		if err != nil || !bytes.Contains(types, []byte("x-kde-passwordManagerHint")) {
			continue
		}
		out, err := exec.CommandContext(ctx, "wl-paste", "-n").Output()
		if err == nil && string(out) == token {
			t.Log("iPhone to Wayland verified with history exclusion")
			return
		}
	}
	t.Fatal("phone to desktop failed")
}
