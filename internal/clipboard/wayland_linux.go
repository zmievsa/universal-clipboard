package clipboard

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"unicode/utf8"
)

// Data-control sends a list of MIME types before the selection event.
// Watch the offers, then fetch only the chosen representation on a separate
// connection. A hung source must never block selection changes or writes.
type wlControl struct {
	*net.UnixConn
}

const (
	wlDisplay  = 1
	wlRegistry = 2
	wlSync     = 3
	wlSeat     = 4
	wlManager  = 5
	wlDevice   = 6
	wlReady    = 7
)

func wlWords(words ...uint32) []byte {
	b := make([]byte, 4*len(words))
	for i, n := range words {
		binary.NativeEndian.PutUint32(b[i*4:], n)
	}
	return b
}

func wlString(s string) []byte {
	n := len(s) + 1
	b := make([]byte, 4+(n+3)&^3)
	binary.NativeEndian.PutUint32(b, uint32(n))
	copy(b[4:], s)
	return b
}

func wlName(b []byte) string {
	if len(b) < 4 {
		return ""
	}
	n := int(binary.NativeEndian.Uint32(b))
	if n < 1 || n > len(b)-4 || b[3+n] != 0 {
		return ""
	}
	return string(b[4 : 3+n])
}

func (c wlControl) request(id, op uint32, body []byte, fd *os.File) error {
	size := 8 + len(body)
	if size > 0xffff {
		return errors.New("Wayland request too large")
	}
	msg := append(wlWords(id, uint32(size)<<16|op), body...)
	if fd == nil {
		_, err := c.Write(msg)
		return err
	}
	n, _, err := c.WriteMsgUnix(msg, unix.UnixRights(int(fd.Fd())), nil)
	if err == nil && n != len(msg) {
		return io.ErrShortWrite
	}
	return err
}

func (c wlControl) event() (uint32, uint16, []byte, error) {
	return readEvent(c)
}

func readEvent(c io.Reader) (uint32, uint16, []byte, error) {
	var h [2]uint32
	if err := binary.Read(c, binary.NativeEndian, &h); err != nil {
		return 0, 0, nil, err
	}
	size := int(h[1]>>16) - 8
	if size < 0 || size%4 != 0 || h[0] == wlDisplay && uint16(h[1]) == 0 {
		return 0, 0, nil, errors.New("Wayland protocol error")
	}
	body := make([]byte, size)
	_, err := io.ReadFull(c, body)
	return h[0], uint16(h[1]), body, err
}

var errNoDataControl = errors.New("Wayland data-control unavailable")

// Both ext-data-control and wlr-data-control have the same version 1
// requests for the regular clipboard. Bind the manager on this display.
func (c wlControl) bind() error {
	if err := c.request(wlDisplay, 1, wlWords(wlRegistry), nil); err != nil {
		return err
	}
	if err := c.request(wlDisplay, 0, wlWords(wlSync), nil); err != nil {
		return err
	}
	globals := make(map[string]uint32)
	for {
		id, op, body, err := c.event()
		if err != nil {
			return err
		}
		if id == wlSync {
			break
		}
		if id == wlRegistry && op == 0 && len(body) >= 12 {
			globals[wlName(body[4:])] = binary.NativeEndian.Uint32(body)
		}
	}
	control := "ext_data_control_manager_v1"
	if globals[control] == 0 {
		control = "zwlr_data_control_manager_v1"
	}
	if globals[control] == 0 {
		return errNoDataControl
	}
	if globals["wl_seat"] == 0 {
		return errors.New("Wayland seat unavailable")
	}
	bind := func(name string, id uint32) error {
		args := append(wlWords(globals[name]), wlString(name)...)
		return c.request(wlRegistry, 0, append(args, wlWords(1, id)...), nil)
	}
	if err := bind("wl_seat", wlSeat); err != nil {
		return err
	}
	if err := bind(control, wlManager); err != nil {
		return err
	}
	return c.request(wlManager, 1, wlWords(wlDevice, wlSeat), nil)
}

func resolveWaylandSocket() string {
	path := os.Getenv("WAYLAND_DISPLAY")
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if path != "" {
		if filepath.IsAbs(path) {
			return path
		}
		return filepath.Join(runtimeDir, path)
	}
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
		candidate := filepath.Join(runtimeDir, name)
		info, err := os.Stat(candidate)
		if err != nil || info.Mode()&os.ModeSocket == 0 {
			continue
		}
		if match != "" {
			return ""
		}
		match = candidate
	}
	return match
}

func dialWayland(ctx context.Context) (wlControl, error) {
	path := resolveWaylandSocket()
	if path == "" {
		return wlControl{}, os.ErrNotExist
	}
	raw, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", path)
	if err != nil {
		return wlControl{}, err
	}
	return wlControl{raw.(*net.UnixConn)}, nil
}

func withWayland(ctx context.Context, fn func(wlControl) error) error {
	c, err := dialWayland(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	c.SetDeadline(time.Now().Add(time.Second))
	if err := c.bind(); err != nil {
		return err
	}
	c.SetDeadline(time.Time{})
	return fn(c)
}

// Some compositors send no selection event for an empty clipboard.
// The sync callback marks the end of the initial state. Keep the offers
// separate because primary selection and clipboard events can interleave.
// This connection closes after the read, releasing all its offers.
func (c wlControl) offer() (uint32, map[string]string, error) {
	if err := c.request(wlDisplay, 0, wlWords(wlReady), nil); err != nil {
		return 0, nil, err
	}
	offers := make(map[uint32]map[string]string)
	var selected uint32
	for {
		id, op, body, err := c.event()
		if err != nil {
			return 0, nil, err
		}
		switch {
		case id == wlReady:
			if selected != 0 && offers[selected] == nil {
				return 0, nil, errors.New("unknown Wayland offer")
			}
			return selected, offers[selected], nil
		case id == wlDevice && op == 2:
			return 0, nil, io.EOF
		case id == wlDevice && op == 0 && len(body) >= 4:
			offers[binary.NativeEndian.Uint32(body)] = make(map[string]string)
		case id == wlDevice && op == 1 && len(body) >= 4:
			selected = binary.NativeEndian.Uint32(body)
		case op == 0 && offers[id] != nil:
			name := wlName(body)
			offers[id][strings.ToLower(name)] = name
		}
	}
}

func (c wlControl) receive(ctx context.Context, id uint32, mime string, limit int) ([]byte, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	err = c.request(id, 0, wlString(mime), w)
	w.Close()
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { r.Close() })
	defer stop()
	data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(data) > limit {
		return nil, errSelectionTooLarge
	}
	return data, err
}

var errSelectionTooLarge = errors.New("clipboard selection exceeds payload limit")

const hint = "x-kde-passwordManagerHint"

type Desktop struct{ owner wlOwner }

func (d *Desktop) Close() { d.owner.close() }
func (d *Desktop) Write(ctx context.Context, text string) error {
	return d.owner.publish(ctx, []string{"UTF8_STRING", "text/plain;charset=utf-8", "text/plain", "STRING", "TEXT", hint}, []byte(text))
}
func (d *Desktop) Watch(ctx context.Context) <-chan struct{} {
	ch := make(chan struct{}, 1)
	go func() {
		defer close(ch)
		withWayland(ctx, func(c wlControl) error { return c.watch(ch) })
	}()
	return ch
}
func (d *Desktop) Read(ctx context.Context, limit int) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var text string
	withWayland(ctx, func(c wlControl) error {
		id, formats, err := c.offer()
		if err != nil || id == 0 {
			return err
		}
		for _, marker := range []string{strings.ToLower(hint), "org.nspasteboard.concealedtype", "org.nspasteboard.transienttype", "text/uri-list"} {
			if _, ok := formats[marker]; ok {
				return nil
			}
		}
		for _, name := range []string{"utf8_string", "text/plain;charset=utf-8", "text/plain", "string", "text"} {
			if mime, ok := formats[name]; ok {
				data, err := c.receive(ctx, id, mime, limit)
				if err == nil && utf8.Valid(data) {
					text = string(data)
				}
				return err
			}
		}
		return nil
	})
	return text
}
func (c wlControl) watch(ch chan<- struct{}) error {
	if err := c.request(wlDisplay, 0, wlWords(wlReady), nil); err != nil {
		return err
	}
	notify := func() {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	ready := false
	for {
		id, op, body, err := c.event()
		if err != nil {
			return err
		}
		if id == wlReady {
			ready = true
			continue
		}
		if id != wlDevice {
			continue
		}
		if op == 2 {
			return io.EOF
		}
		if (op != 1 && op != 3) || len(body) < 4 {
			continue
		}
		offer := binary.NativeEndian.Uint32(body)
		if offer == 0 {
			continue
		}
		if err := c.request(offer, 1, nil, nil); err != nil {
			return err
		}
		if ready && op == 1 {
			notify()
		}
	}
}
