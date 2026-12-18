package clipboard

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Client IDs must be allocated consecutively on each connection.
const (
	wlWriterSource = wlDevice + 1
	wlPublished    = wlWriterSource + 1
)

// A successful copy owns the selection until another source replaces it.
// Only the handshake and acknowledgement belong to the caller's context.
type wlOwner struct {
	mu     sync.Mutex
	active *wlWriter
	closed bool
}

func (o *wlOwner) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closed = true
	if o.active != nil {
		o.active.Close()
		o.active = nil
	}
}

func (o *wlOwner) publish(ctx context.Context, mimes []string, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return io.ErrClosedPipe
	}
	c, err := dialWayland(ctx)
	if err != nil {
		return err
	}
	s := &wlWriter{wlControl: c, mimes: mimes, data: data}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	err = s.start()
	if !stop() || err != nil {
		s.release()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if o.active != nil {
		o.active.Close()
	}
	o.active = s
	go func() {
		defer s.release()
		for {
			if _, err := s.next(); err != nil {
				break
			}
		}
		o.mu.Lock()
		if o.active == s {
			o.active = nil
		}
		o.mu.Unlock()
	}()
	return nil
}

type wlWriter struct {
	wlControl
	mimes []string
	data  []byte
	fds   []int
}

func (s *wlWriter) release() {
	s.Close()
	for _, fd := range s.fds {
		unix.Close(fd)
	}
}

// SCM_RIGHTS descriptors can arrive with the bytes of an earlier event.
// Consume them in order when the corresponding source.send event arrives.
func (s *wlWriter) Read(buf []byte) (int, error) {
	var oob [256]byte
	n, k, flags, _, err := s.ReadMsgUnix(buf, oob[:])
	if k > 0 {
		msgs, e := unix.ParseSocketControlMessage(oob[:k])
		if e != nil {
			return 0, e
		}
		for _, msg := range msgs {
			fds, e := unix.ParseUnixRights(&msg)
			if e != nil {
				return 0, e
			}
			s.fds = append(s.fds, fds...)
		}
	}
	if flags&unix.MSG_CTRUNC != 0 {
		return 0, errors.New("truncated Wayland descriptors")
	}
	if n == 0 && err == nil {
		return 0, io.EOF
	}
	return n, err
}

func (s *wlWriter) start() error {
	if err := s.bind(); err != nil {
		return err
	}
	if err := s.request(wlManager, 0, wlWords(wlWriterSource), nil); err != nil {
		return err
	}
	for _, mime := range s.mimes {
		if err := s.request(wlWriterSource, 0, wlString(mime), nil); err != nil {
			return err
		}
	}
	if err := s.request(wlDevice, 0, wlWords(wlWriterSource), nil); err != nil {
		return err
	}
	if err := s.request(wlDisplay, 0, wlWords(wlPublished), nil); err != nil {
		return err
	}
	for {
		ready, err := s.next()
		if ready || err != nil {
			return err
		}
	}
}

func (s *wlWriter) next() (bool, error) {
	id, op, body, err := readEvent(s)
	if err != nil {
		return false, err
	}
	switch {
	case id == wlPublished:
		return true, nil
	case id == wlWriterSource && op == 1, id == wlDevice && op == 2:
		return false, io.EOF
	case id == wlWriterSource && op == 0:
		if len(s.fds) == 0 {
			return false, errors.New("missing Wayland paste descriptor")
		}
		fd := s.fds[0]
		s.fds = s.fds[1:]
		if !slices.Contains(s.mimes, wlName(body)) || unix.SetNonblock(fd, true) != nil {
			unix.Close(fd)
			return false, nil
		}
		data := s.data
		if wlName(body) == hint {
			data = []byte("secret")
		}
		go writePaste(os.NewFile(uintptr(fd), "Wayland paste"), data)
	}
	return false, nil
}

func writePaste(w *os.File, data []byte) {
	defer w.Close()
	if w.SetWriteDeadline(time.Now().Add(3*time.Second)) == nil {
		w.Write(data)
	}
}
