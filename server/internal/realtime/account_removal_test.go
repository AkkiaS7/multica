package realtime

import (
	"context"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/auth"
)

// An account:deleted frame in a user's scope closes every connection of that
// user on this node, in every workspace, and nobody else's. It arrives here
// both from the local fast path and from the relay, so the check sits in the
// user fanout.
func TestAccountDeletedFrameClosesOnlyThatUsersConnections(t *testing.T) {
	hub := NewHub()
	newClient := func(userID, workspaceID string) *Client {
		c := &Client{hub: hub, send: make(chan []byte, 4), userID: userID, workspaceID: workspaceID}
		hub.registerClient(c)
		return c
	}
	deletedA := newClient("deleted-user", "ws-a")
	deletedB := newClient("deleted-user", "ws-b")
	other := newClient("other-user", "ws-a")

	hub.fanoutUser("deleted-user", AccountDeletedFrame("deleted-user"), "", "")

	for _, c := range []*Client{deletedA, deletedB} {
		if !c.stopped.Load() {
			t.Fatal("deleted user's connection is still open")
		}
	}
	if other.stopped.Load() {
		t.Fatal("another user's connection was closed")
	}
	if totalClients(hub) != 1 {
		t.Fatalf("clients left = %d, want 1", totalClients(hub))
	}
}

func TestAccountDeletedFrameMustNameTheScopeUser(t *testing.T) {
	if isAccountDeletedFrame("user-a", AccountDeletedFrame("user-b")) {
		t.Fatal("a frame for another user must not close this user's connections")
	}
	if isAccountDeletedFrame("user-a", []byte(`{"type":"comment:created","payload":{"content":"account:deleted"}}`)) {
		t.Fatal("ordinary content mentioning the event name is not a deletion frame")
	}
	if !isAccountDeletedFrame("user-a", AccountDeletedFrame("user-a")) {
		t.Fatal("the deletion frame was not recognized")
	}
}

func TestAuthenticateTokenRejectsDeletedAccount(t *testing.T) {
	const userID = "1b4e28ba-2fa1-41d2-883f-0016d3cca427"
	prev := auth.ActiveAccountStates()
	auth.SetAccountStates(auth.NewAccountStates(nil, func(context.Context, string) (bool, error) { return true, nil }))
	t.Cleanup(func() { auth.SetAccountStates(prev) })

	for name, token := range map[string]string{
		"jwt": makeTestTokenForUser(t, userID, "deleted@example.com"),
		"pat": "mul_deleted",
	} {
		uid, errMsg := authenticateToken(token, "", staticPATResolver{"mul_deleted": userID}, context.Background())
		if uid != "" || !strings.Contains(errMsg, auth.AccountDeletedCode) {
			t.Fatalf("%s: authenticateToken = %q, %q; want the account_deleted error", name, uid, errMsg)
		}
		if got := handshakeAuthStatus(errMsg); got != 401 {
			t.Fatalf("%s: handshake status = %d, want 401", name, got)
		}
	}
}

// The deletion notice reaches each node through the user fanout: directly on
// the node that published it, and through deliverEnvelope (shared by the
// legacy and sharded relays) on the others. The hook runs on both paths and
// only for the notice naming the scope user.
func TestAccountDeletedHookRunsOnLocalAndRelayedNotice(t *testing.T) {
	hub := NewHub()
	var got []string
	hub.SetAccountDeletedHook(func(userID string) { got = append(got, userID) })

	hub.fanoutUser("user-a", AccountDeletedFrame("user-a"), "", "")
	deliverEnvelope(hub, nil, nil, newEnvelope("other-node", ScopeUser, "user-b", "", AccountDeletedFrame("user-b"), "evt-1"))
	hub.fanoutUser("user-c", []byte(`{"type":"inbox:new","payload":{}}`), "", "")
	hub.fanoutUser("user-c", AccountDeletedFrame("user-d"), "", "")

	if strings.Join(got, ",") != "user-a,user-b" {
		t.Fatalf("hook ran for %v, want [user-a user-b]", got)
	}
}

// A scope held by RetainScope is active on the node like one with a local
// client: the subscription callbacks (which start and stop the legacy relay's
// consumer) fire on the transitions of rooms and holds combined.
func TestRetainScopeKeepsScopeActiveAlongsideRooms(t *testing.T) {
	hub := NewHub()
	var events []string
	hub.SetSubscriptionCallbacks(
		func(scopeType, scopeID string) { events = append(events, "first:"+scopeType+":"+scopeID) },
		func(scopeType, scopeID string) { events = append(events, "last:"+scopeType+":"+scopeID) },
	)

	hub.RetainScope(ScopeUser, "u1")
	hub.RetainScope(ScopeUser, "u1")
	if !hub.HasLocalSubscribers(ScopeUser, "u1") {
		t.Fatal("a held scope is not reported active")
	}
	found := false
	for _, key := range hub.LocalScopes() {
		found = found || (key.Type == ScopeUser && key.ID == "u1")
	}
	if !found {
		t.Fatal("a held scope is missing from LocalScopes")
	}

	// A realtime client joining and leaving a held scope does not toggle it.
	c := &Client{hub: hub, send: make(chan []byte, 4), userID: "u1"}
	hub.registerClient(c)
	hub.removeClient(c)
	hub.ReleaseScope(ScopeUser, "u1")
	if !hub.HasLocalSubscribers(ScopeUser, "u1") {
		t.Fatal("scope went inactive while a hold remains")
	}
	hub.ReleaseScope(ScopeUser, "u1")
	hub.ReleaseScope(ScopeUser, "u1") // unpaired release is ignored
	if hub.HasLocalSubscribers(ScopeUser, "u1") {
		t.Fatal("scope still active after every hold was released")
	}

	var userEvents []string
	for _, e := range events {
		if strings.HasSuffix(e, ":"+ScopeUser+":u1") {
			userEvents = append(userEvents, e)
		}
	}
	if strings.Join(userEvents, ",") != "first:user:u1,last:user:u1" {
		t.Fatalf("user scope transitions = %v, want one first and one last", userEvents)
	}
}
