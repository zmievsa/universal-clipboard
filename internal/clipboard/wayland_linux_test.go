package clipboard

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func controlPair(t *testing.T) (wlControl, wlControl) {
	t.Helper()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	conn := func(fd int) wlControl {
		f := os.NewFile(uintptr(fd), "control")
		c, err := net.FileConn(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		c.SetDeadline(time.Now().Add(3 * time.Second))
		return wlControl{c.(*net.UnixConn)}
	}
	return conn(pair[0]), conn(pair[1])
}

func testWaylandSocket(t *testing.T) *net.UnixListener {
	t.Helper()
	path := t.TempDir() + "/wl"
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	t.Setenv("WAYLAND_DISPLAY", path)
	return l
}

// A stalled registry round trip must trigger a retry instead of X11 fallback.
func TestWaylandProbeTimeout(t *testing.T) {
	testWaylandSocket(t)
	t.Setenv("DISPLAY", "")
	if err := withWayland(t.Context(), func(wlControl) error { return nil }); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected Wayland timeout, got %v", err)
	}
}

func TestWaylandEmptyClipboard(t *testing.T) {
	c, source := controlPair(t)
	if err := source.request(wlReady, 0, wlWords(0), nil); err != nil {
		t.Fatal(err)
	}
	id, formats, err := c.offer()
	if err != nil || id != 0 || formats != nil {
		t.Fatalf("empty offer %d %v: %v", id, formats, err)
	}
	var req [3]uint32
	if err := binary.Read(source, binary.NativeEndian, &req); err != nil || req != [3]uint32{wlDisplay, 12 << 16, wlReady} {
		t.Fatal("no sync request")
	}
}

func TestWaylandIgnoresPrimaryAndPreservesSensitiveMarker(t *testing.T) {
	c, source := controlPair(t)
	for _, event := range []struct {
		id, op uint32
		data   []byte
	}{
		{wlDevice, 0, wlWords(19)}, {wlDevice, 1, wlWords(19)},
		{wlDevice, 0, wlWords(21)}, {21, 0, wlString("text/plain")},
		{wlDevice, 0, wlWords(20)}, {20, 0, wlString("image/png")}, {wlDevice, 3, wlWords(20)},
		{21, 0, wlString("x-kde-passwordManagerHint")}, {wlDevice, 1, wlWords(21)},
		{wlReady, 0, wlWords(0)},
	} {
		if err := source.request(event.id, event.op, event.data, nil); err != nil {
			t.Fatal(err)
		}
	}
	id, formats, err := c.offer()
	if err != nil || id != 21 || len(formats) != 2 || formats["x-kde-passwordmanagerhint"] != "x-kde-passwordManagerHint" {
		t.Fatalf("offer %d %v: %v", id, formats, err)
	}
}

func TestWaylandReadBounds(t *testing.T) {
	c, source := controlPair(t)
	for _, tc := range []struct {
		name, data string
		want       error
	}{
		{"stalled", "", context.Canceled}, {"oversized", "12345", errSelectionTooLarge}, {"recovery", "1234", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				got, err := c.receive(ctx, 20, "text/plain", 4)
				if err == nil && string(got) != tc.data {
					err = errors.New("wrong data")
				}
				done <- err
			}()
			// Hold the source's write end open across cancellation to simulate
			// a clipboard owner that never responds.
			var buf [256]byte
			oob := make([]byte, unix.CmsgSpace(4))
			_, n, _, _, err := source.ReadMsgUnix(buf[:], oob)
			if err != nil {
				t.Fatal(err)
			}
			msg, err := unix.ParseSocketControlMessage(oob[:n])
			if err != nil || len(msg) != 1 {
				t.Fatal("missing offer pipe")
			}
			fds, err := unix.ParseUnixRights(&msg[0])
			if err != nil || len(fds) != 1 {
				t.Fatal("missing write descriptor")
			}
			w := os.NewFile(uintptr(fds[0]), "source")
			defer w.Close()
			if tc.data == "" {
				cancel()
			} else {
				if _, err := w.WriteString(tc.data); err != nil {
					t.Fatal(err)
				}
				if tc.want == nil {
					w.Close()
				}
			}
			select {
			case err := <-done:
				if !errors.Is(err, tc.want) {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
			case <-time.After(time.Second):
				t.Fatal("source blocked reader")
			}
		})
	}
}

func TestWaylandWatchSkipsInitialAndPrimary(t *testing.T) {
	c, source := controlPair(t)
	ch := make(chan struct{}, 4)
	done := make(chan error, 1)
	go func() { done <- c.watch(ch) }()
	var req [3]uint32
	if err := binary.Read(source, binary.NativeEndian, &req); err != nil || req != [3]uint32{wlDisplay, 12 << 16, wlReady} {
		t.Fatal("no sync request")
	}
	for _, ev := range []struct{ device, op, offer uint32 }{
		{wlDevice, 1, 20}, {wlReady, 0, 0}, {wlDevice, 3, 21}, {wlDevice, 1, 22}, {wlDevice, 2, 0},
	} {
		if err := source.request(ev.device, ev.op, wlWords(ev.offer), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-done; err != io.EOF || len(ch) != 1 {
		t.Fatalf("watch sent %d notifications, err %v", len(ch), err)
	}
}

func TestWaylandWatchSkipsClipboardOnReconnect(t *testing.T) {
	c, server := controlPair(t)
	for _, ev := range []struct{ id, op, arg uint32 }{
		{wlDevice, 1, 20}, {wlDevice, 3, 21}, {wlReady, 0, 0}, {wlDevice, 2, 0},
	} {
		if err := server.request(ev.id, ev.op, wlWords(ev.arg), nil); err != nil {
			t.Fatal(err)
		}
	}
	ch := make(chan struct{}, 2)
	if err := c.watch(ch); err != io.EOF || len(ch) != 0 {
		t.Fatalf("reconnect sent %d notifications, err %v", len(ch), err)
	}
}

func TestWaylandPublicationCancellationAndRecovery(t *testing.T) {
	l := testWaylandSocket(t)
	var owner wlOwner
	defer owner.close()
	for _, stall := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- owner.publish(ctx, []string{"text/plain"}, []byte("paste")) }()
		l.SetDeadline(time.Now().Add(2 * time.Second))
		raw, err := l.AcceptUnix()
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		server := wlControl{raw}
		server.SetDeadline(time.Now().Add(2 * time.Second))
		for i, name := range []string{"wl_seat", "ext_data_control_manager_v1"} {
			body := append(wlWords(uint32(i+10)), wlString(name)...)
			if err := server.request(wlRegistry, 0, append(body, wlWords(1)...), nil); err != nil {
				t.Fatal(err)
			}
		}
		if err := server.request(wlSync, 0, wlWords(0), nil); err != nil {
			t.Fatal(err)
		}
		// Consume the writer's requests up to the publication barrier.
		for {
			var h [2]uint32
			if err := binary.Read(server, binary.NativeEndian, &h); err != nil {
				t.Fatal(err)
			}
			body := make([]byte, int(h[1]>>16)-8)
			if _, err := io.ReadFull(server, body); err != nil {
				t.Fatal(err)
			}
			if h[0] == wlDisplay && uint16(h[1]) == 0 && binary.NativeEndian.Uint32(body) == wlPublished {
				break
			}
		}
		if stall {
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("writer stuck awaiting compositor acknowledgement")
			}
			continue
		}
		if err := server.request(wlPublished, 0, wlWords(0), nil); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		cancel() // A completed copy must outlive the client.
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		r.SetReadDeadline(time.Now().Add(time.Second))
		err = server.request(wlWriterSource, 0, wlString("text/plain"), w)
		w.Close()
		if err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(r); err != nil || string(b) != "paste" {
			t.Fatalf("paste: %q %v", b, err)
		}
	}
}

func TestResolveWaylandSocket_WhenDisplayUnset_ShouldFindSingleRuntimeSocket(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("XDG_RUNTIME_DIR", dir)

	sock1 := filepath.Join(dir, "wayland-1")
	ln1, err := net.Listen("unix", sock1)
	if err != nil {
		t.Fatal(err)
	}
	defer ln1.Close()

	if err := os.WriteFile(sock1+".lock", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if got := resolveWaylandSocket(); got != sock1 {
		t.Fatalf("resolveWaylandSocket() = %q, want %q", got, sock1)
	}

	sock2 := filepath.Join(dir, "wayland-2")
	ln2, err := net.Listen("unix", sock2)
	if err != nil {
		t.Fatal(err)
	}
	defer ln2.Close()

	if got := resolveWaylandSocket(); got != "" {
		t.Fatalf("resolveWaylandSocket() with two sockets = %q, want empty", got)
	}
}
