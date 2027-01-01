package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// A watch is an issue or issues condition that follows how the watched issues
// move instead of firing once on a fact: it waits for them to settle, to enter
// or leave statuses, repeats, or coalesces changes. Its memory lives in
// condition_state as a chatWatchState; a plain condition keeps a fingerprint
// there.
//
// Each pass reads the issues' current statuses and the status changes the
// activity log recorded since the last pass, so a status entered and left
// between two polls is still seen. A hit starts the coalescing window; when
// it ends the wakeup fires if something still hits, reporting every issue's
// final status and the statuses it passed through since the last wake.

const chatWatchMaxPassed = 20

// chatWatchActivityBatch bounds the status changes one pass reads; the rest
// are read on the next pass.
const chatWatchActivityBatch = 500

// watches reports a condition evaluated as a watch.
func (c ChatWakeupCondition) watches() bool {
	return c.State == "settled" || len(c.Enters) > 0 || len(c.Leaves) > 0 || c.Repeat || c.CoalesceSeconds != nil
}

func (c ChatWakeupCondition) watchedIssues() (ids, identifiers []string) {
	if c.Type == "issue" {
		return []string{c.IssueID}, []string{c.Identifier}
	}
	return c.IssueIDs, c.Identifiers
}

func (c ChatWakeupCondition) coalesce() time.Duration {
	if c.CoalesceSeconds == nil {
		return 0
	}
	return time.Duration(*c.CoalesceSeconds) * time.Second
}

// chatWatchCondition returns the condition when it is evaluated as a watch.
func chatWatchCondition(raw []byte) (ChatWakeupCondition, bool) {
	var c ChatWakeupCondition
	if json.Unmarshal(raw, &c) != nil || (c.Type != "issue" && c.Type != "issues") {
		return c, false
	}
	return c, c.watches()
}

// chatWatchRepeats reports a condition that stays active after it fires.
func chatWatchRepeats(raw []byte) bool {
	c, ok := chatWatchCondition(raw)
	return ok && c.Repeat
}

// chatWatchState is what a watch remembers between passes.
type chatWatchState struct {
	// Cursor is the last status change read from the activity log.
	Cursor   time.Time `json:"cursor"`
	CursorID string    `json:"cursor_id,omitempty"`
	// Last is each issue's status at the last pass.
	Last map[string]string `json:"last,omitempty"`
	// Fired is what each level hit looked like when it was last reported, so
	// the same fact does not wake twice. A key is an issue id, or "*" for
	// "every issue reached the target".
	Fired map[string]string `json:"fired,omitempty"`
	// Since is when the coalescing window of a pending wake started.
	Since *time.Time `json:"since,omitempty"`
	// Passed lists the statuses each issue went through since the last wake.
	Passed map[string][]string `json:"passed,omitempty"`
	// Edges are the enters/leaves changes seen since the last wake.
	Edges map[string][]string `json:"edges,omitempty"`
	Fires int                 `json:"fires,omitempty"`
}

func parseChatWatchState(raw string) (chatWatchState, bool) {
	var st chatWatchState
	if raw == "" || json.Unmarshal([]byte(raw), &st) != nil || st.Cursor.IsZero() {
		return chatWatchState{}, false
	}
	return st, true
}

func (st chatWatchState) encode() string {
	data, _ := json.Marshal(st)
	return string(data)
}

type chatWatchedIssue struct {
	id, identifier, title, status string
	deleted                       bool
	terminal                      bool
	// stopped and reason: an in_progress issue nobody works on (settled only).
	stopped bool
	reason  string
}

type chatStatusChange struct {
	issueID, from, to string
	at                time.Time
	id                string
}

// readChatWatchedIssues reads the watched issues, in condition order.
func readChatWatchedIssues(ctx context.Context, tx pgx.Tx, q *db.Queries, workspaceID pgtype.UUID, c ChatWakeupCondition) ([]chatWatchedIssue, error) {
	ids, identifiers := c.watchedIssues()
	parsed := make([]pgtype.UUID, 0, len(ids))
	for _, raw := range ids {
		id, err := util.ParseUUID(raw)
		if err != nil {
			return nil, err
		}
		parsed = append(parsed, id)
	}
	rows, err := tx.Query(ctx, `
		SELECT i.id, ws.issue_prefix||'-'||i.number, i.title, i.status
		FROM issue i JOIN workspace ws ON ws.id = i.workspace_id
		WHERE i.workspace_id = $1 AND i.id = ANY($2::uuid[])`, workspaceID, parsed)
	if err != nil {
		return nil, err
	}
	found := map[string]chatWatchedIssue{}
	for rows.Next() {
		var id pgtype.UUID
		var it chatWatchedIssue
		if err := rows.Scan(&id, &it.identifier, &it.title, &it.status); err != nil {
			rows.Close()
			return nil, err
		}
		it.id = util.UUIDToString(id)
		found[it.id] = it
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var working []pgtype.UUID
	out := make([]chatWatchedIssue, 0, len(ids))
	for i, raw := range ids {
		it, ok := found[raw]
		if !ok {
			it = chatWatchedIssue{id: raw, status: "deleted", deleted: true, terminal: true}
			if i < len(identifiers) {
				it.identifier = identifiers[i]
			}
			out = append(out, it)
			continue
		}
		category, err := issuestatus.CategoryWithError(ctx, q, workspaceID, it.status)
		if err != nil {
			return nil, err
		}
		it.terminal = category == issuestatus.CategoryDone || category == issuestatus.CategoryClosed
		if c.State == "settled" && it.status == issuestatus.InProgress {
			working = append(working, parsed[i])
		}
		out = append(out, it)
	}
	if len(working) > 0 {
		readings, err := ReadIssueDelivery(ctx, tx, q, workspaceID, working)
		if err != nil {
			return nil, err
		}
		for _, d := range readings {
			id := util.UUIDToString(d.ID)
			for i := range out {
				if out[i].id == id {
					out[i].stopped = d.Stopped()
					out[i].reason = d.Reason
					if out[i].reason == "" {
						out[i].reason = d.State
					}
				}
			}
		}
	}
	return out, nil
}

// readChatStatusChanges reads the status changes recorded after the cursor.
func readChatStatusChanges(ctx context.Context, tx pgx.Tx, workspaceID pgtype.UUID, issues []chatWatchedIssue, st chatWatchState) ([]chatStatusChange, error) {
	ids := make([]pgtype.UUID, 0, len(issues))
	for _, it := range issues {
		if id, err := util.ParseUUID(it.id); err == nil {
			ids = append(ids, id)
		}
	}
	cursorID := st.CursorID
	if cursorID == "" {
		cursorID = "00000000-0000-0000-0000-000000000000"
	}
	rows, err := tx.Query(ctx, `
		SELECT issue_id, COALESCE(details->>'from',''), COALESCE(details->>'to',''), created_at, id
		FROM activity_log
		WHERE workspace_id = $1 AND issue_id = ANY($2::uuid[]) AND action = 'status_changed'
		  AND (created_at, id) > ($3::timestamptz, $4::uuid)
		ORDER BY created_at, id
		LIMIT $5`, workspaceID, ids, st.Cursor, cursorID, chatWatchActivityBatch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []chatStatusChange
	for rows.Next() {
		var issueID, id pgtype.UUID
		var ch chatStatusChange
		if err := rows.Scan(&issueID, &ch.from, &ch.to, &ch.at, &id); err != nil {
			return nil, err
		}
		ch.issueID, ch.id = util.UUIDToString(issueID), util.UUIDToString(id)
		out = append(out, ch)
	}
	return out, rows.Err()
}

// baselineChatWatch records where a new or replaced watch starts: the issues'
// current statuses and the newest status change, so only later changes count.
// What already holds still wakes, as with every other condition.
func baselineChatWatch(ctx context.Context, tx pgx.Tx, q *db.Queries, w db.ChatWakeup, c ChatWakeupCondition) (string, error) {
	issues, err := readChatWatchedIssues(ctx, tx, q, w.WorkspaceID, c)
	if err != nil {
		return "", err
	}
	st := chatWatchState{Last: map[string]string{}}
	if err := tx.QueryRow(ctx, "SELECT now()").Scan(&st.Cursor); err != nil {
		return "", err
	}
	for _, it := range issues {
		st.Last[it.id] = it.status
	}
	// A change stamped at or after this transaction's start is already part
	// of the statuses read above; move the cursor past it.
	changes, err := readChatStatusChanges(ctx, tx, w.WorkspaceID, issues, chatWatchState{Cursor: st.Cursor.Add(-time.Minute)})
	if err != nil {
		return "", err
	}
	if n := len(changes); n > 0 && !changes[n-1].at.Before(st.Cursor) {
		st.Cursor, st.CursorID = changes[n-1].at, changes[n-1].id
	}
	return st.encode(), nil
}

// chatWatchOutcome is one pass of a watch.
type chatWatchOutcome struct {
	state    string // what to store now
	next     time.Time
	fire     bool
	observed map[string]any
	// firedState replaces state once the wake's turn is enqueued.
	firedState string
	// last: every watched issue is done or closed, so a repeating watch ends
	// with this wake, or ends quietly when nothing is left to report (end).
	last bool
	end  bool
}

// evaluateChatWatch runs one pass. held is true while the watch's previous
// turn still runs: changes keep accumulating and wake after it ends.
func evaluateChatWatch(ctx context.Context, tx pgx.Tx, q *db.Queries, w db.ChatWakeup, c ChatWakeupCondition, now time.Time, held bool) (chatWatchOutcome, error) {
	var out chatWatchOutcome
	st, ok := parseChatWatchState(w.ConditionState)
	if !ok {
		// Stored before the watch began (or unreadable): start from now.
		raw, err := baselineChatWatch(ctx, tx, q, w, c)
		if err != nil {
			return out, err
		}
		st, _ = parseChatWatchState(raw)
	}
	if st.Last == nil {
		st.Last = map[string]string{}
	}
	if st.Fired == nil {
		st.Fired = map[string]string{}
	}
	if st.Passed == nil {
		st.Passed = map[string][]string{}
	}
	if st.Edges == nil {
		st.Edges = map[string][]string{}
	}
	issues, err := readChatWatchedIssues(ctx, tx, q, w.WorkspaceID, c)
	if err != nil {
		return out, err
	}
	changes, err := readChatStatusChanges(ctx, tx, w.WorkspaceID, issues, st)
	if err != nil {
		return out, err
	}
	if n := len(changes); n > 0 {
		st.Cursor, st.CursorID = changes[n-1].at, changes[n-1].id
	}

	// Follow each issue's moves: the recorded changes, then whatever the
	// current status says that no recorded change covered.
	pass := func(id, from, to string) {
		if from == to {
			return
		}
		trail := st.Passed[id]
		if len(trail) == 0 && from != "" {
			trail = append(trail, from)
		}
		trail = append(trail, to)
		if len(trail) > chatWatchMaxPassed {
			trail = trail[len(trail)-chatWatchMaxPassed:]
		}
		st.Passed[id] = trail
		var edges []string
		if slices.Contains(c.Enters, to) {
			edges = append(edges, "enters:"+to)
		}
		if from != "" && slices.Contains(c.Leaves, from) && !slices.Contains(c.Leaves, to) {
			edges = append(edges, "leaves:"+from)
		}
		for _, e := range edges {
			if !slices.Contains(st.Edges[id], e) {
				st.Edges[id] = append(st.Edges[id], e)
			}
		}
	}
	for _, it := range issues {
		seen := st.Last[it.id]
		for _, ch := range changes {
			if ch.issueID != it.id {
				continue
			}
			from := ch.from
			if from == "" {
				from = seen
			}
			pass(it.id, from, ch.to)
			seen = ch.to
		}
		if seen != it.status {
			pass(it.id, seen, it.status)
		}
		st.Last[it.id] = it.status
	}

	// Level hits: facts that hold now and were not reported in this shape.
	type hit struct {
		key, sig string
	}
	var hits []hit
	level := func(key, sig string) {
		if sig == "" {
			delete(st.Fired, key)
			return
		}
		if st.Fired[key] != sig {
			hits = append(hits, hit{key, sig})
		}
	}
	reasons := map[string][]string{}
	allReached := len(issues) > 0
	for _, it := range issues {
		sig := ""
		switch {
		case it.deleted:
			sig = "deleted"
		case c.State == "settled":
			if !chatIssueStatusInMotion(it.status) {
				sig = "settled:" + it.status
			} else if it.stopped {
				sig = "settled:" + it.status + ":" + it.reason
			}
		case len(c.Enters) > 0 || len(c.Leaves) > 0:
			if slices.Contains(c.Enters, it.status) {
				sig = "enters:" + it.status
			}
		default:
			met, err := c.statusMatches(ctx, q, w.WorkspaceID, it.status)
			if err != nil {
				return out, err
			}
			if !met {
				allReached = false
			}
			if c.Type == "issue" && met {
				sig = "reached:" + it.status
			}
		}
		if sig == "" && c.WakeOnBlocked && chatIssueStatusBlocked(it.status) {
			sig = "blocked:" + it.status
		}
		level(it.id, sig)
		if sig != "" && st.Fired[it.id] != sig {
			reasons[it.id] = append(reasons[it.id], sig)
		}
	}
	if c.Type == "issues" && c.State != "settled" && len(c.Enters) == 0 && len(c.Leaves) == 0 {
		sig := ""
		if allReached {
			parts := make([]string, 0, len(issues))
			for _, it := range issues {
				parts = append(parts, it.id+":"+it.status)
			}
			sig = "all:" + strings.Join(parts, ",")
		}
		level("*", sig)
	}
	edgeHit := false
	for id, edges := range st.Edges {
		if len(edges) > 0 {
			edgeHit = true
			for _, e := range edges {
				if !slices.Contains(reasons[id], e) {
					reasons[id] = append(reasons[id], e)
				}
			}
		}
	}
	terminal := !slices.ContainsFunc(issues, func(it chatWatchedIssue) bool { return !it.terminal })

	out.next = now.Add(chatWakeupPollInterval)
	hitNow := len(hits) > 0 || edgeHit
	window := c.coalesce()
	switch {
	case !hitNow:
		// Nothing to report: what happened so far belongs to no wake, so the
		// next window's sequence starts from the statuses seen now.
		st.Since = nil
		st.Passed = map[string][]string{}
		out.end = c.Repeat && terminal
	case st.Since == nil && window > 0:
		started := now
		st.Since = &started
		out.next = now.Add(window)
	case st.Since != nil && now.Before(st.Since.Add(window)):
		out.next = st.Since.Add(window)
	case held:
		// Report once the previous turn ends; keep collecting until then.
	default:
		out.fire = true
	}
	out.state = st.encode()
	if !out.fire {
		return out, nil
	}

	// What the woken agent reads: every issue that hit, with its final status
	// and the statuses it passed through, plus the rest when several are
	// watched.
	items := make([]map[string]any, 0, len(issues))
	watching := make([]map[string]any, 0, len(issues))
	triggers := []string{}
	addTrigger := func(sig string) {
		kind, _, _ := strings.Cut(sig, ":")
		if !slices.Contains(triggers, kind) {
			triggers = append(triggers, kind)
		}
	}
	allHit := slices.ContainsFunc(hits, func(h hit) bool { return h.key == "*" })
	if allHit {
		addTrigger("all_ready")
	}
	for _, it := range issues {
		entry := map[string]any{"issue_id": it.id, "identifier": it.identifier, "status": it.status}
		if it.title != "" {
			entry["title"] = it.title
		}
		if it.stopped {
			entry["nobody_working"] = true
			entry["stopped_reason"] = it.reason
		}
		if trail := st.Passed[it.id]; len(trail) > 0 {
			entry["passed"] = trail
		}
		if r := reasons[it.id]; len(r) > 0 || allHit {
			if len(r) > 0 {
				entry["why"] = r
				for _, sig := range r {
					addTrigger(sig)
				}
			}
			items = append(items, entry)
			continue
		}
		other := map[string]any{"identifier": it.identifier, "status": it.status}
		if trail := st.Passed[it.id]; len(trail) > 0 {
			other["passed"] = trail
		}
		watching = append(watching, other)
	}
	out.observed = map[string]any{
		"trigger":  strings.Join(triggers, ","),
		"issues":   items,
		"repeat":   c.Repeat,
		"wake":     st.Fires + 1,
		"coalesce": int(window / time.Second),
	}
	if st.Since != nil {
		out.observed["changes_since"] = st.Since.UTC().Format(time.RFC3339)
	}
	if len(watching) > 0 {
		out.observed["others"] = watching
	}
	if c.Type == "issue" && len(issues) == 1 {
		out.observed["issue"] = issues[0].identifier
		out.observed["status"] = issues[0].status
	}
	out.last = !c.Repeat || terminal
	if c.Repeat {
		out.observed["last_wake"] = out.last
	}

	fired := st
	fired.Fired = map[string]string{}
	for k, v := range st.Fired {
		fired.Fired[k] = v
	}
	for _, h := range hits {
		fired.Fired[h.key] = h.sig
	}
	fired.Since, fired.Passed, fired.Edges = nil, nil, nil
	fired.Fires++
	out.firedState = fired.encode()
	return out, nil
}

// decideChatWatch is decide for a watch, after the shared access and
// deadline checks.
func (s *ChatWakeupService) decideChatWatch(ctx context.Context, tx pgx.Tx, qtx *db.Queries, w db.ChatWakeup, c ChatWakeupCondition, now time.Time) (*chatWakeupDecision, error) {
	held := false
	if c.Repeat && w.LastTaskID.Valid {
		status, err := qtx.GetChatWakeupTaskStatus(ctx, db.GetChatWakeupTaskStatusParams{ChatSessionID: w.ChatSessionID, TaskID: w.LastTaskID})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		held = err == nil && !isTerminalTaskStatus(status)
	}
	res, err := evaluateChatWatch(ctx, tx, qtx, w, c, now, held)
	if err != nil {
		return nil, err
	}
	next := res.next
	if next.After(w.ExpiresAt.Time) {
		next = w.ExpiresAt.Time
	}
	if err := qtx.SetChatWakeupEvaluation(ctx, db.SetChatWakeupEvaluationParams{
		ID: w.ID, ConditionState: res.state, NextEvalAt: pgtype.Timestamptz{Time: next, Valid: true},
	}); err != nil {
		return nil, err
	}
	switch {
	case res.fire:
		return &chatWakeupDecision{reason: ChatWakeupReasonCondition, observed: res.observed, watchState: &res.firedState, watchLast: res.last}, nil
	case res.end:
		// End it here, under the row lock this evaluation holds, so a
		// concurrent update of what it watches cannot be ended with it.
		ended, err := qtx.EndChatWakeup(ctx, db.EndChatWakeupParams{ID: w.ID, Status: "fired", EndReason: pgtype.Text{String: chatWatchEndedReason, Valid: true}})
		if err != nil {
			return nil, err
		}
		return &chatWakeupDecision{ended: ended}, nil
	}
	return nil, nil
}

// chatWatchEndedReason ends a repeating watch whose issues all ended with
// nothing left to report.
const chatWatchEndedReason = "watched_issues_ended"

// describeChatWatchTurn tells the woken agent how a repeating watch goes on.
func describeChatWatchTurn(w db.ChatWakeup, last bool) string {
	if !chatWatchRepeats(w.Condition) {
		return ""
	}
	id := util.UUIDToString(w.ID)
	if !last {
		return fmt.Sprintf("This wakeup repeats: it stays active and wakes you again on the next change. If nothing needs the user's attention this time, run `multica chat wakeup checkin %s --note \"<what you saw>\"` and end without a reply. When you no longer need it, run `multica chat wakeup finish %s`.\n", id, id)
	}
	return "This is the repeating wakeup's last wake: it ends with this turn.\n"
}
