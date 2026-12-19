package daemonws

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// dialDaemonTestConn opens a real WebSocket to hub with identity.
func dialDaemonTestConn(t *testing.T, hub *Hub, identity ClientIdentity) *websocket.Conn {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hub.HandleWebSocket(w, r, identity)
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	waitFor(t, func() bool { return hub.clientCount() > 0 }, "connection registered")
	return conn
}

func (h *Hub) clientCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// expectClosed reads until the server closes conn, returning the frames
// received before the close.
func expectClosed(t *testing.T, conn *websocket.Conn) [][]byte {
	t.Helper()
	var frames [][]byte
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for {
		_, raw, err := conn.ReadMessage()
		if err == nil {
			frames = append(frames, raw)
			continue
		}
		if ne, ok := err.(interface{ Timeout() bool }); ok && ne.Timeout() {
			t.Fatal("connection was not closed")
		}
		return frames
	}
}

func TestDisconnectAccountClosesEveryConnectionActingForTheAccount(t *testing.T) {
	hub := NewHub()
	deleted := "11111111-1111-1111-1111-111111111111"
	other := "22222222-2222-2222-2222-222222222222"

	userConn := dialDaemonTestConn(t, hub, ClientIdentity{UserID: deleted, RuntimeIDs: []string{"rt-user"}})
	tokenConn := dialDaemonTestConn(t, hub, ClientIdentity{DaemonID: "d1", DaemonTokenOwnerID: strings.ToUpper(deleted), RuntimeIDs: []string{"rt-token"}})
	otherConn := dialDaemonTestConn(t, hub, ClientIdentity{UserID: other, RuntimeIDs: []string{"rt-other"}})
	// A daemon-token connection that merely carries the user id as X-User-ID
	// acts for its token owner, not for that user.
	foreignTokenConn := dialDaemonTestConn(t, hub, ClientIdentity{DaemonID: "d2", DaemonTokenOwnerID: other, UserID: deleted, RuntimeIDs: []string{"rt-foreign"}})
	waitFor(t, func() bool { return hub.clientCount() == 4 }, "four connections")

	hub.DisconnectAccount(deleted)

	expectClosed(t, userConn)
	expectClosed(t, tokenConn)
	waitFor(t, func() bool { return hub.clientCount() == 2 }, "two connections left")
	if hub.RuntimeConnectionCount("rt-user") != 0 || hub.RuntimeConnectionCount("rt-token") != 0 {
		t.Fatal("closed connections are still indexed by runtime")
	}
	if hub.RuntimeConnectionCount("rt-other") != 1 || hub.RuntimeConnectionCount("rt-foreign") != 1 {
		t.Fatal("connections of other accounts were closed")
	}
	_ = otherConn
	_ = foreignTokenConn
}

// A frame already queued when the connection is revoked, such as a claim
// response that committed just before, is never written: the only frame
// after the revocation is the terminating one.
func TestRevokeDropsQueuedFramesAndWritesOnlyTheFinalFrame(t *testing.T) {
	hub := NewHub()
	serverSide := make(chan *client, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		// Built like HandleWebSocket but without starting the write pump,
		// so the queued frame is guaranteed to still be in the buffer.
		c := &client{
			hub:      hub,
			conn:     conn,
			send:     make(chan []byte, 16),
			identity: ClientIdentity{UserID: "u", RuntimeIDs: []string{"rt-1"}},
			runtimes: map[string]struct{}{"rt-1": {}},
			rpcSem:   make(chan struct{}, maxInFlightRPCPerClient),
		}
		c.ctx, c.cancel = context.WithCancel(context.Background())
		hub.register(c)
		serverSide <- c
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	c := <-serverSide

	queued := rpcResponseFrame("req-ok", http.StatusOK, json.RawMessage(`{"tasks":[{"id":"secret-task"}]}`), "")
	wakeup, _ := taskWakeupFrame(protocol.EventDaemonTaskAvailable, "rt-1", "task-2")
	if !c.trySend(queued) || !c.trySend(wakeup) {
		t.Fatal("could not queue frames")
	}
	final := rpcResponseFrame("req-revoked", http.StatusUnauthorized, json.RawMessage(`{"code":"account_deleted"}`), "")
	hub.revoke(c, final)
	if c.trySend(wakeup) {
		t.Fatal("a revoked connection accepted a new frame")
	}
	go c.writePump()

	frames := expectClosed(t, conn)
	if len(frames) != 1 || string(frames[0]) != string(final) {
		t.Fatalf("frames after revoke = %q, want only the final frame", frames)
	}
	if hub.clientCount() != 0 {
		t.Fatal("revoked connection is still registered")
	}
}

func TestHeartbeatRevokedClosesConnection(t *testing.T) {
	hub := NewHub()
	hub.SetHeartbeatHandler(func(context.Context, ClientIdentity, string, protocol.DaemonHeartbeatRequestPayload) (*protocol.DaemonHeartbeatAckPayload, error) {
		return nil, fmt.Errorf("%w: account deleted", ErrConnectionRevoked)
	})
	conn := dialDaemonTestConn(t, hub, ClientIdentity{UserID: "u", RuntimeIDs: []string{"rt-1"}})

	frame, _ := json.Marshal(protocol.Message{
		Type:    protocol.EventDaemonHeartbeat,
		Payload: mustMarshalRaw(protocol.DaemonHeartbeatRequestPayload{RuntimeID: "rt-1"}),
	})
	if err := conn.WriteMessage(websocket.TextMessage, frame); err != nil {
		t.Fatal(err)
	}
	if frames := expectClosed(t, conn); len(frames) != 0 {
		t.Fatalf("revoked heartbeat got frames %q, want none", frames)
	}
	waitFor(t, func() bool { return hub.clientCount() == 0 }, "connection unregistered")
}

func TestRPCRevokedAnswersThenClosesConnection(t *testing.T) {
	hub := NewHub()
	hub.SetRPCHandler(func(context.Context, ClientIdentity, string, json.RawMessage) (int, json.RawMessage, error) {
		return http.StatusUnauthorized, json.RawMessage(`{"code":"account_deleted"}`), fmt.Errorf("%w: account deleted", ErrConnectionRevoked)
	})
	conn := dialDaemonTestConn(t, hub, ClientIdentity{UserID: "u", RuntimeIDs: []string{"rt-1"}})

	frame, _ := json.Marshal(protocol.Message{
		Type:    protocol.EventDaemonRPCRequest,
		Payload: mustMarshalRaw(protocol.RPCRequestPayload{RequestID: "req-1", Method: "tasks.claim"}),
	})
	if err := conn.WriteMessage(websocket.TextMessage, frame); err != nil {
		t.Fatal(err)
	}
	frames := expectClosed(t, conn)
	if len(frames) != 1 {
		t.Fatalf("got %d frames before close, want the rpc response", len(frames))
	}
	var msg protocol.Message
	var resp protocol.RPCResponsePayload
	if err := json.Unmarshal(frames[0], &msg); err != nil || msg.Type != protocol.EventDaemonRPCResponse {
		t.Fatalf("frame = %s, want rpc response", frames[0])
	}
	if err := json.Unmarshal(msg.Payload, &resp); err != nil || resp.RequestID != "req-1" || resp.Status != http.StatusUnauthorized || string(resp.Body) != `{"code":"account_deleted"}` {
		t.Fatalf("rpc response = %+v, want 401 with the handler's body", resp)
	}
}

// Each connection acting for an account holds it through PrincipalHold for
// as long as it is registered; a Qoder-managed connection holds nothing.
func TestPrincipalHoldTracksConnectionsOfAnAccount(t *testing.T) {
	hub := NewHub()
	var mu sync.Mutex
	held := map[string]int{}
	hub.SetPrincipalHold(&PrincipalHold{
		Retain:  func(u string) { mu.Lock(); held[u]++; mu.Unlock() },
		Release: func(u string) { mu.Lock(); held[u]--; mu.Unlock() },
	})
	count := func(u string) int { mu.Lock(); defer mu.Unlock(); return held[u] }
	// snapshot copies held under mu: the hub's goroutines retain and release
	// concurrently, so the map is never read or formatted outside the lock.
	snapshot := func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		out := make(map[string]int, len(held))
		for u, n := range held {
			out[u] = n
		}
		return out
	}

	const owner = "55555555-5555-5555-5555-555555555555"
	userConn := dialDaemonTestConn(t, hub, ClientIdentity{UserID: owner, RuntimeIDs: []string{"rt-1"}})
	dialDaemonTestConn(t, hub, ClientIdentity{DaemonID: "d", DaemonTokenOwnerID: strings.ToUpper(owner), RuntimeIDs: []string{"rt-2"}})
	dialDaemonTestConn(t, hub, ClientIdentity{DaemonID: "qoder-managed-x", RuntimeIDs: []string{"rt-3"}})
	waitFor(t, func() bool { return hub.clientCount() == 3 }, "three connections")
	if got := count(owner); got != 2 {
		t.Fatalf("holds for the account = %d, want 2", got)
	}
	if holds := snapshot(); len(holds) != 1 {
		t.Fatalf("holds = %v, want only the account", holds)
	}

	userConn.Close()
	waitFor(t, func() bool { return count(owner) == 1 }, "one hold released")
	hub.DisconnectAccount(owner)
	waitFor(t, func() bool { return count(owner) == 0 }, "every hold released")
}

// A deletion whose notice ran before the connection was registered is
// caught by the check right after registration.
func TestHandleWebSocketClosesConnectionOfAccountDeletedBeforeRegistration(t *testing.T) {
	hub := NewHub()
	const deleted = "66666666-6666-6666-6666-666666666666"
	hub.SetAccountRevokedCheck(func(_ context.Context, userID string) (bool, error) {
		return userID == deleted, nil
	})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hub.HandleWebSocket(w, r, ClientIdentity{DaemonID: "d", DaemonTokenOwnerID: deleted, RuntimeIDs: []string{"rt-1"}})
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	if frames := expectClosed(t, conn); len(frames) != 0 {
		t.Fatalf("deleted account's connection got frames %q", frames)
	}
	waitFor(t, func() bool { return hub.clientCount() == 0 }, "connection unregistered")

	// Another account connects normally.
	live := dialDaemonTestConn(t, hub, ClientIdentity{UserID: "77777777-7777-7777-7777-777777777777", RuntimeIDs: []string{"rt-2"}})
	_ = live
	if hub.RuntimeConnectionCount("rt-2") != 1 {
		t.Fatal("a live account's connection was closed")
	}
}

// RecheckAccount closes the connections of a deleted account and keeps the
// others, and an unknown account state keeps the connection.
func TestRecheckAccountClosesOnlyDeletedAccount(t *testing.T) {
	hub := NewHub()
	var mu sync.Mutex
	state := map[string]error{} // nil error + present = deleted
	deleted := map[string]bool{}
	hub.SetAccountRevokedCheck(func(_ context.Context, userID string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		return deleted[userID], state[userID]
	})
	const a, b = "88888888-8888-8888-8888-888888888888", "99999999-9999-9999-9999-999999999999"
	connA := dialDaemonTestConn(t, hub, ClientIdentity{DaemonID: "d", DaemonTokenOwnerID: a, RuntimeIDs: []string{"rt-a"}})
	dialDaemonTestConn(t, hub, ClientIdentity{UserID: b, RuntimeIDs: []string{"rt-b"}})
	waitFor(t, func() bool { return hub.clientCount() == 2 }, "two connections")

	mu.Lock()
	state[a] = fmt.Errorf("redis down")
	mu.Unlock()
	hub.RecheckAccount(a)
	if hub.RuntimeConnectionCount("rt-a") != 1 {
		t.Fatal("unknown account state closed the connection")
	}

	mu.Lock()
	state[a] = nil
	deleted[a] = true
	mu.Unlock()
	hub.RecheckAccount(strings.ToUpper(a))
	expectClosed(t, connA)
	if hub.RuntimeConnectionCount("rt-b") != 1 {
		t.Fatal("another account's connection was closed")
	}
}
