package clipboard

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIsolatedWayland(t *testing.T) {
	if os.Getenv("PHONECLIP_TEST_SWAY") != "1" {
		t.Skip("requires sway and wl-clipboard")
	}
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("WLR_BACKENDS", "headless")
	t.Setenv("WLR_RENDERER", "pixman")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("DISPLAY", "")
	cfg := filepath.Join(dir, "config")
	if err := os.WriteFile(cfg, []byte("xwayland disable\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	sway := exec.CommandContext(ctx, "sway", "-c", cfg)
	sway.Stderr = os.Stderr
	if err := sway.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { sway.Process.Kill(); sway.Wait() }()
	for {
		paths, _ := filepath.Glob(filepath.Join(dir, "wayland-*"))
		if len(paths) > 0 && !strings.HasSuffix(paths[0], ".lock") {
			t.Setenv("WAYLAND_DISPLAY", paths[0])
			break
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(20 * time.Millisecond)
	}
	var d Desktop
	defer d.Close()
	if err := d.Write(ctx, "synthetic phone"); err != nil {
		t.Fatal(err)
	}
	check := func(want, name string, args ...string) {
		out, err := exec.CommandContext(ctx, name, args...).Output()
		if err != nil || strings.TrimSpace(string(out)) != want {
			t.Fatalf("%s: %q %v", name, out, err)
		}
	}
	check("synthetic phone", "wl-paste", "-n")
	check("secret", "wl-paste", "-n", "-t", hint)
	if d.Read(ctx, 1024) != "" {
		t.Fatal("import reflected")
	}
	if _, err := os.Stat("/usr/share/omarchy/shell/plugins/clipboard/capture.sh"); err == nil {
		check(`{"type":"sensitive"}`, "bash", "/usr/share/omarchy/shell/plugins/clipboard/capture.sh", "text")
	}
	changes := d.Watch(ctx)
	for i := 0; i < 20; i++ {
		if err := exec.CommandContext(ctx, "wl-copy", "synthetic desktop").Run(); err != nil {
			t.Fatal(err)
		}
		select {
		case _, ok := <-changes:
			if !ok || d.Read(ctx, 1024) != "synthetic desktop" || d.Read(ctx, 3) != "" {
				t.Fatal("desktop copy or limit failed")
			}
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatal("missing desktop copy")
}
