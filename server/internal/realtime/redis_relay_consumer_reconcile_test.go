package realtime

import (
	"context"
	"sync"
	"testing"

	"github.com/redis/go-redis/v9"
)

func newReconcileTestRelay(t *testing.T) (*Hub, *RedisRelay, context.Context) {
	t.Helper()
	hub := NewHub()
	// Unreachable: consumers spin on errors, which this test does not need.
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
	relay := NewRedisRelay(hub, client)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		relay.Stop()
		relay.Wait()
		client.Close()
	})
	return hub, relay, ctx
}

func (r *RedisRelay) liveConsumer(scopeType, scopeID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.consumers[sk(scopeType, scopeID)]
	return ok && !c.retiring.Load()
}

// A scope emptied and immediately taken again (one daemon connection of an
// account replacing another) fires its stop callback after its start
// callback. The late stop must not retire the consumer the active scope
// still needs.
func TestRedisRelayLateStopKeepsConsumerOfActiveScope(t *testing.T) {
	hub, relay, ctx := newReconcileTestRelay(t)

	hub.RetainScope(ScopeUser, "u1")
	relay.reconcileConsumer(ctx, ScopeUser, "u1") // start for the old holder
	hub.ReleaseScope(ScopeUser, "u1")             // old holder leaves; its stop is delayed
	hub.RetainScope(ScopeUser, "u1")              // new holder arrives
	relay.reconcileConsumer(ctx, ScopeUser, "u1") // new holder's start: consumer still there
	relay.reconcileConsumer(ctx, ScopeUser, "u1") // old holder's late stop
	if !relay.liveConsumer(ScopeUser, "u1") {
		t.Fatal("late stop retired the consumer of an active scope")
	}

	hub.ReleaseScope(ScopeUser, "u1")
	relay.reconcileConsumer(ctx, ScopeUser, "u1")
	if relay.liveConsumer(ScopeUser, "u1") {
		t.Fatal("consumer kept after the scope went inactive")
	}
}

// Concurrent hand-overs through the real subscription callbacks always end
// with a consumer exactly when the scope is active.
func TestRedisRelayConcurrentHandOverConverges(t *testing.T) {
	hub, relay, ctx := newReconcileTestRelay(t)
	reconcile := func(scopeType, scopeID string) { relay.reconcileConsumer(ctx, scopeType, scopeID) }
	hub.SetSubscriptionCallbacks(reconcile, reconcile)

	hub.RetainScope(ScopeUser, "u1")
	for i := 0; i < 200; i++ {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); hub.ReleaseScope(ScopeUser, "u1") }()
		go func() { defer wg.Done(); hub.RetainScope(ScopeUser, "u1") }()
		wg.Wait()
		if !relay.liveConsumer(ScopeUser, "u1") {
			t.Fatalf("hand-over %d left the active scope without a consumer", i)
		}
	}
	hub.ReleaseScope(ScopeUser, "u1")
	if relay.liveConsumer(ScopeUser, "u1") {
		t.Fatal("consumer kept after the last holder left")
	}
}
