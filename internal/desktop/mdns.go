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
	mdnsBrowseTimeout  = 8 * time.Second
	mdnsRetryInterval  = 2 * time.Second
	minDiscoverableTCP = 1024
)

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

func AdvertiseLoop(ctx context.Context, name string, port int) {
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
		cmd := exec.CommandContext(ctx, publishPath, "-f", name, MDNSServiceType, portText)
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

func DiscoverPeerAddresses(ctx context.Context, targetName string) ([]string, error) {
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
	addrs := parseAvahiBrowse(pipe, targetName, systemInterfaceLookup)
	waitErr := cmd.Wait()
	if len(addrs) > 0 {
		return addrs, nil
	}
	if waitErr != nil && browseCtx.Err() == nil {
		return nil, waitErr
	}
	return nil, errors.New("no paired peer found via mDNS")
}

func parseAvahiBrowse(r io.Reader, targetName string, lookup func(string) (interfaceInfo, bool)) []string {
	lines := bufio.NewScanner(io.LimitReader(r, 1<<20))
	seen := make(map[string]struct{})
	var ipv4 []string
	var ipv6 []string
	for lines.Scan() {
		fields := strings.SplitN(lines.Text(), ";", 10)
		if len(fields) != 10 || fields[0] != "=" || fields[3] != targetName || fields[4] != MDNSServiceType || fields[5] != "local" {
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
		addr := net.JoinHostPort(host, strconv.Itoa(port))
		if _, dup := seen[addr]; dup {
			continue
		}
		seen[addr] = struct{}{}
		if ip.To4() != nil {
			ipv4 = append(ipv4, addr)
		} else {
			ipv6 = append(ipv6, addr)
		}
	}
	return append(ipv4, ipv6...)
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
