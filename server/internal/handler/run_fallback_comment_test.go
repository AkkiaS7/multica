package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// The report posted for a squad worker's run that
// ended without a comment reaches the squad leader exactly as the worker's own
// comment would have.

// claimLeaderInput claims a queued run through the daemon claim builder and
// returns the comment and joined wakeup text its prompt gets.
func claimLeaderInput(t *testing.T, taskID string) (triggerContent, joined string) {
	t.Helper()
	dbfx.Exec(t, `UPDATE agent_task_queue SET status = 'dispatched', dispatched_at = clock_timestamp() WHERE id = $1`, taskID)
	task, err := testHandler.Queries.GetAgentTask(t.Context(), parseUUID(taskID))
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := testHandler.Queries.GetAgentRuntime(t.Context(), task.RuntimeID)
	if err != nil {
		t.Fatal(err)
	}
	req := newOwnerDaemonRequest("POST", "/claim", nil)
	req.Header.Set("X-Client-Capabilities", protocol.DaemonCapabilityJoinedWakeupsV1)
	resp, _, _, _, _, failure := testHandler.buildClaimedTaskResponse(req, &task, runtime, uuidToString(task.RuntimeID), testWorkspaceID)
	if failure != nil {
		t.Fatalf("claim: %+v", failure)
	}
	if !resp.IsLeaderTask {
		t.Fatalf("claimed run %s is not a leader run", taskID)
	}
	return resp.TriggerCommentContent, resp.WakeupJoined
}

func TestCompleteTask_RunFallbackReportReachesSquadLeader(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		wakeupWorker bool
		leaderRule   bool
		cliComment   bool
	}{
		{name: "comment delegation"},
		{name: "wakeup delegation", wakeupWorker: true},
		{name: "leader rule joins the leader run", leaderRule: true},
		{name: "run posted its own comment", cliComment: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fx := newSquadCommentTriggerFixture(t)
			issueID := uuidToString(fx.Issue.ID)
			t.Cleanup(func() { cleanupChildDoneIssue(issueID) })
			bystander := createHandlerTestAgent(t, "Quoted Bystander", nil)

			var workerRun string
			if scenario.wakeupWorker {
				rule := createRule(t, issueID, fx.OtherID, pgtype.UUID{}, service.WakeupInput{
					Instruction: "Prepare a report", Kind: "event", EventTypes: []string{"comment.created"},
					FilterActorType: "member", FilterActorID: testUserID,
				})
				commentOn(t, issueID, "/note Inputs for the worker", "", "")
				runWakeupTick(t)
				dbfx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE context->>'wakeup_id' = $1`, rule).Scan(&workerRun)
			} else {
				commentOn(t, issueID, fmt.Sprintf("Prepare a report [@Worker](mention://agent/%s)", fx.OtherID), "", "")
				dbfx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, issueID, fx.OtherID).Scan(&workerRun)
			}
			if workerRun == "" {
				t.Fatal("worker run was not queued")
			}
			claimRun(t, workerRun, true)
			dbfx.Exec(t, `UPDATE agent_task_queue SET delivered_comment_ids = CASE WHEN trigger_comment_id IS NULL THEN '{}'::uuid[] ELSE ARRAY[trigger_comment_id] END WHERE id=$1`, workerRun)
			startRun(t, workerRun)

			var leaderRule string
			if scenario.leaderRule {
				leaderRule = createRule(t, issueID, fx.LeaderID, pgtype.UUID{}, service.WakeupInput{
					Instruction: "Review the worker report", Kind: "event", EventTypes: []string{"comment.created"},
					FilterActorType: "agent", FilterActorID: fx.OtherID,
				})
			}
			if scenario.cliComment {
				var parentID string
				dbfx.QueryRow(t, `SELECT trigger_comment_id FROM agent_task_queue WHERE id=$1`, workerRun).Scan(&parentID)
				w := httptest.NewRecorder()
				r := withURLParam(newRequest("POST", "/api/issues/"+issueID+"/comments", map[string]any{
					"content": "Report posted from the CLI", "parent_id": parentID,
				}), "id", issueID)
				testHandler.CreateComment(w, actAsRun(r, fx.OtherID, workerRun))
				if w.Code != http.StatusCreated {
					t.Fatalf("CLI comment: %d %s", w.Code, w.Body.String())
				}
			}

			report := fmt.Sprintf("Report ready; next step for [@Bystander](mention://agent/%s)", bystander)
			// A repeated completion callback must not route the report twice.
			for range 2 {
				if resp := completeTaskViaHandler(t, workerRun, report); resp.Code != http.StatusOK {
					t.Fatalf("complete: %d %s", resp.Code, resp.Body.String())
				}
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM comment WHERE source_task_id=$1`, workerRun); n != 1 {
				t.Fatalf("comments by the worker run = %d, want 1", n)
			}
			if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, issueID, bystander); n != 0 {
				t.Fatalf("quoted mention started %d runs, want 0", n)
			}
			var leaderRun, trigger string
			dbfx.QueryRow(t, `SELECT id, trigger_comment_id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND is_leader_task AND squad_id=$3`,
				issueID, fx.LeaderID, fx.SquadID).Scan(&leaderRun, &trigger)
			if leaderRun == "" {
				t.Fatal("the leader was not woken")
			}
			var reportID string
			wantRunFallback := !scenario.cliComment
			dbfx.QueryRow(t, `SELECT id FROM comment WHERE source_task_id=$1 AND is_run_fallback=$2`, workerRun, wantRunFallback).Scan(&reportID)
			if reportID == "" || trigger != reportID {
				t.Fatalf("leader trigger = %q, want the worker's comment %q (run fallback=%t)", trigger, reportID, wantRunFallback)
			}

			content, joined := claimLeaderInput(t, leaderRun)
			wantBody := report
			if scenario.cliComment {
				wantBody = "Report posted from the CLI"
			}
			if !strings.Contains(content, wantBody) {
				t.Fatalf("leader input %q is missing the report", content)
			}
			if scenario.leaderRule && !strings.Contains(joined, "Review the worker report") {
				t.Fatalf("leader input is missing the rule instruction: %q", joined)
			}
			startRun(t, leaderRun)
			runWakeupTick(t)

			if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, issueID, fx.LeaderID); n != 1 {
				t.Fatalf("leader runs = %d, want 1", n)
			}
			if leaderRule != "" {
				if n := dbfx.Count(t, `SELECT count(*) FROM issue_wakeup_receipt WHERE wakeup_id=$1 AND processed_at IS NOT NULL AND task_id=$2`,
					leaderRule, leaderRun); n != 1 {
					t.Fatalf("rule receipts handled by the leader run = %d, want 1", n)
				}
			}
		})
	}
}

// A leader agent that also works in its own squad wakes itself as leader with
// the report of its worker run, never with that of its leader run.
func TestCompleteTask_RunFallbackJudgesTheReportingRunsRole(t *testing.T) {
	for _, leaderRole := range []bool{true, false} {
		t.Run(fmt.Sprintf("leader_role=%t", leaderRole), func(t *testing.T) {
			fx := newSquadCommentTriggerFixture(t)
			issueID := uuidToString(fx.Issue.ID)
			t.Cleanup(func() { cleanupChildDoneIssue(issueID) })

			reportingRun := dbfx.Task(t, fx.LeaderID, testutil.Cols{
				"issue_id": issueID, "runtime_id": testRuntimeID, "status": "running",
				"squad_id": fx.SquadID, "is_leader_task": leaderRole,
				"originator_user_id": testUserID, "accountable_user_id": testUserID,
			})
			// A later run in the other role does not change who wrote the report.
			dbfx.Task(t, fx.LeaderID, testutil.Cols{
				"issue_id": issueID, "runtime_id": testRuntimeID, "status": "completed",
				"squad_id": fx.SquadID, "is_leader_task": !leaderRole,
			})

			if resp := completeTaskViaHandler(t, reportingRun, "Completed the requested investigation."); resp.Code != http.StatusOK {
				t.Fatalf("complete: %d %s", resp.Code, resp.Body.String())
			}
			want := 1
			if leaderRole {
				want = 0
			}
			if n := pendingTaskCountForAgentIssue(t, issueID, fx.LeaderID); n != want {
				t.Fatalf("pending leader runs = %d, want %d", n, want)
			}
		})
	}
}

// In direct handoff mode a member's report without a mention hands
// the issue back to the leader, once; a mention quoted in it hands off nothing.
func TestCompleteTask_RunFallbackDirectHandoffReturnsToLeader(t *testing.T) {
	for _, report := range []string{
		"Finished the analysis; results are in the thread.",
		"Finished; quoted " + "%s" + " for context.",
	} {
		t.Run(fmt.Sprintf("quotes_member=%t", strings.Contains(report, "%s")), func(t *testing.T) {
			f := newSquadHandoffFixture(t, service.SquadHandoffModeDirect)
			t.Cleanup(func() { cleanupChildDoneIssue(f.issueID) })
			if strings.Contains(report, "%s") {
				report = fmt.Sprintf(report, handoffMention("agent", "Reviewer", f.memberB))
			}

			for range 2 {
				if resp := completeTaskViaHandler(t, f.memberATask, report); resp.Code != http.StatusOK {
					t.Fatalf("complete: %d %s", resp.Code, resp.Body.String())
				}
			}
			if n := f.queuedTasks(t, f.leaderID); n != 1 {
				t.Fatalf("queued leader runs = %d, want 1", n)
			}
			if n := f.queuedTasks(t, f.memberB); n != 0 {
				t.Fatalf("queued runs of the quoted member = %d, want 0", n)
			}
			handoffs := f.handoffs(t)
			if len(handoffs) != 1 || handoffs[0]["kind"] != squadHandoffKindLeader || handoffs[0]["actor_id"] != f.memberA || handoffs[0]["to_id"] != f.leaderID {
				t.Fatalf("handoffs = %v, want one member-to-leader hand-back", handoffs)
			}
		})
	}
}

// A mention quoted in a report is not replayed when the quoted agent's run,
// which never saw the report, completes.
func TestCompleteTask_RunFallbackQuotedMentionIsNotReplayed(t *testing.T) {
	fx := newSquadCommentTriggerFixture(t)
	issueID := uuidToString(fx.Issue.ID)
	t.Cleanup(func() { cleanupChildDoneIssue(issueID) })
	bystander := createHandlerTestAgent(t, "Quoted Bystander", nil)
	bystanderRun := dbfx.Task(t, bystander, testutil.Cols{
		"issue_id": issueID, "runtime_id": testRuntimeID, "status": "running",
		"originator_user_id": testUserID, "accountable_user_id": testUserID,
	})
	workerRun := dbfx.Task(t, fx.OtherID, testutil.Cols{
		"issue_id": issueID, "runtime_id": testRuntimeID, "status": "running",
		"originator_user_id": testUserID, "accountable_user_id": testUserID,
	})

	report := fmt.Sprintf("Done; next step for [@Bystander](mention://agent/%s)", bystander)
	if resp := completeTaskViaHandler(t, workerRun, report); resp.Code != http.StatusOK {
		t.Fatalf("complete worker: %d %s", resp.Code, resp.Body.String())
	}
	if resp := completeTaskViaHandler(t, bystanderRun, "Finished my own work."); resp.Code != http.StatusOK {
		t.Fatalf("complete bystander: %d %s", resp.Code, resp.Body.String())
	}
	if n := pendingTaskCountForAgentIssue(t, issueID, bystander); n != 0 {
		t.Fatalf("pending runs of the quoted agent = %d, want 0", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2`, issueID, bystander); n != 1 {
		t.Fatalf("runs of the quoted agent = %d, want only its own", n)
	}
}

// A leader agent that also works in its own direct squad reports from its
// worker run while its leader run on the same thread is already claimed: the
// report is held for that leader run, delivered by exactly one follow-up when
// the leader run ends without it, and recorded as a hand-back to the leader.
func TestCompleteTask_RunFallbackLeaderWorkerReportWaitsForClaimedLeader(t *testing.T) {
	fx := newSquadCommentTriggerFixture(t)
	issueID := uuidToString(fx.Issue.ID)
	t.Cleanup(func() { cleanupChildDoneIssue(issueID) })
	dbfx.Exec(t, `UPDATE squad SET handoff_mode = $2 WHERE id = $1`, fx.SquadID, service.SquadHandoffModeDirect)

	commentOn(t, issueID, "Please coordinate this issue", "", "")
	var leaderRun, thread string
	dbfx.QueryRow(t, `SELECT id, trigger_comment_id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND is_leader_task`,
		issueID, fx.LeaderID).Scan(&leaderRun, &thread)
	claimRun(t, leaderRun, true)
	dbfx.Exec(t, `UPDATE agent_task_queue SET delivered_comment_ids = ARRAY[trigger_comment_id] WHERE id=$1`, leaderRun)

	workerRun := dbfx.Task(t, fx.LeaderID, testutil.Cols{
		"issue_id": issueID, "runtime_id": testRuntimeID, "status": "running",
		"squad_id": fx.SquadID, "is_leader_task": false, "trigger_comment_id": thread,
		"originator_user_id": testUserID, "accountable_user_id": testUserID,
	})
	report := "Worker part finished; details in this report."
	if resp := completeTaskViaHandler(t, workerRun, report); resp.Code != http.StatusOK {
		t.Fatalf("complete worker: %d %s", resp.Code, resp.Body.String())
	}
	var reportID string
	dbfx.QueryRow(t, `SELECT id FROM comment WHERE source_task_id=$1 AND is_run_fallback`, workerRun).Scan(&reportID)
	if n := queuedTaskCountForAgentIssue(t, issueID, fx.LeaderID); n != 0 {
		t.Fatalf("queued leader runs while the leader run is active = %d, want 0", n)
	}
	var handoffs []string
	rows, err := testPool.Query(t.Context(), `SELECT details->>'kind', details->>'comment_id', details->>'to_id' FROM activity_log
		WHERE issue_id=$1 AND action=$2`, issueID, service.SquadHandoffAction)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var kind, comment, to string
		if err := rows.Scan(&kind, &comment, &to); err != nil {
			t.Fatal(err)
		}
		handoffs = append(handoffs, kind+":"+comment+":"+to)
	}
	rows.Close()
	if want := squadHandoffKindLeader + ":" + reportID + ":" + fx.LeaderID; len(handoffs) != 1 || handoffs[0] != want {
		t.Fatalf("handoffs = %v, want [%s]", handoffs, want)
	}

	// The leader run starts from its claim, which predates the report, and
	// ends without having received it.
	startRun(t, leaderRun)
	if resp := completeTaskViaHandler(t, leaderRun, ""); resp.Code != http.StatusOK {
		t.Fatalf("complete leader: %d %s", resp.Code, resp.Body.String())
	}
	var followUp string
	dbfx.QueryRow(t, `SELECT id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND is_leader_task AND status='queued' AND trigger_comment_id=$3`,
		issueID, fx.LeaderID, reportID).Scan(&followUp)
	if n := queuedTaskCountForAgentIssue(t, issueID, fx.LeaderID); n != 1 {
		t.Fatalf("queued leader follow-ups = %d, want 1", n)
	}
	if content, _ := claimLeaderInput(t, followUp); !strings.Contains(content, report) {
		t.Fatalf("follow-up input %q is missing the report", content)
	}
}

// A report with no agent route (here: a run on an issue assigned to the agent
// itself) starts nothing; the completion still succeeds and posts the report.
func TestCompleteTask_RunFallbackWithoutRouteStartsNothing(t *testing.T) {
	issueID := dbfx.Issue(t, "report without a route")
	t.Cleanup(func() { cleanupChildDoneIssue(issueID) })
	agentID := handlerTestAgentID(t)
	setIssueAssigneeDirect(t, issueID, "agent", agentID)
	run := dbfx.Task(t, agentID, testutil.Cols{
		"issue_id": issueID, "runtime_id": testRuntimeID, "status": "running",
		"originator_user_id": testUserID, "accountable_user_id": testUserID,
	})

	if resp := completeTaskViaHandler(t, run, "All done."); resp.Code != http.StatusOK {
		t.Fatalf("complete: %d %s", resp.Code, resp.Body.String())
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM comment WHERE source_task_id=$1 AND is_run_fallback`, run); n != 1 {
		t.Fatalf("run reports = %d, want 1", n)
	}
	if n := dbfx.Count(t, `SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND id <> $2`, issueID, run); n != 0 {
		t.Fatalf("runs started by the report = %d, want 0", n)
	}
}
