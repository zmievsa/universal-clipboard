package hub

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type Origin int

const (
	OriginWayland Origin = iota
	OriginPhone
	OriginDesktop
	OriginDesktopFromPhone
)

type Role string

const (
	RoleNone    Role = ""
	RoleListen  Role = "listen"
	RoleConnect Role = "connect"
	RolePeer    Role = "peer"
)

type Desktop interface {
	Watch(context.Context) <-chan struct{}
	Read(context.Context, int) string
	Write(context.Context, string) error
}

type OutboundItem struct {
	Text      string
	FromPhone bool
}

type OutboundQueue struct {
	mu     sync.Mutex
	item   OutboundItem
	has    bool
	notify chan struct{}
}

func NewOutboundQueue() *OutboundQueue {
	return &OutboundQueue{notify: make(chan struct{}, 1)}
}

func (q *OutboundQueue) Push(item OutboundItem) {
	q.mu.Lock()
	q.item = item
	q.has = true
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *OutboundQueue) Pop() (OutboundItem, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.has {
		return OutboundItem{}, false
	}
	item := q.item
	q.item = OutboundItem{}
	q.has = false
	return item, true
}

func (q *OutboundQueue) Clear() {
	q.mu.Lock()
	q.item = OutboundItem{}
	q.has = false
	q.mu.Unlock()
	select {
	case <-q.notify:
	default:
	}
}

func (q *OutboundQueue) Notify() <-chan struct{} {
	return q.notify
}

type TransportSnapshot struct {
	State    string `json:"state"`
	Detail   string `json:"detail,omitempty"`
	Protocol string `json:"protocol,omitempty"`
	PeerAddr string `json:"peer_addr,omitempty"`
}

type Snapshot struct {
	PID         int               `json:"pid"`
	UpdatedAt   time.Time         `json:"updated_at"`
	PhoneBridge string            `json:"phone_bridge"`
	IPhone      TransportSnapshot `json:"iphone"`
	Desktop     TransportSnapshot `json:"desktop"`
}

type Config struct {
	Limit           int
	PhoneConfigured bool
	PhoneDisabled   bool
	DesktopRole     Role
	DesktopID       string
	DesktopDisabled bool
	OnStatus        func(Snapshot)
}

type DesktopPeer struct {
	hub           *Hub
	id            string
	v2            bool
	addr          string
	phoneReady    bool
	outbound      *OutboundQueue
	bridgeStateCh chan struct{}
}

func (p *DesktopPeer) Outbound() *OutboundQueue {
	return p.outbound
}

func (p *DesktopPeer) BridgeStateNotify() <-chan struct{} {
	return p.bridgeStateCh
}

func (p *DesktopPeer) SetPhoneReady(ready bool) {
	p.hub.setAttachedPeerPhoneReady(p, ready)
}

func (p *DesktopPeer) Detach(state, detail string) {
	p.hub.detachDesktopPeer(p, state, detail)
}

type Hub struct {
	desktop Desktop
	limit   int

	waylandOut *OutboundQueue
	phoneOut   *OutboundQueue
	desktopOut *OutboundQueue

	phonePolicyCh chan struct{}
	bridgeStateCh chan struct{}

	mu               sync.Mutex
	phoneConfigured  bool
	phoneDisabled    bool
	desktopRole      Role
	desktopID        string
	desktopDisabled  bool
	desktopConnected bool
	desktopV2        bool
	localPhoneReady  bool
	peerPhoneReady   bool
	peers            map[string]*DesktopPeer
	iphoneSnap       TransportSnapshot
	desktopSnap      TransportSnapshot
	onStatus         func(Snapshot)
	pid              int
}

func New(desktop Desktop, cfg Config, pid int) *Hub {
	if cfg.Limit <= 0 {
		cfg.Limit = 256 << 10
	}
	iphoneState := "unconfigured"
	if cfg.PhoneDisabled {
		iphoneState = "disabled"
	} else if cfg.PhoneConfigured {
		iphoneState = "waiting"
	}
	desktopState := "unconfigured"
	if cfg.DesktopDisabled {
		desktopState = "disabled"
	} else if cfg.DesktopRole != RoleNone {
		desktopState = "waiting"
	}
	return &Hub{
		desktop:         desktop,
		limit:           cfg.Limit,
		waylandOut:      NewOutboundQueue(),
		phoneOut:        NewOutboundQueue(),
		desktopOut:      NewOutboundQueue(),
		phonePolicyCh:   make(chan struct{}, 1),
		bridgeStateCh:   make(chan struct{}, 1),
		phoneConfigured: cfg.PhoneConfigured && !cfg.PhoneDisabled,
		phoneDisabled:   cfg.PhoneDisabled,
		desktopRole:     cfg.DesktopRole,
		desktopID:       cfg.DesktopID,
		desktopDisabled: cfg.DesktopDisabled,
		peers:           make(map[string]*DesktopPeer),
		iphoneSnap:      TransportSnapshot{State: iphoneState},
		desktopSnap:     TransportSnapshot{State: desktopState},
		onStatus:        cfg.OnStatus,
		pid:             pid,
	}
}

func (h *Hub) RunWayland(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	writeErr := make(chan error, 1)
	go func() {
		for {
			select {
			case <-runCtx.Done():
				writeErr <- runCtx.Err()
				return
			case <-h.waylandOut.Notify():
				item, ok := h.waylandOut.Pop()
				if !ok {
					continue
				}
				if err := h.desktop.Write(runCtx, item.Text); err != nil && runCtx.Err() == nil {
					writeErr <- err
					return
				}
			}
		}
	}()
	changes := h.desktop.Watch(runCtx)
	for {
		select {
		case <-runCtx.Done():
			return runCtx.Err()
		case err := <-writeErr:
			return err
		case _, ok := <-changes:
			if !ok {
				if runCtx.Err() != nil {
					return runCtx.Err()
				}
				return context.Canceled
			}
			text := h.desktop.Read(runCtx, h.limit)
			if text != "" {
				h.Publish(OriginWayland, text)
			}
		}
	}
}

func (h *Hub) Publish(origin Origin, text string) {
	h.publishWithSender("", origin, text)
}

func (h *Hub) PublishFromDesktop(senderID string, origin Origin, text string) {
	h.publishWithSender(senderID, origin, text)
}

func (h *Hub) publishWithSender(senderID string, origin Origin, text string) {
	if text == "" || len(text) > h.limit || !utf8.ValidString(text) {
		return
	}
	if origin != OriginWayland {
		h.waylandOut.Push(OutboundItem{Text: text})
	}
	h.mu.Lock()
	desktopConnected := h.desktopConnected
	desktopV2 := h.desktopV2
	relayDesktop := h.desktopRole == RoleListen
	canForwardToPhone := h.shouldRunPhoneLocked() && h.localPhoneReady
	targets := make([]*DesktopPeer, 0, len(h.peers))
	for _, p := range h.peers {
		if senderID != "" && p.id == senderID {
			continue
		}
		targets = append(targets, p)
	}
	h.mu.Unlock()

	switch origin {
	case OriginWayland:
		if desktopConnected {
			h.desktopOut.Push(OutboundItem{Text: text, FromPhone: false})
		}
		for _, p := range targets {
			p.outbound.Push(OutboundItem{Text: text, FromPhone: false})
		}
		if canForwardToPhone {
			h.phoneOut.Push(OutboundItem{Text: text})
		}
	case OriginPhone:
		if desktopConnected && desktopV2 {
			h.desktopOut.Push(OutboundItem{Text: text, FromPhone: true})
		}
		for _, p := range targets {
			if p.v2 {
				p.outbound.Push(OutboundItem{Text: text, FromPhone: true})
			}
		}
	case OriginDesktop:
		if canForwardToPhone {
			h.phoneOut.Push(OutboundItem{Text: text})
		}
		if senderID != "" && relayDesktop {
			for _, p := range targets {
				p.outbound.Push(OutboundItem{Text: text, FromPhone: false})
			}
		}
	case OriginDesktopFromPhone:
		if senderID != "" && relayDesktop {
			for _, p := range targets {
				if p.v2 {
					p.outbound.Push(OutboundItem{Text: text, FromPhone: true})
				}
			}
		}
	}
}

func (h *Hub) DesktopOutbound() *OutboundQueue {
	return h.desktopOut
}

func (h *Hub) PhoneOutbound() *OutboundQueue {
	return h.phoneOut
}

func (h *Hub) PhonePolicyNotify() <-chan struct{} {
	return h.phonePolicyCh
}

func (h *Hub) BridgeStateNotify() <-chan struct{} {
	return h.bridgeStateCh
}

func (h *Hub) ShouldRunPhone() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.shouldRunPhoneLocked()
}

func (h *Hub) shouldRunPhoneLocked() bool {
	if !h.phoneConfigured || h.phoneDisabled {
		return false
	}
	if h.desktopRole == RoleConnect && h.desktopConnected && h.desktopV2 && h.peerPhoneReady {
		return false
	}
	if h.desktopRole == RolePeer && h.desktopConnected && h.desktopV2 && h.peerPhoneReady {
		if !h.localPhoneReady {
			return false
		}
		for _, p := range h.peers {
			if p.v2 && p.phoneReady && (h.desktopID == "" || p.id < h.desktopID) {
				return false
			}
		}
	}
	return true
}

func (h *Hub) HasDesktopPeer(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.peers[id] != nil
}

func (h *Hub) SetDesktopIdle(state, detail string) {
	h.mu.Lock()
	if len(h.peers) > 0 {
		h.mu.Unlock()
		return
	}
	h.desktopSnap = TransportSnapshot{State: state, Detail: detail}
	snap, cb := h.snapshotLocked(), h.onStatus
	h.mu.Unlock()
	if cb != nil {
		cb(snap)
	}
}

func (h *Hub) LocalPhoneReady() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.localPhoneReady
}

func (h *Hub) SetLocalPhoneReady(ready bool, state, detail string) {
	h.mu.Lock()
	prevReady := h.localPhoneReady
	h.localPhoneReady = ready
	if !ready {
		h.phoneOut.Clear()
	}
	if state != "" {
		h.iphoneSnap = TransportSnapshot{State: state, Detail: detail}
	}
	notifyPeers := make([]chan struct{}, 0, len(h.peers))
	if prevReady != ready {
		for _, p := range h.peers {
			notifyPeers = append(notifyPeers, p.bridgeStateCh)
		}
	}
	snap, cb := h.snapshotLocked(), h.onStatus
	h.mu.Unlock()
	if prevReady != ready {
		signalChannel(h.bridgeStateCh)
		for _, ch := range notifyPeers {
			signalChannel(ch)
		}
	}
	if cb != nil {
		cb(snap)
	}
}

func (h *Hub) AttachDesktopPeer(id string, v2 bool, peerAddr string) *DesktopPeer {
	p := &DesktopPeer{
		hub:           h,
		id:            id,
		v2:            v2,
		addr:          peerAddr,
		outbound:      NewOutboundQueue(),
		bridgeStateCh: make(chan struct{}, 1),
	}
	h.mu.Lock()
	prevShouldPhone := h.shouldRunPhoneLocked()
	h.peers[id] = p
	h.recomputePeersLocked("waiting", "")
	nextShouldPhone := h.shouldRunPhoneLocked()
	h.syncStandbyLocked(nextShouldPhone)
	snap, cb := h.snapshotLocked(), h.onStatus
	h.mu.Unlock()
	if prevShouldPhone != nextShouldPhone {
		signalChannel(h.phonePolicyCh)
	}
	if cb != nil {
		cb(snap)
	}
	return p
}

func (h *Hub) detachDesktopPeer(p *DesktopPeer, state, detail string) {
	h.mu.Lock()
	if h.peers[p.id] != p {
		h.mu.Unlock()
		return
	}
	prevShouldPhone := h.shouldRunPhoneLocked()
	delete(h.peers, p.id)
	p.outbound.Clear()
	h.recomputePeersLocked(state, detail)
	nextShouldPhone := h.shouldRunPhoneLocked()
	h.syncStandbyLocked(nextShouldPhone)
	snap, cb := h.snapshotLocked(), h.onStatus
	h.mu.Unlock()
	if prevShouldPhone != nextShouldPhone {
		signalChannel(h.phonePolicyCh)
	}
	if cb != nil {
		cb(snap)
	}
}

func (h *Hub) setAttachedPeerPhoneReady(p *DesktopPeer, ready bool) {
	h.mu.Lock()
	if h.peers[p.id] != p {
		h.mu.Unlock()
		return
	}
	prevShouldPhone := h.shouldRunPhoneLocked()
	p.phoneReady = ready
	h.recomputePeersLocked("waiting", "")
	nextShouldPhone := h.shouldRunPhoneLocked()
	h.syncStandbyLocked(nextShouldPhone)
	snap, cb := h.snapshotLocked(), h.onStatus
	h.mu.Unlock()
	if prevShouldPhone != nextShouldPhone {
		signalChannel(h.phonePolicyCh)
	}
	if cb != nil {
		cb(snap)
	}
}

func (h *Hub) recomputePeersLocked(idleState, idleDetail string) {
	if len(h.peers) == 0 {
		h.desktopConnected = false
		h.desktopV2 = false
		h.peerPhoneReady = false
		h.desktopOut.Clear()
		if idleState != "" {
			h.desktopSnap = TransportSnapshot{State: idleState, Detail: idleDetail}
		}
		return
	}
	h.desktopConnected = true
	anyV2 := false
	anyV1 := false
	anyPhoneReady := false
	addrs := make([]string, 0, len(h.peers))
	for _, p := range h.peers {
		if p.v2 {
			anyV2 = true
			if p.phoneReady {
				anyPhoneReady = true
			}
		} else {
			anyV1 = true
		}
		if p.addr != "" {
			addrs = append(addrs, p.addr)
		}
	}
	sort.Strings(addrs)
	h.desktopV2 = anyV2
	h.peerPhoneReady = anyPhoneReady
	proto := "v1"
	if anyV2 && anyV1 {
		proto = "uclip/2+v1"
	} else if anyV2 {
		proto = "uclip/2"
	}
	h.desktopSnap = TransportSnapshot{
		State:    "connected",
		Protocol: proto,
		PeerAddr: strings.Join(addrs, ", "),
	}
}

func (h *Hub) syncStandbyLocked(nextShouldPhone bool) {
	if !nextShouldPhone && h.phoneConfigured && !h.phoneDisabled {
		h.iphoneSnap = TransportSnapshot{State: "standby", Detail: "peer bridging iPhone"}
	} else if nextShouldPhone && h.iphoneSnap.State == "standby" {
		h.iphoneSnap = TransportSnapshot{State: "waiting"}
	}
}

func (h *Hub) SetDesktopConnected(connected, v2 bool, peerAddr, state, detail string) {
	h.mu.Lock()
	prevShouldPhone := h.shouldRunPhoneLocked()
	h.desktopConnected = connected
	h.desktopV2 = connected && v2
	if !connected {
		h.peerPhoneReady = false
		h.desktopOut.Clear()
	}
	proto := ""
	if connected {
		if v2 {
			proto = "uclip/2"
		} else {
			proto = "v1"
		}
	}
	if state != "" {
		h.desktopSnap = TransportSnapshot{
			State:    state,
			Detail:   detail,
			Protocol: proto,
			PeerAddr: peerAddr,
		}
	}
	nextShouldPhone := h.shouldRunPhoneLocked()
	if !nextShouldPhone && h.phoneConfigured && !h.phoneDisabled {
		h.iphoneSnap = TransportSnapshot{State: "standby", Detail: "peer bridging iPhone"}
	} else if nextShouldPhone && h.iphoneSnap.State == "standby" {
		h.iphoneSnap = TransportSnapshot{State: "waiting"}
	}
	snap, cb := h.snapshotLocked(), h.onStatus
	h.mu.Unlock()
	if prevShouldPhone != nextShouldPhone {
		signalChannel(h.phonePolicyCh)
	}
	if cb != nil {
		cb(snap)
	}
}

func (h *Hub) SetPeerPhoneReady(ready bool) {
	h.mu.Lock()
	prevShouldPhone := h.shouldRunPhoneLocked()
	h.peerPhoneReady = ready
	nextShouldPhone := h.shouldRunPhoneLocked()
	if !nextShouldPhone && h.phoneConfigured && !h.phoneDisabled {
		h.iphoneSnap = TransportSnapshot{State: "standby", Detail: "peer bridging iPhone"}
	} else if nextShouldPhone && h.iphoneSnap.State == "standby" {
		h.iphoneSnap = TransportSnapshot{State: "waiting"}
	}
	snap, cb := h.snapshotLocked(), h.onStatus
	h.mu.Unlock()
	if prevShouldPhone != nextShouldPhone {
		signalChannel(h.phonePolicyCh)
	}
	if cb != nil {
		cb(snap)
	}
}

func (h *Hub) Snapshot() Snapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snapshotLocked()
}

func (h *Hub) snapshotLocked() Snapshot {
	bridge := "none"
	if h.localPhoneReady {
		bridge = "local"
	} else if h.desktopConnected && h.desktopV2 && h.peerPhoneReady {
		bridge = "peer"
	}
	return Snapshot{
		PID:         h.pid,
		UpdatedAt:   time.Now().UTC(),
		PhoneBridge: bridge,
		IPhone:      h.iphoneSnap,
		Desktop:     h.desktopSnap,
	}
}

func (h *Hub) PhoneEndpoint() Desktop {
	return &phoneEndpoint{hub: h}
}

type phoneEndpoint struct {
	hub *Hub
}

func (p *phoneEndpoint) Watch(ctx context.Context) <-chan struct{} {
	ch := make(chan struct{}, 1)
	go func() {
		defer close(ch)
		notify := p.hub.phoneOut.Notify()
		for {
			select {
			case <-ctx.Done():
				return
			case <-notify:
				select {
				case ch <- struct{}{}:
				default:
				}
			}
		}
	}()
	return ch
}

func (p *phoneEndpoint) Read(_ context.Context, limit int) string {
	item, ok := p.hub.phoneOut.Pop()
	if !ok || len(item.Text) > limit {
		return ""
	}
	return item.Text
}

func (p *phoneEndpoint) Write(_ context.Context, text string) error {
	p.hub.Publish(OriginPhone, text)
	return nil
}

func signalChannel(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
