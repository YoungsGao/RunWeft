package devicechannel

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	IdleTimeout = 90 * time.Second
	maxPending  = 64
	maxFrame    = 8 << 20
)

var (
	ErrOffline   = errors.New("connector is offline")
	ErrBusy      = errors.New("connector has too many pending requests")
	ErrDuplicate = errors.New("connector id already connected")
	ErrProtocol  = errors.New("invalid connector RPC response")
)

type RPCError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

type Message struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	OK     *bool           `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  *RPCError       `json:"error"`
}

type request struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Method string `json:"method"`
	Params any    `json:"params"`
}

// Hub tracks socket ownership. Each Peer owns its own requests, so an
// answer from an older socket can never resolve a call on its replacement.
type Hub struct {
	mu      sync.Mutex
	peers   map[string]*Peer
	remote  map[string]*Peer
	redis   *Redis
	closed  bool
	Observe Observer
}

type Peer struct {
	socket   *websocket.Conn
	mu       sync.Mutex
	pending  map[string]chan Message
	outbox   chan request
	done     chan struct{}
	lastSeen time.Time
	device   string
	lease    string
	redis    *Redis
	observe  Observer
}

func New() *Hub { return &Hub{peers: make(map[string]*Peer)} }

func NewDistributed(r *Redis) *Hub {
	h := New()
	h.redis = r
	h.remote = make(map[string]*Peer)
	return h
}

func (h *Hub) Closed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	peers := h.peers
	h.peers = make(map[string]*Peer)
	h.remote = nil
	h.mu.Unlock()
	for id, peer := range peers {
		peer.close("server shutting down")
		if h.redis != nil {
			h.redis.release(id, peer.lease)
		}
	}
}

func (h *Hub) Attach(id string, socket *websocket.Conn) (*Peer, error) {
	var lease string
	if h.redis != nil {
		var err error
		lease, err = h.redis.acquire(id)
		if err != nil {
			return nil, err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		if h.redis != nil {
			h.redis.release(id, lease)
		}
		return nil, ErrOffline
	}
	if previous := h.peers[id]; previous != nil {
		if h.redis == nil && previous.live() {
			return nil, ErrDuplicate
		}
		previous.close("connector heartbeat timed out")
	}
	now := time.Now()
	peer := &Peer{socket: socket, pending: make(map[string]chan Message), outbox: make(chan request, maxPending),
		done: make(chan struct{}), lastSeen: now, device: id, lease: lease, redis: h.redis, observe: h.Observe}
	socket.SetReadLimit(maxFrame)
	_ = socket.SetReadDeadline(now.Add(IdleTimeout))
	socket.SetPongHandler(func(string) error {
		peer.touch()
		return nil
	})
	h.peers[id] = peer
	delete(h.remote, id)
	go peer.write()
	if h.redis != nil {
		go h.redis.renew(id, lease, peer)
	}
	return peer, nil
}

func (h *Hub) Detach(id string, peer *Peer) {
	h.mu.Lock()
	if h.peers[id] == peer {
		delete(h.peers, id)
	}
	h.mu.Unlock()
	peer.close("connector disconnected")
	if h.redis != nil {
		h.redis.release(id, peer.lease)
	}
}

func (h *Hub) Disconnect(id, reason string) {
	h.mu.Lock()
	peer := h.peers[id]
	if peer != nil {
		delete(h.peers, id)
	}
	delete(h.remote, id)
	h.mu.Unlock()
	if peer != nil {
		peer.close(reason)
	}
	if h.redis != nil {
		if peer != nil {
			h.redis.release(id, peer.lease)
		} else {
			h.redis.revoke(id)
		}
	}
}

func (h *Hub) disconnectLease(id, lease, reason string) {
	h.mu.Lock()
	p := h.peers[id]
	if p != nil && p.lease == lease {
		delete(h.peers, id)
	} else {
		p = nil
	}
	h.mu.Unlock()
	if p != nil {
		p.close(reason)
	}
}

func (h *Hub) local(id string) *Peer {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.peers[id]
}

func (h *Hub) Current(id string, peer *Peer) bool {
	if peer == nil || peer.device != id {
		return false
	}
	if h.redis != nil && !h.redis.current(id, peer.lease) {
		return false
	}
	if peer.socket == nil {
		return !h.Closed()
	}
	return h.local(id) == peer && peer.live()
}

func (h *Hub) Online(id string) bool {
	return h.OnlinePeer(id) != nil
}

// OnlinePeer returns the particular connection observed by the caller.
// Matching this pointer fences results from an earlier connection.
func (h *Hub) OnlinePeer(id string) *Peer {
	if h.redis != nil {
		ctx, cancel := context.WithTimeout(h.redis.ctx, 1500*time.Millisecond)
		lease, err := h.redis.lease(ctx, id)
		cancel()
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.closed || lease == "" || err != nil {
			delete(h.remote, id)
			return nil
		}
		if peer := h.peers[id]; peer != nil && peer.lease == lease && peer.live() {
			return peer
		}
		owner, _, _ := strings.Cut(lease, "|")
		if owner == h.redis.instance {
			return nil
		}
		if peer := h.remote[id]; peer != nil && peer.lease == lease {
			return peer
		}
		const remotePeerLimit = 2048
		if len(h.remote) >= remotePeerLimit {
			for key := range h.remote {
				delete(h.remote, key)
				break
			}
		}
		peer := &Peer{device: id, lease: lease, redis: h.redis, done: make(chan struct{}), observe: h.Observe}
		h.remote[id] = peer
		return peer
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	peer := h.peers[id]
	if peer == nil || !peer.live() {
		return nil
	}
	return peer
}

func (h *Hub) Call(ctx context.Context, id, method string, params any) (json.RawMessage, error) {
	peer := h.OnlinePeer(id)
	if peer == nil {
		return nil, ErrOffline
	}
	return peer.Call(ctx, method, params)
}

func (p *Peer) Done() <-chan struct{} { return p.done }

func (p *Peer) live() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.done:
		return false
	default:
		return time.Since(p.lastSeen) < IdleTimeout
	}
}

func (p *Peer) touch() {
	p.mu.Lock()
	p.lastSeen = time.Now()
	p.mu.Unlock()
	_ = p.socket.SetReadDeadline(time.Now().Add(IdleTimeout))
}

func (p *Peer) close(reason string) {
	p.mu.Lock()
	select {
	case <-p.done:
		p.mu.Unlock()
		return
	default:
		close(p.done)
	}
	p.mu.Unlock()
	_ = p.socket.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseServiceRestart, reason),
		time.Now().Add(100*time.Millisecond))
	_ = p.socket.Close()
}

func (p *Peer) Read() (Message, error) {
	var message Message
	kind, raw, err := p.socket.ReadMessage()
	if err != nil {
		return message, err
	}
	if kind != websocket.TextMessage {
		return message, nil
	}
	if err := json.Unmarshal(raw, &message); err != nil {
		if message.Type == "response" && message.ID != "" {
			// A malformed reply belongs to one RPC. The other requests on
			// this socket can still complete.
			message.OK = nil
			return message, nil
		}
		return Message{}, nil
	}
	p.touch()
	return message, nil
}

func (p *Peer) Resolve(message Message) {
	p.mu.Lock()
	defer p.mu.Unlock()
	receiver := p.pending[message.ID]
	if receiver != nil {
		select {
		case receiver <- message:
		default: // A duplicate reply races the original result.
		}
	}
}

func (p *Peer) Call(ctx context.Context, method string, params any) (_ json.RawMessage, failure error) {
	started := time.Now()
	raw := make([]byte, 12)
	_, _ = rand.Read(raw)
	id := "rpc_" + base64.RawURLEncoding.EncodeToString(raw)
	defer func() { observeCall(ctx, p, method, id, params, started, failure) }()
	if p.socket == nil && p.redis != nil {
		return p.redis.call(ctx, p.device, p.lease, method, id, params)
	}
	if p.redis != nil && !p.redis.current(p.device, p.lease) {
		return nil, ErrOffline
	}
	if !p.live() {
		return nil, ErrOffline
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	receiver := make(chan Message, 1)
	p.mu.Lock()
	if len(p.pending) >= maxPending {
		p.mu.Unlock()
		return nil, ErrBusy
	}
	p.pending[id] = receiver
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
	}()
	select {
	case p.outbox <- request{id, "request", method, params}:
	case <-p.done:
		return nil, ErrOffline
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
		return nil, ErrBusy
	}
	select {
	case <-p.done:
		return nil, ErrOffline
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-receiver:
		if p.redis != nil && !p.redis.current(p.device, p.lease) {
			return nil, ErrOffline
		}
		if result.OK == nil {
			return nil, ErrProtocol
		}
		if !*result.OK {
			if result.Error == nil {
				return nil, ErrProtocol
			}
			return nil, result.Error
		}
		return result.Result, nil
	}
}

func (p *Peer) write() {
	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-p.done:
			return
		case <-heartbeat.C:
			if err := p.socket.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)); err != nil {
				p.close("connector heartbeat failed")
				return
			}
		case next := <-p.outbox:
			p.mu.Lock()
			active := p.pending[next.ID] != nil
			p.mu.Unlock()
			if !active || !p.live() {
				continue
			}
			if p.redis != nil && !p.redis.current(p.device, p.lease) {
				p.close("connector lease lost")
				return
			}
			_ = p.socket.SetWriteDeadline(time.Now().Add(3 * time.Second))
			if err := p.socket.WriteJSON(next); err != nil {
				p.close("connector write failed")
				return
			}
		}
	}
}
