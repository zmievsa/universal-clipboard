package hub

import (
	"context"
	"sync"
	"testing"
	"time"
)

type stubDesktop struct {
	mu      sync.Mutex
	text    string
	changes chan struct{}
	written chan string
}

func newStubDesktop() *stubDesktop {
	return &stubDesktop{
		changes: make(chan struct{}, 4),
		written: make(chan string, 8),
	}
}

func (s *stubDesktop) Watch(ctx context.Context) <-chan struct{} {
	out := make(chan struct{}, 1)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.changes:
				select {
				case out <- struct{}{}:
				default:
				}
			}
		}
	}()
	return out
}

func (s *stubDesktop) Read(_ context.Context, _ int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.text
}

func (s *stubDesktop) Write(ctx context.Context, text string) error {
	s.mu.Lock()
	s.text = text
	s.mu.Unlock()
	select {
	case s.written <- text:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func expectText(t *testing.T, ch <-chan string, want string) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %q", want)
	}
}

func TestHubRouting_WhenV2AndV1Connected_ShouldPreventPhoneLoopsAndAllowRepeatedCopies(t *testing.T) {
	board := newStubDesktop()
	h := New(board, Config{PhoneConfigured: true, DesktopRole: RoleListen}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go h.RunWayland(ctx)

	h.SetLocalPhoneReady(true, "connected", "")
	h.SetDesktopConnected(true, true, "192.168.1.149:1234", "connected", "")

	h.Publish(OriginPhone, "from-phone")
	expectText(t, board.written, "from-phone")
	item, ok := h.DesktopOutbound().Pop()
	if !ok || item.Text != "from-phone" || !item.FromPhone {
		t.Fatalf("desktop outbound = %+v, %v", item, ok)
	}
	if _, echoed := h.PhoneOutbound().Pop(); echoed {
		t.Fatal("phone copy echoed back to phone")
	}

	h.Publish(OriginDesktopFromPhone, "relayed-phone")
	expectText(t, board.written, "relayed-phone")
	if _, echoed := h.PhoneOutbound().Pop(); echoed {
		t.Fatal("relayed phone copy forwarded to phone")
	}
	if _, echoed := h.DesktopOutbound().Pop(); echoed {
		t.Fatal("relayed phone copy echoed back to desktop")
	}

	h.Publish(OriginDesktop, "from-m3")
	expectText(t, board.written, "from-m3")
	phoneItem, ok := h.PhoneOutbound().Pop()
	if !ok || phoneItem.Text != "from-m3" {
		t.Fatalf("phone outbound = %+v, %v", phoneItem, ok)
	}

	h.Publish(OriginWayland, "repeat-me")
	first, ok1 := h.DesktopOutbound().Pop()
	h.Publish(OriginWayland, "repeat-me")
	second, ok2 := h.DesktopOutbound().Pop()
	if !ok1 || !ok2 || first.Text != "repeat-me" || second.Text != "repeat-me" {
		t.Fatalf("intentional repeated copy suppressed: (%+v,%v) (%+v,%v)", first, ok1, second, ok2)
	}

	h.SetDesktopConnected(true, false, "192.168.1.149:1234", "connected", "")
	h.DesktopOutbound().Clear()
	h.Publish(OriginPhone, "phone-not-for-v1")
	expectText(t, board.written, "phone-not-for-v1")
	if _, leaked := h.DesktopOutbound().Pop(); leaked {
		t.Fatal("phone copy forwarded to v1 desktop peer")
	}
}

func TestHubFailover_WhenConnectorSeesListenerPhoneState_ShouldStandDownAndTakeOver(t *testing.T) {
	board := newStubDesktop()
	h := New(board, Config{PhoneConfigured: true, DesktopRole: RoleConnect}, 2)

	if !h.ShouldRunPhone() {
		t.Fatal("connector should run phone when desktop is disconnected")
	}
	h.SetDesktopConnected(true, true, "192.168.1.112:47158", "connected", "")
	if !h.ShouldRunPhone() {
		t.Fatal("connector should run phone until listener reports phone ready")
	}

	h.SetPeerPhoneReady(true)
	if h.ShouldRunPhone() {
		t.Fatal("connector should stand down when listener bridges phone")
	}
	if snap := h.Snapshot(); snap.PhoneBridge != "peer" || snap.IPhone.State != "standby" {
		t.Fatalf("unexpected standby snapshot: %+v", snap)
	}

	h.SetPeerPhoneReady(false)
	if !h.ShouldRunPhone() {
		t.Fatal("connector should take over when listener loses phone")
	}

	h.SetPeerPhoneReady(true)
	h.SetDesktopConnected(false, false, "", "waiting", "")
	if !h.ShouldRunPhone() {
		t.Fatal("connector should resume independent phone sync when desktop disconnects")
	}
}

func TestOutboundQueue_WhenStalledOrDisconnected_ShouldKeepLatestAndClearOnDisconnect(t *testing.T) {
	board := newStubDesktop()
	h := New(board, Config{PhoneConfigured: true, DesktopRole: RoleListen}, 3)
	h.SetLocalPhoneReady(true, "connected", "")
	h.SetDesktopConnected(true, true, "192.168.1.149:1234", "connected", "")

	h.Publish(OriginWayland, "first")
	h.Publish(OriginWayland, "latest")
	item, ok := h.PhoneOutbound().Pop()
	if !ok || item.Text != "latest" {
		t.Fatalf("phone outbound = %+v, %v, want latest", item, ok)
	}

	h.Publish(OriginWayland, "stale-before-disconnect")
	h.SetDesktopConnected(false, false, "", "waiting", "")
	if _, ok := h.DesktopOutbound().Pop(); ok {
		t.Fatal("pending desktop copy survived disconnect")
	}
}

func TestHubPeerFailover_WhenTwoPeersConnectWithoutHub_ShouldElectSinglePhoneBridgeAndFailOver(t *testing.T) {
	boardLow := newStubDesktop()
	boardHigh := newStubDesktop()
	low := New(boardLow, Config{PhoneConfigured: true, DesktopRole: RolePeer, DesktopID: "deskclip-1111111111111111"}, 1)
	high := New(boardHigh, Config{PhoneConfigured: true, DesktopRole: RolePeer, DesktopID: "deskclip-9999999999999999"}, 2)

	low.SetLocalPhoneReady(true, "connected", "")
	high.SetLocalPhoneReady(true, "connected", "")

	peerOnLow := low.AttachDesktopPeer("deskclip-9999999999999999", true, "192.168.1.20:47158")
	peerOnHigh := high.AttachDesktopPeer("deskclip-1111111111111111", true, "192.168.1.10:47158")
	peerOnLow.SetPhoneReady(true)
	peerOnHigh.SetPhoneReady(true)

	if !low.ShouldRunPhone() {
		t.Fatal("lower-ID peer should keep phone bridge on tie")
	}
	if high.ShouldRunPhone() {
		t.Fatal("higher-ID peer should stand down on tie")
	}

	low.SetLocalPhoneReady(false, "waiting", "")
	peerOnHigh.SetPhoneReady(false)
	if !high.ShouldRunPhone() {
		t.Fatal("higher-ID peer should take over when lower-ID peer loses phone")
	}

	high.SetLocalPhoneReady(true, "connected", "")
	peerOnLow.SetPhoneReady(true)
	if low.ShouldRunPhone() {
		t.Fatal("idle peer should stand down when connected peer already bridges phone")
	}

	peerOnLow.Detach("waiting", "")
	if !low.ShouldRunPhone() {
		t.Fatal("disconnected peer should resume phone bridge")
	}
}
