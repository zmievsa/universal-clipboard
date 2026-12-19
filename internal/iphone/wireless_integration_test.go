package iphone

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

func ensureWaylandDisplay(t *testing.T) string {
	t.Helper()
	if display := os.Getenv("WAYLAND_DISPLAY"); display != "" {
		return display
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		return ""
	}
	entries, err := os.ReadDir(runtimeDir)
	if err != nil {
		return ""
	}
	var match string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "wayland-") || strings.HasSuffix(name, ".lock") {
			continue
		}
		info, err := os.Stat(filepath.Join(runtimeDir, name))
		if err != nil || info.Mode()&os.ModeSocket == 0 {
			continue
		}
		if match != "" {
			return ""
		}
		match = name
	}
	if match != "" {
		t.Setenv("WAYLAND_DISPLAY", match)
	}
	return match
}

func saveDesktopClipboard(ctx context.Context) (string, []byte, bool) {
	typesOut, err := exec.CommandContext(ctx, "wl-paste", "--list-types").Output()
	if err != nil {
		return "", nil, false
	}
	var chosen string
	for _, line := range strings.Split(string(typesOut), "\n") {
		mime := strings.TrimSpace(line)
		if mime == "" || strings.HasPrefix(mime, "x-kde-") || mime == "SAVE_TARGETS" || mime == "TARGETS" || mime == "TIMESTAMP" {
			continue
		}
		chosen = mime
		if mime == "text/plain;charset=utf-8" || mime == "image/png" {
			break
		}
	}
	if chosen == "" {
		return "", nil, false
	}
	data, err := exec.CommandContext(ctx, "wl-paste", "-n", "-t", chosen).Output()
	if err != nil {
		return "", nil, false
	}
	return chosen, data, true
}

func TestWirelessPasteboard(t *testing.T) {
	if os.Getenv("PHONECLIP_LIVE") != "1" {
		t.Skip()
	}
	display := ensureWaylandDisplay(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	id, err := os.ReadFile(filepath.Join(dir, "uclip", "iphone", "device"))
	if err != nil {
		id, err = os.ReadFile(filepath.Join(dir, "phoneclip", "device"))
	}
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
	prevMime, prevDesktop, hasPrevDesktop := saveDesktopClipboard(ctx)
	t.Setenv("USBMUXD_SOCKET_ADDRESS", "unix://"+t.TempDir()+"/absent")
	desktop := readyDesktop{ready: make(chan struct{})}
	defer desktop.Close()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, string(id), true, &desktop, 256<<10) }()
	defer func() {
		cancel()
		<-done
		if hasPrevDesktop {
			restoreCtx, restoreCancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer restoreCancel()
			cmd := exec.CommandContext(restoreCtx, "wl-copy", "-t", prevMime)
			cmd.Stdin = bytes.NewReader(prevDesktop)
			_ = cmd.Run()
		}
	}()
	select {
	case <-desktop.ready:
	case err := <-done:
		t.Fatalf("wireless bridge exited early (WAYLAND_DISPLAY=%q): %v", display, err)
	case <-ctx.Done():
		t.Fatalf("wireless bridge did not become ready (WAYLAND_DISPLAY=%q)", display)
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
	var prevPhone string
	if before, err := request(pull("allResolved")); err == nil {
		prevPhone = before.text()
	}
	if prevPhone != "" {
		defer func() {
			_, _ = request(setText(prevPhone))
		}()
	}
	token := uuid.New().String()
	if err := exec.CommandContext(ctx, "wl-copy", token).Run(); err != nil {
		t.Fatal(err)
	}
	if desktop.Read(ctx, 256<<10) != token {
		t.Fatalf("Wayland did not publish test token (WAYLAND_DISPLAY=%q)", display)
	}
	matched := false
	var lastObserved string
	for range 20 {
		time.Sleep(200 * time.Millisecond)
		result, err := request(pull("allResolved"))
		if err != nil {
			t.Fatal(err)
		}
		lastObserved = result.text()
		if lastObserved == token {
			matched = true
			break
		}
	}
	if !matched {
		var runErr error
		select {
		case runErr = <-done:
		default:
		}
		t.Fatalf("desktop to phone failed (WAYLAND_DISPLAY=%q, observed=%q, runErr=%v)", display, lastObserved, runErr)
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
	t.Fatalf("phone to desktop failed (WAYLAND_DISPLAY=%q)", display)
}
