package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func generateTestCert(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "deskclip"},
		DNSNames:              []string{"deskclip"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, priv)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return pair, certPEM
}

func mustCIDR(t *testing.T, cidr string) net.Addr {
	t.Helper()
	ip, network, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatal(err)
	}
	return &net.IPNet{IP: ip, Mask: network.Mask}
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
		if got := shouldAdvertise(tc.addr); got != tc.want {
			t.Errorf("shouldAdvertise(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}

func TestServiceName_WhenLoadedFromListenerAndPeerPEM_ShouldMatchOnlySameCert(t *testing.T) {
	listenerPair, listenerPEM := generateTestCert(t)
	_, otherPEM := generateTestCert(t)

	parsedPeer, err := parsePeerCertificate(listenerPEM)
	if err != nil {
		t.Fatal(err)
	}
	parsedOther, err := parsePeerCertificate(otherPEM)
	if err != nil {
		t.Fatal(err)
	}

	listenerName := serviceName(listenerPair.Certificate[0])
	peerName := serviceName(parsedPeer.Raw)
	otherName := serviceName(parsedOther.Raw)

	if listenerName != peerName {
		t.Fatalf("listener name %q != peer name %q", listenerName, peerName)
	}
	if listenerName == otherName {
		t.Fatalf("distinct certificates collided on service name %q", listenerName)
	}
}

type fakeClipboard struct {
	mu      sync.Mutex
	text    string
	written chan string
}

func newFakeClipboard() *fakeClipboard {
	return &fakeClipboard{written: make(chan string, 8)}
}

func (f *fakeClipboard) Watch(ctx context.Context) <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch
}

func (f *fakeClipboard) Read(_ context.Context, _ int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.text
}

func (f *fakeClipboard) Write(ctx context.Context, text string) error {
	f.mu.Lock()
	f.text = text
	f.mu.Unlock()
	select {
	case f.written <- text:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func sendFrame(t *testing.T, conn *tls.Conn, text string) {
	t.Helper()
	conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	frame := append(binary.BigEndian.AppendUint32(nil, uint32(len(text))), text...)
	if _, err := conn.Write(frame); err != nil {
		t.Fatalf("write %q: %v", text, err)
	}
}

func expectWrite(t *testing.T, board *fakeClipboard, want string) {
	t.Helper()
	select {
	case got := <-board.written:
		if got != want {
			t.Fatalf("clipboard got %q, want %q", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %q", want)
	}
}

func TestListenAndServe_WhenAuthorizedPeerReconnectsOrUnauthorizedDials_ShouldReplaceOnlyAfterAuth(t *testing.T) {
	serverPair, serverPEM := generateTestCert(t)
	clientPair, clientPEM := generateTestCert(t)
	strangerPair, _ := generateTestCert(t)

	serverRoots := x509.NewCertPool()
	serverRoots.AppendCertsFromPEM(clientPEM)
	serverConfig := &tls.Config{
		Certificates: []tls.Certificate{serverPair},
		MinVersion:   tls.VersionTLS13,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    serverRoots,
		ServerName:   "deskclip",
	}

	clientRoots := x509.NewCertPool()
	clientRoots.AppendCertsFromPEM(serverPEM)
	clientConfig := &tls.Config{
		Certificates: []tls.Certificate{clientPair},
		MinVersion:   tls.VersionTLS13,
		RootCAs:      clientRoots,
		ServerName:   "deskclip",
	}
	strangerConfig := &tls.Config{
		Certificates: []tls.Certificate{strangerPair},
		MinVersion:   tls.VersionTLS13,
		RootCAs:      clientRoots,
		ServerName:   "deskclip",
	}

	listener, err := tls.Listen("tcp", "127.0.0.1:0", serverConfig)
	if err != nil {
		t.Fatal(err)
	}
	board := newFakeClipboard()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- listenAndServe(ctx, listener, board)
	}()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("listenAndServe: %v", err)
		}
	}()

	addr := listener.Addr().String()

	first, err := dialPeer(ctx, addr, 2*time.Second, clientConfig)
	if err != nil {
		t.Fatalf("dial first: %v", err)
	}
	defer first.Close()
	sendFrame(t, first, "from-first")
	expectWrite(t, board, "from-first")

	if rogue, err := dialPeer(ctx, addr, 2*time.Second, strangerConfig); err == nil {
		rogue.SetReadDeadline(time.Now().Add(2 * time.Second))
		var probe [1]byte
		if _, readErr := rogue.Read(probe[:]); readErr == nil {
			rogue.Close()
			t.Fatal("unauthorized peer unexpectedly remained open")
		}
		rogue.Close()
	}

	sendFrame(t, first, "still-alive")
	expectWrite(t, board, "still-alive")

	second, err := dialPeer(ctx, addr, 2*time.Second, clientConfig)
	if err != nil {
		t.Fatalf("dial second: %v", err)
	}
	defer second.Close()
	sendFrame(t, second, "from-second")
	expectWrite(t, board, "from-second")

	first.SetReadDeadline(time.Now().Add(2 * time.Second))
	var buf [1]byte
	if _, err := first.Read(buf[:]); err == nil {
		t.Fatal("replaced session was not closed")
	}
}

func TestInitPairStatus_WhenPairingTwoPeers_ShouldCreateValidMutualTLSConfigs(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "deskclip-a")
	dirB := filepath.Join(t.TempDir(), "deskclip-b")

	var outA bytes.Buffer
	if err := runInit([]string{"--dir", dirA}, &outA); err != nil {
		t.Fatalf("init A: %v", err)
	}
	if err := runInit([]string{"--dir", dirA}, &outA); err == nil {
		t.Fatal("expected init without --force to fail when identity exists")
	}
	keyInfo, err := os.Stat(filepath.Join(dirA, "key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if keyInfo.Mode().Perm() != 0600 {
		t.Fatalf("key.pem perm = %o, want 0600", keyInfo.Mode().Perm())
	}

	var outB bytes.Buffer
	if err := runInit([]string{"--dir", dirB}, &outB); err != nil {
		t.Fatalf("init B: %v", err)
	}

	if err := runPair([]string{"--dir", dirA, "--role", "listen", "--peer", "-"}, strings.NewReader("not-a-cert"), &outA); err == nil {
		t.Fatal("expected invalid peer PEM to be rejected")
	}

	var pairOutA bytes.Buffer
	if err := runPair([]string{"--dir", dirA, "--role", "listen", "--peer", filepath.Join(dirB, "cert.pem")}, nil, &pairOutA); err != nil {
		t.Fatalf("pair A: %v", err)
	}
	if !strings.Contains(pairOutA.String(), "connection: LISTEN=:47158") || !strings.Contains(pairOutA.String(), "ufw allow") {
		t.Fatalf("unexpected listener pair output:\n%s", pairOutA.String())
	}

	certA, err := os.ReadFile(filepath.Join(dirA, "cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	var pairOutB bytes.Buffer
	if err := runPair([]string{"--dir", dirB, "--role", "connect", "--peer", "-"}, bytes.NewReader(certA), &pairOutB); err != nil {
		t.Fatalf("pair B: %v", err)
	}
	if !strings.Contains(pairOutB.String(), "connection: CONNECT=mdns") {
		t.Fatalf("unexpected connector pair output:\n%s", pairOutB.String())
	}

	idA, err := tls.LoadX509KeyPair(filepath.Join(dirA, "cert.pem"), filepath.Join(dirA, "key.pem"))
	if err != nil {
		t.Fatalf("load A keypair: %v", err)
	}
	peerB, err := os.ReadFile(filepath.Join(dirB, "peer.pem"))
	if err != nil {
		t.Fatal(err)
	}
	parsedPeerB, err := parsePeerCertificate(peerB)
	if err != nil {
		t.Fatal(err)
	}
	if serviceName(idA.Certificate[0]) != serviceName(parsedPeerB.Raw) {
		t.Fatalf("service names mismatch: %s vs %s", serviceName(idA.Certificate[0]), serviceName(parsedPeerB.Raw))
	}

	var statusOut bytes.Buffer
	if err := runStatus(t.Context(), []string{"--dir", dirA}, &statusOut); err != nil {
		t.Fatalf("status A: %v", err)
	}
	if !strings.Contains(statusOut.String(), "connection: LISTEN=:47158") || !strings.Contains(statusOut.String(), serviceName(idA.Certificate[0])) {
		t.Fatalf("unexpected status output:\n%s", statusOut.String())
	}
}
