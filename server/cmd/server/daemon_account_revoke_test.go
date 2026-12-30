package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/daemonws"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/realtime"
)

// The router wires the realtime hub's account deletion notice to the daemon
// hub, so a node closes the deleted account's daemon WebSockets however the
// notice reached it (local publish or any relay mode).
func TestRouterClosesDaemonConnectionsOnAccountDeletion(t *testing.T) {
	hub := realtime.NewHub()
	daemonHub := daemonws.NewHub()
	NewRouterWithOptions(nil, hub, events.New(), analytics.NoopClient{}, nil, RouterOptions{DaemonHub: daemonHub})

	const deleted = "44444444-4444-4444-4444-444444444444"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		daemonHub.HandleWebSocket(w, r, daemonws.ClientIdentity{DaemonID: "d", DaemonTokenOwnerID: deleted, RuntimeIDs: []string{"rt-1"}})
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()
	deadline := time.Now().Add(2 * time.Second)
	for daemonHub.RuntimeConnectionCount("rt-1") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("daemon connection not registered")
		}
		time.Sleep(5 * time.Millisecond)
	}

	hub.SendToUser(deleted, realtime.AccountEndedFrame(realtime.EventAccountDeleted, deleted))

	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for {
		_, raw, err := conn.ReadMessage()
		if err == nil {
			t.Fatalf("daemon received a frame before close: %s", raw)
		}
		if ne, ok := err.(interface{ Timeout() bool }); ok && ne.Timeout() {
			t.Fatal("daemon connection was not closed")
		}
		break
	}
	if daemonHub.RuntimeConnectionCount("rt-1") != 0 {
		t.Fatal("daemon connection is still registered")
	}
}
