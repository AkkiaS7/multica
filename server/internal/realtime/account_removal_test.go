package realtime

import (
	"context"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// An account:deleted or account:suspended frame in a user's scope closes every
// connection of that user on this node, in every workspace, and nobody else's.
// It arrives here both from the local fast path and from the relay, so the
// check sits in the user fanout.
func TestAccountEndedFrameClosesOnlyThatUsersConnections(t *testing.T) {
	for _, eventType := range []string{EventAccountDeleted, EventAccountSuspended} {
		hub := NewHub()
		newClient := func(userID, workspaceID string) *Client {
			c := &Client{hub: hub, send: make(chan []byte, 4), userID: userID, workspaceID: workspaceID}
			hub.registerClient(c)
			return c
		}
		endedA := newClient("ended-user", "ws-a")
		endedB := newClient("ended-user", "ws-b")
		other := newClient("other-user", "ws-a")

		hub.fanoutUser("ended-user", AccountEndedFrame(eventType, "ended-user"), "", "")

		for _, c := range []*Client{endedA, endedB} {
			if !c.stopped.Load() {
				t.Fatalf("%s: the account's connection is still open", eventType)
			}
		}
		if other.stopped.Load() {
			t.Fatalf("%s: another user's connection was closed", eventType)
		}
		if totalClients(hub) != 1 {
			t.Fatalf("%s: clients left = %d, want 1", eventType, totalClients(hub))
		}
	}
}

func TestAccountEndedFrameMustNameTheScopeUser(t *testing.T) {
	for _, eventType := range []string{EventAccountDeleted, EventAccountSuspended} {
		if isAccountEndedFrame("user-a", AccountEndedFrame(eventType, "user-b")) {
			t.Fatal("a frame for another user must not close this user's connections")
		}
		if isAccountEndedFrame("user-a", []byte(`{"type":"comment:created","payload":{"content":"`+eventType+`"}}`)) {
			t.Fatal("ordinary content mentioning the event name does not end the account's connections")
		}
		if !isAccountEndedFrame("user-a", AccountEndedFrame(eventType, "user-a")) {
			t.Fatalf("the %s frame was not recognized", eventType)
		}
	}
}

func TestAuthenticateTokenRejectsDeletedAndSuspendedAccounts(t *testing.T) {
	const userID = "1b4e28ba-2fa1-41d2-883f-0016d3cca427"
	for state, want := range map[auth.AccountState]struct {
		message string
		status  int
	}{
		auth.AccountDeleted:   {auth.AccountDeletedCode, 401},
		auth.AccountSuspended: {auth.AccountSuspendedError, 403},
	} {
		testutil.SetAccountState(t, userID, state)
		for name, token := range map[string]string{
			"jwt": makeTestTokenForUser(t, userID, "someone@example.com"),
			"pat": "mul_ended",
		} {
			uid, errMsg := authenticateToken(token, "", staticPATResolver{"mul_ended": userID}, context.Background())
			if uid != "" || !strings.Contains(errMsg, want.message) {
				t.Fatalf("%s %s: authenticateToken = %q, %q; want %q", state, name, uid, errMsg, want.message)
			}
			if got := handshakeAuthStatus(errMsg); got != want.status {
				t.Fatalf("%s %s: handshake status = %d, want %d", state, name, got, want.status)
			}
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

	hub.fanoutUser("user-a", AccountEndedFrame(EventAccountDeleted, "user-a"), "", "")
	deliverEnvelope(hub, nil, nil, newEnvelope("other-node", ScopeUser, "user-b", "", AccountEndedFrame(EventAccountDeleted, "user-b"), "evt-1"))
	hub.fanoutUser("user-c", []byte(`{"type":"inbox:new","payload":{}}`), "", "")
	hub.fanoutUser("user-c", AccountEndedFrame(EventAccountDeleted, "user-d"), "", "")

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
