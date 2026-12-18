package iphone

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"testing"
)

func TestDeviceProofBoundToEnrollmentAndSession(t *testing.T) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	remote, local := make([]byte, 32), make([]byte, 32)
	rand.Read(remote)
	rand.Read(local)
	identity := []byte("device")
	enrolled := enrollment{Peer: public, Identity: identity}
	signature := ed25519.Sign(private, bytes.Join([][]byte{remote, identity, local}, nil))
	proof := append([]byte{1, 6}, identity...)
	proof = append(append(proof, 10, 64), signature...)
	if err := enrolled.verifyDevice(proof, remote, local); err != nil {
		t.Fatal(err)
	}
	wrong, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if (enrollment{Peer: wrong, Identity: identity}).verifyDevice(proof, remote, local) == nil {
		t.Fatal("accepted another phone")
	}
	if (enrollment{Peer: public, Identity: []byte("other")}).verifyDevice(proof, remote, local) == nil {
		t.Fatal("accepted another identity")
	}
	local[0] ^= 1
	if enrolled.verifyDevice(proof, remote, local) == nil {
		t.Fatal("accepted replayed signature")
	}
}

func TestLocalHost(t *testing.T) {
	addrs := []net.Addr{&net.IPNet{IP: net.ParseIP("192.168.0.2"), Mask: net.CIDRMask(24, 32)}, &net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)}}
	for ip, want := range map[string]string{"192.168.0.2": "", "192.168.0.3": "192.168.0.3", "127.0.0.1": "", "203.0.113.1": "", "224.0.0.1": "", "fe80::2": "fe80::2%wlan0", "fe80::1": ""} {
		if got := localHost(net.ParseIP(ip), "wlan0", addrs); got != want {
			t.Errorf("%s: got %q, want %q", ip, got, want)
		}
	}
}
