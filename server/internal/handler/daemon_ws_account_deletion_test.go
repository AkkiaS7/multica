package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/daemonws"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// A daemon WebSocket opened before an account deletion keeps the identity it
// authenticated with, and the account stays a member of the workspaces it
// leaves until the cleanup job runs. Between the deletion commit and the
// cleanup, the connection must neither claim work nor keep its runtime alive.
// (Closing it on the deletion event is covered in cmd/server.)
func TestDaemonWSRefusesDeletedAccountBeforeCleanup(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	installAccountStates(t)
	ctx := context.Background()

	userID, email := newDeletionTestUser(t, "")
	// A workspace another owner runs: the deletion leaves it, so the member
	// row stays until the cleanup job removes it.
	ws := dbfx.Workspace(t, "Daemon WS deletion", "account-deletion-daemon-ws-"+uuid.NewString()[:8])
	dbfx.Member(t, ws, testUserID, "owner")
	dbfx.Member(t, ws, userID, "member")
	daemonID := "account-deletion-daemon-" + uuid.NewString()[:8]
	runtimeID := dbfx.Runtime(t, "Deleted account runtime", testutil.Cols{
		"workspace_id": ws,
		"daemon_id":    daemonID,
		"runtime_mode": "local",
		"provider":     "multica_daemon",
		"owner_id":     userID,
	})
	agentID := dbfx.Agent(t, "Deleted account agent", runtimeID, testutil.Cols{
		"workspace_id": ws,
		"runtime_mode": "local",
		"visibility":   "workspace",
		"owner_id":     userID,
	})
	taskID := dbfx.Task(t, agentID, testutil.Cols{"runtime_id": runtimeID})

	// Both principal kinds: a user credential and an mdt_ token bound to the
	// account.
	identities := map[string]func() daemonws.ClientIdentity{
		"user credential": func() daemonws.ClientIdentity {
			return daemonws.ClientIdentity{
				UserID:        userID,
				WorkspaceID:   ws,
				WorkspaceIDs:  []string{ws},
				RuntimeIDs:    []string{runtimeID},
				RuntimeLeases: map[string]*daemonws.RuntimeLease{runtimeID: daemonws.NewRuntimeLease(ws, "online", time.Now(), true)},
			}
		},
		"daemon token": func() daemonws.ClientIdentity {
			return daemonws.ClientIdentity{
				DaemonID:           daemonID,
				DaemonTokenOwnerID: userID,
				WorkspaceID:        ws,
				WorkspaceIDs:       []string{ws},
				RuntimeIDs:         []string{runtimeID},
				RuntimeLeases:      map[string]*daemonws.RuntimeLease{runtimeID: daemonws.NewRuntimeLease(ws, "online", time.Now(), true)},
			}
		},
	}

	for name, identity := range identities {
		ack, err := testHandler.HandleDaemonWSHeartbeat(ctx, identity(), runtimeID, protocol.DaemonHeartbeatRequestPayload{})
		if err != nil || ack == nil || ack.RuntimeGone {
			t.Fatalf("%s: heartbeat before deletion = %+v, %v; want a live ack", name, ack, err)
		}
	}

	// Commit the deletion and run what follows the commit, but not the
	// cleanup job.
	codeID := dbfx.Insert(t, "verification_code", testutil.Cols{
		"email": email, "code_hash": "x", "purpose": auth.VerificationPurposeAccountDeletion,
		"expires_at": testutil.Raw("now() + interval '10 minutes'"),
	})
	commit, err := testHandler.commitAccountDeletion(ctx, parseUUID(userID), email, parseUUID(codeID), "web", map[string]bool{})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	testHandler.afterAccountDeletionCommit(ctx, userID, commit)

	if n := dbfx.Count(t, `SELECT count(*) FROM member WHERE workspace_id = $1 AND user_id = $2`, ws, userID); n != 1 {
		t.Fatalf("member rows = %d; the test needs the cleanup not to have run yet", n)
	}

	for name, identity := range identities {
		ack, err := testHandler.HandleDaemonWSHeartbeat(ctx, identity(), runtimeID, protocol.DaemonHeartbeatRequestPayload{})
		if !errors.Is(err, daemonws.ErrConnectionRevoked) || ack != nil {
			t.Fatalf("%s: heartbeat after deletion = %+v, %v; want ErrConnectionRevoked", name, ack, err)
		}
	}

	body, _ := json.Marshal(map[string]any{"daemon_id": daemonID, "runtime_ids": []string{runtimeID}, "max_tasks": 5})
	for name, identity := range identities {
		status, respBody, err := testHandler.DaemonRPCHandler(ctx, identity(), "tasks.claim", body)
		if !errors.Is(err, daemonws.ErrConnectionRevoked) || status != http.StatusUnauthorized {
			t.Fatalf("%s: claim after deletion = %d %s, %v; want 401 + ErrConnectionRevoked", name, status, respBody, err)
		}
		var resp map[string]string
		if err := json.Unmarshal(respBody, &resp); err != nil || resp["code"] != auth.AccountDeletedCode {
			t.Fatalf("%s: claim body = %s, want code %q", name, respBody, auth.AccountDeletedCode)
		}
	}
	var taskStatus string
	dbfx.QueryRow(t, `SELECT status FROM agent_task_queue WHERE id = $1`, taskID).Scan(&taskStatus)
	if taskStatus != "queued" {
		t.Fatalf("task status = %q, want it left queued", taskStatus)
	}
}

// A connection without a human principal (Qoder-managed) is governed by its
// own credential, not by an account state.
func TestCheckDaemonConnectionAccountSkipsQoderManaged(t *testing.T) {
	prev := auth.ActiveAccountStates()
	auth.SetAccountStates(auth.NewAccountStates(nil, func(context.Context, string) (auth.AccountState, error) {
		return auth.AccountDeleted, nil
	}))
	t.Cleanup(func() { auth.SetAccountStates(prev) })

	if err := checkDaemonConnectionAccount(context.Background(), daemonws.ClientIdentity{DaemonID: "qoder-managed-x"}); err != nil {
		t.Fatalf("qoder-managed connection: %v, want nil", err)
	}
	err := checkDaemonConnectionAccount(context.Background(), daemonws.ClientIdentity{UserID: uuid.NewString()})
	if !errors.Is(err, daemonws.ErrConnectionRevoked) {
		t.Fatalf("deleted user connection: %v, want ErrConnectionRevoked", err)
	}
}

// When the account state cannot be read, the claim is refused without
// closing the connection.
func TestDaemonRPCRefusesClaimWhenAccountStateUnknown(t *testing.T) {
	if testHandler == nil {
		t.Skip("database not available")
	}
	prev := auth.ActiveAccountStates()
	auth.SetAccountStates(auth.NewAccountStates(nil, func(context.Context, string) (auth.AccountState, error) {
		return "", errors.New("database unavailable")
	}))
	t.Cleanup(func() { auth.SetAccountStates(prev) })

	status, _, err := testHandler.DaemonRPCHandler(context.Background(), daemonws.ClientIdentity{UserID: uuid.NewString()}, "tasks.claim", nil)
	if status != http.StatusServiceUnavailable || err == nil || errors.Is(err, daemonws.ErrConnectionRevoked) {
		t.Fatalf("status=%d err=%v, want 503 without revoking the connection", status, err)
	}
}

// A suspended account's frames are refused, but its connection stays open:
// only deletion closes daemon connections, as suspension can be undone.
func TestCheckDaemonConnectionAccountSuspendedKeepsConnection(t *testing.T) {
	prev := auth.ActiveAccountStates()
	auth.SetAccountStates(auth.NewAccountStates(nil, func(context.Context, string) (auth.AccountState, error) {
		return auth.AccountSuspended, nil
	}))
	t.Cleanup(func() { auth.SetAccountStates(prev) })

	err := checkDaemonConnectionAccount(context.Background(), daemonws.ClientIdentity{UserID: uuid.NewString()})
	if !errors.Is(err, auth.ErrAccountSuspended) || errors.Is(err, daemonws.ErrConnectionRevoked) {
		t.Fatalf("suspended user connection: %v, want ErrAccountSuspended without revoking", err)
	}
}
