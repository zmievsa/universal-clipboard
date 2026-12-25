package desktop

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zmievsa/universal-clipboard/internal/hub"
)

type stubBoard struct {
	mu      sync.Mutex
	text    string
	written chan string
}

func newStubBoard() *stubBoard {
	return &stubBoard{written: make(chan string, 16)}
}

func (s *stubBoard) Watch(ctx context.Context) <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch
}

func (s *stubBoard) Read(_ context.Context, _ int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.text
}

func (s *stubBoard) Write(ctx context.Context, text string) error {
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

func expectBoardWrite(t *testing.T, board *stubBoard, want string) {
	t.Helper()
	select {
	case got := <-board.written:
		if got != want {
			t.Fatalf("board got %q, want %q", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %q", want)
	}
}

func mustCIDR(t *testing.T, cidr string) net.Addr {
	t.Helper()
	ip, network, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatal(err)
	}
	return &net.IPNet{IP: ip, Mask: network.Mask}
}

func newPairedConfigs(t *testing.T) (*Config, *Config) {
	t.Helper()
	dirA := filepath.Join(t.TempDir(), "listener")
	dirB := filepath.Join(t.TempDir(), "connector")
	if err := InitIdentity(dirA, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := InitIdentity(dirB, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := PairPeer(dirA, hub.RoleListen, filepath.Join(dirB, "cert.pem"), "127.0.0.1:0", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := PairPeer(dirB, hub.RoleConnect, filepath.Join(dirA, "cert.pem"), "mdns", nil, nil); err != nil {
		t.Fatal(err)
	}
	cfgA, err := LoadConfig(dirA)
	if err != nil {
		t.Fatal(err)
	}
	cfgB, err := LoadConfig(dirB)
	if err != nil {
		t.Fatal(err)
	}
	return cfgA, cfgB
}

func TestParseAvahiBrowse_WhenMixedRecordsAndInterfaces_ShouldReturnOnLinkPeerAddressesIPv4First(t *testing.T) {
	target := "deskclip-0123456789abcdef"
	input := strings.Join([]string{
		"+;wlan0;IPv4;" + target + ";_deskclip._tcp;local",
		"=;wlan0;IPv6;" + target + ";_deskclip._tcp;local;zephyrus.local;fe80::673b:4afb:f469:2f0a;47158;",
		"=;wlan0;IPv6;" + target + ";_deskclip._tcp;local;zephyrus.local;fd8e:b7aa:eb75::1;47158;",
		"=;wlan0;IPv4;" + target + ";_deskclip._tcp;local;zephyrus.local;192.168.1.112;47158;",
		"=;wlan0;IPv4;" + target + ";_deskclip._tcp;local;zephyrus.local;192.168.1.112;47158;",
		"=;wlan0;IPv4;" + target + ";_deskclip._tcp;local;self.local;192.168.1.149;47158;",
		"=;wlan0;IPv4;" + target + ";_deskclip._tcp;local;other-net.local;10.0.0.5;47158;",
		"=;wlan0;IPv4;deskclip-deadbeef00000000;_deskclip._tcp;local;stranger.local;192.168.1.200;47158;",
		"=;br-docker;IPv4;" + target + ";_deskclip._tcp;local;zephyrus.local;172.18.0.1;47158;",
		"=;wlan0;IPv4;" + target + ";_deskclip._tcp;local;zephyrus.local;192.168.1.112;80;",
	}, "\n")
	ifaces := map[string]interfaceInfo{
		"wlan0": {
			physical: true,
			addrs: []net.Addr{
				mustCIDR(t, "192.168.1.149/24"),
				mustCIDR(t, "fd8e:b7aa:eb75::2/64"),
				mustCIDR(t, "fe80::1/64"),
			},
		},
		"br-docker": {
			physical: false,
			addrs:    []net.Addr{mustCIDR(t, "172.18.0.2/16")},
		},
	}
	got := parseAvahiBrowse(strings.NewReader(input), target, func(name string) (interfaceInfo, bool) {
		info, ok := ifaces[name]
		return info, ok
	})
	want := []string{
		"192.168.1.112:47158",
		"[fe80::673b:4afb:f469:2f0a%wlan0]:47158",
		"[fd8e:b7aa:eb75::1]:47158",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestShouldAdvertise_WhenWildcardVsExplicitBind_ShouldAdvertiseOnlyWildcards(t *testing.T) {
	cases := []struct {
		addr string
		want bool
	}{
		{":47158", true},
		{"0.0.0.0:47158", true},
		{"[::]:47158", true},
		{"192.168.1.112:47158", false},
		{"100.66.246.12:47158", false},
		{"127.0.0.1:47158", false},
		{"invalid", false},
	}
	for _, tc := range cases {
		if got := ShouldAdvertise(tc.addr); got != tc.want {
			t.Errorf("ShouldAdvertise(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}

func TestInitAndPair_WhenExchangingCerts_ShouldMatchServiceNamesAndProtectKey(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "a")
	dirB := filepath.Join(t.TempDir(), "b")
	var out bytes.Buffer
	if err := InitIdentity(dirA, false, &out); err != nil {
		t.Fatal(err)
	}
	if err := InitIdentity(dirA, false, &out); err == nil {
		t.Fatal("expected init without --force to fail")
	}
	keyInfo, err := os.Stat(filepath.Join(dirA, "key.pem"))
	if err != nil || keyInfo.Mode().Perm() != 0600 {
		t.Fatalf("key.pem stat = %v, perm = %o", err, keyInfo.Mode().Perm())
	}
	if err := InitIdentity(dirB, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := PairPeer(dirA, hub.RoleListen, "-", "", strings.NewReader("invalid"), nil); err == nil {
		t.Fatal("expected invalid peer PEM to fail")
	}
	if err := PairPeer(dirA, hub.RoleListen, filepath.Join(dirB, "cert.pem"), "", nil, &out); err != nil {
		t.Fatal(err)
	}
	certA, err := os.ReadFile(filepath.Join(dirA, "cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if err := PairPeer(dirB, hub.RoleConnect, "-", "", bytes.NewReader(certA), &out); err != nil {
		t.Fatal(err)
	}
	cfgA, err := LoadConfig(dirA)
	if err != nil {
		t.Fatal(err)
	}
	cfgB, err := LoadConfig(dirB)
	if err != nil {
		t.Fatal(err)
	}
	if cfgA.ServiceID != cfgB.PeerID || cfgB.ServiceID != cfgA.PeerID {
		t.Fatalf("service IDs mismatch: A=(%s,%s) B=(%s,%s)", cfgA.ServiceID, cfgA.PeerID, cfgB.ServiceID, cfgB.PeerID)
	}
}

func TestTransportV2_WhenBothPeersRunUclip2_ShouldRelayPhoneAndCoordinateFailover(t *testing.T) {
	cfgListen, cfgConnect := newPairedConfigs(t)
	boardListen := newStubBoard()
	boardConnect := newStubBoard()

	hubListen := hub.New(boardListen, hub.Config{PhoneConfigured: true, DesktopRole: hub.RoleListen}, 1)
	hubConnect := hub.New(boardConnect, hub.Config{PhoneConfigured: true, DesktopRole: hub.RoleConnect}, 2)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go hubListen.RunWayland(ctx)
	go hubConnect.RunWayland(ctx)

	hubListen.SetLocalPhoneReady(true, "connected", "")

	ln, err := tls.Listen("tcp", "127.0.0.1:0", ServerTLSConfig(cfgListen))
	if err != nil {
		t.Fatal(err)
	}
	listenDone := make(chan error, 1)
	go func() {
		listenDone <- ListenAndServe(ctx, ln, hubListen, 256<<10)
	}()
	defer func() {
		cancel()
		<-listenDone
	}()

	conn, err := DialPeer(ctx, ln.Addr().String(), 2*time.Second, ClientTLSConfig(cfgConnect))
	if err != nil {
		t.Fatal(err)
	}
	if conn.ConnectionState().NegotiatedProtocol != ProtoV2 {
		t.Fatalf("negotiated protocol = %q, want %q", conn.ConnectionState().NegotiatedProtocol, ProtoV2)
	}
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		ServeConn(ctx, conn, hubConnect, 256<<10)
	}()
	defer func() {
		cancel()
		<-clientDone
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !hubConnect.ShouldRunPhone() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if hubConnect.ShouldRunPhone() {
		t.Fatal("connector did not stand down when listener bridged phone")
	}

	hubListen.Publish(hub.OriginPhone, "from-iphone")
	expectBoardWrite(t, boardListen, "from-iphone")
	expectBoardWrite(t, boardConnect, "from-iphone")
	if _, leaked := hubConnect.PhoneOutbound().Pop(); leaked {
		t.Fatal("relayed phone copy queued for connector phone")
	}

	hubConnect.Publish(hub.OriginWayland, "from-m3")
	expectBoardWrite(t, boardListen, "from-m3")
	select {
	case <-hubListen.PhoneOutbound().Notify():
		item, ok := hubListen.PhoneOutbound().Pop()
		if !ok || item.Text != "from-m3" {
			t.Fatalf("listener phone outbound = %+v, %v", item, ok)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for m3 copy to reach listener phone queue")
	}

	hubListen.SetLocalPhoneReady(false, "waiting", "")
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if hubConnect.ShouldRunPhone() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !hubConnect.ShouldRunPhone() {
		t.Fatal("connector did not take over phone bridge after listener lost phone")
	}
}

func TestTransportV1Interop_WhenLegacyClientHasNoALPN_ShouldFallbackAndReplaceStaleSessions(t *testing.T) {
	cfgListen, cfgConnect := newPairedConfigs(t)
	boardListen := newStubBoard()
	hubListen := hub.New(boardListen, hub.Config{PhoneConfigured: true, DesktopRole: hub.RoleListen}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go hubListen.RunWayland(ctx)

	ln, err := tls.Listen("tcp", "127.0.0.1:0", ServerTLSConfig(cfgListen))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- ListenAndServe(ctx, ln, hubListen, 256<<10)
	}()
	defer func() {
		cancel()
		<-done
	}()

	legacyCfg := &tls.Config{
		Certificates: []tls.Certificate{cfgConnect.Identity},
		MinVersion:   tls.VersionTLS13,
		RootCAs:      cfgConnect.Roots,
		ServerName:   "deskclip",
	}
	first, err := DialPeer(ctx, ln.Addr().String(), 2*time.Second, legacyCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if proto := first.ConnectionState().NegotiatedProtocol; proto != "" {
		t.Fatalf("legacy client negotiated %q, want empty", proto)
	}

	writeLegacy := func(c *tls.Conn, text string) {
		c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		frame := append(binary.BigEndian.AppendUint32(nil, uint32(len(text))), text...)
		if _, err := c.Write(frame); err != nil {
			t.Fatal(err)
		}
	}
	writeLegacy(first, "legacy-hello")
	expectBoardWrite(t, boardListen, "legacy-hello")

	hubListen.Publish(hub.OriginWayland, "listener-to-legacy")
	first.SetReadDeadline(time.Now().Add(2 * time.Second))
	got, err := readFrame(first, false, 256<<10)
	if err != nil || got.text != "listener-to-legacy" {
		t.Fatalf("legacy read = %+v, %v", got, err)
	}

	strangerDir := filepath.Join(t.TempDir(), "stranger")
	if err := InitIdentity(strangerDir, false, nil); err != nil {
		t.Fatal(err)
	}
	strangerID, err := tls.LoadX509KeyPair(filepath.Join(strangerDir, "cert.pem"), filepath.Join(strangerDir, "key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	strangerRoots := x509.NewCertPool()
	strangerRoots.AddCert(cfgConnect.PeerCert)
	if rogue, err := DialPeer(ctx, ln.Addr().String(), 2*time.Second, &tls.Config{
		Certificates: []tls.Certificate{strangerID},
		MinVersion:   tls.VersionTLS13,
		RootCAs:      strangerRoots,
		ServerName:   "deskclip",
	}); err == nil {
		rogue.SetReadDeadline(time.Now().Add(2 * time.Second))
		var b [1]byte
		if _, readErr := rogue.Read(b[:]); readErr == nil {
			rogue.Close()
			t.Fatal("unauthorized client remained open")
		}
		rogue.Close()
	}

	writeLegacy(first, "still-connected")
	expectBoardWrite(t, boardListen, "still-connected")

	second, err := DialPeer(ctx, ln.Addr().String(), 2*time.Second, legacyCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	writeLegacy(second, "replaced-session")
	expectBoardWrite(t, boardListen, "replaced-session")

	first.SetReadDeadline(time.Now().Add(2 * time.Second))
	var b [1]byte
	if _, err := first.Read(b[:]); err == nil {
		t.Fatal("stale session was not closed on reconnect")
	}
}

func TestMultiPeerBroadcast_WhenTwoCompanionsConnect_ShouldRelayAcrossAllThreeWithoutEcho(t *testing.T) {
	dirHub := filepath.Join(t.TempDir(), "hub")
	dirComp1 := filepath.Join(t.TempDir(), "comp1")
	dirComp2 := filepath.Join(t.TempDir(), "comp2")
	for _, d := range []string{dirHub, dirComp1, dirComp2} {
		if err := InitIdentity(d, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := PairPeer(dirHub, hub.RoleListen, filepath.Join(dirComp1, "cert.pem"), "127.0.0.1:0", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := AddPeer(dirHub, filepath.Join(dirComp2, "cert.pem"), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := PairPeer(dirComp1, hub.RoleConnect, filepath.Join(dirHub, "cert.pem"), "mdns", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := PairPeer(dirComp2, hub.RoleConnect, filepath.Join(dirHub, "cert.pem"), "mdns", nil, nil); err != nil {
		t.Fatal(err)
	}
	cfgHub, err := LoadConfig(dirHub)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfgHub.PeerIDs) != 2 {
		t.Fatalf("PeerIDs = %v, want 2", cfgHub.PeerIDs)
	}
	cfg1, err := LoadConfig(dirComp1)
	if err != nil {
		t.Fatal(err)
	}
	cfg2, err := LoadConfig(dirComp2)
	if err != nil {
		t.Fatal(err)
	}

	boardHub, board1, board2 := newStubBoard(), newStubBoard(), newStubBoard()
	hHub := hub.New(boardHub, hub.Config{DesktopRole: hub.RoleListen}, 1)
	h1 := hub.New(board1, hub.Config{DesktopRole: hub.RoleConnect}, 2)
	h2 := hub.New(board2, hub.Config{DesktopRole: hub.RoleConnect}, 3)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go hHub.RunWayland(ctx)
	go h1.RunWayland(ctx)
	go h2.RunWayland(ctx)

	ln, err := tls.Listen("tcp", "127.0.0.1:0", ServerTLSConfig(cfgHub))
	if err != nil {
		t.Fatal(err)
	}
	listenDone := make(chan error, 1)
	go func() { listenDone <- ListenAndServe(ctx, ln, hHub, 256<<10) }()
	defer func() {
		cancel()
		<-listenDone
	}()

	c1, err := DialPeer(ctx, ln.Addr().String(), 2*time.Second, ClientTLSConfig(cfg1))
	if err != nil {
		t.Fatal(err)
	}
	go ServeConn(ctx, c1, h1, 256<<10)

	c2, err := DialPeer(ctx, ln.Addr().String(), 2*time.Second, ClientTLSConfig(cfg2))
	if err != nil {
		t.Fatal(err)
	}
	go ServeConn(ctx, c2, h2, 256<<10)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if h1.Snapshot().Desktop.State == "connected" && h2.Snapshot().Desktop.State == "connected" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if h1.Snapshot().Desktop.State != "connected" || h2.Snapshot().Desktop.State != "connected" {
		t.Fatalf("peers not connected: c1=%+v c2=%+v", h1.Snapshot().Desktop, h2.Snapshot().Desktop)
	}

	h1.Publish(hub.OriginWayland, "from-comp1")
	expectBoardWrite(t, boardHub, "from-comp1")
	expectBoardWrite(t, board2, "from-comp1")
	select {
	case echoed := <-board1.written:
		t.Fatalf("comp1 echoed its own copy: %q", echoed)
	case <-time.After(150 * time.Millisecond):
	}

	hHub.Publish(hub.OriginWayland, "from-hub")
	expectBoardWrite(t, board1, "from-hub")
	expectBoardWrite(t, board2, "from-hub")
}

func TestParseAvahiBrowsePeers_WhenMixedListenAndPeerTXT_ShouldSeparatePeersAndRespectDialOrder(t *testing.T) {
	hubID := "deskclip-00b96bd0914bee5f"
	m3ID := "deskclip-6e30e659e05310c9"
	dellID := "deskclip-7d2d56e4f23d40ec"
	input := strings.Join([]string{
		"=;wlan0;IPv4;" + hubID + ";_deskclip._tcp;local;zephyrus.local;192.168.1.112;47158;",
		"=;wlan0;IPv4;" + m3ID + ";_deskclip._tcp;local;m3.local;192.168.1.149;47158;\"role=peer\"",
		"=;wlan0;IPv4;" + dellID + ";_deskclip._tcp;local;dell.local;192.168.1.121;47158;\"role=peer\"",
	}, "\n")
	ifaces := map[string]interfaceInfo{
		"wlan0": {
			physical: true,
			addrs:    []net.Addr{mustCIDR(t, "192.168.1.99/24")},
		},
	}
	got := parseAvahiBrowsePeers(strings.NewReader(input), []string{hubID, m3ID, dellID}, func(name string) (interfaceInfo, bool) {
		info, ok := ifaces[name]
		return info, ok
	})
	if len(got) != 3 {
		t.Fatalf("got %d peers (%+v), want 3", len(got), got)
	}
	if got[0].ServiceID != hubID || got[0].IsPeer {
		t.Fatalf("hub peer = %+v, want IsPeer=false", got[0])
	}
	if got[1].ServiceID != m3ID || !got[1].IsPeer {
		t.Fatalf("m3 peer = %+v, want IsPeer=true", got[1])
	}
	if !ShouldDialPeer(dellID, got[0]) {
		t.Fatal("higher-ID peer must still dial a listen-only hub")
	}
	if ShouldDialPeer(dellID, got[1]) {
		t.Fatal("higher-ID peer must not dial a lower-ID peer")
	}
	if !ShouldDialPeer(m3ID, got[2]) {
		t.Fatal("lower-ID peer must dial a higher-ID peer")
	}
}

func TestPeerMesh_WhenTwoPeersConnectDirectAndToHub_ShouldSyncWithoutLoops(t *testing.T) {
	dirHub := filepath.Join(t.TempDir(), "hub")
	dirA := filepath.Join(t.TempDir(), "peerA")
	dirB := filepath.Join(t.TempDir(), "peerB")
	for _, d := range []string{dirHub, dirA, dirB} {
		if err := InitIdentity(d, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := PairPeer(dirHub, hub.RoleListen, filepath.Join(dirA, "cert.pem"), "127.0.0.1:0", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := AddPeer(dirHub, filepath.Join(dirB, "cert.pem"), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := PairPeer(dirA, hub.RolePeer, filepath.Join(dirHub, "cert.pem"), "127.0.0.1:0", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := AddPeer(dirA, filepath.Join(dirB, "cert.pem"), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := AddPeer(dirA, filepath.Join(dirA, "cert.pem"), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := PairPeer(dirB, hub.RolePeer, filepath.Join(dirHub, "cert.pem"), "127.0.0.1:0", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := AddPeer(dirB, filepath.Join(dirA, "cert.pem"), nil, nil); err != nil {
		t.Fatal(err)
	}
	cfgHub, err := LoadConfig(dirHub)
	if err != nil {
		t.Fatal(err)
	}
	cfgA, err := LoadConfig(dirA)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfgA.PeerIDs) != 2 {
		t.Fatalf("self cert not filtered from PeerIDs: %v", cfgA.PeerIDs)
	}
	cfgB, err := LoadConfig(dirB)
	if err != nil {
		t.Fatal(err)
	}

	boardHub, boardA, boardB := newStubBoard(), newStubBoard(), newStubBoard()
	hHub := hub.New(boardHub, hub.Config{DesktopRole: hub.RoleListen, DesktopID: cfgHub.ServiceID}, 1)
	hA := hub.New(boardA, hub.Config{PhoneConfigured: true, DesktopRole: hub.RolePeer, DesktopID: cfgA.ServiceID}, 2)
	hB := hub.New(boardB, hub.Config{PhoneConfigured: true, DesktopRole: hub.RolePeer, DesktopID: cfgB.ServiceID}, 3)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go hHub.RunWayland(ctx)
	go hA.RunWayland(ctx)
	go hB.RunWayland(ctx)

	lnB, err := tls.Listen("tcp", "127.0.0.1:0", ServerTLSConfig(cfgB))
	if err != nil {
		t.Fatal(err)
	}
	doneB := make(chan error, 1)
	go func() { doneB <- ListenAndServe(ctx, lnB, hB, 256<<10) }()
	defer func() {
		cancel()
		<-doneB
	}()

	directConn, err := DialPeer(ctx, lnB.Addr().String(), 2*time.Second, ClientTLSConfig(cfgA))
	if err != nil {
		t.Fatal(err)
	}
	go ServeConn(ctx, directConn, hA, 256<<10)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if hA.HasDesktopPeer(cfgB.ServiceID) && hB.HasDesktopPeer(cfgA.ServiceID) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !hA.HasDesktopPeer(cfgB.ServiceID) || !hB.HasDesktopPeer(cfgA.ServiceID) {
		t.Fatal("direct cafe peers did not connect without hub")
	}

	hA.Publish(hub.OriginWayland, "cafe-copy-a")
	expectBoardWrite(t, boardB, "cafe-copy-a")
	hB.Publish(hub.OriginWayland, "cafe-copy-b")
	expectBoardWrite(t, boardA, "cafe-copy-b")

	lnHub, err := tls.Listen("tcp", "127.0.0.1:0", ServerTLSConfig(cfgHub))
	if err != nil {
		t.Fatal(err)
	}
	doneHub := make(chan error, 1)
	go func() { doneHub <- ListenAndServe(ctx, lnHub, hHub, 256<<10) }()
	defer func() {
		cancel()
		<-doneHub
	}()

	connAH, err := DialPeer(ctx, lnHub.Addr().String(), 2*time.Second, ClientTLSConfig(cfgA))
	if err != nil {
		t.Fatal(err)
	}
	go ServeConn(ctx, connAH, hA, 256<<10)
	connBH, err := DialPeer(ctx, lnHub.Addr().String(), 2*time.Second, ClientTLSConfig(cfgB))
	if err != nil {
		t.Fatal(err)
	}
	go ServeConn(ctx, connBH, hB, 256<<10)

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if hHub.HasDesktopPeer(cfgA.ServiceID) && hHub.HasDesktopPeer(cfgB.ServiceID) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	hA.Publish(hub.OriginWayland, "triangle-copy")
	expectBoardWrite(t, boardHub, "triangle-copy")
	expectBoardWrite(t, boardB, "triangle-copy")
	select {
	case echoed := <-boardA.written:
		t.Fatalf("peerA received looped echo: %q", echoed)
	case <-time.After(200 * time.Millisecond):
	}
}
