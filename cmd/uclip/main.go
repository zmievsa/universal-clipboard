package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zmievsa/universal-clipboard/internal/clipboard"
	"github.com/zmievsa/universal-clipboard/internal/desktop"
	"github.com/zmievsa/universal-clipboard/internal/hub"
	"github.com/zmievsa/universal-clipboard/internal/iphone"
)

const clipboardLimit = 256 << 10

var validDeviceID = regexp.MustCompile("^[a-fA-F0-9-]{16,64}$")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if err := os.Setenv("USBMUXD_SOCKET_ADDRESS", "unix:///var/run/usbmuxd"); err != nil {
		return err
	}
	if len(args) == 0 {
		return errors.New("usage: uclip run | status | pair iphone | desktop init|pair|add-peer | enable|disable iphone|desktop | migrate | disable-legacy-wifi")
	}
	paths, err := resolvePaths()
	if err != nil {
		return err
	}
	switch args[0] {
	case "run":
		return runDaemon(ctx, paths, args[1:])
	case "status":
		return runStatus(ctx, paths, out)
	case "migrate":
		migrated, err := migrateLegacy(paths)
		if err != nil {
			return err
		}
		if migrated {
			fmt.Fprintf(out, "migrated legacy credentials into %s\n", paths.root)
		} else {
			fmt.Fprintf(out, "nothing to migrate in %s\n", paths.root)
		}
		return nil
	case "pair":
		if len(args) != 2 || args[1] != "iphone" {
			return errors.New("usage: uclip pair iphone")
		}
		return pairIPhone(ctx, paths.iphoneDir)
	case "disable-legacy-wifi":
		id, ok := readDeviceID(paths.iphoneDir)
		if !ok {
			return errors.New("connect an unlocked iPhone by USB and run uclip pair iphone first")
		}
		return iphone.DisableLegacyWifi(ctx, id)
	case "desktop":
		return runDesktopCommand(paths.desktopDir, args[1:], in, out)
	case "enable":
		return setTransportEnabled(paths, args[1:], true, out)
	case "disable":
		return setTransportEnabled(paths, args[1:], false, out)
	default:
		return errors.New("usage: uclip run | status | pair iphone | desktop init|pair|add-peer | enable|disable iphone|desktop | migrate | disable-legacy-wifi")
	}
}

func runDesktopCommand(defaultDir string, args []string, in io.Reader, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: uclip desktop init|pair|add-peer")
	}
	switch args[0] {
	case "init":
		fs := flag.NewFlagSet("desktop init", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		dir := fs.String("dir", defaultDir, "")
		force := fs.Bool("force", false, "")
		if err := fs.Parse(args[1:]); err != nil {
			return errors.New("usage: uclip desktop init [--dir PATH] [--force]")
		}
		return desktop.InitIdentity(*dir, *force, out)
	case "pair":
		fs := flag.NewFlagSet("desktop pair", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		dir := fs.String("dir", defaultDir, "")
		role := fs.String("role", "", "")
		peer := fs.String("peer", "", "")
		addr := fs.String("addr", "", "")
		if err := fs.Parse(args[1:]); err != nil {
			return errors.New("usage: uclip desktop pair --role listen|connect|peer --peer CERT_PATH|- [--addr ADDR] [--dir PATH]")
		}
		return desktop.PairPeer(*dir, hub.Role(*role), *peer, *addr, in, out)
	case "add-peer":
		fs := flag.NewFlagSet("desktop add-peer", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		dir := fs.String("dir", defaultDir, "")
		peer := fs.String("peer", "", "")
		if err := fs.Parse(args[1:]); err != nil {
			return errors.New("usage: uclip desktop add-peer --peer CERT_PATH|- [--dir PATH]")
		}
		return desktop.AddPeer(*dir, *peer, in, out)
	default:
		return errors.New("usage: uclip desktop init|pair|add-peer")
	}
}

func setTransportEnabled(paths configPaths, args []string, enabled bool, out io.Writer) error {
	if len(args) != 1 || (args[0] != "iphone" && args[0] != "desktop") {
		return errors.New("usage: uclip enable|disable iphone|desktop")
	}
	dir := paths.iphoneDir
	if args[0] == "desktop" {
		dir = paths.desktopDir
	}
	marker := filepath.Join(dir, "disabled")
	if enabled {
		if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
			return err
		}
		fmt.Fprintf(out, "%s transport enabled\n", args[0])
		return nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := desktop.WriteFileAtomic(marker, []byte("disabled\n"), 0600); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s transport disabled\n", args[0])
	return nil
}

func pairIPhone(ctx context.Context, iphoneDir string) error {
	if err := os.MkdirAll(iphoneDir, 0700); err != nil {
		return err
	}
	pairCtx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	id, err := iphone.Pair(pairCtx, "")
	if err != nil {
		return err
	}
	if !validDeviceID.MatchString(id) {
		return errors.New("invalid iPhone identifier")
	}
	return desktop.WriteFileAtomic(filepath.Join(iphoneDir, "device"), []byte(id), 0600)
}

func readDeviceID(iphoneDir string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(iphoneDir, "device"))
	if err != nil {
		return "", false
	}
	id := strings.TrimSpace(string(raw))
	if !validDeviceID.MatchString(id) {
		return "", false
	}
	return id, true
}

func runDaemon(ctx context.Context, paths configPaths, args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	usbOnly := fs.Bool("usb-only", false, "")
	if err := fs.Parse(args); err != nil {
		return errors.New("usage: uclip run [--usb-only]")
	}
	if migrated, err := migrateLegacy(paths); err != nil {
		log.Printf("legacy migration warning: %v", err)
	} else if migrated {
		log.Printf("Migrated legacy credentials into %s", paths.root)
	}
	phoneDisabled := fileExists(filepath.Join(paths.iphoneDir, "disabled"))
	desktopDisabled := fileExists(filepath.Join(paths.desktopDir, "disabled"))
	deviceID, phoneConfigured := readDeviceID(paths.iphoneDir)

	var deskCfg *desktop.Config
	var deskErr error
	if !desktopDisabled {
		if fileExists(filepath.Join(paths.desktopDir, "connection")) || fileExists(filepath.Join(paths.desktopDir, "peer.pem")) {
			deskCfg, deskErr = desktop.LoadConfig(paths.desktopDir)
		}
	}
	if (!phoneConfigured || phoneDisabled) && (deskCfg == nil || desktopDisabled) {
		if deskErr != nil {
			return fmt.Errorf("desktop config error: %w", deskErr)
		}
		log.Print("No enabled transports configured. Run `uclip pair iphone` or `uclip desktop init`.")
		return nil
	}

	var board clipboard.Desktop
	defer board.Close()

	role := hub.RoleNone
	desktopID := ""
	if deskCfg != nil {
		role = deskCfg.Role
		desktopID = deskCfg.ServiceID
	}
	h := hub.New(&board, hub.Config{
		Limit:           clipboardLimit,
		PhoneConfigured: phoneConfigured,
		PhoneDisabled:   phoneDisabled,
		DesktopRole:     role,
		DesktopID:       desktopID,
		DesktopDisabled: desktopDisabled,
		OnStatus: func(snap hub.Snapshot) {
			writeStatusSnapshot(paths.statusFile, snap)
		},
	}, os.Getpid())
	if deskErr != nil {
		log.Printf("Desktop transport config error: %v", deskErr)
		h.SetDesktopConnected(false, false, "", "error", deskErr.Error())
	} else {
		writeStatusSnapshot(paths.statusFile, h.Snapshot())
	}
	if paths.statusFile != "" {
		defer os.Remove(paths.statusFile)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	if phoneConfigured && !phoneDisabled {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runIPhoneSupervisor(runCtx, h, func(sessionCtx context.Context) error {
				return iphone.RunWithStatus(sessionCtx, deviceID, !*usbOnly, h.PhoneEndpoint(), clipboardLimit, func(ready bool) {
					if ready {
						h.SetLocalPhoneReady(true, "connected", "")
					} else {
						h.SetLocalPhoneReady(false, "waiting", "")
					}
				})
			})
		}()
	}
	if deskCfg != nil && !desktopDisabled {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runDesktopSupervisor(runCtx, h, func(sessionCtx context.Context) error {
				return desktop.Run(sessionCtx, deskCfg, h, clipboardLimit)
			})
		}()
	}

	waylandErr := h.RunWayland(runCtx)
	cancel()
	wg.Wait()
	if ctx.Err() != nil {
		return nil
	}
	return waylandErr
}

func runIPhoneSession(ctx context.Context, h *hub.Hub, runner func(context.Context) error) error {
	sessionCtx, sessionCancel := context.WithCancel(ctx)
	defer sessionCancel()
	done := make(chan error, 1)
	go func() {
		done <- runner(sessionCtx)
	}()
	for {
		select {
		case <-ctx.Done():
			sessionCancel()
			<-done
			return ctx.Err()
		case <-h.PhonePolicyNotify():
			if !h.ShouldRunPhone() {
				sessionCancel()
				return <-done
			}
		case err := <-done:
			return err
		}
	}
}

func runIPhoneSupervisor(ctx context.Context, h *hub.Hub, runner func(context.Context) error) {
	for ctx.Err() == nil {
		if !h.ShouldRunPhone() {
			select {
			case <-ctx.Done():
				return
			case <-h.PhonePolicyNotify():
				continue
			}
		}
		h.SetLocalPhoneReady(false, "waiting", "")
		runErr := runIPhoneSession(ctx, h, runner)
		if ctx.Err() != nil {
			return
		}
		if !h.ShouldRunPhone() {
			h.SetLocalPhoneReady(false, "standby", "peer bridging iPhone")
			continue
		}
		if runErr != nil {
			log.Printf("iPhone transport: %v", runErr)
			h.SetLocalPhoneReady(false, "error", runErr.Error())
		} else {
			h.SetLocalPhoneReady(false, "waiting", "")
		}
		timer := time.NewTimer(3 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-h.PhonePolicyNotify():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func runDesktopSupervisor(ctx context.Context, h *hub.Hub, runner func(context.Context) error) {
	for ctx.Err() == nil {
		err := runner(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("Desktop transport: %v", err)
			h.SetDesktopConnected(false, false, "", "error", err.Error())
		}
		timer := time.NewTimer(5 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func runStatus(ctx context.Context, paths configPaths, out io.Writer) error {
	if _, err := migrateLegacy(paths); err != nil {
		fmt.Fprintf(out, "migration_warning: %v\n", err)
	}
	snap, live := readLiveStatus(paths.statusFile)
	if state := systemdUserState(ctx, "uclip.service"); state != "" {
		fmt.Fprintf(out, "service: %s\n", state)
	}
	if live {
		fmt.Fprintf(out, "daemon: running (pid=%d)\n", snap.PID)
		fmt.Fprintf(out, "phone_bridge: %s\n", snap.PhoneBridge)
	} else {
		fmt.Fprintln(out, "daemon: stopped")
		fmt.Fprintln(out, "phone_bridge: none")
	}

	phoneDisabled := fileExists(filepath.Join(paths.iphoneDir, "disabled"))
	deviceID, phonePaired := readDeviceID(paths.iphoneDir)
	wifiEnrolled := fileExists(filepath.Join(paths.iphoneDir, "wireless.json"))
	iphoneState := "unconfigured"
	if phoneDisabled {
		iphoneState = "disabled"
	} else if live {
		iphoneState = formatTransport(snap.IPhone)
	} else if phonePaired {
		iphoneState = "configured"
	}
	fmt.Fprintf(out, "iphone: %s", iphoneState)
	if phonePaired {
		fmt.Fprintf(out, " (device=%s wifi_enrolled=%t)", deviceID, wifiEnrolled)
	}
	fmt.Fprintln(out)

	desktopDisabled := fileExists(filepath.Join(paths.desktopDir, "disabled"))
	deskCfg, deskErr := desktop.LoadConfig(paths.desktopDir)
	desktopState := "unconfigured"
	if desktopDisabled {
		desktopState = "disabled"
	} else if live {
		desktopState = formatTransport(snap.Desktop)
	} else if deskCfg != nil {
		desktopState = "configured"
	} else if fileExists(filepath.Join(paths.desktopDir, "cert.pem")) || fileExists(filepath.Join(paths.desktopDir, "connection")) {
		desktopState = fmt.Sprintf("error (%v)", deskErr)
	}
	if deskCfg != nil {
		if len(deskCfg.PeerIDs) > 1 {
			fmt.Fprintf(out, "desktop: %s (role=%s addr=%s local=%s peers=%s)", desktopState, deskCfg.Role, deskCfg.Address, deskCfg.ServiceID, strings.Join(deskCfg.PeerIDs, ","))
		} else {
			fmt.Fprintf(out, "desktop: %s (role=%s addr=%s local=%s peer=%s)", desktopState, deskCfg.Role, deskCfg.Address, deskCfg.ServiceID, deskCfg.PeerID)
		}
	} else {
		fmt.Fprintf(out, "desktop: %s", desktopState)
	}
	fmt.Fprintln(out)

	if deskCfg != nil && (deskCfg.Role == hub.RolePeer || (deskCfg.Role == hub.RoleConnect && deskCfg.Address == "mdns")) && (!live || snap.Desktop.State != "connected") {
		if peers, err := desktop.DiscoverPeers(ctx, deskCfg.PeerIDs); err == nil {
			var found []string
			for _, p := range peers {
				found = append(found, fmt.Sprintf("%s=%s", p.ServiceID, strings.Join(p.Addrs, ",")))
			}
			fmt.Fprintf(out, "mdns_discovered: %s\n", strings.Join(found, "; "))
		} else {
			fmt.Fprintf(out, "mdns_discovered: none (%v)\n", err)
		}
	}
	if p, err := desktop.FindAvahiBinary("avahi-browse"); err == nil {
		fmt.Fprintf(out, "avahi_browse: %s\n", p)
	} else {
		fmt.Fprintf(out, "avahi_browse: %v\n", err)
	}
	if p, err := desktop.FindAvahiBinary("avahi-publish-service"); err == nil {
		fmt.Fprintf(out, "avahi_publish: %s\n", p)
	} else {
		fmt.Fprintf(out, "avahi_publish: %v\n", err)
	}
	if conn, err := net.DialTimeout("unix", "/var/run/usbmuxd", time.Second); err == nil {
		conn.Close()
		fmt.Fprintln(out, "usbmuxd: reachable")
	} else {
		fmt.Fprintf(out, "usbmuxd: unavailable (%v)\n", err)
	}
	return nil
}

func formatTransport(t hub.TransportSnapshot) string {
	var parts []string
	parts = append(parts, t.State)
	if t.Protocol != "" {
		parts = append(parts, t.Protocol)
	}
	if t.PeerAddr != "" {
		parts = append(parts, t.PeerAddr)
	}
	if t.Detail != "" {
		parts = append(parts, t.Detail)
	}
	return strings.Join(parts, ", ")
}

func systemdUserState(ctx context.Context, unit string) string {
	systemctl, err := exec.LookPath("systemctl")
	if err != nil {
		return ""
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	activeOut, _ := exec.CommandContext(cmdCtx, systemctl, "--user", "is-active", unit).Output()
	enabledOut, _ := exec.CommandContext(cmdCtx, systemctl, "--user", "is-enabled", unit).Output()
	active := strings.TrimSpace(string(activeOut))
	enabled := strings.TrimSpace(string(enabledOut))
	if active == "" && enabled == "" {
		return ""
	}
	return fmt.Sprintf("active=%s enabled=%s", active, enabled)
}
