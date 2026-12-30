package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/daemonws"
	"github.com/multica-ai/multica/server/internal/realtime"
	"github.com/redis/go-redis/v9"
)

// legacyRelayRevokeTestRedisDB is this test's logical Redis DB. It only
// writes keys scoped to a fresh account id and deletes them afterwards.
const legacyRelayRevokeTestRedisDB = 10

type legacyRelayNode struct {
	hub       *realtime.Hub
	daemonHub *daemonws.Hub
	relay     *realtime.RedisRelay
}

func startLegacyRelayNode(t *testing.T, ctx context.Context, rdb redis.UniversalClient) legacyRelayNode {
	t.Helper()
	hub := realtime.NewHub()
	go hub.Run()
	daemonHub := daemonws.NewHub()
	wireDaemonAccountRevocation(hub, daemonHub)
	relay := realtime.NewRedisRelay(hub, rdb)
	relay.Start(ctx)
	t.Cleanup(func() {
		relay.Stop()
	})
	return legacyRelayNode{hub: hub, daemonHub: daemonHub, relay: relay}
}

// Two API nodes on the legacy relay. The remote node holds only a daemon
// WebSocket of the account, with no realtime connection of it. The deletion
// notice published on the other node must still reach it and close the
// daemon connection, without waiting for the daemon's next claim or
// heartbeat.
func TestLegacyRelayClosesRemoteDaemonOnlyConnectionOnAccountDeletion(t *testing.T) {
	url := os.Getenv("REDIS_TEST_URL")
	if url == "" {
		t.Skip("REDIS_TEST_URL not set")
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatalf("parse REDIS_TEST_URL: %v", err)
	}
	opts.DB = legacyRelayRevokeTestRedisDB
	rdb := redis.NewClient(opts)
	t.Cleanup(func() { rdb.Close() })
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Skipf("REDIS_TEST_URL unreachable: %v", err)
	}

	deleted := uuid.NewString()
	t.Cleanup(func() {
		rdb.Del(context.Background(),
			realtime.StreamKey(realtime.ScopeUser, deleted),
			realtime.NodesKey(realtime.ScopeUser, deleted))
	})

	ctx, cancel := context.WithCancel(context.Background())
	publisher := startLegacyRelayNode(t, ctx, rdb)
	remote := startLegacyRelayNode(t, ctx, rdb)
	t.Cleanup(func() {
		cancel()
		publisher.relay.Wait()
		remote.relay.Wait()
	})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remote.daemonHub.HandleWebSocket(w, r, daemonws.ClientIdentity{
			DaemonID: "d", DaemonTokenOwnerID: deleted, RuntimeIDs: []string{"rt-remote"},
		})
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	// The remote node consumes the account's user stream only because of the
	// daemon connection. Wait for its consumer group: a notice published
	// before the group exists is not delivered to it.
	group := "node:" + remote.relay.NodeID()
	deadline := time.Now().Add(5 * time.Second)
	for {
		groups, _ := rdb.XInfoGroups(context.Background(), realtime.StreamKey(realtime.ScopeUser, deleted)).Result()
		if len(groups) == 1 && groups[0].Name == group {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("remote node never started consuming the account's user stream (groups=%v)", groups)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !remote.hub.HasLocalSubscribers(realtime.ScopeUser, deleted) || publisher.hub.HasLocalSubscribers(realtime.ScopeUser, deleted) {
		t.Fatal("only the remote node should hold the account's user scope")
	}

	// What the account:deleted listener does on the node that committed the
	// deletion.
	publisher.relay.SendToUser(deleted, realtime.AccountEndedFrame(realtime.EventAccountDeleted, deleted))

	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for {
		_, raw, err := conn.ReadMessage()
		if err == nil {
			t.Fatalf("daemon received a frame before close: %s", raw)
		}
		if ne, ok := err.(interface{ Timeout() bool }); ok && ne.Timeout() {
			t.Fatal("remote daemon connection was not closed by the relayed deletion notice")
		}
		break
	}
	deadline = time.Now().Add(5 * time.Second)
	for remote.daemonHub.RuntimeConnectionCount("rt-remote") != 0 || remote.hub.HasLocalSubscribers(realtime.ScopeUser, deleted) {
		if time.Now().After(deadline) {
			t.Fatal("remote node still registers the connection or holds the account's user scope")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func legacyRelayTestRedis(t *testing.T) *redis.Client {
	t.Helper()
	url := os.Getenv("REDIS_TEST_URL")
	if url == "" {
		t.Skip("REDIS_TEST_URL not set")
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		t.Fatalf("parse REDIS_TEST_URL: %v", err)
	}
	opts.DB = legacyRelayRevokeTestRedisDB
	rdb := redis.NewClient(opts)
	t.Cleanup(func() { rdb.Close() })
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Skipf("REDIS_TEST_URL unreachable: %v", err)
	}
	return rdb
}

// newLegacyRelayAccount returns a fresh account id whose relay keys are
// removed after the test.
func newLegacyRelayAccount(t *testing.T, rdb *redis.Client) string {
	t.Helper()
	id := uuid.NewString()
	t.Cleanup(func() {
		rdb.Del(context.Background(),
			realtime.StreamKey(realtime.ScopeUser, id),
			realtime.NodesKey(realtime.ScopeUser, id),
			"mul:auth:account_deleted:v1:"+id)
	})
	return id
}

func startLegacyRelayPair(t *testing.T, rdb *redis.Client) (publisher, remote legacyRelayNode) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	publisher = startLegacyRelayNode(t, ctx, rdb)
	remote = startLegacyRelayNode(t, ctx, rdb)
	t.Cleanup(func() {
		cancel()
		publisher.relay.Wait()
		remote.relay.Wait()
	})
	return publisher, remote
}

// dialDaemon opens a daemon WebSocket to node for the account (as an mdt_
// token owner) and returns once HandleWebSocket returned, i.e. after the
// registration check.
func dialDaemon(t *testing.T, node legacyRelayNode, account, runtimeID string) *websocket.Conn {
	t.Helper()
	handled := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		node.daemonHub.HandleWebSocket(w, r, daemonws.ClientIdentity{
			DaemonID: "d", DaemonTokenOwnerID: account, RuntimeIDs: []string{runtimeID},
		})
		close(handled)
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	<-handled
	return conn
}

func expectDaemonClosed(t *testing.T, conn *websocket.Conn, what string) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for {
		_, raw, err := conn.ReadMessage()
		if err == nil {
			t.Fatalf("%s: daemon received a frame before close: %s", what, raw)
		}
		if ne, ok := err.(interface{ Timeout() bool }); ok && ne.Timeout() {
			t.Fatalf("%s: daemon connection was not closed", what)
		}
		return
	}
}

// One daemon connection of an account replacing another on the remote node,
// over and over and concurrently, can empty and retake the account's scope
// with the relay's stop running after its start. The node must still be
// consuming the account's stream afterwards.
func TestLegacyRelayHandOverKeepsDaemonAccountConsumed(t *testing.T) {
	rdb := legacyRelayTestRedis(t)
	account := newLegacyRelayAccount(t, rdb)
	publisher, remote := startLegacyRelayPair(t, rdb)

	prevRuntime := "rt-handover-0"
	prev := dialDaemon(t, remote, account, prevRuntime)
	var oldRuntimes []string
	for i := 1; i <= 30; i++ {
		var wg sync.WaitGroup
		var next *websocket.Conn
		nextRuntime := "rt-handover-" + uuid.NewString()[:8]
		old := prev
		wg.Add(2)
		go func() { defer wg.Done(); old.Close() }()
		go func() { defer wg.Done(); next = dialDaemon(t, remote, account, nextRuntime) }()
		wg.Wait()
		oldRuntimes = append(oldRuntimes, prevRuntime)
		prev, prevRuntime = next, nextRuntime
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		left := 0
		for _, rt := range oldRuntimes {
			left += remote.daemonHub.RuntimeConnectionCount(rt)
		}
		if left == 0 && remote.daemonHub.RuntimeConnectionCount(prevRuntime) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("old connections left = %d, want only the newest connection", left)
		}
		time.Sleep(10 * time.Millisecond)
	}

	publisher.relay.SendToUser(account, realtime.AccountEndedFrame(realtime.EventAccountDeleted, account))
	expectDaemonClosed(t, prev, "after hand-overs")
}

// A deletion published after the remote connection registered but before
// the node's consumer for the account existed is not delivered to it (the
// consumer group starts at "$"). The check when the consumer becomes ready
// must close the connection.
//
// The order is forced explicitly: registration check (account live), then
// the deletion is recorded, then the readiness check runs. The relay may
// create the consumer group before the connection is in the hub, so the
// readiness hook waits for the registration check (which runs after
// register) instead of relying on goroutine scheduling.
func TestLegacyRelayDeletionBeforeConsumerReadyClosesDaemon(t *testing.T) {
	rdb := legacyRelayTestRedis(t)
	account := newLegacyRelayAccount(t, rdb)
	publisher, remote := startLegacyRelayPair(t, rdb)
	const runtimeID = "rt-ready"

	// Published before the remote node consumes the account's stream, so the
	// notice itself never reaches the remote node.
	publisher.relay.SendToUser(account, realtime.AccountEndedFrame(realtime.EventAccountDeleted, account))

	var deleted atomic.Bool
	registrationChecked := make(chan struct{})
	var registrationOnce sync.Once
	remote.daemonHub.SetAccountRevokedCheck(func(_ context.Context, userID string) (bool, error) {
		if userID != account {
			return false, nil
		}
		d := deleted.Load()
		registrationOnce.Do(func() {
			if d {
				t.Error("registration check saw the account deleted; the readiness check would not be exercised")
			}
			close(registrationChecked)
		})
		return d, nil
	})

	type readiness struct{ before, after int }
	readyDone := make(chan readiness, 1)
	var readyOnce sync.Once
	// Replaces the production hook (which only calls RecheckAccount for user
	// scopes) so the test controls when it runs.
	remote.hub.SetScopeReadyHook(func(scopeType, scopeID string) {
		if scopeType != realtime.ScopeUser || scopeID != account {
			return
		}
		readyOnce.Do(func() {
			select {
			case <-registrationChecked:
			case <-time.After(10 * time.Second):
				t.Error("registration check never ran")
				close(readyDone)
				return
			}
			// What afterAccountDeletionCommit records before publishing.
			deleted.Store(true)
			before := remote.daemonHub.RuntimeConnectionCount(runtimeID)
			remote.daemonHub.RecheckAccount(scopeID)
			readyDone <- readiness{before: before, after: remote.daemonHub.RuntimeConnectionCount(runtimeID)}
		})
	})

	conn := dialDaemon(t, remote, account, runtimeID)

	var r readiness
	var ok bool
	select {
	case r, ok = <-readyDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the account's consumer never became ready on the remote node")
	}
	if !ok {
		t.FailNow()
	}
	if r.before != 1 || r.after != 0 {
		t.Fatalf("connections before/after the readiness check = %d/%d, want 1/0", r.before, r.after)
	}
	expectDaemonClosed(t, conn, "deletion before consumer ready")
}

// The real sequence with the real account state: the deletion is recorded
// and its notice published right after the daemon connects, without waiting
// for anything, so it lands anywhere in the connection's set-up.
func TestLegacyRelayDeletionDuringConnectSetUpClosesDaemon(t *testing.T) {
	rdb := legacyRelayTestRedis(t)
	prevStates := auth.ActiveAccountStates()
	var deletedMu sync.Mutex
	deleted := map[string]bool{}
	auth.SetAccountStates(auth.NewAccountStates(rdb, func(_ context.Context, userID string) (auth.AccountState, error) {
		deletedMu.Lock()
		defer deletedMu.Unlock()
		return auth.AccountStateOf(deleted[userID], false), nil
	}))
	t.Cleanup(func() { auth.SetAccountStates(prevStates) })
	publisher, remote := startLegacyRelayPair(t, rdb)

	for i := 0; i < 20; i++ {
		account := newLegacyRelayAccount(t, rdb)
		conn := dialDaemon(t, remote, account, "rt-setup-"+uuid.NewString()[:8])
		// What afterAccountDeletionCommit does: record, then publish.
		deletedMu.Lock()
		deleted[account] = true
		deletedMu.Unlock()
		auth.ActiveAccountStates().Set(context.Background(), account, auth.AccountDeleted)
		publisher.relay.SendToUser(account, realtime.AccountEndedFrame(realtime.EventAccountDeleted, account))
		expectDaemonClosed(t, conn, "deletion during set-up")
	}
}
