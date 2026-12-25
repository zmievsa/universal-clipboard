package desktop

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	MDNSServiceType    = "_deskclip._tcp"
	PeerRoleTXT        = "role=peer"
	mdnsBrowseTimeout  = 8 * time.Second
	mdnsRetryInterval  = 2 * time.Second
	minDiscoverableTCP = 1024
)

type DiscoveredPeer struct {
	ServiceID string
	Addrs     []string
	IsPeer    bool
}

type interfaceInfo struct {
	physical bool
	addrs    []net.Addr
}

func FindAvahiBinary(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s not found; install avahi and start avahi-daemon", name)
	}
	return path, nil
}

func ParsePeerCertificates(pemBytes []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	for len(pemBytes) > 0 {
		block, rest := pem.Decode(pemBytes)
		if block == nil {
			break
		}
		pemBytes = rest
		if block.Type == "CERTIFICATE" {
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return nil, err
			}
			certs = append(certs, cert)
		}
	}
	if len(certs) == 0 {
		return nil, errors.New("invalid peer certificate")
	}
	return certs, nil
}

func ParsePeerCertificate(pemBytes []byte) (*x509.Certificate, error) {
	certs, err := ParsePeerCertificates(pemBytes)
	if err != nil {
		return nil, err
	}
	return certs[0], nil
}

func ServiceName(certDER []byte) string {
	sum := sha256.Sum256(certDER)
	return fmt.Sprintf("deskclip-%x", sum[:8])
}

func ShouldAdvertise(listenAddr string) bool {
	host, _, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return false
	}
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

func AdvertiseLoop(ctx context.Context, name string, port int, txt ...string) {
	portText := strconv.Itoa(port)
	var lastErr string
	for ctx.Err() == nil {
		publishPath, err := FindAvahiBinary("avahi-publish-service")
		if err != nil {
			if err.Error() != lastErr {
				log.Printf("mDNS advertise %s: %s", name, err.Error())
				lastErr = err.Error()
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(mdnsRetryInterval):
			}
			continue
		}
		args := append([]string{"-f", name, MDNSServiceType, portText}, txt...)
		cmd := exec.CommandContext(ctx, publishPath, args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
		err = cmd.Run()
		if ctx.Err() != nil {
			return
		}
		msg := "avahi-publish-service exited"
		if err != nil {
			msg = err.Error()
		}
		if msg != lastErr {
			log.Printf("mDNS advertise %s: %s", name, msg)
			lastErr = msg
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(mdnsRetryInterval):
		}
	}
}

func DiscoverPeers(ctx context.Context, targetNames []string) ([]DiscoveredPeer, error) {
	browsePath, err := FindAvahiBinary("avahi-browse")
	if err != nil {
		return nil, err
	}
	browseCtx, cancel := context.WithTimeout(ctx, mdnsBrowseTimeout)
	defer cancel()
	cmd := exec.CommandContext(browseCtx, browsePath, "-rptk", MDNSServiceType)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	peers := parseAvahiBrowsePeers(pipe, targetNames, systemInterfaceLookup)
	waitErr := cmd.Wait()
	if len(peers) > 0 {
		return peers, nil
	}
	if waitErr != nil && browseCtx.Err() == nil {
		return nil, waitErr
	}
	return nil, errors.New("no paired peer found via mDNS")
}

func DiscoverPeerAddresses(ctx context.Context, targetName string) ([]string, error) {
	peers, err := DiscoverPeers(ctx, []string{targetName})
	if err != nil {
		return nil, err
	}
	return peers[0].Addrs, nil
}

func parseAvahiBrowse(r io.Reader, targetName string, lookup func(string) (interfaceInfo, bool)) []string {
	peers := parseAvahiBrowsePeers(r, []string{targetName}, lookup)
	if len(peers) == 0 {
		return nil
	}
	return peers[0].Addrs
}

func parseAvahiBrowsePeers(r io.Reader, targetNames []string, lookup func(string) (interfaceInfo, bool)) []DiscoveredPeer {
	targets := make(map[string]struct{}, len(targetNames))
	for _, name := range targetNames {
		if name != "" {
			targets[name] = struct{}{}
		}
	}
	type peerAccum struct {
		ipv4   []string
		ipv6   []string
		seen   map[string]struct{}
		isPeer bool
	}
	accums := make(map[string]*peerAccum)
	lines := bufio.NewScanner(io.LimitReader(r, 1<<20))
	for lines.Scan() {
		fields := strings.SplitN(lines.Text(), ";", 10)
		if len(fields) != 10 || fields[0] != "=" || fields[4] != MDNSServiceType || fields[5] != "local" {
			continue
		}
		name := fields[3]
		if _, ok := targets[name]; !ok {
			continue
		}
		port, err := strconv.Atoi(fields[8])
		if err != nil || port < minDiscoverableTCP || port > 65535 {
			continue
		}
		info, ok := lookup(fields[1])
		if !ok || !info.physical {
			continue
		}
		ip := net.ParseIP(fields[7])
		if ip == nil {
			continue
		}
		host := localHost(ip, fields[1], info.addrs)
		if host == "" {
			continue
		}
		acc := accums[name]
		if acc == nil {
			acc = &peerAccum{seen: make(map[string]struct{})}
			accums[name] = acc
		}
		if hasTXTToken(fields[9], PeerRoleTXT) {
			acc.isPeer = true
		}
		addr := net.JoinHostPort(host, strconv.Itoa(port))
		if _, dup := acc.seen[addr]; dup {
			continue
		}
		acc.seen[addr] = struct{}{}
		if ip.To4() != nil {
			acc.ipv4 = append(acc.ipv4, addr)
		} else {
			acc.ipv6 = append(acc.ipv6, addr)
		}
	}
	var out []DiscoveredPeer
	seenTarget := make(map[string]struct{}, len(targetNames))
	for _, name := range targetNames {
		if _, dup := seenTarget[name]; dup {
			continue
		}
		seenTarget[name] = struct{}{}
		acc := accums[name]
		if acc == nil {
			continue
		}
		addrs := append(acc.ipv4, acc.ipv6...)
		if len(addrs) == 0 {
			continue
		}
		out = append(out, DiscoveredPeer{
			ServiceID: name,
			Addrs:     addrs,
			IsPeer:    acc.isPeer,
		})
	}
	return out
}

func hasTXTToken(raw, want string) bool {
	for _, field := range strings.Fields(raw) {
		if strings.Trim(field, "\"") == want {
			return true
		}
	}
	return false
}

func systemInterfaceLookup(name string) (interfaceInfo, bool) {
	link, err := net.InterfaceByName(name)
	if err != nil {
		return interfaceInfo{}, false
	}
	if link.Flags&(net.FlagUp|net.FlagMulticast|net.FlagLoopback|net.FlagPointToPoint) != net.FlagUp|net.FlagMulticast {
		return interfaceInfo{}, false
	}
	if _, err := os.Stat(filepath.Join("/sys/class/net", link.Name, "device")); err != nil {
		return interfaceInfo{}, false
	}
	addrs, err := link.Addrs()
	if err != nil {
		return interfaceInfo{}, false
	}
	return interfaceInfo{physical: true, addrs: addrs}, true
}

func localHost(ip net.IP, link string, addrs []net.Addr) string {
	if !ip.IsGlobalUnicast() && !ip.IsLinkLocalUnicast() {
		return ""
	}
	local := false
	for _, a := range addrs {
		network, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if network.IP.Equal(ip) {
			return ""
		}
		if network.Contains(ip) {
			local = true
		}
	}
	if !local {
		return ""
	}
	if ip.To4() == nil && ip.IsLinkLocalUnicast() {
		return ip.String() + "%" + link
	}
	return ip.String()
}
