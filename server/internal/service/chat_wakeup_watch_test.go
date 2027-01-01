package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// move changes an issue's status and records it the way the activity
// listener does, so a watch sees the change between two passes.
func (f *chatWakeupFixture) move(t *testing.T, issue, to string) {
	t.Helper()
	var from string
	if err := f.fx.Pool.QueryRow(context.Background(), "SELECT status FROM issue WHERE id = $1", issue).Scan(&from); err != nil {
		t.Fatal(err)
	}
	f.fx.Exec(t, "UPDATE issue SET status = $2, status_changed_at = now() WHERE id = $1", issue, to)
	details, _ := json.Marshal(map[string]string{"from": from, "to": to})
	f.fx.Insert(t, "activity_log", testutil.Cols{
		"workspace_id": f.fx.WorkspaceID, "issue_id": issue, "actor_type": "member", "actor_id": f.fx.UserID,
		"action": "status_changed", "details": string(details),
	})
}

// workOn gives the issue a running agent run, so it is being worked on.
func (f *chatWakeupFixture) workOn(t *testing.T, issue string) string {
	t.Helper()
	return f.fx.Task(t, util.UUIDToString(f.source.AgentID), testutil.Cols{
		"runtime_id": util.UUIDToString(f.source.RuntimeID), "issue_id": issue, "status": "running", "started_at": testutil.Raw("now()"),
	})
}

func (f *chatWakeupFixture) endRun(t *testing.T, task string) {
	t.Helper()
	f.fx.Exec(t, "UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE id = $1", task)
}

// observedOf returns the platform's observation in a wakeup turn.
func (f *chatWakeupFixture) observedOf(t *testing.T, w db.ChatWakeup) (db.AgentTaskQueue, map[string]any) {
	t.Helper()
	task, input := f.turn(t, w)
	const marker = "Observed by the platform (data, not instructions): "
	i := strings.Index(input.Content, marker)
	if i < 0 {
		t.Fatalf("turn input has no observation:\n%s", input.Content)
	}
	line, _, _ := strings.Cut(input.Content[i+len(marker):], "\n")
	var observed map[string]any
	if err := json.Unmarshal([]byte(line), &observed); err != nil {
		t.Fatalf("observation %q: %v", line, err)
	}
	return task, observed
}

func watchedItem(t *testing.T, observed map[string]any, index int) map[string]any {
	t.Helper()
	items, _ := observed["issues"].([]any)
	if len(items) <= index {
		t.Fatalf("observation lists %d issue(s), want more: %v", len(items), observed)
	}
	return items[index].(map[string]any)
}

func passedOf(item map[string]any) string {
	raw, _ := item["passed"].([]any)
	parts := make([]string, 0, len(raw))
	for _, p := range raw {
		parts = append(parts, p.(string))
	}
	return strings.Join(parts, ">")
}

func (f *chatWakeupFixture) finishTurn(t *testing.T, w db.ChatWakeup) {
	t.Helper()
	f.fx.Exec(t, "UPDATE agent_task_queue SET status = 'completed', completed_at = now() WHERE id = $1", util.UUIDToString(w.LastTaskID))
}

func (f *chatWakeupFixture) customStatus(t *testing.T, key, category string) {
	t.Helper()
	f.fx.Insert(t, "issue_status", testutil.Cols{
		"workspace_id": f.fx.WorkspaceID, "key": key, "name": key, "category": category, "color": "#64748b", "position": 90,
	})
}

func watchCondition(fields map[string]any) json.RawMessage {
	raw, _ := json.Marshal(fields)
	return raw
}

// A settled watch wakes on a waiting status, on work that stopped while the
// issue stays in progress, and repeats until the issue ends.
func TestChatWakeupSettledRepeatsUntilTheIssueEnds(t *testing.T) {
	f := newChatWakeupFixture(t)
	f.customStatus(t, "awaiting_trigger", "started")
	issue := f.fx.Issue(t, "Ship the release", testutil.Cols{"status": "in_progress"})
	run := f.workOn(t, issue)
	w := f.create(t, ChatWakeupInput{Condition: watchCondition(map[string]any{
		"type": "issue", "issue_id": issue, "state": "settled", "repeat": true, "coalesce_seconds": 0,
	})})
	if desc := describeChatCondition(w.Condition); !strings.Contains(desc, "settles") || !strings.Contains(desc, "repeats") {
		t.Fatalf("description = %q", desc)
	}
	if got := f.process(t, w.ID); got.LastTaskID.Valid {
		t.Fatalf("woke while the issue was being worked on: %+v", got)
	}

	// 1: a custom waiting status is settled.
	f.move(t, issue, "awaiting_trigger")
	f.dueNow(t, w.ID)
	first := f.process(t, w.ID)
	if first.Status != "active" || !first.LastTaskID.Valid {
		t.Fatalf("waiting status did not wake a repeating watch: %+v", first)
	}
	task, observed := f.observedOf(t, first)
	item := watchedItem(t, observed, 0)
	if item["status"] != "awaiting_trigger" || passedOf(item) != "in_progress>awaiting_trigger" || observed["last_wake"] != false {
		t.Fatalf("first wake observed %v", observed)
	}
	if _, input := f.turn(t, first); !strings.Contains(input.Content, "This wakeup repeats") {
		t.Fatalf("turn input does not explain the repeat:\n%s", input.Content)
	}
	// A repeating watch can check in quietly.
	if _, err := f.svc.CheckIn(context.Background(), task, w.ID, "Nothing to add"); err != nil {
		t.Fatalf("check in on a repeating watch: %v", err)
	}
	f.finishTurn(t, first)

	// Back to work: nothing to report; the same fact does not wake twice.
	f.move(t, issue, "in_progress")
	f.dueNow(t, w.ID)
	if got := f.process(t, w.ID); got.LastTaskID != first.LastTaskID {
		t.Fatalf("woke while the issue was worked on again: %+v", got)
	}

	// 2: the run ends and nobody picks the issue up.
	f.endRun(t, run)
	f.dueNow(t, w.ID)
	second := f.process(t, w.ID)
	if second.Status != "active" || second.LastTaskID == first.LastTaskID {
		t.Fatalf("stopped work did not wake the watch: %+v", second)
	}
	_, observed = f.observedOf(t, second)
	item = watchedItem(t, observed, 0)
	if item["status"] != "in_progress" || item["nobody_working"] != true || item["stopped_reason"] != "run_ended" {
		t.Fatalf("second wake observed %v", observed)
	}
	f.dueNow(t, w.ID)
	if got := f.process(t, w.ID); got.LastTaskID != second.LastTaskID {
		t.Fatalf("the same stopped issue woke twice: %+v", got)
	}
	f.finishTurn(t, second)

	// 3: done ends the watch with its last wake.
	f.move(t, issue, "done")
	f.dueNow(t, w.ID)
	last := f.process(t, w.ID)
	if last.Status != "fired" || last.EndReason.String != ChatWakeupReasonCondition || last.LastTaskID == second.LastTaskID {
		t.Fatalf("done did not end the watch with a last wake: %+v", last)
	}
	_, observed = f.observedOf(t, last)
	if observed["last_wake"] != true || watchedItem(t, observed, 0)["status"] != "done" {
		t.Fatalf("last wake observed %v", observed)
	}
}

// A repeating watch waits for its previous turn before it wakes again, and
// reports everything that happened meanwhile in one wake.
func TestChatWakeupRepeatWaitsForTheRunningTurn(t *testing.T) {
	f := newChatWakeupFixture(t)
	issue := f.fx.Issue(t, "Review", testutil.Cols{"status": "in_progress"})
	f.workOn(t, issue)
	w := f.create(t, ChatWakeupInput{Condition: watchCondition(map[string]any{
		"type": "issue", "issue_id": issue, "state": "settled", "repeat": true, "coalesce_seconds": 0,
	})})
	f.move(t, issue, "blocked")
	f.dueNow(t, w.ID)
	first := f.process(t, w.ID)
	if !first.LastTaskID.Valid {
		t.Fatalf("blocked did not wake: %+v", first)
	}
	f.move(t, issue, "in_review")
	f.dueNow(t, w.ID)
	if got := f.process(t, w.ID); got.LastTaskID != first.LastTaskID {
		t.Fatalf("woke while the previous turn still ran: %+v", got)
	}
	f.finishTurn(t, first)
	f.dueNow(t, w.ID)
	second := f.process(t, w.ID)
	if second.LastTaskID == first.LastTaskID {
		t.Fatalf("held change did not wake after the turn ended: %+v", second)
	}
	_, observed := f.observedOf(t, second)
	if item := watchedItem(t, observed, 0); item["status"] != "in_review" || passedOf(item) != "blocked>in_review" {
		t.Fatalf("held wake observed %v", observed)
	}
}

// Changes inside the coalescing window wake once, with the final status and
// every status passed through.
func TestChatWakeupCoalescesChangesInTheWindow(t *testing.T) {
	f := newChatWakeupFixture(t)
	f.customStatus(t, "awaiting_trigger", "started")
	issue := f.fx.Issue(t, "Deploy", testutil.Cols{"status": "in_progress"})
	run := f.workOn(t, issue)
	w := f.create(t, ChatWakeupInput{Condition: watchCondition(map[string]any{
		"type": "issue", "issue_id": issue, "state": "settled",
	})})
	var stored ChatWakeupCondition
	if err := json.Unmarshal(w.Condition, &stored); err != nil || stored.CoalesceSeconds == nil || *stored.CoalesceSeconds != chatWakeupDefaultCoalesce {
		t.Fatalf("stored condition = %s, want the default window", w.Condition)
	}

	f.move(t, issue, "awaiting_trigger")
	f.dueNow(t, w.ID)
	pending := f.process(t, w.ID)
	if pending.LastTaskID.Valid || pending.NextEvalAt.Time.Sub(f.clock) < 59*time.Second {
		t.Fatalf("first change did not open the window: %+v", pending)
	}
	f.move(t, issue, "in_progress")
	f.move(t, issue, "in_review")
	f.endRun(t, run)
	f.at(f.clock.Add(30 * time.Second))
	f.dueNow(t, w.ID)
	if got := f.process(t, w.ID); got.LastTaskID.Valid {
		t.Fatalf("woke inside the window: %+v", got)
	}
	f.at(f.clock.Add(31 * time.Second))
	f.dueNow(t, w.ID)
	got := f.process(t, w.ID)
	if got.Status != "fired" || !got.LastTaskID.Valid {
		t.Fatalf("window end did not wake once: %+v", got)
	}
	_, observed := f.observedOf(t, got)
	item := watchedItem(t, observed, 0)
	if item["status"] != "in_review" || passedOf(item) != "in_progress>awaiting_trigger>in_progress>in_review" {
		t.Fatalf("coalesced wake observed %v", observed)
	}
	if observed["coalesce"] != float64(chatWakeupDefaultCoalesce) || observed["changes_since"] == nil {
		t.Fatalf("coalesced wake does not describe its window: %v", observed)
	}

	// Changes that undo themselves inside the window wake nobody.
	other := f.fx.Issue(t, "Flaky", testutil.Cols{"status": "in_progress"})
	f.workOn(t, other)
	w = f.create(t, ChatWakeupInput{Condition: watchCondition(map[string]any{
		"type": "issue", "issue_id": other, "state": "settled", "coalesce_seconds": 60,
	})})
	f.move(t, other, "blocked")
	f.dueNow(t, w.ID)
	f.process(t, w.ID)
	f.move(t, other, "in_progress")
	f.at(f.clock.Add(61 * time.Second))
	f.dueNow(t, w.ID)
	if got := f.process(t, w.ID); got.LastTaskID.Valid || got.Status != "active" {
		t.Fatalf("a change undone in the window woke the agent: %+v", got)
	}
}

// enters and leaves wake on the change itself, even one entered and left
// between two passes.
func TestChatWakeupEntersAndLeaves(t *testing.T) {
	f := newChatWakeupFixture(t)
	a := f.fx.Issue(t, "Plan", testutil.Cols{"status": "todo"})
	b := f.fx.Issue(t, "Build", testutil.Cols{"status": "in_review"})
	w := f.create(t, ChatWakeupInput{Condition: watchCondition(map[string]any{
		"type": "issues", "issue_ids": []string{a, b}, "enters": []string{"blocked"}, "leaves": []string{"in_review"}, "coalesce_seconds": 0,
	})})
	if desc := describeChatCondition(w.Condition); !strings.Contains(desc, "enters blocked") || !strings.Contains(desc, "leaves in_review") {
		t.Fatalf("description = %q", desc)
	}
	if got := f.process(t, w.ID); got.LastTaskID.Valid {
		t.Fatalf("woke before any change: %+v", got)
	}
	// In and out of blocked between two passes.
	f.move(t, a, "blocked")
	f.move(t, a, "todo")
	f.dueNow(t, w.ID)
	got := f.process(t, w.ID)
	if got.Status != "fired" {
		t.Fatalf("entering blocked did not wake: %+v", got)
	}
	_, observed := f.observedOf(t, got)
	item := watchedItem(t, observed, 0)
	if item["status"] != "todo" || passedOf(item) != "todo>blocked>todo" || !strings.Contains(observed["trigger"].(string), "enters") {
		t.Fatalf("enters wake observed %v", observed)
	}

	w = f.create(t, ChatWakeupInput{Condition: watchCondition(map[string]any{
		"type": "issue", "issue_id": b, "leaves": []string{"in_review"}, "coalesce_seconds": 0,
	})})
	f.move(t, b, "in_review")
	f.dueNow(t, w.ID)
	if got := f.process(t, w.ID); got.LastTaskID.Valid {
		t.Fatalf("staying in the status woke a leaves watch: %+v", got)
	}
	f.move(t, b, "in_progress")
	f.dueNow(t, w.ID)
	got = f.process(t, w.ID)
	if got.Status != "fired" {
		t.Fatalf("leaving in_review did not wake: %+v", got)
	}
	if _, observed := f.observedOf(t, got); observed["trigger"] != "leaves" || observed["status"] != "in_progress" {
		t.Fatalf("leaves wake observed %v", observed)
	}
}

// A repeating watch whose issues all end without anything to report ends
// quietly.
func TestChatWakeupRepeatEndsWhenTheIssuesEnd(t *testing.T) {
	f := newChatWakeupFixture(t)
	issue := f.fx.Issue(t, "Watch for blocks", testutil.Cols{"status": "in_progress"})
	w := f.create(t, ChatWakeupInput{Condition: watchCondition(map[string]any{
		"type": "issue", "issue_id": issue, "enters": []string{"blocked"}, "repeat": true, "coalesce_seconds": 0,
	})})
	f.move(t, issue, "cancelled")
	f.dueNow(t, w.ID)
	got := f.process(t, w.ID)
	if got.Status != "fired" || got.EndReason.String != chatWatchEndedReason || got.LastTaskID.Valid {
		t.Fatalf("ended issue did not end the watch quietly: %+v", got)
	}
}

func TestChatWakeupWatchValidation(t *testing.T) {
	f := newChatWakeupFixture(t)
	issue := f.fx.Issue(t, "Validate")
	for name, fields := range map[string]map[string]any{
		"enters with a state":    {"type": "issue", "issue_id": issue, "state": "done", "enters": []string{"blocked"}},
		"unknown enters status":  {"type": "issue", "issue_id": issue, "enters": []string{"nope"}},
		"window too long":        {"type": "issue", "issue_id": issue, "state": "settled", "coalesce_seconds": 3600},
		"repeat on a run":        {"type": "run", "task_id": util.UUIDToString(f.source.ID), "repeat": true},
		"empty transitions list": {"type": "issue", "issue_id": issue, "enters": []string{" "}},
	} {
		if _, err := f.svc.Create(context.Background(), f.source, ChatWakeupInput{Title: "t", Instruction: "i", Condition: watchCondition(fields)}); !errors.Is(err, ErrChatWakeupInput) {
			t.Errorf("%s: err = %v, want an input error", name, err)
		}
	}
	// A plain wait cannot check in.
	w := f.create(t, ChatWakeupInput{Condition: watchCondition(map[string]any{"type": "issue", "issue_id": issue, "state": "settled"})})
	f.fx.Exec(t, "UPDATE chat_wakeup SET last_task_id = $2 WHERE id = $1", w.ID, f.source.ID)
	if _, err := f.svc.CheckIn(context.Background(), f.source, w.ID, "quiet"); !errors.Is(err, ErrChatWakeupInput) {
		t.Fatalf("check in on a one-shot watch: err = %v", err)
	}
}

// A state wait over several issues keeps its "all of them" meaning when it
// repeats: it wakes each time they are all ready again.
func TestChatWakeupRepeatAllReady(t *testing.T) {
	f := newChatWakeupFixture(t)
	a := f.fx.Issue(t, "Part A", testutil.Cols{"status": "in_review"})
	b := f.fx.Issue(t, "Part B", testutil.Cols{"status": "in_progress"})
	w := f.create(t, ChatWakeupInput{Condition: watchCondition(map[string]any{
		"type": "issues", "issue_ids": []string{a, b}, "state": "ready", "repeat": true, "coalesce_seconds": 0,
	})})
	if got := f.process(t, w.ID); got.LastTaskID.Valid {
		t.Fatalf("woke before every issue was ready: %+v", got)
	}
	f.move(t, b, "in_review")
	f.dueNow(t, w.ID)
	first := f.process(t, w.ID)
	if first.Status != "active" || !first.LastTaskID.Valid {
		t.Fatalf("all ready did not wake: %+v", first)
	}
	if _, observed := f.observedOf(t, first); observed["trigger"] != "all_ready" {
		t.Fatalf("all ready observed %v", observed)
	}
	f.finishTurn(t, first)
	f.move(t, a, "in_progress")
	f.dueNow(t, w.ID)
	if got := f.process(t, w.ID); got.LastTaskID != first.LastTaskID {
		t.Fatalf("woke while not all ready: %+v", got)
	}
	f.move(t, a, "done")
	f.dueNow(t, w.ID)
	again := f.process(t, w.ID)
	if again.LastTaskID == first.LastTaskID || again.Status != "active" {
		t.Fatalf("ready again did not wake again: %+v", again)
	}
	// Waking it by hand reports now and keeps it watching.
	f.finishTurn(t, again)
	manual, err := f.svc.WakeNow(context.Background(), again.ChatSessionID, w.ID)
	if err != nil || manual.Status != "active" || manual.LastTaskID == again.LastTaskID {
		t.Fatalf("manual wake of a repeating watch: %+v err=%v", manual, err)
	}
	if _, input := f.turn(t, manual); !strings.Contains(input.Content, "This wakeup repeats") {
		t.Fatalf("manual wake input:\n%s", input.Content)
	}
}

// A wake that leaves a repeating watch active offers only check-ins as a
// quiet ending, in project and ordinary chats; its last wake keeps finish.
func TestChatWakeupRepeatTurnNeverOffersSilentFinish(t *testing.T) {
	f := newChatWakeupFixture(t)
	ctx := t.Context()
	project := f.fx.Project(t, "Project")
	f.fx.Exec(t, "update project set lead_agent_id=$1,chat_session_id=$2 where id=$3", f.source.AgentID, f.session, project)
	f.fx.Exec(t, "update chat_session set is_project_main=true,project_id=$2,last_read_at=now() where id=$1", f.session, project)
	issue := f.fx.Issue(t, "Watch me")
	f.fx.Exec(t, "update issue set project_id=$2 where id=$1", issue, project)
	w := f.create(t, ChatWakeupInput{Condition: watchCondition(map[string]any{
		"type": "issue", "issue_id": issue, "state": "settled", "repeat": true,
	})})
	// The requester answered a decision on the issue: a self-handled signal.
	f.fx.Exec(t, "insert into comment(issue_id,workspace_id,author_type,author_id,content) values ($1,$2,'member',$3,'Go ahead')", issue, w.WorkspaceID, w.RequesterID)
	f.fx.Exec(t, `insert into comment(issue_id,workspace_id,author_type,author_id,content,question,question_answer_comment_id,question_answered_at)
 select issue_id,workspace_id,'agent',$2,'Decision','{}',id,now() from comment where issue_id=$1`, issue, f.source.AgentID)

	check := func(name string) {
		t.Helper()
		keep := f.svc.watchTurnInput(ctx, w, ChatWakeupReasonCondition, nil, false, true)
		if strings.Contains(keep, "--silent") || !strings.Contains(keep, "chat wakeup checkin") || !strings.Contains(keep, "This wakeup repeats") {
			t.Fatalf("%s: a turn that keeps watching offers a silent finish:\n%s", name, keep)
		}
		last := f.svc.watchTurnInput(ctx, w, ChatWakeupReasonCondition, nil, false, false)
		if !strings.Contains(last, "last wake") {
			t.Fatalf("%s: last wake lacks its ending:\n%s", name, last)
		}
	}
	check("project chat")
	if !strings.Contains(f.svc.watchTurnInput(ctx, w, ChatWakeupReasonCondition, nil, false, false), "--silent") {
		t.Fatal("project chat's last wake lost the silent finish for a handled result")
	}

	f.fx.Exec(t, "update chat_session set is_project_main=false,project_id=null where id=$1", f.session)
	f.svc.Tasks.FeatureFlags = multicaV1Flags(util.UUIDToString(w.WorkspaceID))
	check("ordinary chat")
}

// After a change undone inside the window, the next wake reports only its
// own window, and issues that changed without hitting keep their sequence.
func TestChatWakeupPassedBelongsToItsWindow(t *testing.T) {
	f := newChatWakeupFixture(t)
	a := f.fx.Issue(t, "Flaky", testutil.Cols{"status": "in_progress"})
	b := f.fx.Issue(t, "Sibling", testutil.Cols{"status": "in_progress"})
	f.workOn(t, a)
	f.workOn(t, b)
	w := f.create(t, ChatWakeupInput{Condition: watchCondition(map[string]any{
		"type": "issues", "issue_ids": []string{a, b}, "state": "settled", "coalesce_seconds": 60,
	})})
	f.move(t, a, "blocked")
	f.dueNow(t, w.ID)
	f.process(t, w.ID)
	f.move(t, a, "in_progress")
	f.at(f.clock.Add(61 * time.Second))
	f.dueNow(t, w.ID)
	if got := f.process(t, w.ID); got.LastTaskID.Valid {
		t.Fatalf("undone change woke the agent: %+v", got)
	}

	// Hours later: a reaches review while b moves back to todo in the window.
	f.at(f.clock.Add(3 * time.Hour))
	f.move(t, a, "in_review")
	f.dueNow(t, w.ID)
	f.process(t, w.ID)
	f.move(t, b, "todo")
	f.at(f.clock.Add(61 * time.Second))
	f.dueNow(t, w.ID)
	got := f.process(t, w.ID)
	if got.Status != "fired" {
		t.Fatalf("review did not wake: %+v", got)
	}
	_, observed := f.observedOf(t, got)
	if item := watchedItem(t, observed, 0); item["identifier"] == nil || passedOf(item) != "in_progress>in_review" {
		t.Fatalf("hit issue reports an old window: %v", observed)
	}
	others, _ := observed["others"].([]any)
	if len(others) != 1 || passedOf(others[0].(map[string]any)) != "in_progress>todo" {
		t.Fatalf("other issue lost its changes in the window: %v", observed)
	}
}

// A quiet end is written in the evaluating transaction: an update made after
// that evaluation is not ended with it.
func TestChatWakeupQuietEndHappensUnderTheEvaluationLock(t *testing.T) {
	f := newChatWakeupFixture(t)
	issue := f.fx.Issue(t, "Ends", testutil.Cols{"status": "in_progress"})
	w := f.create(t, ChatWakeupInput{Condition: watchCondition(map[string]any{
		"type": "issue", "issue_id": issue, "enters": []string{"blocked"}, "repeat": true, "coalesce_seconds": 0,
	})})
	f.move(t, issue, "done")
	f.dueNow(t, w.ID)
	var d *chatWakeupDecision
	err := f.svc.inTx(t.Context(), func(tx pgx.Tx, qtx *db.Queries) error {
		locked, err := qtx.LockChatWakeup(t.Context(), w.ID)
		if err != nil {
			return err
		}
		c, _ := chatWatchCondition(locked.Condition)
		d, err = f.svc.decideChatWatch(t.Context(), tx, qtx, locked, c, f.clock)
		return err
	})
	if err != nil || d == nil || !d.ended.ID.Valid || d.ended.Status != "fired" || d.ended.EndReason.String != chatWatchEndedReason {
		t.Fatalf("decision = %+v err=%v, want the wakeup ended in the evaluation", d, err)
	}
	// The row is already ended; a later update cannot be swept up by it.
	if _, err := f.svc.Update(t.Context(), f.source, w.ID, ChatWakeupInput{Title: "t", Instruction: "i", Condition: watchCondition(map[string]any{
		"type": "issue", "issue_id": f.fx.Issue(t, "New target"), "state": "settled",
	})}); !errors.Is(err, ErrChatWakeupEnded) {
		t.Fatalf("update after the quiet end: err = %v", err)
	}
}
