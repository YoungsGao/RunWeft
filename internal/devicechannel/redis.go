package devicechannel

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const leaseTTL = 12 * time.Second

var renewLease = redis.NewScript(`if redis.call('GET',KEYS[1]) == ARGV[1] then return redis.call('PEXPIRE',KEYS[1],ARGV[2]) end return 0`)
var releaseLease = redis.NewScript(`if redis.call('GET',KEYS[1]) == ARGV[1] then return redis.call('DEL',KEYS[1]) end return 0`)
var popTicket = redis.NewScript(`local v=redis.call('GET',KEYS[1]); if v then redis.call('DEL',KEYS[1]); end; return v`)

type Redis struct {
	client   *redis.Client
	prefix   string
	instance string
	ctx      context.Context
	cancel   context.CancelFunc
	streams  chan json.RawMessage
	mu       sync.Mutex
	pending  map[string]redisPending
}

type redisPending struct {
	lease string
	reply chan redisEnvelope
}

type redisEnvelope struct {
	Type      string
	Device    string
	Lease     string
	ID        string
	Instance  string
	Method    string
	Deadline  int64
	RequestID string
	Body      json.RawMessage
	Error     *RPCError
}

func NewRedis(ctx context.Context, rawURL, prefix, instance string) (*Redis, error) {
	options, err := redis.ParseURL(rawURL)
	if err != nil {
		return nil, errors.New("invalid AA_REDIS_URL")
	}
	options.Protocol = 2
	options.DisableIdentity = true
	options.MaxRetries = -1
	options.DialTimeout = 2 * time.Second
	options.ReadTimeout = 2 * time.Second
	options.WriteTimeout = 2 * time.Second
	options.ContextTimeoutEnabled = true
	client := redis.NewClient(options)
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, errors.New("Redis is unavailable")
	}
	lifetime, cancel := context.WithCancel(context.Background())
	return &Redis{client: client, prefix: "aa:v2:" + prefix + ":", instance: instance, ctx: lifetime, cancel: cancel,
		streams: make(chan json.RawMessage, 256), pending: make(map[string]redisPending)}, nil
}

func (r *Redis) Start(ctx context.Context, h *Hub, onEvent func([]byte)) error {
	sub := r.client.Subscribe(r.ctx, r.topic(r.instance), r.prefix+"events")
	if _, err := sub.Receive(ctx); err != nil {
		_ = sub.Close()
		return err
	}
	in := sub.Channel(redis.WithChannelSize(256))
	limit := make(chan struct{}, 128)
	go func() {
		defer sub.Close()
		for {
			select {
			case <-r.ctx.Done():
				return
			case msg, ok := <-in:
				if !ok {
					return
				}
				if len(msg.Payload) > maxFrame+4096 {
					continue
				}
				var data redisEnvelope
				if json.Unmarshal([]byte(msg.Payload), &data) != nil {
					continue
				}
				switch data.Type {
				case "event":
					if msg.Channel == r.prefix+"events" && data.Instance != r.instance {
						onEvent(data.Body)
					}
				case "reply":
					r.mu.Lock()
					pending, ok := r.pending[data.ID]
					r.mu.Unlock()
					if ok && pending.lease == data.Lease {
						select {
						case pending.reply <- data:
						default:
						}
					}
				case "revoke":
					h.disconnectLease(data.Device, data.Lease, "connector credential changed")
				case "call":
					select {
					case limit <- struct{}{}:
						go func() { defer func() { <-limit }(); r.serveCall(h, data) }()
					default:
						// Calls already published have an unknown outcome when their deadline expires.
					}
				}
			}
		}
	}()
	go func() {
		for {
			select {
			case <-r.ctx.Done():
				return
			case event := <-r.streams:
				ctx, cancel := context.WithTimeout(r.ctx, 2*time.Second)
				_ = r.publish(ctx, r.prefix+"events", redisEnvelope{Type: "event", Instance: r.instance, Body: event})
				cancel()
			}
		}
	}()
	return nil
}

func (r *Redis) Close()                         { r.cancel(); _ = r.client.Close() }
func (r *Redis) Ping(ctx context.Context) error { return r.client.Ping(ctx).Err() }
func (r *Redis) topic(id string) string         { return r.prefix + "rpc:" + id }
func (r *Redis) key(id string) string           { return r.prefix + "owner:" + id }

func (r *Redis) broadcast(data []byte) {
	select {
	case r.streams <- json.RawMessage(data):
	default:
	}
}

func (r *Redis) Broadcast(data []byte) { r.broadcast(data) }

func (r *Redis) lease(ctx context.Context, id string) (string, error) {
	value, err := r.client.Get(ctx, r.key(id)).Result()
	if errors.Is(err, redis.Nil) {
		return "", nil
	}
	return value, err
}

func (r *Redis) current(id, token string) bool {
	ctx, cancel := context.WithTimeout(r.ctx, 1500*time.Millisecond)
	defer cancel()
	value, err := r.lease(ctx, id)
	return err == nil && value == token
}

func (r *Redis) acquire(id string) (string, error) {
	ctx, cancel := context.WithTimeout(r.ctx, 2*time.Second)
	defer cancel()
	token := r.instance + "|" + redisID()
	ok, err := r.client.SetNX(ctx, r.key(id), token, leaseTTL).Result()
	if err != nil {
		return "", ErrOffline
	}
	if !ok {
		return "", ErrDuplicate
	}
	return token, nil
}

func (r *Redis) release(id, token string) {
	ctx, cancel := context.WithTimeout(r.ctx, 1500*time.Millisecond)
	defer cancel()
	_, _ = releaseLease.Run(ctx, r.client, []string{r.key(id)}, token).Result()
}

func (r *Redis) renew(id, token string, p *Peer) {
	tick := time.NewTicker(leaseTTL / 3)
	defer tick.Stop()
	for {
		select {
		case <-r.ctx.Done():
			p.close("coordination stopped")
			return
		case <-p.done:
			return
		case <-tick.C:
			ctx, cancel := context.WithTimeout(r.ctx, 1500*time.Millisecond)
			ok, err := renewLease.Run(ctx, r.client, []string{r.key(id)}, token, leaseTTL.Milliseconds()).Int()
			cancel()
			if err != nil || ok != 1 {
				p.close("connector lease lost")
				return
			}
		}
	}
}

func (r *Redis) revoke(id string) {
	ctx, cancel := context.WithTimeout(r.ctx, 2*time.Second)
	defer cancel()
	token, err := r.lease(ctx, id)
	if err != nil || token == "" {
		return
	}
	owner, _, _ := strings.Cut(token, "|")
	ok, err := releaseLease.Run(ctx, r.client, []string{r.key(id)}, token).Int()
	if err == nil && ok == 1 {
		_ = r.publish(ctx, r.topic(owner), redisEnvelope{Type: "revoke", Device: id, Lease: token})
	}
}

func redisID() string {
	raw := make([]byte, 18)
	_, _ = rand.Read(raw)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func (r *Redis) publish(ctx context.Context, topic string, data redisEnvelope) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	n, err := r.client.Publish(ctx, topic, raw).Result()
	if err == nil && n == 0 {
		return ErrOffline
	}
	return err
}

func (r *Redis) call(ctx context.Context, device, token, method, id string, params any) (json.RawMessage, error) {
	if !r.current(device, token) {
		return nil, ErrOffline
	}
	payload, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	if len(payload) > maxFrame {
		return nil, ErrProtocol
	}
	owner, _, ok := strings.Cut(token, "|")
	if !ok || owner == "" {
		return nil, ErrOffline
	}
	pending := redisPending{lease: token, reply: make(chan redisEnvelope, 1)}
	r.mu.Lock()
	if len(r.pending) >= 512 {
		r.mu.Unlock()
		return nil, ErrBusy
	}
	r.pending[id] = pending
	r.mu.Unlock()
	defer func() { r.mu.Lock(); delete(r.pending, id); r.mu.Unlock() }()
	limit, ok := ctx.Deadline()
	if !ok {
		limit = time.Now().Add(30 * time.Second)
	}
	if err := r.publish(ctx, r.topic(owner), redisEnvelope{Type: "call", Device: device, Lease: token, ID: id, Instance: r.instance,
		Method: method, Deadline: limit.UnixMilli(), RequestID: RequestID(ctx), Body: payload}); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-r.ctx.Done():
		return nil, ErrOffline
	case reply := <-pending.reply:
		if !r.current(device, token) {
			return nil, ErrOffline
		}
		if reply.Error != nil {
			return nil, reply.Error
		}
		return reply.Body, nil
	}
}

func (r *Redis) serveCall(h *Hub, call redisEnvelope) {
	limit := time.UnixMilli(call.Deadline)
	if call.ID == "" || call.Instance == "" || !limit.After(time.Now()) {
		return
	}
	ctx, cancel := context.WithDeadline(WithRequestID(r.ctx, call.RequestID), limit)
	defer cancel()
	p := h.local(call.Device)
	if p == nil || p.lease != call.Lease || !r.current(call.Device, call.Lease) {
		return
	}
	raw, err := p.Call(ctx, call.Method, call.Body)
	if !r.current(call.Device, call.Lease) || ctx.Err() != nil {
		return
	}
	response := redisEnvelope{Type: "reply", Device: call.Device, Lease: call.Lease, ID: call.ID, Body: raw}
	if err != nil && !errors.As(err, &response.Error) {
		response.Error = &RPCError{Code: "rpc_forward_failed", Message: "connector call was interrupted"}
	}
	_ = r.publish(ctx, r.topic(call.Instance), response)
}

func (r *Redis) PutTicket(ctx context.Context, hash string, data []byte, ttl time.Duration) error {
	return r.client.Set(ctx, r.prefix+"ticket:"+hash, data, ttl).Err()
}

func (r *Redis) PopTicket(ctx context.Context, hash string) ([]byte, error) {
	value, err := popTicket.Run(ctx, r.client, []string{r.prefix + "ticket:" + hash}).Text()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	return []byte(value), err
}
