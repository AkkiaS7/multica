package service

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

// A daemon that predates the witness reports Claude Code's connection errors
// under a catchall. FailTask must relabel them before retry eligibility is
// decided, so the run gets provider_network's budget instead of ending. A reset
// or connection error printed by a local tool in any backend's stderr tail keeps
// its reason and is not retried.
func TestFailTaskClaudeConnectionDroppedRetry(t *testing.T) {
	pool := newResolveOriginatorPool(t)
	ctx := context.Background()
	q := db.New(pool)
	_, _, agentID, issueID := seedAttributionFixture(t, pool)
	svc := &TaskService{Queries: q, TxStarter: pool, Bus: events.New()}

	var runtimeID string
	if err := pool.QueryRow(ctx, `SELECT runtime_id::text FROM agent WHERE id = $1`, agentID).Scan(&runtimeID); err != nil {
		t.Fatalf("read agent runtime: %v", err)
	}

	for _, tc := range []struct {
		name       string
		raw        string
		reported   taskfailure.Reason
		wantReason taskfailure.Reason
		wantRetry  bool
	}{
		{
			name:       "gateway drop from legacy daemon",
			raw:        "API Error: Connection dropped (ECONNRESET). Check the gateway set in ANTHROPIC_BASE_URL, then try again.",
			reported:   taskfailure.ReasonAgentUnknown,
			wantReason: taskfailure.ReasonAgentProviderNetwork,
			wantRetry:  true,
		},
		{
			name:       "direct connection drop from legacy daemon",
			raw:        "claude exited with error: exit status 1\nAPI Error: Connection dropped (ECONNRESET). A VPN, firewall, or security software can cause this. Check those or switch networks, then try again.",
			reported:   taskfailure.ReasonAgentProcessFailure,
			wantReason: taskfailure.ReasonAgentProviderNetwork,
			wantRetry:  true,
		},
		{
			name:       "local mcp connection dropped in stderr",
			raw:        "claude exited with error: exit status 1; claude stderr: [MCP] API Error: Connection dropped while fetching tool schema",
			reported:   taskfailure.ReasonAgentProcessFailure,
			wantReason: taskfailure.ReasonAgentProcessFailure,
			wantRetry:  false,
		},
		{
			name:       "zcode stderr no route",
			raw:        "zcode process exited before the turn completed; zcode stderr: [MCP] API Error: No internet route to the tool server",
			reported:   taskfailure.ReasonAgentProcessFailure,
			wantReason: taskfailure.ReasonAgentProcessFailure,
			wantRetry:  false,
		},
		{
			name:       "local mcp reset in stderr",
			raw:        "claude exited with error: exit status 1; claude stderr: [MCP] read ECONNRESET",
			reported:   taskfailure.ReasonAgentProcessFailure,
			wantReason: taskfailure.ReasonAgentProcessFailure,
			wantRetry:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var parentID pgtype.UUID
			if err := pool.QueryRow(ctx, `
				INSERT INTO agent_task_queue (agent_id, runtime_id, issue_id, status, priority, attempt, max_attempts, session_id, work_dir)
				VALUES ($1, $2, $3, 'running', 0, 1, 2, 'src-session', '/tmp/src-workdir')
				RETURNING id
			`, agentID, runtimeID, issueID).Scan(&parentID); err != nil {
				t.Fatalf("insert parent task: %v", err)
			}
			t.Cleanup(func() {
				pool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE parent_task_id = $1 OR id = $1`, parentID)
			})

			if _, err := svc.FailTask(ctx, parentID, tc.raw, "src-session", "/tmp/src-workdir", "", tc.reported.String(), false, "", ""); err != nil {
				t.Fatalf("FailTask: %v", err)
			}

			var parentReason string
			if err := pool.QueryRow(ctx, `SELECT coalesce(failure_reason, '') FROM agent_task_queue WHERE id = $1`, parentID).Scan(&parentReason); err != nil {
				t.Fatalf("read parent: %v", err)
			}
			if parentReason != tc.wantReason.String() {
				t.Errorf("parent failure_reason = %q, want %q", parentReason, tc.wantReason)
			}

			var (
				n                      int
				childAttempt, childMax int32
				childSession           string
			)
			if err := pool.QueryRow(ctx, `
				SELECT count(*), coalesce(max(attempt), 0), coalesce(max(max_attempts), 0), coalesce(max(session_id), '')
				FROM agent_task_queue WHERE parent_task_id = $1
			`, parentID).Scan(&n, &childAttempt, &childMax, &childSession); err != nil {
				t.Fatalf("read child: %v", err)
			}
			if !tc.wantRetry {
				if n != 0 {
					t.Fatalf("expected no retry child, got %d", n)
				}
				return
			}
			if n != 1 {
				t.Fatalf("expected exactly one retry child, got %d", n)
			}
			if childAttempt != 2 || childMax != providerNetworkMaxAttempts {
				t.Errorf("child attempt/max = %d/%d, want 2/%d", childAttempt, childMax, providerNetworkMaxAttempts)
			}
			if childSession != "src-session" {
				t.Errorf("child session_id = %q, want the parent's session resumed", childSession)
			}
		})
	}
}
