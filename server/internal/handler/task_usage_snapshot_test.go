package handler

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/events"
	obsmetrics "github.com/multica-ai/multica/server/internal/metrics"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestReportTaskUsageSnapshotsReplaceRowsAndOnlyMeterTerminal(t *testing.T) {
	issueID := dbfx.Issue(t, "live usage")
	agentID := dbfx.Agent(t, "live usage agent", testRuntimeID)
	taskID := dbfx.Task(t, agentID, testutil.Cols{"issue_id": issueID, "runtime_id": testRuntimeID, "status": "running"})
	h := *testHandler
	h.Bus = events.New()
	h.TaskService = service.NewTaskService(h.Queries, testPool, h.Hub, h.Bus)
	m := obsmetrics.NewBusinessMetrics()
	h.TaskService.Metrics = m
	var updates []events.Event
	h.Bus.Subscribe(protocol.EventTaskUsage, func(e events.Event) { updates = append(updates, e) })
	path := "/api/daemon/tasks/" + taskID + "/usage"
	entry := TaskUsagePayload{Provider: "Anthropic", Model: "claude-opus-5", InputTokens: 100, OutputTokens: 50,
		CacheReadTokens: 20, CacheWriteTokens: 10, CostUSDTicks: 10_000_000_000}
	report := func(snapshot bool) {
		t.Helper()
		body := map[string]any{"usage": []TaskUsagePayload{entry}}
		if snapshot {
			body["snapshot"] = true
		}
		req := withURLParam(newOwnerDaemonRequest(http.MethodPost, path, body), "taskId", taskID)
		var response map[string]string
		testutil.Call(t, h.ReportTaskUsage, req).Want(http.StatusOK).JSON(&response)
		if response["status"] != "ok" {
			t.Fatalf("usage response = %v", response)
		}
	}

	// Neither malformed input nor an unrelated daemon may write or notify.
	bad := withURLParam(newOwnerDaemonRequest(http.MethodPost, path, map[string]any{
		"usage": []TaskUsagePayload{entry}, "snapshot": "yes",
	}), "taskId", taskID)
	testutil.Call(t, h.ReportTaskUsage, bad).Want(http.StatusBadRequest)
	denied := withURLParam(newDaemonTokenRequest(http.MethodPost, path, map[string]any{
		"usage": []TaskUsagePayload{entry}, "snapshot": true,
	}, uuid.NewString(), uuid.NewString()), "taskId", taskID)
	testutil.Call(t, h.ReportTaskUsage, denied).Want(http.StatusNotFound)
	empty := withURLParam(newOwnerDaemonRequest(http.MethodPost, path, map[string]any{"usage": []TaskUsagePayload{}, "snapshot": true}), "taskId", taskID)
	testutil.Call(t, h.ReportTaskUsage, empty).Want(http.StatusOK)
	if len(updates) != 0 {
		t.Fatal("rejected or empty usage published a refresh")
	}

	report(true)
	entry.InputTokens = 200
	report(true)
	rows, err := h.Queries.GetTaskUsage(context.Background(), parseUUID(taskID))
	if err != nil || len(rows) != 1 {
		t.Fatalf("snapshot rows = %v, err=%v; want one overwritten row", rows, err)
	}
	if rows[0].InputTokens != 200 || rows[0].Provider != "anthropic" || rows[0].CostUsdTicks.Int64 != entry.CostUSDTicks {
		t.Fatalf("latest cumulative snapshot was not preserved: %+v", rows[0])
	}
	for _, name := range []string{"multica_llm_tokens_total", "multica_llm_cost_usd_total"} {
		if got := counterValue(t, m, name); got != 0 {
			t.Errorf("snapshots incremented %s by %v", name, got)
		}
	}

	// Omitting snapshot is the existing daemon contract and still meters once.
	entry.InputTokens = 300
	report(false)
	rows, err = h.Queries.GetTaskUsage(context.Background(), parseUUID(taskID))
	if err != nil || len(rows) != 1 || rows[0].InputTokens != 300 {
		t.Fatalf("terminal usage = %v, err=%v; want one row with 300 input tokens", rows, err)
	}
	if got := counterValue(t, m, "multica_llm_tokens_total"); got != 380 {
		t.Errorf("metered tokens = %v, want final total 380", got)
	}
	if got := counterValue(t, m, "multica_llm_cost_usd_total"); math.Abs(got-1) > 1e-10 {
		t.Errorf("metered cost = %v, want final cost $1", got)
	}

	// The daemon retries the terminal report across outages. A replay after a
	// processed attempt lost its response stores the same row and must not
	// meter again.
	report(false)
	if got := counterValue(t, m, "multica_llm_tokens_total"); got != 380 {
		t.Errorf("replayed terminal report metered tokens again: %v, want 380", got)
	}
	if got := counterValue(t, m, "multica_llm_cost_usd_total"); math.Abs(got-1) > 1e-10 {
		t.Errorf("replayed terminal report metered cost again: %v, want $1", got)
	}
	if len(updates) != 4 {
		t.Fatalf("refresh events = %d, want one per successful report", len(updates))
	}
	for _, update := range updates {
		payload, ok := update.Payload.(protocol.TaskUsageUpdatedPayload)
		if !ok || update.WorkspaceID != testWorkspaceID || update.TaskID != taskID || payload.TaskID != taskID ||
			payload.IssueID != issueID || payload.ChatSessionID != "" || payload.DocID != "" {
			t.Errorf("usage refresh has wrong scope: %+v", update)
		}
	}
}

// A snapshot that already carries the run's final figures does not consume the
// terminal report's metering: the first terminal report still meters once, and
// only its replays are skipped.
func TestReportTaskUsageTerminalAfterEqualSnapshotMetersOnce(t *testing.T) {
	agentID := dbfx.Agent(t, "terminal replay agent", testRuntimeID)
	taskID := dbfx.Task(t, agentID, testutil.Cols{"issue_id": dbfx.Issue(t, "terminal replay"), "runtime_id": testRuntimeID, "status": "running"})
	h := *testHandler
	h.Bus = events.New()
	h.TaskService = service.NewTaskService(h.Queries, testPool, h.Hub, h.Bus)
	m := obsmetrics.NewBusinessMetrics()
	h.TaskService.Metrics = m
	path := "/api/daemon/tasks/" + taskID + "/usage"
	entries := []TaskUsagePayload{
		{Provider: "anthropic", Model: "claude-opus-5", InputTokens: 100, OutputTokens: 50},
		{Provider: "anthropic", Model: "claude-sonnet-5", InputTokens: 7, OutputTokens: 3},
	}
	report := func(snapshot bool) {
		t.Helper()
		body := map[string]any{"usage": entries}
		if snapshot {
			body["snapshot"] = true
		}
		testutil.Call(t, h.ReportTaskUsage, withURLParam(newOwnerDaemonRequest(http.MethodPost, path, body), "taskId", taskID)).Want(http.StatusOK)
	}

	report(true)
	if got := counterValue(t, m, "multica_llm_tokens_total"); got != 0 {
		t.Fatalf("snapshot metered %v tokens, want 0", got)
	}
	for range 3 {
		report(false)
		if got := counterValue(t, m, "multica_llm_tokens_total"); got != 160 {
			t.Fatalf("metered tokens = %v after terminal reports, want both models once (160)", got)
		}
	}
	var metered int
	dbfx.QueryRow(t, `SELECT count(*) FROM task_usage WHERE task_id = $1 AND terminal_metered_at IS NOT NULL`, taskID).Scan(&metered)
	if metered != len(entries) {
		t.Fatalf("terminal-metered rows = %d, want %d", metered, len(entries))
	}
}

func TestReportTaskUsageEventCarriesChatScope(t *testing.T) {
	agentID := dbfx.Agent(t, "chat usage agent", testRuntimeID)
	sessionID := dbfx.ChatSession(t, agentID)
	taskID := dbfx.Task(t, agentID, testutil.Cols{"chat_session_id": sessionID, "runtime_id": testRuntimeID, "status": "running"})
	h := *testHandler
	h.Bus = events.New()
	h.TaskService = service.NewTaskService(h.Queries, testPool, h.Hub, h.Bus)
	var updates []events.Event
	h.Bus.Subscribe(protocol.EventTaskUsage, func(e events.Event) { updates = append(updates, e) })
	body := map[string]any{"usage": []TaskUsagePayload{{Provider: "anthropic", Model: "claude-opus-5", InputTokens: 1}}, "snapshot": true}
	req := withURLParam(newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+taskID+"/usage", body), "taskId", taskID)
	testutil.Call(t, h.ReportTaskUsage, req).Want(http.StatusOK)

	if len(updates) != 1 {
		t.Fatalf("refresh events = %d, want 1", len(updates))
	}
	// A chat run's usage must not read as an unscoped event, which clients
	// treat as a change to every open issue.
	payload, ok := updates[0].Payload.(protocol.TaskUsageUpdatedPayload)
	if !ok || payload.ChatSessionID != sessionID || payload.IssueID != "" || updates[0].ChatSessionID != sessionID {
		t.Fatalf("chat usage refresh has wrong scope: %+v", updates[0])
	}
}

func TestQuotaRefusalUsageRefreshAndRollup(t *testing.T) {
	agentID := dbfx.Agent(t, "quota only", testRuntimeID)
	taskID := dbfx.Task(t, agentID, testutil.Cols{
		"issue_id": dbfx.Issue(t, "quota refusal"), "runtime_id": testRuntimeID,
		"status": "failed", "failure_reason": "agent_error.provider_quota_limit",
		"started_at": testutil.Raw("now() - interval '2 seconds'"), "completed_at": testutil.Raw("now()"),
	})
	h := *testHandler
	h.Bus = events.New()
	updates := 0
	h.Bus.Subscribe(protocol.EventTaskUsage, func(e events.Event) {
		if e.TaskID == taskID {
			updates++
		}
	})
	entry := TaskUsagePayload{Provider: "codex", Model: "test-model", QuotaRefused: true}
	report := func(snapshot bool) {
		t.Helper()
		req := newOwnerDaemonRequest(http.MethodPost, "/api/daemon/tasks/"+taskID+"/usage", map[string]any{
			"usage": []TaskUsagePayload{entry}, "snapshot": snapshot,
		})
		testutil.Call(t, h.ReportTaskUsage, withURLParam(req, "taskId", taskID)).Want(http.StatusOK)
	}
	report(true)
	if updates != 0 {
		t.Fatal("a snapshot cannot confirm a refusal")
	}
	report(false)
	report(false)
	if updates != 1 {
		t.Fatalf("got %d refresh events, want one for the first insert", updates)
	}

	// A metered run without a rollup row would leave the leaderboard pending.
	dbfx.Exec(t, `SELECT rollup_task_usage_hourly_window(now() - interval '5 minutes', now() + interval '1 minute')`)
	var tasks, tokens, cost int64
	dbfx.QueryRow(t, `SELECT task_count, input_tokens + output_tokens + cache_read_tokens + cache_write_tokens, cost_usd_ticks
        FROM task_usage_hourly WHERE workspace_id=$1 AND agent_id=$2 AND model=$3`, testWorkspaceID, agentID, entry.Model).Scan(&tasks, &tokens, &cost)
	if tasks != 1 || tokens != 0 || cost != 0 {
		t.Fatalf("rollup tasks=%d tokens=%d cost=%d, want 1/0/0", tasks, tokens, cost)
	}

	entry.InputTokens = 42
	report(false)
	rows, err := h.Queries.GetTaskUsage(t.Context(), parseUUID(taskID))
	if err != nil || len(rows) != 1 || rows[0].InputTokens != 42 {
		t.Fatalf("real usage must win over a refusal flag, got %+v, err=%v", rows, err)
	}
}

// commitFaultStarter wraps the handler's transactions so a test can make the
// next commit fail, either without committing (the write is lost) or after
// committing (the write landed but the caller never learned it).
type commitFaultStarter struct {
	inner txStarter
	mode  *atomic.Value // "", "lost" or "committed"
}

type commitFaultTx struct {
	pgx.Tx
	mode *atomic.Value
}

func (s commitFaultStarter) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := s.inner.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return commitFaultTx{Tx: tx, mode: s.mode}, nil
}

func (tx commitFaultTx) Commit(ctx context.Context) error {
	switch mode, _ := tx.mode.Swap("").(string); mode {
	case "lost":
		_ = tx.Tx.Rollback(ctx)
		return errors.New("injected: commit lost")
	case "committed":
		if err := tx.Tx.Commit(ctx); err != nil {
			return err
		}
		return errors.New("injected: commit outcome unknown")
	}
	return tx.Tx.Commit(ctx)
}

// A terminal usage report meters at most once, whatever fails between writing
// the row and metering it: a failure that leaves no claim answers 5xx so the
// daemon's replay meters once, and a claim that committed without the caller
// knowing is never metered again — under-counting once beats double-counting.
func TestReportTaskUsageTerminalFailuresMeterAtMostOnce(t *testing.T) {
	entry := TaskUsagePayload{Provider: "anthropic", Model: "claude-opus-5", InputTokens: 100, OutputTokens: 50}
	setup := func(t *testing.T) (h Handler, m *obsmetrics.BusinessMetrics, taskID string, report func(snapshot bool, want int)) {
		t.Helper()
		agentID := dbfx.Agent(t, "terminal failure agent", testRuntimeID)
		taskID = dbfx.Task(t, agentID, testutil.Cols{"issue_id": dbfx.Issue(t, "terminal failure"), "runtime_id": testRuntimeID, "status": "running"})
		h = *testHandler
		h.Bus = events.New()
		h.TaskService = service.NewTaskService(h.Queries, testPool, h.Hub, h.Bus)
		m = obsmetrics.NewBusinessMetrics()
		h.TaskService.Metrics = m
		path := "/api/daemon/tasks/" + taskID + "/usage"
		report = func(snapshot bool, want int) {
			t.Helper()
			body := map[string]any{"usage": []TaskUsagePayload{entry}}
			if snapshot {
				body["snapshot"] = true
			}
			testutil.Call(t, h.ReportTaskUsage, withURLParam(newOwnerDaemonRequest(http.MethodPost, path, body), "taskId", taskID)).Want(want)
		}
		return h, m, taskID, report
	}
	metered := func(t *testing.T, m *obsmetrics.BusinessMetrics) float64 {
		t.Helper()
		return counterValue(t, m, "multica_llm_tokens_total")
	}

	t.Run("claim fails", func(t *testing.T) {
		_, m, taskID, report := setup(t)
		// Fail only this fixture's claim: the upsert never names the column,
		// so the trigger cannot fire for it or for other tests' rows.
		suffix := strings.ReplaceAll(taskID, "-", "")
		fn, trigger := "test_fail_claim_"+suffix, "test_fail_claim_"+suffix
		ctx := context.Background()
		if _, err := testPool.Exec(ctx, `CREATE FUNCTION `+fn+`() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected claim failure'; END $$`); err != nil {
			t.Fatalf("install failure function: %v", err)
		}
		dropTrigger := func() {
			// Shared-table DDL goes through ExecDDL so a lock held by another
			// package's test retries instead of queueing behind it.
			if err := testutil.ExecDDL(ctx, testPool, `DROP TRIGGER IF EXISTS `+trigger+` ON task_usage`); err != nil {
				t.Errorf("drop failure trigger: %v", err)
			}
			if _, err := testPool.Exec(ctx, `DROP FUNCTION IF EXISTS `+fn+`()`); err != nil {
				t.Errorf("drop failure function: %v", err)
			}
		}
		t.Cleanup(dropTrigger)
		if err := testutil.ExecDDL(ctx, testPool, `CREATE TRIGGER `+trigger+` BEFORE UPDATE OF terminal_metered_at ON task_usage
			FOR EACH ROW WHEN (NEW.task_id = '`+taskID+`'::uuid) EXECUTE FUNCTION `+fn+`()`); err != nil {
			t.Fatalf("install failure trigger: %v", err)
		}

		// The row already exists from a snapshot, so the terminal upsert
		// succeeds and only the claim after it fails.
		report(true, http.StatusOK)
		report(false, http.StatusInternalServerError)
		if got := metered(t, m); got != 0 {
			t.Fatalf("failed claim metered %v tokens, want 0", got)
		}
		var unclaimed int
		dbfx.QueryRow(t, `SELECT count(*) FROM task_usage WHERE task_id = $1 AND terminal_metered_at IS NULL`, taskID).Scan(&unclaimed)
		if unclaimed != 1 {
			t.Fatalf("unclaimed rows after the failed claim = %d, want the snapshot row left unclaimed", unclaimed)
		}

		dropTrigger()
		report(false, http.StatusOK)
		report(false, http.StatusOK)
		if got := metered(t, m); got != 150 {
			t.Fatalf("metered %v tokens after the replays, want exactly one terminal report (150)", got)
		}
	})

	t.Run("commit lost", func(t *testing.T) {
		h, m, taskID, _ := setup(t)
		mode := &atomic.Value{}
		h.TxStarter = commitFaultStarter{inner: testHandler.TxStarter, mode: mode}
		path := "/api/daemon/tasks/" + taskID + "/usage"
		send := func(want int) {
			t.Helper()
			body := map[string]any{"usage": []TaskUsagePayload{entry}}
			testutil.Call(t, h.ReportTaskUsage, withURLParam(newOwnerDaemonRequest(http.MethodPost, path, body), "taskId", taskID)).Want(want)
		}
		mode.Store("lost")
		send(http.StatusInternalServerError)
		if got := metered(t, m); got != 0 {
			t.Fatalf("lost commit metered %v tokens, want 0", got)
		}
		send(http.StatusOK)
		send(http.StatusOK)
		if got := metered(t, m); got != 150 {
			t.Fatalf("metered %v tokens after the replays, want 150", got)
		}
	})

	t.Run("commit landed but reported failure", func(t *testing.T) {
		h, m, taskID, _ := setup(t)
		mode := &atomic.Value{}
		h.TxStarter = commitFaultStarter{inner: testHandler.TxStarter, mode: mode}
		path := "/api/daemon/tasks/" + taskID + "/usage"
		send := func(want int) {
			t.Helper()
			body := map[string]any{"usage": []TaskUsagePayload{entry}}
			testutil.Call(t, h.ReportTaskUsage, withURLParam(newOwnerDaemonRequest(http.MethodPost, path, body), "taskId", taskID)).Want(want)
		}
		mode.Store("committed")
		send(http.StatusInternalServerError)
		send(http.StatusOK)
		// The claim committed with the first attempt, so nothing ever meters
		// it: at most once, accepting this one under-count.
		if got := metered(t, m); got != 0 {
			t.Fatalf("metered %v tokens, want 0: the replay must not meter a claim that already committed", got)
		}
		rows, err := h.Queries.GetTaskUsage(context.Background(), parseUUID(taskID))
		if err != nil || len(rows) != 1 || rows[0].InputTokens != 100 {
			t.Fatalf("stored usage = %+v, err=%v; want the reported row", rows, err)
		}
	})
}
