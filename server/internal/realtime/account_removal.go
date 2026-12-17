package realtime

import (
	"bytes"
	"encoding/json"
	"time"
)

// EventAccountDeleted is the user-scope frame that ends every realtime
// connection of an account deleted by its owner (MUL-10578). It travels the
// ordinary user fanout, so the relay carries it to every node.
const EventAccountDeleted = "account:deleted"

// AccountDeletedFrame builds the frame DisconnectUser and the relay deliver.
func AccountDeletedFrame(userID string) []byte {
	frame, _ := json.Marshal(map[string]any{
		"type":    EventAccountDeleted,
		"payload": map[string]string{"user_id": userID},
	})
	return frame
}

// isAccountDeletedFrame reports whether a user-scope frame is the deletion
// notice for userID. The byte check keeps ordinary frames off the JSON path.
func isAccountDeletedFrame(userID string, raw []byte) bool {
	if !bytes.Contains(raw, []byte(EventAccountDeleted)) {
		return false
	}
	var frame struct {
		Type    string `json:"type"`
		Payload struct {
			UserID string `json:"user_id"`
		} `json:"payload"`
	}
	return json.Unmarshal(raw, &frame) == nil && frame.Type == EventAccountDeleted && frame.Payload.UserID == userID
}

// SetAccountDeletedHook installs fn to run whenever this node receives an
// account's deletion notice, before the account's realtime connections close.
// The notice reaches every node over the user fanout in every relay mode, so
// connections held outside this hub (daemon WebSockets) can be closed with
// it. fn must not block.
func (h *Hub) SetAccountDeletedHook(fn func(userID string)) {
	if h == nil {
		return
	}
	if fn == nil {
		h.onAccountDeleted.Store(nil)
		return
	}
	h.onAccountDeleted.Store(&fn)
}

// SetScopeReadyHook installs fn to run each time a relay that consumes
// streams per scope (the legacy Redis relay) starts receiving a scope's
// messages on this node. Messages published before that point do not reach
// this node, so a holder of the scope re-checks whatever such a message
// would have told it. fn must not block.
func (h *Hub) SetScopeReadyHook(fn func(scopeType, scopeID string)) {
	if h == nil {
		return
	}
	if fn == nil {
		h.onScopeReady.Store(nil)
		return
	}
	h.onScopeReady.Store(&fn)
}

func (h *Hub) notifyScopeReady(scopeType, scopeID string) {
	if h == nil {
		return
	}
	if fn := h.onScopeReady.Load(); fn != nil {
		(*fn)(scopeType, scopeID)
	}
}

// DisconnectUser closes every connection of userID on this node, sending
// notice first where the writer is idle. The account's credentials are
// already refused, so a client cannot reconnect.
func (h *Hub) DisconnectUser(userID string, notice []byte) {
	if h == nil || userID == "" {
		return
	}
	h.mu.RLock()
	var clients []*Client
	for client := range h.clients {
		if client.userID == userID {
			clients = append(clients, client)
		}
	}
	h.mu.RUnlock()
	deadline := time.Now().Add(removalNoticeWait)
	for _, client := range clients {
		h.stopClient(client, notice, deadline)
	}
}
