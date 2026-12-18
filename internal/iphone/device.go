// Package iphone connects a trusted iPhone's CoreDevice pasteboard to UClip.
package iphone

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/danielpaulus/go-ios/ios"
	"github.com/danielpaulus/go-ios/ios/amfi"
	"github.com/grandcat/zeroconf"
	"golang.org/x/term"
	"howett.net/plist"
)

const proxyName = "com.apple.internal.devicecompute.CoreDeviceProxy"

func init() {
	// Device logs can include identifiers and payloads. Only log our own events.
	ios.SetLogger(slog.New(slog.DiscardHandler))
}

func usbmuxd() string {
	if runtime.GOOS == "windows" {
		return "the Apple Devices app"
	}
	return "usbmuxd"
}

const wsaeconnrefused = syscall.Errno(10061)

func usbPhone(devices []ios.DeviceEntry, id string) (ios.DeviceEntry, error) {
	var found ios.DeviceEntry
	for _, d := range devices {
		if d.Properties.ConnectionType != "USB" || id != "" && d.Properties.SerialNumber != id {
			continue
		}
		if found.Properties.SerialNumber != "" {
			return ios.DeviceEntry{}, errors.New("leave only one unlocked iPhone connected by USB and retry")
		}
		found = d
	}
	return found, nil
}

// Bound both the dial and the reply, even if usbmuxd stalls.
func muxRequest[T any](ctx context.Context, request func(*ios.UsbMuxConnection) (T, error)) (T, error) {
	network, addr, _ := strings.Cut(ios.GetUsbmuxdSocket(), "://")
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var dialer net.Dialer
	c, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		var zero T
		return zero, err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	return request(ios.NewUsbMuxConnection(ios.NewDeviceConnectionWithConn(c)))
}

func usbDevices(ctx context.Context) []ios.DeviceEntry {
	devices, _ := muxRequest(ctx, (*ios.UsbMuxConnection).ListDevices)
	return devices.DeviceList
}

func waitUSB(ctx context.Context, id string) (ios.DeviceEntry, error) {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	const message = "Waiting for an unlocked iPhone over USB (2 min, Ctrl+C to cancel)"
	animate := term.IsTerminal(int(os.Stderr.Fd())) && os.Getenv("TERM") != "dumb"
	frames := []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")
	for waiting := false; ; waiting = true {
		list, muxErr := muxRequest(ctx, (*ios.UsbMuxConnection).ListDevices) // Plugging in the first phone can start usbmuxd.
		if ctx.Err() != nil {
			return ios.DeviceEntry{}, ctx.Err()
		}
		if runtime.GOOS == "windows" && errors.Is(muxErr, wsaeconnrefused) {
			return ios.DeviceEntry{}, errors.New("Apple's USB service is not running. Install the Apple Devices app from the Microsoft Store, or restart Apple Mobile Device Service, then try again")
		}
		d, err := usbPhone(list.DeviceList, "")
		if err != nil {
			return d, err
		}
		if serial := d.Properties.SerialNumber; serial != "" {
			if id != "" && serial != id {
				return d, errors.New("reconnect the same iPhone over USB")
			}
			return d, nil
		}
		if !waiting {
			if animate {
				defer fmt.Fprint(os.Stderr, "\r\033[K")
			} else {
				fmt.Fprintln(os.Stderr, message)
			}
		}
		for _, frame := range frames {
			if animate {
				width, _, _ := term.GetSize(int(os.Stderr.Fd()))
				label := message[:min(len(message), max(0, width-3))]
				if os.Getenv("NO_COLOR") == "" {
					fmt.Fprintf(os.Stderr, "\r\033[36m%c\033[0m %s", frame, label)
				} else {
					fmt.Fprintf(os.Stderr, "\r%c %s", frame, label)
				}
			}
			select {
			case <-ctx.Done():
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					hint := "no iPhone detected. Check the USB data cable and " + usbmuxd() + ", then try again"
					if muxErr != nil {
						return d, fmt.Errorf("%s: %w", hint, muxErr)
					}
					return d, errors.New(hint)
				}
				return d, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
}

func awaitTrust(ctx context.Context, pair func() error, prompt io.Writer) error {
	timeout := time.After(2 * time.Minute)
	locked := false
	for {
		err := pair()
		if err == nil {
			return nil
		}
		if strings.Contains(err.Error(), "PasswordProtected") {
			if !locked {
				fmt.Fprintln(prompt, "Unlock the iPhone to continue.")
				locked = true
			}
		} else if !strings.Contains(err.Error(), "PairingDialog") {
			return fmt.Errorf("pairing failed (%v). Unlock the iPhone and accept the Trust prompt", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout:
			return errors.New("timed out waiting for the iPhone to be unlocked and trusted")
		case <-time.After(time.Second):
		}
	}
}

func Pair(ctx context.Context, id string, wifi bool) (string, error) {
	d, err := waitUSB(ctx, id)
	if err != nil {
		return "", err
	}
	fmt.Fprintln(os.Stderr, "Tap Trust on the iPhone if prompted.")
	phone, err := ios.ConnectLockdownWithSession(d)
	if err != nil {
		if err := awaitTrust(ctx, func() error { return ios.Pair(d) }, os.Stderr); err != nil {
			return "", err
		}
		phone, err = ios.ConnectLockdownWithSession(d)
		if err != nil {
			return "", errors.New("could not open a trusted iPhone session")
		}
	}
	defer closePhone(phone)
	serial := d.Properties.SerialNumber
	raw, _ := phone.GetValue("ProductType")
	product, _ := raw.(string)
	udid, err := phone.GetValue("UniqueDeviceID")
	if err != nil || udid != serial || !strings.HasPrefix(product, "iPhone") {
		return "", errors.New("expected a trusted iPhone")
	}
	enabled, err := phone.GetValueForDomain("DeveloperModeStatus", "com.apple.security.mac.amfi")
	if err != nil {
		return "", errors.New("could not check Developer Mode")
	}
	if enabled != true {
		service, err := amfi.New(d)
		if err == nil {
			defer service.Close()
			err = service.RevealDevMode()
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Could not reveal the Developer Mode switch automatically.")
		}
		return serial, ErrDeveloperMode
	}
	if wifi {
		if err := setWifi(phone, true); err != nil {
			return "", err
		}
	}
	return serial, nil
}

var ErrDeveloperMode = errors.New("Developer Mode is off. On the iPhone, go to Settings > Privacy & Security > Developer Mode. Turn it on, restart, unlock and confirm the prompt.")

func closePhone(phone *ios.LockDownConnection) {
	phone.Conn().SetDeadline(time.Now().Add(2 * time.Second))
	phone.Close()
}

func setWifi(phone *ios.LockDownConnection, enabled bool) error {
	conn := phone.Conn()
	conn.SetDeadline(time.Now().Add(timeout))
	codec := ios.NewPlistCodecReadWriter(conn, conn)
	request := dict{"Label": "uclip", "Request": "SetValue", "Key": "EnableWifiConnections", "Domain": "com.apple.mobile.wireless_lockdown", "Value": enabled}
	var reply dict
	if codec.Write(request) != nil || codec.Read(&reply) != nil || reply["Request"] != "SetValue" || reply["Error"] != nil {
		return errors.New("could not change wireless access. Unlock the iPhone and retry")
	}
	return nil
}

func DisableWifi(ctx context.Context, id string) error {
	d, err := waitUSB(ctx, id)
	if err != nil {
		return err
	}
	phone, err := ios.ConnectLockdownWithSession(d)
	if err != nil {
		return errors.New("could not open a trusted iPhone session")
	}
	defer closePhone(phone)
	return setWifi(phone, false)
}

// usbmuxd may be stopped when the phone is unplugged. Linux also stores
// pairing records on disk, including those made by previous UClip releases.
func pairRecord(ctx context.Context, id string) (ios.PairRecord, error) {
	record, err := muxRequest(ctx, func(mux *ios.UsbMuxConnection) (ios.PairRecord, error) {
		return mux.ReadPair(id)
	})
	if err == nil && record.HostID != "" {
		return record, nil
	}
	home, _ := os.UserHomeDir()
	for _, dir := range []string{"/var/lib/lockdown", filepath.Join(home, ".local/share/pymobiledevice3")} {
		data, err := os.ReadFile(filepath.Join(dir, id+".plist"))
		if err == nil {
			if _, err := plist.Unmarshal(data, &record); err == nil && record.HostID != "" {
				return record, nil
			}
		}
	}
	return ios.PairRecord{}, errors.New("pairing record unavailable. Reconnect over USB and rerun setup")
}

func wireless(ctx context.Context, id string) (net.Conn, error) {
	record, err := pairRecord(ctx, id)
	if err != nil {
		return nil, err
	}
	resolver, err := zeroconf.NewResolver()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	entries := make(chan *zeroconf.ServiceEntry, 16)
	if err := resolver.Browse(ctx, "_apple-mobdev2._tcp", "local.", entries); err != nil {
		return nil, err
	}
	for entry := range entries {
		for _, ip := range append(entry.AddrIPv4, entry.AddrIPv6...) {
			if ip.IsLinkLocalUnicast() && ip.To4() == nil {
				continue
			}
			attempt, stop := context.WithTimeout(ctx, 2*time.Second)
			conn, err := wirelessProxy(attempt, ip.String(), id, record)
			stop()
			if err == nil {
				cancel()
				// The resolver may already be blocked delivering more entries.
				for range entries {
				}
				return conn, nil
			}
		}
	}
	return nil, errors.New("paired iPhone unavailable over Wi-Fi")
}

func wirelessProxy(ctx context.Context, host, id string, record ios.PairRecord) (net.Conn, error) {
	dial := func(port int) (*ios.DeviceConnection, error) {
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return nil, err
		}
		deadline, _ := ctx.Deadline()
		conn.SetDeadline(deadline)
		return ios.NewDeviceConnectionWithConn(conn), nil
	}
	// The Bonjour port can be byte-swapped. Lockdown listens on TCP 62078.
	conn, err := dial(62078)
	if err != nil {
		return nil, err
	}
	phone := ios.NewLockDownConnection(conn)
	start := func(name string) (net.Conn, error) {
		svc, err := phone.StartService(name)
		if err != nil {
			return nil, err
		}
		service, err := dial(int(svc.Port))
		if err != nil {
			return nil, err
		}
		if !svc.EnableServiceSSL {
			service.Close()
			return nil, errors.New("wireless service requires TLS")
		}
		if err := service.EnableSessionSsl(record); err != nil || !pairedPeer(service.Conn(), record) {
			service.Close()
			return nil, errors.New("could not authenticate the iPhone service")
		}
		service.Conn().SetDeadline(time.Time{})
		return service.Conn(), nil
	}
	if _, err := phone.StartSession(record); err != nil {
		conn.Close()
		return nil, err
	}
	if !pairedPeer(conn.Conn(), record) {
		conn.Close()
		return nil, errors.New("unexpected iPhone certificate")
	}
	udid, err := phone.GetValue("UniqueDeviceID")
	if err != nil || udid != id {
		conn.Close()
		return nil, errors.New("unexpected iPhone")
	}

	// A network host must answer the device's heartbeat for the full
	// lifetime of its services. Open it before requesting CoreDevice.
	heartbeat, err := start("com.apple.mobile.heartbeat")
	if err != nil {
		conn.Close()
		return nil, err
	}
	go answerHeartbeat(heartbeat)
	proxy, err := start(proxyName)
	if err != nil {
		heartbeat.Close()
		conn.Close()
		return nil, err
	}
	return &wifiTunnel{Conn: proxy, heartbeat: heartbeat, lockdown: conn.Conn()}, nil
}

type wifiTunnel struct {
	net.Conn
	heartbeat, lockdown net.Conn
}

func (c *wifiTunnel) Close() error {
	return errors.Join(c.Conn.Close(), c.heartbeat.Close(), c.lockdown.Close())
}

func answerHeartbeat(conn net.Conn) {
	defer conn.Close()
	codec := ios.NewPlistCodecReadWriter(conn, conn)
	for {
		var ping dict
		if codec.Read(&ping) != nil || codec.Write(dict{"Command": "Polo"}) != nil {
			return
		}
	}
}

// Bonjour is discovery only. Check the TLS peer against the USB pairing.
func pairedPeer(conn net.Conn, record ios.PairRecord) bool {
	secure, ok := conn.(*tls.Conn)
	cert, _ := pem.Decode(record.DeviceCertificate)
	if !ok || cert == nil {
		return false
	}
	peers := secure.ConnectionState().PeerCertificates
	return len(peers) > 0 && bytes.Equal(peers[0].Raw, cert.Bytes)
}
