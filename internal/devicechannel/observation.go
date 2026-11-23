package devicechannel

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

type requestIDKey struct{}

func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

type RPCObservation struct {
	ConnectorID string
	RuntimeID   string
	SessionID   string
	RequestID   string
	RPCID       string
	Method      string
	Transport   string
	Result      string
	Duration    time.Duration
}

type Observer func(RPCObservation)

func observeCall(ctx context.Context, p *Peer, method, id string, params any, started time.Time, err error) {
	if p.observe == nil {
		return
	}
	event := RPCObservation{ConnectorID: p.device, RequestID: RequestID(ctx), RPCID: id, Method: method,
		Transport: "websocket", Result: rpcStatus(err), Duration: time.Since(started)}
	if p.socket == nil {
		event.Transport = "redis"
	}
	switch value := params.(type) {
	case map[string]any:
		event.RuntimeID, _ = value["runtimeId"].(string)
		event.SessionID, _ = value["sessionId"].(string)
	case json.RawMessage:
		var ids struct{ RuntimeID, SessionID string }
		if json.Unmarshal(value, &ids) == nil {
			event.RuntimeID, event.SessionID = ids.RuntimeID, ids.SessionID
		}
	}
	p.observe(event)
}

func rpcStatus(err error) string {
	var remote *RPCError
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, ErrOffline):
		return "offline"
	case errors.Is(err, ErrBusy):
		return "busy"
	case errors.Is(err, ErrProtocol):
		return "protocol_error"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &remote):
		return "remote_error"
	default:
		return "error"
	}
}

type Stats struct {
	LocalConnections int
	PendingLocal     int
	PendingRedis     int
}

func (h *Hub) Stats() Stats {
	h.mu.Lock()
	defer h.mu.Unlock()
	stats := Stats{LocalConnections: len(h.peers)}
	for _, peer := range h.peers {
		peer.mu.Lock()
		stats.PendingLocal += len(peer.pending)
		peer.mu.Unlock()
	}
	if h.redis != nil {
		h.redis.mu.Lock()
		stats.PendingRedis = len(h.redis.pending)
		h.redis.mu.Unlock()
	}
	return stats
}
