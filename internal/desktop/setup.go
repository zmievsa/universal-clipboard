package desktop

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/zmievsa/universal-clipboard/internal/hub"
)

const (
	DefaultListenAddr  = ":47158"
	DefaultConnectAddr = "mdns"
)

type Config struct {
	Dir       string
	Role      hub.Role
	Address   string
	Identity  tls.Certificate
	PeerCert  *x509.Certificate
	Roots     *x509.CertPool
	ServiceID string
	PeerID    string
	PeerIDs   []string
}

func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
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

func GenerateIdentityPEM() ([]byte, []byte, []byte, error) {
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

func InitIdentity(dir string, force bool, out io.Writer) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	if !force {
		if _, err := os.Stat(certPath); err == nil {
			return fmt.Errorf("identity already exists in %s (pass --force to replace)", dir)
		}
		if _, err := os.Stat(keyPath); err == nil {
			return fmt.Errorf("identity already exists in %s (pass --force to replace)", dir)
		}
	}
	certPEM, keyPEM, der, err := GenerateIdentityPEM()
	if err != nil {
		return err
	}
	if err := WriteFileAtomic(keyPath, keyPEM, 0600); err != nil {
		return err
	}
	if err := WriteFileAtomic(certPath, certPEM, 0644); err != nil {
		return err
	}
	if out != nil {
		fmt.Fprintf(out, "dir: %s\n", dir)
		fmt.Fprintf(out, "service: %s\n", ServiceName(der))
		fmt.Fprintf(out, "cert: %s\n", certPath)
		fmt.Fprintf(out, "next: copy %s to the peer and run uclip desktop pair\n", certPath)
	}
	return nil
}

func PairPeer(dir string, role hub.Role, peerSource, addr string, in io.Reader, out io.Writer) error {
	if role != hub.RoleListen && role != hub.RoleConnect && role != hub.RolePeer {
		return errors.New("set --role listen, --role connect, or --role peer")
	}
	if peerSource == "" {
		return errors.New("set --peer to the peer certificate path or - for stdin")
	}
	var peerPEM []byte
	var err error
	if peerSource == "-" {
		peerPEM, err = io.ReadAll(io.LimitReader(in, 64<<10))
	} else {
		peerPEM, err = os.ReadFile(peerSource)
	}
	if err != nil {
		return err
	}
	peerCert, err := ParsePeerCertificate(peerPEM)
	if err != nil {
		return err
	}
	value := addr
	var line string
	if role == hub.RoleListen || role == hub.RolePeer {
		if value == "" {
			value = DefaultListenAddr
		}
		if _, _, err := net.SplitHostPort(value); err != nil {
			return fmt.Errorf("invalid listen address %q: %w", value, err)
		}
		if role == hub.RolePeer {
			line = "PEER=" + value
		} else {
			line = "LISTEN=" + value
		}
	} else {
		if value == "" {
			value = DefaultConnectAddr
		}
		if value != "mdns" {
			if _, _, err := net.SplitHostPort(value); err != nil {
				return fmt.Errorf("invalid connect address %q: %w", value, err)
			}
		}
		line = "CONNECT=" + value
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := WriteFileAtomic(filepath.Join(dir, "peer.pem"), peerPEM, 0644); err != nil {
		return err
	}
	if err := WriteFileAtomic(filepath.Join(dir, "connection"), []byte(line+"\n"), 0600); err != nil {
		return err
	}
	if out != nil {
		fmt.Fprintf(out, "dir: %s\n", dir)
		fmt.Fprintf(out, "connection: %s\n", line)
		fmt.Fprintf(out, "peer_service: %s\n", ServiceName(peerCert.Raw))
		if (role == hub.RoleListen || role == hub.RolePeer) && ShouldAdvertise(value) {
			_, port, _ := net.SplitHostPort(value)
			fmt.Fprintf(out, "firewall: allow TCP port %s from your LAN (e.g. for s in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 fc00::/7 fe80::/10; do sudo ufw allow in from $s to any port %s proto tcp comment 'uclip lan'; done)\n", port, port)
		}
		fmt.Fprintln(out, "next: systemctl --user daemon-reload && systemctl --user enable --now uclip.service")
	}
	return nil
}

func ParseConnectionFile(path string) (hub.Role, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return hub.RoleNone, "", err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if v, ok := strings.CutPrefix(line, "LISTEN="); ok && v != "" {
			return hub.RoleListen, strings.TrimSpace(v), nil
		}
		if v, ok := strings.CutPrefix(line, "CONNECT="); ok && v != "" {
			return hub.RoleConnect, strings.TrimSpace(v), nil
		}
		if v, ok := strings.CutPrefix(line, "PEER="); ok && v != "" {
			return hub.RolePeer, strings.TrimSpace(v), nil
		}
	}
	if err := scanner.Err(); err != nil {
		return hub.RoleNone, "", err
	}
	return hub.RoleNone, "", errors.New("connection file must set LISTEN, CONNECT, or PEER")
}

func AddPeer(dir, peerSource string, in io.Reader, out io.Writer) error {
	if peerSource == "" {
		return errors.New("set --peer to the peer certificate path or - for stdin")
	}
	var peerPEM []byte
	var err error
	if peerSource == "-" {
		peerPEM, err = io.ReadAll(io.LimitReader(in, 64<<10))
	} else {
		peerPEM, err = os.ReadFile(peerSource)
	}
	if err != nil {
		return err
	}
	peerCert, err := ParsePeerCertificate(peerPEM)
	if err != nil {
		return err
	}
	peersDir := filepath.Join(dir, "peers.d")
	if err := os.MkdirAll(peersDir, 0700); err != nil {
		return err
	}
	serviceID := ServiceName(peerCert.Raw)
	dest := filepath.Join(peersDir, serviceID+".pem")
	if err := WriteFileAtomic(dest, peerPEM, 0644); err != nil {
		return err
	}
	if out != nil {
		fmt.Fprintf(out, "dir: %s\n", dir)
		fmt.Fprintf(out, "peer_service: %s\n", serviceID)
		fmt.Fprintf(out, "peer_file: %s\n", dest)
		fmt.Fprintln(out, "next: systemctl --user restart uclip.service")
	}
	return nil
}

func LoadConfig(dir string) (*Config, error) {
	identity, err := tls.LoadX509KeyPair(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"))
	if err != nil {
		return nil, err
	}
	certs, err := loadPeerCertificates(dir)
	if err != nil {
		return nil, err
	}
	localID := ServiceName(identity.Certificate[0])
	roots := x509.NewCertPool()
	seen := make(map[string]struct{}, len(certs))
	peerIDs := make([]string, 0, len(certs))
	var firstCert *x509.Certificate
	for _, cert := range certs {
		id := ServiceName(cert.Raw)
		if id == localID {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		roots.AddCert(cert)
		peerIDs = append(peerIDs, id)
		if firstCert == nil {
			firstCert = cert
		}
	}
	if len(peerIDs) == 0 {
		return nil, os.ErrNotExist
	}
	role, addr, err := ParseConnectionFile(filepath.Join(dir, "connection"))
	if err != nil {
		return nil, err
	}
	return &Config{
		Dir:       dir,
		Role:      role,
		Address:   addr,
		Identity:  identity,
		PeerCert:  firstCert,
		Roots:     roots,
		ServiceID: localID,
		PeerID:    peerIDs[0],
		PeerIDs:   peerIDs,
	}, nil
}

func loadPeerCertificates(dir string) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	peerPath := filepath.Join(dir, "peer.pem")
	if raw, err := os.ReadFile(peerPath); err == nil {
		parsed, parseErr := ParsePeerCertificates(raw)
		if parseErr != nil {
			return nil, parseErr
		}
		certs = append(certs, parsed...)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	entries, err := os.ReadDir(filepath.Join(dir, "peers.d"))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".pem") {
			continue
		}
		raw, readErr := os.ReadFile(filepath.Join(dir, "peers.d", entry.Name()))
		if readErr != nil {
			return nil, readErr
		}
		parsed, parseErr := ParsePeerCertificates(raw)
		if parseErr != nil {
			return nil, parseErr
		}
		certs = append(certs, parsed...)
	}
	if len(certs) == 0 {
		return nil, os.ErrNotExist
	}
	return certs, nil
}
