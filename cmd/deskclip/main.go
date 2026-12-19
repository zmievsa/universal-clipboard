package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"time"
	"unicode/utf8"

	"github.com/zmievsa/universal-clipboard/internal/clipboard"
)

const limit = 256 << 10

func main() {
	identity, err := tls.LoadX509KeyPair("cert.pem", "key.pem")
	if err != nil {
		log.Fatal(err)
	}
	peer, err := os.ReadFile("peer.pem")
	if err != nil {
		log.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(peer) {
		log.Fatal("invalid peer certificate")
	}
	config := &tls.Config{Certificates: []tls.Certificate{identity}, MinVersion: tls.VersionTLS13, RootCAs: roots, ServerName: "deskclip"}
	var desktop clipboard.Desktop
	defer desktop.Close()
	if address := os.Getenv("LISTEN"); address != "" {
		config.ClientAuth = tls.RequireAndVerifyClientCert
		config.ClientCAs = roots
		listener, err := tls.Listen("tcp", address, config)
		if err != nil {
			log.Fatal(err)
		}
		defer listener.Close()
		log.Print("Waiting for peer")
		for {
			conn, err := listener.Accept()
			if err != nil {
				log.Fatal(err)
			}
			serve(conn.(*tls.Conn), &desktop)
		}
	}
	target := os.Getenv("CONNECT")
	if target == "" {
		log.Fatal("set LISTEN or CONNECT")
	}
	for {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 8 * time.Second}, "tcp", target, config)
		if err == nil {
			serve(conn, &desktop)
		} else {
			log.Print(err)
		}
		time.Sleep(5 * time.Second)
	}
}

func serve(conn *tls.Conn, desktop *clipboard.Desktop) {
	defer conn.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := conn.HandshakeContext(ctx); err != nil {
		log.Print(err)
		return
	}
	log.Print("Connected to paired desktop")
	defer log.Print("Desktop disconnected")
	changes := desktop.Watch(ctx)
	incoming := make(chan string)
	go func() {
		defer close(incoming)
		for {
			conn.SetReadDeadline(time.Now().Add(45 * time.Second))
			text, err := receive(conn)
			if err != nil {
				return
			}
			if text != "" {
				select {
				case incoming <- text:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		var text string
		select {
		case value, ok := <-incoming:
			if !ok {
				return
			}
			if err := desktop.Write(ctx, value); err != nil {
				log.Print(err)
				return
			}
			continue
		case _, ok := <-changes:
			if !ok {
				log.Fatal("Wayland watcher stopped")
			}
			text = desktop.Read(ctx, limit)
			if text == "" || len(text) > limit {
				continue
			}
		case <-ticker.C:
		}
		conn.SetWriteDeadline(time.Now().Add(6 * time.Second))
		if _, err := conn.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(text))), text...)); err != nil {
			return
		}
	}
}

func receive(r io.Reader) (string, error) {
	var size uint32
	if err := binary.Read(r, binary.BigEndian, &size); err != nil {
		return "", err
	}
	if size > limit {
		return "", errors.New("oversized copy")
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return "", err
	}
	if !utf8.Valid(data) {
		return "", errors.New("invalid text")
	}
	return string(data), nil
}
