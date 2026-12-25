package desktop

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/zmievsa/universal-clipboard/internal/hub"
)

const (
	ProtoV2           = "uclip/2"
	handshakeTimeout  = 5 * time.Second
	dialTimeout       = 4 * time.Second
	staticDialTimeout = 8 * time.Second
	reconnectDelay    = 2 * time.Second
	retryDelay        = 5 * time.Second
	maxHandshakes     = 8
)

const (
	frameHeartbeat   byte = 0x00
	frameDesktopCopy byte = 0x01
	framePhoneCopy   byte = 0x02
	frameBridgeState byte = 0x03
)

type wireFrame struct {
	kind       byte
	text       string
	phoneReady bool
}

func ServerTLSConfig(cfg *Config) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{cfg.Identity},
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{ProtoV2},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    cfg.Roots,
		RootCAs:      cfg.Roots,
		ServerName:   "deskclip",
	}
}

func ClientTLSConfig(cfg *Config) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{cfg.Identity},
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{ProtoV2},
		RootCAs:      cfg.Roots,
		ServerName:   "deskclip",
	}
}

func ShouldDialPeer(localID string, peer DiscoveredPeer) bool {
	return !peer.IsPeer || localID < peer.ServiceID
}

func Run(ctx context.Context, cfg *Config, h *hub.Hub, limit int) error {
	if cfg.Role == hub.RoleListen {
		listener, err := tls.Listen("tcp", cfg.Address, ServerTLSConfig(cfg))
		if err != nil {
			h.SetDesktopConnected(false, false, "", "error", err.Error())
			return err
		}
		defer listener.Close()
		if ShouldAdvertise(cfg.Address) {
			if tcpAddr, ok := listener.Addr().(*net.TCPAddr); ok {
				log.Printf("Advertising %s on port %d", cfg.ServiceID, tcpAddr.Port)
				go AdvertiseLoop(ctx, cfg.ServiceID, tcpAddr.Port)
			}
		}
		h.SetDesktopConnected(false, false, "", "waiting", "listening on "+cfg.Address)
		log.Print("Waiting for desktop peer")
		return ListenAndServe(ctx, listener, h, limit)
	}
	if cfg.Role == hub.RolePeer {
		listener, err := tls.Listen("tcp", cfg.Address, ServerTLSConfig(cfg))
		if err != nil {
			h.SetDesktopConnected(false, false, "", "error", err.Error())
			return err
		}
		defer listener.Close()
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		if ShouldAdvertise(cfg.Address) {
			if tcpAddr, ok := listener.Addr().(*net.TCPAddr); ok {
				log.Printf("Advertising %s on port %d (%s)", cfg.ServiceID, tcpAddr.Port, PeerRoleTXT)
				go AdvertiseLoop(runCtx, cfg.ServiceID, tcpAddr.Port, PeerRoleTXT)
			}
		}
		h.SetDesktopIdle("waiting", "peer mesh on "+cfg.Address)
		log.Printf("Starting desktop peer mesh on %s", cfg.Address)
		var dialLoopWG sync.WaitGroup
		dialLoopWG.Add(1)
		go func() {
			defer dialLoopWG.Done()
			connectPeersMDNS(runCtx, cfg, ClientTLSConfig(cfg), h, limit)
		}()
		err = ListenAndServe(runCtx, listener, h, limit)
		cancel()
		dialLoopWG.Wait()
		return err
	}
	tlsCfg := ClientTLSConfig(cfg)
	if cfg.Address == "mdns" {
		connectMDNS(ctx, cfg.PeerIDs, tlsCfg, h, limit)
		return ctx.Err()
	}
	connectStatic(ctx, cfg.Address, tlsCfg, h, limit)
	return ctx.Err()
}

func peerServiceID(conn *tls.Conn) string {
	state := conn.ConnectionState()
	if len(state.PeerCertificates) > 0 {
		return ServiceName(state.PeerCertificates[0].Raw)
	}
	return conn.RemoteAddr().String()
}

type activePeerSession struct {
	cancel context.CancelFunc
	conn   *tls.Conn
	done   chan struct{}
}

func ListenAndServe(ctx context.Context, listener net.Listener, h *hub.Hub, limit int) error {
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
		active := make(map[string]*activePeerSession)
		stopSession := func(id string) {
			sess := active[id]
			if sess == nil {
				return
			}
			delete(active, id)
			sess.cancel()
			sess.conn.Close()
			<-sess.done
		}
		defer func() {
			for id := range active {
				stopSession(id)
			}
		}()
		for {
			select {
			case <-runCtx.Done():
				return
			case next := <-authed:
				peerID := peerServiceID(next)
				stopSession(peerID)
				sessionCtx, sessionCancel := context.WithCancel(runCtx)
				done := make(chan struct{})
				active[peerID] = &activePeerSession{
					cancel: sessionCancel,
					conn:   next,
					done:   done,
				}
				go func(c *tls.Conn) {
					defer close(done)
					ServeConn(sessionCtx, c, h, limit)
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

func connectPeersMDNS(ctx context.Context, cfg *Config, tlsCfg *tls.Config, h *hub.Hub, limit int) {
	var mu sync.Mutex
	active := make(map[string]struct{})
	var wg sync.WaitGroup
	defer wg.Wait()
	var lastErr string
	for ctx.Err() == nil {
		peers, err := DiscoverPeers(ctx, cfg.PeerIDs)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if err.Error() != lastErr {
				log.Print(err)
				lastErr = err.Error()
				h.SetDesktopIdle("waiting", lastErr)
			}
			sleepContext(ctx, retryDelay)
			continue
		}
		lastErr = ""
		for _, peer := range peers {
			if !ShouldDialPeer(cfg.ServiceID, peer) || h.HasDesktopPeer(peer.ServiceID) {
				continue
			}
			mu.Lock()
			_, busy := active[peer.ServiceID]
			if !busy {
				active[peer.ServiceID] = struct{}{}
			}
			mu.Unlock()
			if busy {
				continue
			}
			wg.Add(1)
			go func(dp DiscoveredPeer) {
				defer wg.Done()
				defer func() {
					mu.Lock()
					delete(active, dp.ServiceID)
					mu.Unlock()
				}()
				for _, addr := range dp.Addrs {
					if ctx.Err() != nil {
						return
					}
					conn, dialErr := DialPeer(ctx, addr, dialTimeout, tlsCfg)
					if dialErr != nil {
						continue
					}
					ServeConn(ctx, conn, h, limit)
					return
				}
			}(peer)
		}
		sleepContext(ctx, retryDelay)
	}
}

func connectMDNS(ctx context.Context, targetNames []string, config *tls.Config, h *hub.Hub, limit int) {
	var lastErr string
	for ctx.Err() == nil {
		peers, err := DiscoverPeers(ctx, targetNames)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if err.Error() != lastErr {
				log.Print(err)
				lastErr = err.Error()
				h.SetDesktopConnected(false, false, "", "waiting", lastErr)
			}
			sleepContext(ctx, retryDelay)
			continue
		}
		connected := false
		for _, peer := range peers {
			for _, addr := range peer.Addrs {
				if ctx.Err() != nil {
					return
				}
				conn, dialErr := DialPeer(ctx, addr, dialTimeout, config)
				if dialErr != nil {
					err = dialErr
					continue
				}
				lastErr = ""
				connected = true
				ServeConn(ctx, conn, h, limit)
				break
			}
			if connected {
				break
			}
		}
		if !connected {
			if err != nil && err.Error() != lastErr {
				log.Print(err)
				lastErr = err.Error()
				h.SetDesktopConnected(false, false, "", "waiting", lastErr)
			}
			sleepContext(ctx, retryDelay)
			continue
		}
		sleepContext(ctx, reconnectDelay)
	}
}

func connectStatic(ctx context.Context, target string, config *tls.Config, h *hub.Hub, limit int) {
	var lastErr string
	for ctx.Err() == nil {
		conn, err := DialPeer(ctx, target, staticDialTimeout, config)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if err.Error() != lastErr {
				log.Print(err)
				lastErr = err.Error()
				h.SetDesktopConnected(false, false, "", "waiting", lastErr)
			}
			sleepContext(ctx, retryDelay)
			continue
		}
		lastErr = ""
		ServeConn(ctx, conn, h, limit)
		sleepContext(ctx, retryDelay)
	}
}

func DialPeer(ctx context.Context, addr string, timeout time.Duration, config *tls.Config) (*tls.Conn, error) {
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

func ServeConn(ctx context.Context, conn *tls.Conn, h *hub.Hub, limit int) {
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
	v2 := conn.ConnectionState().NegotiatedProtocol == ProtoV2
	protoLabel := "v1"
	if v2 {
		protoLabel = ProtoV2
	}
	peerID := peerServiceID(conn)
	remoteAddr := conn.RemoteAddr().String()
	log.Printf("Connected to paired desktop (%s, %s, %s)", peerID, remoteAddr, protoLabel)
	peer := h.AttachDesktopPeer(peerID, v2, remoteAddr)
	defer func() {
		peer.Detach("waiting", "")
		log.Printf("Desktop disconnected (%s)", peerID)
	}()
	if v2 {
		if err := writeV2BridgeState(conn, h.LocalPhoneReady()); err != nil {
			return
		}
	}
	incoming := make(chan wireFrame)
	go func() {
		defer close(incoming)
		for {
			conn.SetReadDeadline(time.Now().Add(45 * time.Second))
			frame, err := readFrame(conn, v2, limit)
			if err != nil {
				return
			}
			if frame.kind == frameHeartbeat {
				continue
			}
			select {
			case incoming <- frame:
			case <-sessionCtx.Done():
				return
			}
		}
	}()
	outbound := peer.Outbound()
	bridgeNotify := peer.BridgeStateNotify()
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-sessionCtx.Done():
			return
		case frame, ok := <-incoming:
			if !ok {
				return
			}
			switch frame.kind {
			case frameDesktopCopy:
				h.PublishFromDesktop(peerID, hub.OriginDesktop, frame.text)
			case framePhoneCopy:
				h.PublishFromDesktop(peerID, hub.OriginDesktopFromPhone, frame.text)
			case frameBridgeState:
				if v2 {
					peer.SetPhoneReady(frame.phoneReady)
				}
			}
		case <-bridgeNotify:
			if !v2 {
				continue
			}
			if err := writeV2BridgeState(conn, h.LocalPhoneReady()); err != nil {
				return
			}
		case <-outbound.Notify():
			item, ok := outbound.Pop()
			if !ok {
				continue
			}
			if v2 {
				kind := frameDesktopCopy
				if item.FromPhone {
					kind = framePhoneCopy
				}
				if err := writeV2Copy(conn, kind, item.Text); err != nil {
					return
				}
			} else if !item.FromPhone {
				if err := writeV1Frame(conn, item.Text); err != nil {
					return
				}
			}
		case <-ticker.C:
			var err error
			if v2 {
				err = writeV2Heartbeat(conn)
			} else {
				err = writeV1Frame(conn, "")
			}
			if err != nil {
				return
			}
		}
	}
}

func writeV1Frame(conn net.Conn, text string) error {
	conn.SetWriteDeadline(time.Now().Add(6 * time.Second))
	buf := append(binary.BigEndian.AppendUint32(nil, uint32(len(text))), text...)
	_, err := conn.Write(buf)
	return err
}

func writeV2Copy(conn net.Conn, kind byte, text string) error {
	conn.SetWriteDeadline(time.Now().Add(6 * time.Second))
	buf := make([]byte, 5+len(text))
	buf[0] = kind
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(text)))
	copy(buf[5:], text)
	_, err := conn.Write(buf)
	return err
}

func writeV2Heartbeat(conn net.Conn) error {
	conn.SetWriteDeadline(time.Now().Add(6 * time.Second))
	var buf [5]byte
	buf[0] = frameHeartbeat
	_, err := conn.Write(buf[:])
	return err
}

func writeV2BridgeState(conn net.Conn, ready bool) error {
	conn.SetWriteDeadline(time.Now().Add(6 * time.Second))
	var buf [6]byte
	buf[0] = frameBridgeState
	binary.BigEndian.PutUint32(buf[1:5], 1)
	if ready {
		buf[5] = 1
	}
	_, err := conn.Write(buf[:])
	return err
}

func readFrame(r io.Reader, v2 bool, limit int) (wireFrame, error) {
	if !v2 {
		var size uint32
		if err := binary.Read(r, binary.BigEndian, &size); err != nil {
			return wireFrame{}, err
		}
		if int(size) > limit {
			return wireFrame{}, errors.New("oversized copy")
		}
		if size == 0 {
			return wireFrame{kind: frameHeartbeat}, nil
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(r, data); err != nil {
			return wireFrame{}, err
		}
		if !utf8.Valid(data) {
			return wireFrame{}, errors.New("invalid text")
		}
		return wireFrame{kind: frameDesktopCopy, text: string(data)}, nil
	}
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return wireFrame{}, err
	}
	kind := hdr[0]
	size := binary.BigEndian.Uint32(hdr[1:5])
	switch kind {
	case frameHeartbeat:
		if size != 0 {
			return wireFrame{}, errors.New("invalid heartbeat size")
		}
		return wireFrame{kind: frameHeartbeat}, nil
	case frameBridgeState:
		if size != 1 {
			return wireFrame{}, errors.New("invalid bridge state size")
		}
		var state [1]byte
		if _, err := io.ReadFull(r, state[:]); err != nil {
			return wireFrame{}, err
		}
		return wireFrame{kind: frameBridgeState, phoneReady: state[0] == 1}, nil
	case frameDesktopCopy, framePhoneCopy:
		if size == 0 || int(size) > limit {
			return wireFrame{}, errors.New("invalid copy size")
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(r, data); err != nil {
			return wireFrame{}, err
		}
		if !utf8.Valid(data) {
			return wireFrame{}, errors.New("invalid text")
		}
		return wireFrame{kind: kind, text: string(data)}, nil
	default:
		return wireFrame{}, errors.New("unknown frame type")
	}
}
