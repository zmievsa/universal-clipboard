package main

import (
	"context"
	"errors"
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
	"syscall"
	"time"

	"github.com/zmievsa/universal-clipboard/internal/clipboard"
	"github.com/zmievsa/universal-clipboard/internal/iphone"
)

var validDeviceID = regexp.MustCompile("^[a-fA-F0-9-]{16,64}$")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, args []string) error {
	if err := os.Setenv("USBMUXD_SOCKET_ADDRESS", "unix:///var/run/usbmuxd"); err != nil {
		return err
	}
	if len(args) != 1 {
		return errors.New("usage: phoneclip pair | status | run | disable-legacy-wifi | run-wifi")
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	dir = filepath.Join(dir, "phoneclip")
	path := filepath.Join(dir, "device")
	if args[0] == "status" {
		return printStatus(ctx, dir, os.Stdout)
	}
	if args[0] == "pair" {
		if err := os.MkdirAll(dir, 0700); err != nil {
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
		f, err := os.CreateTemp(dir, ".device-*")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		_, err = f.WriteString(id)
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		return os.Rename(f.Name(), path)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !validDeviceID.Match(raw) {
		return errors.New("connect an unlocked iPhone by USB and run phoneclip pair first")
	}
	id := string(raw)
	switch args[0] {
	case "disable-legacy-wifi":
		return iphone.DisableLegacyWifi(ctx, id)
	case "run", "run-wifi":
		var desktop clipboard.Desktop
		defer desktop.Close()
		return iphone.Run(ctx, id, args[0] == "run-wifi", &desktop, 256<<10)
	default:
		return errors.New("unknown command")
	}
}

func printStatus(ctx context.Context, dir string, out io.Writer) error {
	devicePath := filepath.Join(dir, "device")
	raw, err := os.ReadFile(devicePath)
	paired := err == nil && validDeviceID.Match(raw)
	if paired {
		fmt.Fprintf(out, "paired: yes (%s)\n", strings.TrimSpace(string(raw)))
	} else {
		fmt.Fprintf(out, "paired: no (run phoneclip pair with an unlocked iPhone over USB)\n")
	}
	if _, err := os.Stat(filepath.Join(dir, "wireless.json")); err == nil {
		fmt.Fprintln(out, "wifi_enrolled: yes")
	} else {
		fmt.Fprintln(out, "wifi_enrolled: no (run enroll.py over USB for Wi-Fi sync)")
	}
	if avahiPath, err := exec.LookPath("avahi-browse"); err == nil {
		fmt.Fprintf(out, "avahi_browse: %s\n", avahiPath)
	} else {
		fmt.Fprintln(out, "avahi_browse: missing (install avahi and start avahi-daemon)")
	}
	if conn, err := net.DialTimeout("unix", "/var/run/usbmuxd", time.Second); err == nil {
		conn.Close()
		fmt.Fprintln(out, "usbmuxd: reachable")
	} else {
		fmt.Fprintf(out, "usbmuxd: unavailable (%v)\n", err)
	}
	if state := systemdUserState(ctx, "phoneclip.service"); state != "" {
		fmt.Fprintf(out, "service: %s\n", state)
	}
	return nil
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
