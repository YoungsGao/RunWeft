package devicechannel

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"
)

func TestRedisExpiredOwnerCannotRenewOrRoute(t *testing.T) {
	address := os.Getenv("AA_TEST_REDIS_URL")
	if address == "" {
		t.Skip("set AA_TEST_REDIS_URL to run against Redis")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	domain := redisID()
	makeHub := func(id string) (*Hub, *Redis) {
		t.Helper()
		coord, err := NewRedis(ctx, address, domain, id)
		if err != nil {
			t.Fatal(err)
		}
		h := NewDistributed(coord)
		t.Cleanup(func() { h.Close(); coord.Close() })
		if err := coord.Start(ctx, h, func([]byte) {}); err != nil {
			t.Fatal(err)
		}
		return h, coord
	}
	old, coord := makeHub("old")
	next, nextCoord := makeHub("next")
	first, client := socketPair(t)
	peer, err := old.Attach("device", first)
	if err != nil {
		t.Fatal(err)
	}
	second, _ := socketPair(t)
	if _, err := next.Attach("device", second); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("second owner: %v", err)
	}
	inFlight := callInBackground(ctx, old, "device", "first-call")
	request := readRequest(t, client)
	key := coord.key("device")
	if err := coord.client.PExpire(ctx, key, time.Millisecond).Err(); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	for {
		value, err := coord.lease(ctx, "device")
		if err != nil {
			t.Fatal(err)
		}
		if value == "" {
			break
		}
		select {
		case <-deadline:
			t.Fatal("test lease did not expire")
		case <-time.After(3 * time.Millisecond):
		}
	}
	fresh, err := next.Attach("device", second)
	if err != nil {
		t.Fatal(err)
	}
	if old.Current("device", peer) || !next.Current("device", fresh) {
		t.Fatal("an expired peer was treated as the owner")
	}
	if _, err := peer.Call(ctx, "unsafe-after-lease", nil); !errors.Is(err, ErrOffline) {
		t.Fatalf("old peer can dispatch: %v", err)
	}
	renewed, err := renewLease.Run(ctx, coord.client, []string{key}, peer.lease, leaseTTL.Milliseconds()).Int()
	if err != nil || renewed != 0 {
		t.Fatalf("old lease renewed: %d, %v", renewed, err)
	}
	ok := true
	peer.Resolve(Message{ID: request.ID, Type: "response", OK: &ok, Result: json.RawMessage("{}")})
	if outcome := <-inFlight; !errors.Is(outcome.err, ErrOffline) {
		t.Fatalf("old in-flight result: %v", outcome)
	}
	old.Detach("device", peer)
	if !nextCoord.current("device", fresh.lease) {
		t.Fatal("old release deleted replacement lease")
	}
}
