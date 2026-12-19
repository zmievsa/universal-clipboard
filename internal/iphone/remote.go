package iphone

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/danielpaulus/go-ios/ios/tunnel/tlspsk"
	"github.com/dchest/siphash"

	"golang.org/x/crypto/chacha20poly1305"
)

type enrollment struct {
	Device, Host              string
	Seed, Peer, Identity, IRK []byte
}

func loadEnrollment(id string) (enrollment, error) {
	var e enrollment
	dir, err := os.UserConfigDir()
	if err != nil {
		return e, err
	}
	path := filepath.Join(dir, "uclip", "iphone", "wireless.json")
	info, err := os.Lstat(path)
	if err != nil {
		path = filepath.Join(dir, "phoneclip", "wireless.json")
		info, err = os.Lstat(path)
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return e, errors.New("missing or insecure wireless enrollment")
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &e) != nil || e.Device != id || len(e.Host) != 36 || len(e.Seed) != 32 || len(e.Peer) != 32 || len(e.Identity) == 0 || len(e.IRK) != 16 {
		return enrollment{}, errors.New("invalid wireless enrollment")
	}
	return e, nil
}

func (e enrollment) matches(txt []string) bool {
	var id, tag string
	for _, item := range txt {
		key, value, _ := strings.Cut(item, "=")
		switch key {
		case "identifier":
			id = value
		case "authTag":
			tag = value
		}
	}
	raw, err := base64.StdEncoding.DecodeString(tag)
	if err != nil || len(raw) != 6 || id == "" {
		return false
	}
	sum := siphash.Hash(binary.LittleEndian.Uint64(e.IRK), binary.LittleEndian.Uint64(e.IRK[8:]), []byte(id))
	expected := binary.BigEndian.AppendUint64(nil, sum)
	return subtle.ConstantTimeCompare(expected[2:], raw) == 1
}

type remoteControl struct {
	net.Conn
	seq int
}

func (c *remoteControl) exchange(message dict) (dict, error) {
	data, err := json.Marshal(dict{"message": message, "originatedBy": "host", "sequenceNumber": c.seq})
	c.seq++
	if err != nil || len(data) > 65535 {
		return nil, errors.New("invalid pairing request")
	}
	frame := binary.BigEndian.AppendUint16([]byte("RPPairing"), uint16(len(data)))
	if _, err = c.Write(append(frame, data...)); err != nil {
		return nil, err
	}
	if _, err = io.ReadFull(c, frame); err != nil {
		return nil, err
	}
	if string(frame[:9]) != "RPPairing" {
		return nil, errors.New("invalid pairing response")
	}
	body := make([]byte, binary.BigEndian.Uint16(frame[9:]))
	if _, err = io.ReadFull(c, body); err != nil {
		return nil, err
	}
	var reply struct{ Message dict }
	if json.Unmarshal(body, &reply) != nil || reply.Message == nil {
		return nil, errors.New("invalid pairing envelope")
	}
	return reply.Message, nil
}

func nested(m dict, keys ...string) dict {
	for _, k := range keys {
		m, _ = m[k].(dict)
	}
	return m
}

func decode(m dict, key string) ([]byte, error) {
	v, _ := m[key].(string)
	if v == "" {
		return nil, errors.New("missing pairing data")
	}
	return base64.StdEncoding.DecodeString(v)
}

func parseTLV(data []byte) (map[byte][]byte, error) {
	out := make(map[byte][]byte)
	for len(data) > 0 {
		if len(data) < 2 || int(data[1])+2 > len(data) {
			return nil, errors.New("malformed pairing data")
		}
		n := int(data[1]) + 2
		out[data[0]] = append(out[data[0]], data[2:n]...)
		data = data[n:]
	}
	return out, nil
}

func (c *remoteControl) verifyStep(state byte, tag byte, value []byte) (map[byte][]byte, error) {
	tlv := append([]byte{6, 1, state, tag, byte(len(value))}, value...)
	event := dict{"data": tlv, "kind": "verifyManualPairing", "startNewSession": state == 1}
	reply, err := c.exchange(dict{"plain": dict{"_0": dict{"event": dict{"_0": dict{"pairingData": dict{"_0": event}}}}}})
	if err != nil {
		return nil, err
	}
	data, err := decode(nested(reply, "plain", "_0", "event", "_0", "pairingData", "_0"), "data")
	if err != nil {
		return nil, err
	}
	fields, err := parseTLV(data)
	if err != nil || fields[7] != nil || !bytes.Equal(fields[6], []byte{state + 1}) {
		return nil, errors.New("pair verification rejected")
	}
	return fields, nil
}

func (e enrollment) verifyDevice(plain, remote, local []byte) error {
	fields, err := parseTLV(plain)
	if err != nil || !bytes.Equal(fields[1], e.Identity) || !ed25519.Verify(e.Peer, bytes.Join([][]byte{remote, fields[1], local}, nil), fields[10]) {
		return errors.New("device signature failed")
	}
	return nil
}

func (c *remoteControl) authenticate(e enrollment) ([]byte, error) {
	hello := dict{"hostOptions": dict{"attemptPairVerify": true}, "wireProtocolVersion": 19}
	reply, err := c.exchange(dict{"plain": dict{"_0": dict{"request": dict{"_0": dict{"handshake": dict{"_0": hello}}}}}})
	if err != nil {
		return nil, err
	}
	if nested(reply, "plain", "_0", "response", "_1", "handshake", "_0") == nil {
		return nil, errors.New("missing handshake")
	}
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	local := key.PublicKey().Bytes()
	fields, err := c.verifyStep(1, 3, local)
	if err != nil {
		return nil, err
	}
	remote, err := ecdh.X25519().NewPublicKey(fields[3])
	if err != nil {
		return nil, err
	}
	secret, err := key.ECDH(remote)
	if err != nil {
		return nil, err
	}
	derived, err := hkdf.Key(sha512.New, secret, []byte("Pair-Verify-Encrypt-Salt"), "Pair-Verify-Encrypt-Info", 32)
	if err != nil {
		return nil, err
	}
	aead, err := chacha20poly1305.New(derived)
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(nil, []byte("\x00\x00\x00\x00PV-Msg02"), fields[5], nil)
	if err != nil {
		return nil, errors.New("invalid encrypted device proof")
	}
	if err = e.verifyDevice(plain, fields[3], local); err != nil {
		return nil, err
	}
	signature := ed25519.Sign(ed25519.NewKeyFromSeed(e.Seed), bytes.Join([][]byte{local, []byte(e.Host), fields[3]}, nil))
	proof := append([]byte{1, byte(len(e.Host))}, e.Host...)
	proof = append(append(proof, 10, 64), signature...)
	_, err = c.verifyStep(3, 5, aead.Seal(nil, []byte("\x00\x00\x00\x00PV-Msg03"), proof, nil))
	if err != nil {
		return nil, err
	}
	return secret, nil
}

func (c *remoteControl) listener(secret []byte) (int, error) {
	req := dict{"key": secret, "peerConnectionsInfo": []dict{{"owningPID": os.Getpid(), "owningProcessName": "CoreDeviceService"}}, "transportProtocolType": "tcp"}
	data, err := json.Marshal(dict{"request": dict{"_0": dict{"createListener": req}}})
	if err != nil {
		return 0, err
	}
	clientKey, err := hkdf.Key(sha512.New, secret, nil, "ClientEncrypt-main", 32)
	if err != nil {
		return 0, err
	}
	serverKey, err := hkdf.Key(sha512.New, secret, nil, "ServerEncrypt-main", 32)
	if err != nil {
		return 0, err
	}
	client, _ := chacha20poly1305.New(clientKey)
	server, _ := chacha20poly1305.New(serverKey)
	nonce := make([]byte, 12)
	reply, err := c.exchange(dict{"streamEncrypted": dict{"_0": client.Seal(nil, nonce, data, nil)}})
	if err != nil {
		return 0, err
	}
	encrypted, err := decode(nested(reply, "streamEncrypted"), "_0")
	if err != nil {
		return 0, err
	}
	plain, err := server.Open(nil, nonce, encrypted, nil)
	if err != nil {
		return 0, err
	}
	var response dict
	if json.Unmarshal(plain, &response) != nil {
		return 0, errors.New("invalid listener response")
	}
	port, _ := nested(response, "response", "_1", "createListener")["port"].(float64)
	if port < 1024 || port > 65535 || port != float64(int(port)) {
		return 0, errors.New("missing tunnel port")
	}
	return int(port), nil
}

type remoteTunnel struct {
	net.Conn
	control net.Conn
}

func (c *remoteTunnel) Close() error { return errors.Join(c.Conn.Close(), c.control.Close()) }

func (e enrollment) connect(ctx context.Context, host string, port int) (net.Conn, error) {
	dial := func(p int) (net.Conn, error) {
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(p)))
		if err == nil {
			deadline, _ := ctx.Deadline()
			conn.SetDeadline(deadline)
		}
		return conn, err
	}
	control, err := dial(port)
	if err != nil {
		return nil, err
	}
	c := remoteControl{Conn: control}
	success := false
	defer func() {
		if !success {
			control.Close()
		}
	}()
	secret, err := c.authenticate(e)
	if err != nil {
		return nil, err
	}
	port, err = c.listener(secret)
	if err != nil {
		return nil, err
	}
	raw, err := dial(port)
	if err != nil {
		return nil, err
	}
	conn, err := tlspsk.Client(raw, secret)
	if err != nil {
		raw.Close()
		return nil, err
	}
	control.SetDeadline(time.Time{})
	conn.SetDeadline(time.Time{})
	success = true
	return &remoteTunnel{conn, control}, nil
}

func remoteWireless(ctx context.Context, id string) (net.Conn, error) {
	e, err := loadEnrollment(id)
	if err != nil {
		return nil, err
	}
	avahiBrowse, err := exec.LookPath("avahi-browse")
	if err != nil {
		return nil, errors.New("avahi-browse not found; install avahi and start avahi-daemon")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, avahiBrowse, "-rptk", "_remotepairing._tcp")
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	defer func() { cancel(); cmd.Wait() }()
	lines := bufio.NewScanner(io.LimitReader(pipe, 1<<20))
	last := errors.New("no paired advertisement")
	for lines.Scan() {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		fields := strings.SplitN(lines.Text(), ";", 10)
		if len(fields) != 10 || fields[0] != "=" || fields[4] != "_remotepairing._tcp" || fields[5] != "local" {
			continue
		}
		port, err := strconv.Atoi(fields[8])
		if err != nil || port < 1024 || port > 65535 {
			continue
		}
		txt := strings.Fields(fields[9])
		for i, v := range txt {
			txt[i] = strings.Trim(v, "\"")
		}
		if !e.matches(txt) {
			continue
		}
		link, err := net.InterfaceByName(fields[1])
		if err != nil || link.Flags&(net.FlagUp|net.FlagMulticast|net.FlagLoopback|net.FlagPointToPoint) != net.FlagUp|net.FlagMulticast {
			continue
		}
		if _, err = os.Stat(filepath.Join("/sys/class/net", link.Name, "device")); err != nil {
			continue
		}
		addrs, _ := link.Addrs()
		host := localHost(net.ParseIP(fields[7]), link.Name, addrs)
		if host == "" {
			continue
		}
		attempt, stop := context.WithTimeout(ctx, 3*time.Second)
		conn, err := e.connect(attempt, host, port)
		stop()
		if err == nil {
			return conn, nil
		}
		last = err
	}
	return nil, last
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
