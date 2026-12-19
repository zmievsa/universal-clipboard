package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultListenAddr  = ":47158"
	defaultConnectAddr = "mdns"
)

func defaultDeskclipDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "deskclip"), nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func generateIdentityPEM() ([]byte, []byte, []byte, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, nil, nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "deskclip"},
		DNSNames:              []string{"deskclip"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, pub, priv)
	if err != nil {
		return nil, nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, nil, nil, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, der, nil
}

func runInit(args []string, out io.Writer) error {
	defaultDir, err := defaultDeskclipDir()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", defaultDir, "")
	force := fs.Bool("force", false, "")
	if err := fs.Parse(args); err != nil {
		return errors.New("usage: deskclip init [--dir PATH] [--force]")
	}
	if err := os.MkdirAll(*dir, 0700); err != nil {
		return err
	}
	certPath := filepath.Join(*dir, "cert.pem")
	keyPath := filepath.Join(*dir, "key.pem")
	if !*force {
		if _, err := os.Stat(certPath); err == nil {
			return fmt.Errorf("identity already exists in %s (pass --force to replace)", *dir)
		}
		if _, err := os.Stat(keyPath); err == nil {
			return fmt.Errorf("identity already exists in %s (pass --force to replace)", *dir)
		}
	}
	certPEM, keyPEM, der, err := generateIdentityPEM()
	if err != nil {
		return err
	}
	if err := writeFileAtomic(keyPath, keyPEM, 0600); err != nil {
		return err
	}
	if err := writeFileAtomic(certPath, certPEM, 0644); err != nil {
		return err
	}
	fmt.Fprintf(out, "dir: %s\n", *dir)
	fmt.Fprintf(out, "service: %s\n", serviceName(der))
	fmt.Fprintf(out, "cert: %s\n", certPath)
	fmt.Fprintf(out, "next: copy %s to the peer and run deskclip pair\n", certPath)
	return nil
}

func runPair(args []string, in io.Reader, out io.Writer) error {
	defaultDir, err := defaultDeskclipDir()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("pair", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", defaultDir, "")
	role := fs.String("role", "", "")
	peerSource := fs.String("peer", "", "")
	addr := fs.String("addr", "", "")
	if err := fs.Parse(args); err != nil {
		return errors.New("usage: deskclip pair --role listen|connect --peer CERT_PATH|- [--addr ADDR] [--dir PATH]")
	}
	if *role != "listen" && *role != "connect" {
		return errors.New("set --role listen or --role connect")
	}
	if *peerSource == "" {
		return errors.New("set --peer to the peer certificate path or - for stdin")
	}
	var peerPEM []byte
	if *peerSource == "-" {
		peerPEM, err = io.ReadAll(io.LimitReader(in, 64<<10))
	} else {
		peerPEM, err = os.ReadFile(*peerSource)
	}
	if err != nil {
		return err
	}
	peerCert, err := parsePeerCertificate(peerPEM)
	if err != nil {
		return err
	}
	value := *addr
	var line string
	if *role == "listen" {
		if value == "" {
			value = defaultListenAddr
		}
		if _, _, err := net.SplitHostPort(value); err != nil {
			return fmt.Errorf("invalid listen address %q: %w", value, err)
		}
		line = "LISTEN=" + value
	} else {
		if value == "" {
			value = defaultConnectAddr
		}
		if value != "mdns" {
			if _, _, err := net.SplitHostPort(value); err != nil {
				return fmt.Errorf("invalid connect address %q: %w", value, err)
			}
		}
		line = "CONNECT=" + value
	}
	if err := os.MkdirAll(*dir, 0700); err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(*dir, "peer.pem"), peerPEM, 0644); err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(*dir, "connection"), []byte(line+"\n"), 0600); err != nil {
		return err
	}
	fmt.Fprintf(out, "dir: %s\n", *dir)
	fmt.Fprintf(out, "connection: %s\n", line)
	fmt.Fprintf(out, "peer_service: %s\n", serviceName(peerCert.Raw))
	if *role == "listen" && shouldAdvertise(value) {
		_, port, _ := net.SplitHostPort(value)
		fmt.Fprintf(out, "firewall: allow TCP port %s from your LAN (e.g. for s in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 fc00::/7 fe80::/10; do sudo ufw allow in from $s to any port %s proto tcp comment 'deskclip lan'; done)\n", port, port)
	}
	fmt.Fprintln(out, "next: systemctl --user daemon-reload && systemctl --user enable --now deskclip.service")
	return nil
}

func runStatus(ctx context.Context, args []string, out io.Writer) error {
	defaultDir, err := defaultDeskclipDir()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", defaultDir, "")
	if err := fs.Parse(args); err != nil {
		return errors.New("usage: deskclip status [--dir PATH]")
	}
	fmt.Fprintf(out, "dir: %s\n", *dir)
	if certPEM, err := os.ReadFile(filepath.Join(*dir, "cert.pem")); err == nil {
		if cert, err := parsePeerCertificate(certPEM); err == nil {
			fmt.Fprintf(out, "local_service: %s\n", serviceName(cert.Raw))
		} else {
			fmt.Fprintln(out, "local_service: invalid cert.pem")
		}
	} else {
		fmt.Fprintln(out, "local_service: missing (run deskclip init)")
	}
	var peerService string
	if peerPEM, err := os.ReadFile(filepath.Join(*dir, "peer.pem")); err == nil {
		if peerCert, err := parsePeerCertificate(peerPEM); err == nil {
			peerService = serviceName(peerCert.Raw)
			fmt.Fprintf(out, "peer_service: %s\n", peerService)
		} else {
			fmt.Fprintln(out, "peer_service: invalid peer.pem")
		}
	} else {
		fmt.Fprintln(out, "peer_service: missing (run deskclip pair)")
	}
	var connLine string
	if rawConn, err := os.ReadFile(filepath.Join(*dir, "connection")); err == nil {
		connLine = strings.TrimSpace(string(rawConn))
		fmt.Fprintf(out, "connection: %s\n", connLine)
	} else {
		fmt.Fprintln(out, "connection: missing (run deskclip pair)")
	}
	if p, err := findAvahiBinary("avahi-browse"); err == nil {
		fmt.Fprintf(out, "avahi_browse: %s\n", p)
	} else {
		fmt.Fprintf(out, "avahi_browse: %v\n", err)
	}
	if p, err := findAvahiBinary("avahi-publish-service"); err == nil {
		fmt.Fprintf(out, "avahi_publish: %s\n", p)
	} else {
		fmt.Fprintf(out, "avahi_publish: %v\n", err)
	}
	if connLine == "CONNECT=mdns" && peerService != "" {
		if addrs, err := discoverPeerAddresses(ctx, peerService); err == nil {
			fmt.Fprintf(out, "discovered: %s\n", strings.Join(addrs, ", "))
		} else {
			fmt.Fprintf(out, "discovered: none (%v)\n", err)
		}
	}
	if state := deskclipServiceState(ctx); state != "" {
		fmt.Fprintf(out, "service: %s\n", state)
	}
	return nil
}

func deskclipServiceState(ctx context.Context) string {
	systemctl, err := exec.LookPath("systemctl")
	if err != nil {
		return ""
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	activeOut, _ := exec.CommandContext(cmdCtx, systemctl, "--user", "is-active", "deskclip.service").Output()
	enabledOut, _ := exec.CommandContext(cmdCtx, systemctl, "--user", "is-enabled", "deskclip.service").Output()
	active := strings.TrimSpace(string(activeOut))
	enabled := strings.TrimSpace(string(enabledOut))
	if active == "" && enabled == "" {
		return ""
	}
	return fmt.Sprintf("active=%s enabled=%s", active, enabled)
}
