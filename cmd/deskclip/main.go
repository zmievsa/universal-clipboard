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
	"os/signal"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/zmievsa/universal-clipboard/internal/clipboard"
)

const (
	limit             = 256 << 10
	handshakeTimeout  = 5 * time.Second
	dialTimeout       = 4 * time.Second
	staticDialTimeout = 8 * time.Second
	reconnectDelay    = 2 * time.Second
	retryDelay        = 5 * time.Second
	maxHandshakes     = 8
)

type clipboardStore interface {
	Watch(ctx context.Context) <-chan struct{}
	Read(ctx context.Context, limit int) string
	Write(ctx context.Context, text string) error
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if len(os.Args) > 1 {
		var err error
		switch os.Args[1] {
		case "init":
			err = runInit(os.Args[2:], os.Stdout)
		case "pair":
			err = runPair(os.Args[2:], os.Stdin, os.Stdout)
		case "status":
			err = runStatus(ctx, os.Args[2:], os.Stdout)
		default:
			err = errors.New("usage: deskclip [init | pair | status]")
		}
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	identity, err := tls.LoadX509KeyPair("cert.pem", "key.pem")
	if err != nil {
		log.Fatal(err)
	}
	peerPEM, err := os.ReadFile("peer.pem")
	if err != nil {
		log.Fatal(err)
	}
	peerCert, err := parsePeerCertificate(peerPEM)
	if err != nil {
		log.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(peerPEM) {
		log.Fatal("invalid peer certificate")
	}
	config := &tls.Config{
		Certificates: []tls.Certificate{identity},
		MinVersion:   tls.VersionTLS13,
		RootCAs:      roots,
		ServerName:   "deskclip",
	}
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
		if shouldAdvertise(address) {
			if tcpAddr, ok := listener.Addr().(*net.TCPAddr); ok {
				name := serviceName(identity.Certificate[0])
				log.Printf("Advertising %s on port %d", name, tcpAddr.Port)
				go advertiseLoop(ctx, name, tcpAddr.Port)
			}
		}
		log.Print("Waiting for peer")
		if err := listenAndServe(ctx, listener, &desktop); err != nil && ctx.Err() == nil {
			log.Fatal(err)
		}
		return
	}
	target := os.Getenv("CONNECT")
	if target == "" {
		log.Fatal("set LISTEN or CONNECT")
	}
	if target == "mdns" {
		connectMDNS(ctx, serviceName(peerCert.Raw), config, &desktop)
		return
	}
	connectStatic(ctx, target, config, &desktop)
}

func listenAndServe(ctx context.Context, listener net.Listener, desktop clipboardStore) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		<-runCtx.Done()
		listener.Close()
	}()
	authed := make(chan *tls.Conn)
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		var activeCancel context.CancelFunc
		var activeConn *tls.Conn
		var activeDone chan struct{}
		stopActive := func() {
			if activeCancel == nil {
				return
			}
			activeCancel()
			activeConn.Close()
			<-activeDone
			activeCancel = nil
			activeConn = nil
			activeDone = nil
		}
		defer stopActive()
		for {
			select {
			case <-runCtx.Done():
				return
			case next := <-authed:
				stopActive()
				sessionCtx, sessionCancel := context.WithCancel(runCtx)
				done := make(chan struct{})
				activeCancel = sessionCancel
				activeConn = next
				activeDone = done
				go func(c *tls.Conn) {
					defer close(done)
					serve(sessionCtx, c, desktop)
				}(next)
			}
		}
	}()
	sem := make(chan struct{}, maxHandshakes)
	var handshakes sync.WaitGroup
	var acceptErr error
	for {
		raw, err := listener.Accept()
		if err != nil {
			if runCtx.Err() == nil {
				acceptErr = err
			}
			break
		}
		conn, ok := raw.(*tls.Conn)
		if !ok {
			raw.Close()
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-runCtx.Done():
			conn.Close()
			continue
		}
		handshakes.Add(1)
		go func(c *tls.Conn) {
			defer handshakes.Done()
			defer func() { <-sem }()
			hsCtx, hsCancel := context.WithTimeout(runCtx, handshakeTimeout)
			c.SetDeadline(time.Now().Add(handshakeTimeout))
			err := c.HandshakeContext(hsCtx)
			hsCancel()
			if err != nil {
				log.Print(err)
				c.Close()
				return
			}
			c.SetDeadline(time.Time{})
			select {
			case authed <- c:
			case <-runCtx.Done():
				c.Close()
			}
		}(conn)
	}
	cancel()
	handshakes.Wait()
	<-serveDone
	return acceptErr
}

func connectMDNS(ctx context.Context, targetName string, config *tls.Config, desktop clipboardStore) {
	var lastErr string
	for ctx.Err() == nil {
		addrs, err := discoverPeerAddresses(ctx, targetName)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if err.Error() != lastErr {
				log.Print(err)
				lastErr = err.Error()
			}
			sleepContext(ctx, retryDelay)
			continue
		}
		connected := false
		for _, addr := range addrs {
			if ctx.Err() != nil {
				return
			}
			conn, dialErr := dialPeer(ctx, addr, dialTimeout, config)
			if dialErr != nil {
				err = dialErr
				continue
			}
			lastErr = ""
			connected = true
			serve(ctx, conn, desktop)
			break
		}
		if !connected {
			if err != nil && err.Error() != lastErr {
				log.Print(err)
				lastErr = err.Error()
			}
			sleepContext(ctx, retryDelay)
			continue
		}
		sleepContext(ctx, reconnectDelay)
	}
}

func connectStatic(ctx context.Context, target string, config *tls.Config, desktop clipboardStore) {
	var lastErr string
	for ctx.Err() == nil {
		conn, err := dialPeer(ctx, target, staticDialTimeout, config)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if err.Error() != lastErr {
				log.Print(err)
				lastErr = err.Error()
			}
			sleepContext(ctx, retryDelay)
			continue
		}
		lastErr = ""
		serve(ctx, conn, desktop)
		sleepContext(ctx, retryDelay)
	}
}

func dialPeer(ctx context.Context, addr string, timeout time.Duration, config *tls.Config) (*tls.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: timeout},
		Config:    config,
	}
	raw, err := dialer.DialContext(dialCtx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	return raw.(*tls.Conn), nil
}

func sleepContext(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func serve(ctx context.Context, conn *tls.Conn, desktop clipboardStore) {
	defer conn.Close()
	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopClose := context.AfterFunc(sessionCtx, func() {
		conn.Close()
	})
	defer stopClose()
	if !conn.ConnectionState().HandshakeComplete {
		conn.SetDeadline(time.Now().Add(handshakeTimeout))
		if err := conn.HandshakeContext(sessionCtx); err != nil {
			log.Print(err)
			return
		}
		conn.SetDeadline(time.Time{})
	}
	log.Printf("Connected to paired desktop (%s)", conn.RemoteAddr())
	defer log.Print("Desktop disconnected")
	changes := desktop.Watch(sessionCtx)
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
				case <-sessionCtx.Done():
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
		case <-sessionCtx.Done():
			return
		case value, ok := <-incoming:
			if !ok {
				return
			}
			if err := desktop.Write(sessionCtx, value); err != nil {
				log.Print(err)
				return
			}
			continue
		case _, ok := <-changes:
			if !ok {
				if sessionCtx.Err() != nil {
					return
				}
				log.Fatal("Wayland watcher stopped")
			}
			text = desktop.Read(sessionCtx, limit)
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
