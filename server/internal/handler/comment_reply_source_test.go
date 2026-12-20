package handler

// Routing of member replies in agent-started threads.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// replySourceTaskAgents lists the agents that have any task on the issue,
// read from the raw queue so no history filter can hide an extra wake.
func replySourceTaskAgents(t *testing.T, issueID string) []string {
	t.Helper()
	rows, err := testPool.Query(context.Background(),
		`SELECT agent_id::text FROM agent_task_queue WHERE issue_id = $1`, issueID)
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	defer rows.Close()
	var agents []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan task: %v", err)
		}
		agents = append(agents, id)
	}
	sort.Strings(agents)
	return agents
}

func requireReplySourceTaskAgents(t *testing.T, issueID string, want ...string) {
	t.Helper()
	got := replySourceTaskAgents(t, issueID)
	sort.Strings(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("task agents = %v, want %v", got, want)
	}
}

type replySourceIssue struct {
	issueID  string
	rootID   string
	rootBy   string // agent that wrote the thread root
	leaderID string // squad leader, when the issue is squad-assigned
	agentID  string // agent assignee, when the issue is agent-assigned
}

// newAgentThreadIssue builds an issue whose only thread was started by an
// agent that is not the issue's owner, like a patrol or another squad's notice.
func newAgentThreadIssue(t *testing.T, assignee string) replySourceIssue {
	t.Helper()
	fx := replySourceIssue{rootBy: createHandlerTestAgent(t, "Notice Author", nil)}
	var cols testutil.Cols
	switch assignee {
	case "squad":
		fx.leaderID = createHandlerTestAgent(t, "Owner Leader", nil)
		squadID := dbfx.Squad(t, "Owner Squad", fx.leaderID)
		cols = testutil.Cols{"assignee_type": "squad", "assignee_id": squadID}
	case "agent":
		fx.agentID = createHandlerTestAgent(t, "Owner Agent", nil)
		cols = testutil.Cols{"assignee_type": "agent", "assignee_id": fx.agentID}
	}
	if cols == nil {
		fx.issueID = dbfx.Issue(t, "agent thread")
	} else {
		fx.issueID = dbfx.Issue(t, "agent thread", cols)
	}
	fx.rootID = dbfx.Comment(t, fx.issueID, "Patrol hit: please take a look",
		testutil.Cols{"author_type": "agent", "author_id": fx.rootBy})
	return fx
}

// Acceptance 1: a plain reply from the thread input box of an agent-started
// thread wakes only the issue owner (the squad leader for a squad), never the
// root author; with no owner it keeps waking the root author.
func TestAgentThreadInputReplyWakesIssueAssignee(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	for _, tc := range []struct {
		assignee string
		want     func(replySourceIssue) string
		source   string
	}{
		{assignee: "squad", want: func(f replySourceIssue) string { return f.leaderID }, source: string(commentTriggerSourceIssueAssignee)},
		{assignee: "agent", want: func(f replySourceIssue) string { return f.agentID }, source: string(commentTriggerSourceIssueAssignee)},
		{assignee: "", want: func(f replySourceIssue) string { return f.rootBy }, source: string(commentTriggerSourceThreadParent)},
	} {
		t.Run("assignee="+tc.assignee, func(t *testing.T) {
			fx := newAgentThreadIssue(t, tc.assignee)
			want := tc.want(fx)
			body := map[string]any{"content": "approved, ship it", "parent_id": fx.rootID, "reply_source": "thread_input"}

			preview := previewCommentTriggersForTest(t, fx.issueID, body)
			requirePreviewAgents(t, preview, want)
			if preview.Agents[0].Source != tc.source {
				t.Fatalf("preview source = %q, want %q", preview.Agents[0].Source, tc.source)
			}

			replyID := postCommentForTriggerPreviewTest(t, fx.issueID, body)
			requireReplySourceTaskAgents(t, fx.issueID, want)

			var stored *string
			if err := testPool.QueryRow(context.Background(),
				`SELECT reply_source FROM comment WHERE id = $1`, replyID).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored == nil || *stored != "thread_input" {
				t.Fatalf("stored reply_source = %v, want thread_input", stored)
			}
		})
	}
}

// Acceptance 2: the Reply action and quoted-selection replies aim at one
// comment and send no reply_source, so they keep waking that comment's agent —
// the root author or a nested reply's author alike.
func TestAimedReplyToAgentCommentWakesThatAgent(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	t.Run("root", func(t *testing.T) {
		fx := newAgentThreadIssue(t, "squad")
		body := map[string]any{"content": "why did this fire?", "parent_id": fx.rootID}
		requirePreviewAgents(t, previewCommentTriggersForTest(t, fx.issueID, body), fx.rootBy)
		postCommentForTriggerPreviewTest(t, fx.issueID, body)
		requireReplySourceTaskAgents(t, fx.issueID, fx.rootBy)
	})
	t.Run("nested agent reply", func(t *testing.T) {
		fx := newAgentThreadIssue(t, "squad")
		otherAgent := createHandlerTestAgent(t, "Nested Agent", nil)
		nestedID := dbfx.Comment(t, fx.issueID, "I looked into it",
			testutil.Cols{"author_type": "agent", "author_id": otherAgent, "parent_id": fx.rootID})
		body := map[string]any{"content": "what did you find?", "parent_id": nestedID}
		requirePreviewAgents(t, previewCommentTriggersForTest(t, fx.issueID, body), otherAgent)
		postCommentForTriggerPreviewTest(t, fx.issueID, body)
		requireReplySourceTaskAgents(t, fx.issueID, otherAgent)
	})
}

// Acceptance 3: a member-started thread keeps its routing whether or not the
// reply comes from the thread input box.
func TestMemberThreadRoutingUnchangedByThreadInput(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	for _, source := range []string{"", "thread_input"} {
		t.Run("reply_source="+source, func(t *testing.T) {
			mentioned := createHandlerTestAgent(t, "Root Mentioned", nil)
			leader := createHandlerTestAgent(t, "Member Thread Leader", nil)
			squadID := dbfx.Squad(t, "Member Thread Squad", leader)
			issueID := dbfx.Issue(t, "member thread", testutil.Cols{"assignee_type": "squad", "assignee_id": squadID})
			rootID := dbfx.Comment(t, issueID, fmt.Sprintf("[@Helper](mention://agent/%s) please check", mentioned))
			body := map[string]any{"content": "any update?", "parent_id": rootID}
			if source != "" {
				body["reply_source"] = source
			}
			requirePreviewAgents(t, previewCommentTriggersForTest(t, issueID, body), mentioned)
			postCommentForTriggerPreviewTest(t, issueID, body)
			requireReplySourceTaskAgents(t, issueID, mentioned)
		})
	}
}

// Acceptance 4: replying to a member comment inside an agent-started thread
// used to wake nobody; it now wakes the issue owner.
func TestReplyToMemberCommentInAgentThreadWakesAssignee(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	t.Run("squad assignee", func(t *testing.T) {
		fx := newAgentThreadIssue(t, "squad")
		memberID := dbfx.Comment(t, fx.issueID, "this needs a decision", testutil.Cols{"parent_id": fx.rootID})
		body := map[string]any{"content": "decision: go ahead", "parent_id": memberID}
		requirePreviewAgents(t, previewCommentTriggersForTest(t, fx.issueID, body), fx.leaderID)
		postCommentForTriggerPreviewTest(t, fx.issueID, body)
		requireReplySourceTaskAgents(t, fx.issueID, fx.leaderID)
	})
	t.Run("no assignee", func(t *testing.T) {
		fx := newAgentThreadIssue(t, "")
		memberID := dbfx.Comment(t, fx.issueID, "this needs a decision", testutil.Cols{"parent_id": fx.rootID})
		body := map[string]any{"content": "decision: go ahead", "parent_id": memberID}
		requirePreviewAgents(t, previewCommentTriggersForTest(t, fx.issueID, body))
		postCommentForTriggerPreviewTest(t, fx.issueID, body)
		requireReplySourceTaskAgents(t, fx.issueID)
	})
}

// Only an issue with no assignee falls back to the root author. An assignee
// that cannot run — a member, or an archived agent — wakes nobody, never the
// unrelated agent that started the thread.
func TestAgentThreadInputReplyWithUnrunnableAssigneeWakesNobody(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	for _, tc := range []struct {
		name string
		cols func(t *testing.T) testutil.Cols
	}{
		{name: "member assignee", cols: func(t *testing.T) testutil.Cols {
			return testutil.Cols{"assignee_type": "member", "assignee_id": testUserID}
		}},
		{name: "archived agent assignee", cols: func(t *testing.T) testutil.Cols {
			agentID := createHandlerTestAgent(t, "Archived Owner", nil)
			if _, err := testPool.Exec(context.Background(), `UPDATE agent SET archived_at = now() WHERE id = $1`, agentID); err != nil {
				t.Fatal(err)
			}
			return testutil.Cols{"assignee_type": "agent", "assignee_id": agentID}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rootBy := createHandlerTestAgent(t, "Notice Author", nil)
			issueID := dbfx.Issue(t, "agent thread", tc.cols(t))
			rootID := dbfx.Comment(t, issueID, "Patrol hit", testutil.Cols{"author_type": "agent", "author_id": rootBy})
			body := map[string]any{"content": "approved", "parent_id": rootID, "reply_source": "thread_input"}
			requirePreviewAgents(t, previewCommentTriggersForTest(t, issueID, body))
			postCommentForTriggerPreviewTest(t, issueID, body)
			requireReplySourceTaskAgents(t, issueID)
		})
	}
}

// A deleted agent root keeps only the thread's shape: a reply to a member
// comment under it starts nothing either.
func TestReplyToMemberCommentUnderDeletedAgentRootWakesNobody(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	fx := newAgentThreadIssue(t, "squad")
	memberID := dbfx.Comment(t, fx.issueID, "this needs a decision", testutil.Cols{"parent_id": fx.rootID})
	if _, err := testHandler.deleteComment(context.Background(), parseUUID(fx.rootID), parseUUID(testWorkspaceID)); err != nil {
		t.Fatalf("deleteComment: %v", err)
	}
	for _, source := range []string{"", "thread_input"} {
		body := map[string]any{"content": "decision: go ahead", "parent_id": memberID}
		if source != "" {
			body["reply_source"] = source
		}
		requirePreviewAgents(t, previewCommentTriggersForTest(t, fx.issueID, body))
		postCommentForTriggerPreviewTest(t, fx.issueID, body)
		requireReplySourceTaskAgents(t, fx.issueID)
	}
}

// Replays recompute routing from the stored row: an edit of a thread-input
// reply still reaches the owner, not the root author.
func TestEditedThreadInputReplyKeepsAssigneeRouting(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	fx := newAgentThreadIssue(t, "squad")
	replyID := postCommentForTriggerPreviewTest(t, fx.issueID, map[string]any{
		"content": "first take", "parent_id": fx.rootID, "reply_source": "thread_input",
	})
	requirePreviewAgents(t, previewCommentTriggersForTest(t, fx.issueID, map[string]any{
		"content": "second take", "editing_comment_id": replyID,
	}), fx.leaderID)
	if _, err := testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE issue_id = $1`, fx.issueID); err != nil {
		t.Fatal(err)
	}
	updateCommentForTriggerPreviewTest(t, replyID, map[string]any{"content": "second take"})
	requireReplySourceTaskAgents(t, fx.issueID, fx.leaderID)
}

func TestCreateCommentRejectsInvalidReplySource(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	fx := newAgentThreadIssue(t, "")
	for name, body := range map[string]map[string]any{
		"unknown value":   {"content": "x", "parent_id": fx.rootID, "reply_source": "button"},
		"top-level reply": {"content": "x", "reply_source": "thread_input"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, path := range []string{"/comments", "/comments/trigger-preview"} {
				w := httptest.NewRecorder()
				r := withURLParam(newRequest(http.MethodPost, "/api/issues/"+fx.issueID+path, body), "id", fx.issueID)
				if path == "/comments" {
					testHandler.CreateComment(w, r)
				} else {
					testHandler.PreviewCommentTriggers(w, r)
				}
				if w.Code != http.StatusBadRequest {
					t.Fatalf("%s: status = %d, want 400: %s", path, w.Code, w.Body.String())
				}
			}
		})
	}
	requireReplySourceTaskAgents(t, fx.issueID)
}

func postCommentResponseForReplySourceTest(t *testing.T, issueID string, body map[string]any) CommentResponse {
	t.Helper()
	w := httptest.NewRecorder()
	r := withURLParam(newRequest(http.MethodPost, "/api/issues/"+issueID+"/comments", body), "id", issueID)
	testHandler.CreateComment(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("CreateComment: expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var resp CommentResponse
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func requireOnlyAgentOutcome(t *testing.T, resp CommentResponse, agentID string, want DispatchStatus) {
	t.Helper()
	for _, o := range resp.TriggerOutcomes {
		if o.TargetType == "agent" && o.TargetID == agentID {
			if o.Status != want {
				t.Fatalf("outcome for %s = %s/%s, want %s", agentID, o.Status, o.ReasonCode, want)
			}
			return
		}
	}
	t.Fatalf("no outcome for %s in %+v", agentID, resp.TriggerOutcomes)
}

// A resend names the one agent that missed the reply (only_agent_ids). The
// limit is stored with the comment: creation, edits and completion replay all
// route through it, so an assignee changed after the client's preview is never
// started, and the response says whether the named agent was.
func TestResendOnlyStartsTheNamedAgent(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	ctx := context.Background()
	fx := newAgentThreadIssue(t, "agent")
	body := map[string]any{"content": "please pick this up", "parent_id": fx.rootID, "reply_source": "thread_input"}
	requirePreviewAgents(t, previewCommentTriggersForTest(t, fx.issueID, body), fx.agentID)

	newOwner := createHandlerTestAgent(t, "New Owner", nil)
	if _, err := testPool.Exec(ctx, `UPDATE issue SET assignee_id = $2 WHERE id = $1`, fx.issueID, newOwner); err != nil {
		t.Fatal(err)
	}
	body["only_agent_ids"] = []string{fx.agentID}
	requirePreviewAgents(t, previewCommentTriggersForTest(t, fx.issueID, body))

	// Creation: the new owner is not started and the named agent is reported blocked.
	resp := postCommentResponseForReplySourceTest(t, fx.issueID, body)
	requireOnlyAgentOutcome(t, resp, fx.agentID, DispatchBlocked)
	requireReplySourceTaskAgents(t, fx.issueID)

	// Edit: re-routing the stored comment keeps the limit.
	updateCommentForTriggerPreviewTest(t, resp.ID, map[string]any{"content": "please pick this up now"})
	requireReplySourceTaskAgents(t, fx.issueID)

	// Completion replay: a finished run of the new owner in this thread
	// re-reads the comment and still does not start the new owner.
	runtimeID := handlerTestRuntimeID(t)
	ownerRun := dbfx.Task(t, newOwner, testutil.Cols{
		"runtime_id": runtimeID, "issue_id": fx.issueID, "comment_thread_id": fx.rootID, "trigger_comment_id": fx.rootID,
		"status": "completed", "created_at": testutil.Raw("now() - interval '1 minute'"),
		"started_at": testutil.Raw("now() - interval '1 minute'"), "completed_at": testutil.Raw("now()"),
	})
	completed, err := testHandler.Queries.GetAgentTask(ctx, parseUUID(ownerRun))
	if err != nil {
		t.Fatal(err)
	}
	testHandler.reconcileCommentsOnCompletion(ctx, &completed)
	if n := countQueuedCommentTriggerTasks(t, fx.issueID, newOwner); n != 0 {
		t.Fatalf("completion replay started the new owner %d times", n)
	}

	// Unchanged routing still reaches the named agent, and says so.
	if _, err := testPool.Exec(ctx, `UPDATE issue SET assignee_id = $2 WHERE id = $1`, fx.issueID, fx.agentID); err != nil {
		t.Fatal(err)
	}
	resp = postCommentResponseForReplySourceTest(t, fx.issueID, body)
	requireOnlyAgentOutcome(t, resp, fx.agentID, DispatchQueued)
	if n := countQueuedCommentTriggerTasks(t, fx.issueID, fx.agentID); n != 1 {
		t.Fatalf("named agent queued %d times, want 1", n)
	}
}

// Only member comments may carry only_agent_ids: the agent-only fallback
// routes never apply the limit.
func TestOnlyAgentIDsRejectedForAgentAuthors(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	fx := newAgentThreadIssue(t, "agent")
	taskID := dbfx.Task(t, fx.rootBy, testutil.Cols{
		"runtime_id": handlerTestRuntimeID(t), "issue_id": fx.issueID, "trigger_comment_id": fx.rootID,
		"status": "running", "started_at": testutil.Raw("now()"),
	})
	w := httptest.NewRecorder()
	r := withURLParam(agentRequest(http.MethodPost, "/api/issues/"+fx.issueID+"/comments", map[string]any{
		"content": "done", "parent_id": fx.rootID, "only_agent_ids": []string{fx.agentID},
	}, fx.rootBy, taskID), "id", fx.issueID)
	testHandler.CreateComment(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
	}
}
