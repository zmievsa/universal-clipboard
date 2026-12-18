package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/zmievsa/universal-clipboard/internal/clipboard"
	"github.com/zmievsa/universal-clipboard/internal/iphone"
)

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
		return errors.New("usage: phoneclip pair | run | enable-wifi | disable-wifi | run-wifi")
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	dir = filepath.Join(dir, "phoneclip")
	path := filepath.Join(dir, "device")
	valid := regexp.MustCompile("^[a-fA-F0-9-]{16,64}$")
	if args[0] == "pair" {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		pairCtx, cancel := context.WithTimeout(ctx, 4*time.Minute)
		defer cancel()
		id, err := iphone.Pair(pairCtx, "", false)
		if err != nil {
			return err
		}
		if !valid.MatchString(id) {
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
	if err != nil || !valid.Match(raw) {
		return errors.New("connect an unlocked iPhone by USB and run phoneclip pair first")
	}
	id := string(raw)
	switch args[0] {
	case "enable-wifi":
		_, err := iphone.Pair(ctx, id, true)
		return err
	case "disable-wifi":
		return iphone.DisableWifi(ctx, id)
	case "run", "run-wifi":
		var desktop clipboard.Desktop
		defer desktop.Close()
		return iphone.Run(ctx, id, args[0] == "run-wifi", &desktop, 256<<10)
	default:
		return errors.New("unknown command")
	}
}
