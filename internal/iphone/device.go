// Package iphone connects a trusted iPhone's CoreDevice pasteboard to UClip.
package iphone

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/danielpaulus/go-ios/ios"
	"github.com/danielpaulus/go-ios/ios/amfi"
	"golang.org/x/term"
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
		} else if strings.Contains(err.Error(), "UserDeniedPairing") {
			return fmt.Errorf("pairing denied (%v). Unplug and reconnect the unlocked iPhone (or run sudo usbreset 05ac:12a8), restart usbmuxd if idevice_id -l is empty, then rerun phoneclip pair and tap Trust", err)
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

func Pair(ctx context.Context, id string) (string, error) {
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
	return serial, nil
}

var ErrDeveloperMode = errors.New("Developer Mode is off. On the iPhone, go to Settings > Privacy & Security > Developer Mode. Turn it on, restart, unlock and confirm the prompt.")

func closePhone(phone *ios.LockDownConnection) {
	phone.Conn().SetDeadline(time.Now().Add(2 * time.Second))
	phone.Close()
}

func disableLegacy(phone *ios.LockDownConnection) error {
	conn := phone.Conn()
	conn.SetDeadline(time.Now().Add(timeout))
	codec := ios.NewPlistCodecReadWriter(conn, conn)
	request := dict{"Label": "uclip", "Request": "SetValue", "Key": "EnableWifiConnections", "Domain": "com.apple.mobile.wireless_lockdown", "Value": false}
	var reply dict
	if codec.Write(request) != nil || codec.Read(&reply) != nil || reply["Request"] != "SetValue" || reply["Error"] != nil {
		return errors.New("could not change wireless access. Unlock the iPhone and retry")
	}
	return nil
}

func DisableLegacyWifi(ctx context.Context, id string) error {
	d, err := waitUSB(ctx, id)
	if err != nil {
		return err
	}
	phone, err := ios.ConnectLockdownWithSession(d)
	if err != nil {
		return errors.New("could not open a trusted iPhone session")
	}
	defer closePhone(phone)
	return disableLegacy(phone)
}
