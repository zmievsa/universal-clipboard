package iphone

import (
	"context"
	"errors"
	"log"
	"net"
	"time"
	"unicode/utf8"

	"github.com/danielpaulus/go-ios/ios"
)

const changed = "com.apple.pasteboard.notify.changed"

type Desktop interface {
	Watch(context.Context) <-chan struct{}
	Read(context.Context, int) string
	Write(context.Context, string) error
}

func Run(ctx context.Context, id string, wifi bool, desktop Desktop, limit int) error {
	return RunWithStatus(ctx, id, wifi, desktop, limit, nil)
}

func RunWithStatus(ctx context.Context, id string, wifi bool, desktop Desktop, limit int, onReady func(bool)) error {
	err := runBridge(ctx, id, wifi, desktop, limit, true, onReady)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(3 * time.Second):
		return runBridge(ctx, id, wifi, desktop, limit, false, onReady)
	}
}

func runBridge(ctx context.Context, id string, wifi bool, desktop Desktop, limit int, allowMount bool, onReady func(bool)) error {
	var proxy net.Conn
	var device ios.DeviceEntry
	for waiting := false; ; waiting = true {
		if wifi {
			if c, err := remoteWireless(ctx, id); err == nil {
				proxy = c
				log.Print("Connected via authenticated Wi-Fi.")
				break
			}
		}
		device, _ = usbPhone(usbDevices(ctx), id)
		if device.Properties.SerialNumber != "" {
			service, err := ios.ConnectToService(device, proxyName)
			if err != nil {
				return errors.New("could not open CoreDevice over USB. Unlock the paired iPhone and check Developer Mode")
			}
			proxy = service.Conn()
			log.Print("Connected via USB.")
			break
		}
		if !waiting {
			log.Print("Waiting for the paired iPhone.")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	defer proxy.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	tun, err := openTunnel(ctx, proxy)
	if err != nil {
		return errors.New("could not open the CoreDevice tunnel")
	}
	ports, err := tun.services(ctx, id)
	if err != nil {
		return errors.New("could not verify services on the paired iPhone")
	}
	if ports.board == 0 {
		if !allowMount {
			return errors.New("pasteboard service unavailable after mounting the Developer Disk Image")
		}
		if ports.image == 0 {
			return errors.New("iPhone image service unavailable. Check Developer Mode")
		}
		return tun.mountImage(ctx, ports)
	}
	if ports.notifications == 0 {
		return errors.New("iPhone notification service unavailable")
	}
	notifications, err := tun.dial(ctx, ports.notifications)
	if err != nil {
		return errors.New("could not connect to iPhone notifications")
	}
	defer notifications.Close()
	notes := ios.NewPlistCodecReadWriter(notifications, notifications)
	if ios.RsdCheckin(notifications) != nil || notes.Write(dict{"Command": "ObserveNotification", "Name": changed}) != nil {
		return errors.New("could not subscribe to iPhone notifications")
	}
	notifications.SetDeadline(time.Time{})
	conn, err := tun.dial(ctx, ports.board)
	if err != nil {
		return errors.New("could not connect to the iPhone pasteboard")
	}
	defer conn.Close()
	client, err := connectXPC(conn, 3)
	if err != nil {
		return errors.New("could not start the pasteboard service")
	}
	events := make(chan struct{}, 1)
	go watchPhone(ctx, notes, events)
	return syncText(ctx, boardClient(conn, client), events, desktop, limit, onReady)
}

func watchPhone(ctx context.Context, notes ios.PlistCodecReadWriter, events chan<- struct{}) {
	defer close(events)
	for ctx.Err() == nil {
		var note struct{ Command, Name string }
		if notes.Read(&note) != nil || note.Command == "ProxyDeath" {
			return
		}
		if note.Name == changed {
			// Changes coalesce on the general pasteboard.
			select {
			case events <- struct{}{}:
			default:
			}
		}
	}
}

// A single loop owns the board. Even if a notification arrives during SET,
// its revision is recorded before the next PULL can run.
func syncText(ctx context.Context, request requestFunc, events <-chan struct{}, desktop Desktop, limit int, onReady func(bool)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	initial, err := request(pull("allPromised"))
	if err != nil {
		return errors.New("could not read the iPhone pasteboard revision")
	}
	seen := initial.revision
	copies := desktop.Watch(ctx)
	log.Print("Ready for native text copy and paste.")
	if onReady != nil {
		onReady(true)
		defer onReady(false)
	}
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case _, ok := <-copies:
			if !ok {
				return errors.New("Wayland connection closed")
			}
			text := desktop.Read(ctx, limit)
			if text == "" || len(text) > limit || !utf8.ValidString(text) {
				continue
			}
			result, err := request(setText(text))
			if err != nil {
				return errors.New("could not write the iPhone pasteboard")
			}
			seen = result.revision
			continue
		case _, ok := <-events:
			if !ok {
				return errors.New("iPhone notifications stopped")
			}
		case <-ticker.C: // Also detect a silently broken Wi-Fi connection.
		}
		info, err := request(pull("allPromised"))
		if err != nil {
			return errors.New("could not check the iPhone pasteboard")
		}
		if info.revision == seen {
			continue
		}
		seen = info.revision
		if !info.offersText() {
			continue
		}
		// Resolving secondary rich representations can stall Notes for a minute.
		data, err := request(pull("promiseSecondary"))
		if err != nil {
			return errors.New("could not read the iPhone pasteboard")
		}
		text := data.text()
		if text == "" && data.listsTextAfterRichFormat() {
			data, err = request(pull("allResolved"))
			if err != nil {
				return errors.New("could not read the iPhone pasteboard text")
			}
			text = data.text()
		}
		seen = data.revision
		if text != "" && len(text) <= limit && utf8.ValidString(text) {
			if desktop.Write(ctx, text) != nil {
				return errors.New("could not write the Wayland clipboard")
			}
		}
	}
}
