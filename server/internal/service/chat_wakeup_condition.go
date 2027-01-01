package service

import (
	"bytes"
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
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// ChatWakeupCondition is a fact the platform can look up on its own. A chat
// wakeup is not anchored to an issue, so every condition names what it
// watches. Fields marked "display" are filled in by the server.
type ChatWakeupCondition struct {
	// issue | issues | children_done | pull_request | run | issue_reply
	Type string `json:"type"`
	// issue, children_done, issue_reply
	IssueID    string `json:"issue_id,omitempty"`
	Identifier string `json:"identifier,omitempty"` // display
	// issues: arbitrary batch of issues watched together (1..50).
	IssueIDs    []string `json:"issue_ids,omitempty"`
	Identifiers []string `json:"identifiers,omitempty"` // display
	// issue / issues: also wake early once a watched issue is blocked or
	// awaiting_decision while the target is not reached yet.
	WakeOnBlocked bool `json:"wake_on_blocked,omitempty"`
	// issue / issues: ready | done | ended | in_review | blocked | settled, or
	// Status for one status key.
	State  string `json:"state,omitempty"`
	Status string `json:"status,omitempty"`
	// issue / issues, instead of State or Status: wake when a watched issue
	// enters one of Enters, or moves out of one of Leaves into a status
	// outside it. Both can be given.
	Enters []string `json:"enters,omitempty"`
	Leaves []string `json:"leaves,omitempty"`
	// issue / issues: after a wake the wakeup stays active and wakes again on
	// the next change, until every watched issue is done or closed, or it
	// expires.
	Repeat bool `json:"repeat,omitempty"`
	// issue / issues: changes within this many seconds of the first one wake
	// once, reporting the final status and the statuses passed through. The
	// server stores it for settled, enters/leaves and repeat waits (default
	// chatWakeupDefaultCoalesce); 0 wakes at once.
	CoalesceSeconds *int32 `json:"coalesce_seconds,omitempty"`
	// children_done: this stage and earlier ones; every sub-issue when omitted.
	Stage *int32 `json:"stage,omitempty"`
	// pull_request: owner/name, number and merged | closed | checks_finished.
	Repo   string `json:"repo,omitempty"`
	Number int32  `json:"number,omitempty"`
	Event  string `json:"event,omitempty"`
	// run: one agent run reaching a terminal state.
	TaskID string `json:"task_id,omitempty"`
	// issue_reply: a comment by AuthorID (any member when empty) after Since.
	AuthorID   string `json:"author_id,omitempty"`
	AuthorName string `json:"author_name,omitempty"` // display
	Since      string `json:"since,omitempty"`       // display
}

const (
	chatWakeupMaxWatchedIssues = 50
	chatWakeupMaxStatusList    = 20
	chatWakeupDefaultCoalesce  = 60
	chatWakeupMaxCoalesce      = 600
)

// chatWakeupIssueStates are the State values an issue or issues condition takes.
var chatWakeupIssueStates = []string{"ready", "done", "ended", "in_review", "blocked", "settled"}

// ChatWakeupIssueProgress describes live status of one watched issue for UI display.
type ChatWakeupIssueProgress struct {
	IssueID    string `json:"issue_id"`
	Identifier string `json:"identifier"`
	Title      string `json:"title"`
	Status     string `json:"status"`
	Satisfied  bool   `json:"satisfied"`
	Blocked    bool   `json:"blocked,omitempty"`
}

// ChatWakeupProgress summarizes live readiness of a multi-issue conditional wakeup.
type ChatWakeupProgress struct {
	Ready int                       `json:"ready"`
	Total int                       `json:"total"`
	Items []ChatWakeupIssueProgress `json:"items"`
}

func badChatCondition(msg string) error {
	return fmt.Errorf("%w: %s", ErrChatWakeupInput, msg)
}

// errChatConditionPending explains a wait the platform cannot resolve yet; the
// rule keeps polling and shows the reason.
type errChatConditionPending struct{ msg string }

func (e errChatConditionPending) Error() string { return e.msg }

// errChatConditionHidden means the condition reads an issue or run in a
// private project the wakeup's requester or the agent's owner cannot see.
var errChatConditionHidden = errors.New("chat wakeup condition is in a private project")

// chatConditionProjects lists the projects whose content a condition reads.
// children_done reports only counts of sub-issues, so the parent's project is
// the one that matters there.
func chatConditionProjects(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, c ChatWakeupCondition) ([]pgtype.UUID, error) {
	switch c.Type {
	case "issue", "children_done", "issue_reply":
		id, err := util.ParseUUID(c.IssueID)
		if err != nil {
			return nil, err
		}
		issue, err := q.GetIssue(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && issue.WorkspaceID != workspaceID) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return []pgtype.UUID{issue.ProjectID}, nil
	case "issues":
		projects := make([]pgtype.UUID, 0, len(c.IssueIDs))
		for _, rawID := range c.IssueIDs {
			id, err := util.ParseUUID(rawID)
			if err != nil {
				return nil, err
			}
			issue, err := q.GetIssue(ctx, id)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && issue.WorkspaceID != workspaceID) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if issue.ProjectID.Valid {
				projects = append(projects, issue.ProjectID)
			}
		}
		return projects, nil
	case "run":
		id, err := util.ParseUUID(c.TaskID)
		if err != nil {
			return nil, err
		}
		task, err := q.GetAgentTask(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return projectaccess.TaskProjects(ctx, q, task)
	}
	return nil, nil
}

// checkChatConditionAccess applies the private-project rule every run obeys:
// the requester and the agent's owner must both see what the condition reads.
func checkChatConditionAccess(ctx context.Context, q *db.Queries, workspaceID, requesterID, agentOwnerID pgtype.UUID, raw []byte) error {
	var c ChatWakeupCondition
	if err := json.Unmarshal(raw, &c); err != nil {
		return err
	}
	projects, err := chatConditionProjects(ctx, q, workspaceID, c)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(projects, func(p pgtype.UUID) bool { return p.Valid }) {
		return nil
	}
	hidden, err := projectaccess.ForPrincipals(ctx, q, workspaceID, requesterID, agentOwnerID)
	if err != nil {
		return fmt.Errorf("resolve project access: %w", err)
	}
	for _, p := range projects {
		if p.Valid && !hidden.CanSeeProject(p) {
			return errChatConditionHidden
		}
	}
	return nil
}

// validateChatCondition normalizes a condition against the session's
// workspace. It rejects anything the platform could never evaluate, so a typo
// fails at creation instead of waiting out the whole deadline, and anything in
// a private project the requester or the agent's owner cannot see.
func (s *ChatWakeupService) validateChatCondition(ctx context.Context, tx pgx.Tx, q *db.Queries, workspaceID, requesterID, agentOwnerID pgtype.UUID, raw json.RawMessage, now time.Time) (json.RawMessage, error) {
	normalized, err := s.normalizeChatCondition(ctx, tx, workspaceID, raw, now)
	if err != nil {
		return nil, err
	}
	if err := checkChatConditionAccess(ctx, q, workspaceID, requesterID, agentOwnerID, normalized); err != nil {
		if errors.Is(err, errChatConditionHidden) {
			return nil, badChatCondition("this is in a private project that the person who asked, or this agent's owner, cannot see")
		}
		return nil, err
	}
	return normalized, nil
}

func (s *ChatWakeupService) normalizeChatCondition(ctx context.Context, tx pgx.Tx, workspaceID pgtype.UUID, raw json.RawMessage, now time.Time) (json.RawMessage, error) {
	var c ChatWakeupCondition
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, badChatCondition("unreadable condition")
	}
	issueRef := func() (pgtype.UUID, string, error) {
		id, err := util.ParseUUID(c.IssueID)
		if err != nil {
			return id, "", badChatCondition("issue_id must be a UUID")
		}
		var identifier string
		err = tx.QueryRow(ctx, "SELECT ws.issue_prefix||'-'||i.number FROM issue i JOIN workspace ws ON ws.id=i.workspace_id WHERE i.workspace_id=$1 AND i.id=$2", workspaceID, id).Scan(&identifier)
		if errors.Is(err, pgx.ErrNoRows) {
			return id, "", badChatCondition("unknown issue")
		}
		return id, identifier, err
	}
	var out ChatWakeupCondition
	switch c.Type {
	case "issue":
		id, identifier, err := issueRef()
		if err != nil {
			return nil, err
		}
		out = ChatWakeupCondition{Type: c.Type, IssueID: util.UUIDToString(id), Identifier: identifier, WakeOnBlocked: c.WakeOnBlocked}
		if err := normalizeChatIssueTarget(ctx, tx, workspaceID, c, &out, ""); err != nil {
			return nil, err
		}
	case "issues":
		if len(c.IssueIDs) == 0 {
			return nil, badChatCondition("issue_ids must list at least one issue")
		}
		if len(c.IssueIDs) > chatWakeupMaxWatchedIssues {
			return nil, badChatCondition(fmt.Sprintf("issue_ids is limited to %d issues", chatWakeupMaxWatchedIssues))
		}
		seen := make(map[string]struct{}, len(c.IssueIDs))
		ids := make([]string, 0, len(c.IssueIDs))
		identifiers := make([]string, 0, len(c.IssueIDs))
		for _, rawID := range c.IssueIDs {
			id, err := util.ParseUUID(strings.TrimSpace(rawID))
			if err != nil {
				return nil, badChatCondition("every issue_id in issue_ids must be a UUID")
			}
			normID := util.UUIDToString(id)
			if _, dup := seen[normID]; dup {
				continue
			}
			seen[normID] = struct{}{}
			var identifier string
			err = tx.QueryRow(ctx, "SELECT ws.issue_prefix||'-'||i.number FROM issue i JOIN workspace ws ON ws.id=i.workspace_id WHERE i.workspace_id=$1 AND i.id=$2", workspaceID, id).Scan(&identifier)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, badChatCondition("unknown issue in issue_ids")
			}
			if err != nil {
				return nil, err
			}
			ids = append(ids, normID)
			identifiers = append(identifiers, identifier)
		}
		out = ChatWakeupCondition{
			Type:          c.Type,
			IssueIDs:      ids,
			Identifiers:   identifiers,
			WakeOnBlocked: c.WakeOnBlocked,
		}
		if err := normalizeChatIssueTarget(ctx, tx, workspaceID, c, &out, "ready"); err != nil {
			return nil, err
		}
	case "children_done":
		if c.watches() {
			return nil, badChatCondition("repeat, coalesce_seconds, enters and leaves apply to issue and issues conditions")
		}
		id, identifier, err := issueRef()
		if err != nil {
			return nil, err
		}
		if c.Stage != nil && (*c.Stage < 1 || *c.Stage > 1000) {
			return nil, badChatCondition("stage must be a positive number")
		}
		out = ChatWakeupCondition{Type: c.Type, IssueID: util.UUIDToString(id), Identifier: identifier, Stage: c.Stage}
	case "pull_request":
		if c.watches() {
			return nil, badChatCondition("repeat, coalesce_seconds, enters and leaves apply to issue and issues conditions")
		}
		switch c.Event {
		case "merged", "closed":
		case "checks_finished":
			if s.Tasks == nil || !s.Tasks.PRSnapshotsEnabled {
				return nil, badChatCondition("PR checks cannot be watched on this server: GitHub check snapshots are not configured")
			}
		default:
			return nil, badChatCondition("event must be merged, closed or checks_finished")
		}
		repo, err := normalizePRTarget(ctx, tx, workspaceID, c.Repo, c.Number)
		var bad prTargetInputError
		if errors.As(err, &bad) {
			return nil, badChatCondition(bad.msg)
		}
		if err != nil {
			return nil, err
		}
		out = ChatWakeupCondition{Type: c.Type, Repo: repo, Number: c.Number, Event: c.Event}
	case "run":
		if c.watches() {
			return nil, badChatCondition("repeat, coalesce_seconds, enters and leaves apply to issue and issues conditions")
		}
		id, err := util.ParseUUID(c.TaskID)
		if err != nil {
			return nil, badChatCondition("task_id must be a UUID")
		}
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM agent_task_queue t JOIN agent a ON a.id=t.agent_id WHERE t.id=$1 AND a.workspace_id=$2)", id, workspaceID).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, badChatCondition("unknown run")
		}
		out = ChatWakeupCondition{Type: c.Type, TaskID: util.UUIDToString(id)}
	case "issue_reply":
		if c.watches() {
			return nil, badChatCondition("repeat, coalesce_seconds, enters and leaves apply to issue and issues conditions")
		}
		id, identifier, err := issueRef()
		if err != nil {
			return nil, err
		}
		out = ChatWakeupCondition{Type: c.Type, IssueID: util.UUIDToString(id), Identifier: identifier, Since: now.UTC().Format(time.RFC3339Nano)}
		if c.AuthorID != "" {
			author, err := util.ParseUUID(c.AuthorID)
			if err != nil {
				return nil, badChatCondition("author_id must be a member's user id")
			}
			var name string
			err = tx.QueryRow(ctx, `SELECT u.name FROM member m JOIN "user" u ON u.id=m.user_id WHERE m.workspace_id=$1 AND m.user_id=$2`, workspaceID, author).Scan(&name)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, badChatCondition("author_id is not a member of this workspace")
			}
			if err != nil {
				return nil, err
			}
			out.AuthorID, out.AuthorName = util.UUIDToString(author), name
		}
	default:
		return nil, badChatCondition("type must be issue, issues, children_done, pull_request, run or issue_reply")
	}
	normalized, _ := json.Marshal(out)
	return normalized, nil
}

// normalizeChatIssueTarget reads what an issue or issues condition waits for:
// a state, one status, or statuses to enter or leave, plus how it repeats and
// coalesces. defaultState applies when none is given.
func normalizeChatIssueTarget(ctx context.Context, tx pgx.Tx, workspaceID pgtype.UUID, c ChatWakeupCondition, out *ChatWakeupCondition, defaultState string) error {
	knownStatus := func(key string) error {
		if issuestatus.IsBuiltIn(key) {
			return nil
		}
		var ok bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM issue_status WHERE workspace_id=$1 AND key=$2)", workspaceID, key).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return badChatCondition(fmt.Sprintf("unknown status %q", key))
		}
		return nil
	}
	statusList := func(name string, keys []string) ([]string, error) {
		out := make([]string, 0, len(keys))
		for _, raw := range keys {
			key := strings.TrimSpace(raw)
			if key == "" || slices.Contains(out, key) {
				continue
			}
			if err := knownStatus(key); err != nil {
				return nil, err
			}
			out = append(out, key)
		}
		if len(out) > chatWakeupMaxStatusList {
			return nil, badChatCondition(fmt.Sprintf("%s is limited to %d statuses", name, chatWakeupMaxStatusList))
		}
		return out, nil
	}
	transitions := len(c.Enters) > 0 || len(c.Leaves) > 0
	switch {
	case c.Status != "" && c.State != "":
		return badChatCondition("use state or status, not both")
	case transitions && (c.Status != "" || c.State != ""):
		return badChatCondition("use enters/leaves or a state/status, not both")
	case transitions:
		var err error
		if out.Enters, err = statusList("enters", c.Enters); err != nil {
			return err
		}
		if out.Leaves, err = statusList("leaves", c.Leaves); err != nil {
			return err
		}
		if len(out.Enters) == 0 && len(out.Leaves) == 0 {
			return badChatCondition("enters or leaves must name a status")
		}
	case c.Status != "":
		if err := knownStatus(c.Status); err != nil {
			if errors.Is(err, ErrChatWakeupInput) {
				return badChatCondition("unknown status")
			}
			return err
		}
		out.Status = c.Status
	case c.State == "" && defaultState != "":
		out.State = defaultState
	case slices.Contains(chatWakeupIssueStates, c.State):
		out.State = c.State
	default:
		return badChatCondition("state must be ready, done, ended, in_review, blocked or settled, or pass a status key or enters/leaves")
	}
	out.Repeat = c.Repeat
	if c.CoalesceSeconds != nil && (*c.CoalesceSeconds < 0 || *c.CoalesceSeconds > chatWakeupMaxCoalesce) {
		return badChatCondition(fmt.Sprintf("coalesce_seconds must be between 0 and %d", chatWakeupMaxCoalesce))
	}
	out.CoalesceSeconds = c.CoalesceSeconds
	if out.watches() && out.CoalesceSeconds == nil {
		window := int32(chatWakeupDefaultCoalesce)
		out.CoalesceSeconds = &window
	}
	return nil
}

// chatConditionFiresOnChange reports whether facts already true at creation
// are ignored. Finished checks usually belong to the head the agent is about
// to replace, so a checks condition waits for a newer result.
func chatConditionFiresOnChange(raw []byte) bool {
	var c ChatWakeupCondition
	_ = json.Unmarshal(raw, &c)
	return c.Type == "pull_request" && c.Event == "checks_finished"
}

// evaluateChatCondition reports whether the condition holds, a fingerprint of
// the satisfying facts and what was observed, for the woken agent.
func (s *ChatWakeupService) evaluateChatCondition(ctx context.Context, tx pgx.Tx, q *db.Queries, w db.ChatWakeup) (bool, string, map[string]any, error) {
	var c ChatWakeupCondition
	if err := json.Unmarshal(w.Condition, &c); err != nil {
		return false, "", nil, err
	}
	switch c.Type {
	case "issue":
		var status string
		err := tx.QueryRow(ctx, "SELECT status FROM issue WHERE id=$1 AND workspace_id=$2", c.IssueID, w.WorkspaceID).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return true, "deleted", map[string]any{"issue": c.Identifier, "deleted": true}, nil
		}
		if err != nil {
			return false, "", nil, err
		}
		observed := map[string]any{"issue": c.Identifier, "status": status}
		// Stored single-issue conditions always carry a state or a status
		// key, so the shared matcher's empty-state default never applies.
		met, err := c.statusMatches(ctx, q, w.WorkspaceID, status)
		if err != nil {
			return false, "", nil, err
		}
		if !met && c.WakeOnBlocked && chatIssueStatusBlocked(status) {
			// Same early wake the multi-issue form offers: a blocked issue
			// usually waits on someone, so report it instead of waiting on.
			observed["trigger"] = "blocked"
			return true, "status:" + status, observed, nil
		}
		return met, "status:" + status, observed, nil
	case "issues":
		parsedIDs := make([]pgtype.UUID, 0, len(c.IssueIDs))
		for _, rawID := range c.IssueIDs {
			id, err := util.ParseUUID(rawID)
			if err != nil {
				return false, "", nil, err
			}
			parsedIDs = append(parsedIDs, id)
		}
		type watchedRow struct {
			identifier string
			title      string
			status     string
		}
		rows, err := tx.Query(ctx, `
			SELECT i.id, ws.issue_prefix||'-'||i.number, i.title, i.status
			FROM issue i
			JOIN workspace ws ON ws.id = i.workspace_id
			WHERE i.workspace_id = $1 AND i.id = ANY($2::uuid[])`,
			w.WorkspaceID, parsedIDs,
		)
		if err != nil {
			return false, "", nil, err
		}
		found := make(map[string]watchedRow, len(c.IssueIDs))
		for rows.Next() {
			var id pgtype.UUID
			var r watchedRow
			if err := rows.Scan(&id, &r.identifier, &r.title, &r.status); err != nil {
				rows.Close()
				return false, "", nil, err
			}
			found[util.UUIDToString(id)] = r
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return false, "", nil, err
		}

		items := make([]ChatWakeupIssueProgress, 0, len(c.IssueIDs))
		blockedItems := make([]map[string]any, 0)
		statusParts := make([]string, 0, len(c.IssueIDs))
		blockedParts := make([]string, 0)
		readyCount := 0
		for idx, rawID := range c.IssueIDs {
			fallbackIdent := rawID
			if idx < len(c.Identifiers) && c.Identifiers[idx] != "" {
				fallbackIdent = c.Identifiers[idx]
			}
			row, exists := found[rawID]
			if !exists {
				// Deleted issues count as satisfied so a wait does not hang forever.
				readyCount++
				statusParts = append(statusParts, rawID+":deleted")
				items = append(items, ChatWakeupIssueProgress{
					IssueID:    rawID,
					Identifier: fallbackIdent,
					Status:     "deleted",
					Satisfied:  true,
				})
				continue
			}
			satisfied, err := c.statusMatches(ctx, q, w.WorkspaceID, row.status)
			if err != nil {
				return false, "", nil, err
			}
			isBlocked := !satisfied && chatIssueStatusBlocked(row.status)
			if satisfied {
				readyCount++
			}
			if isBlocked {
				blockedItems = append(blockedItems, map[string]any{
					"issue_id":   rawID,
					"identifier": row.identifier,
					"title":      row.title,
					"status":     row.status,
				})
				blockedParts = append(blockedParts, rawID+":"+row.status)
			}
			statusParts = append(statusParts, rawID+":"+row.status)
			items = append(items, ChatWakeupIssueProgress{
				IssueID:    rawID,
				Identifier: row.identifier,
				Title:      row.title,
				Status:     row.status,
				Satisfied:  satisfied,
				Blocked:    isBlocked,
			})
		}

		total := len(c.IssueIDs)
		allSatisfied := total > 0 && readyCount == total
		earlyBlocked := c.WakeOnBlocked && len(blockedItems) > 0
		trigger := ""
		fingerprint := ""
		if allSatisfied {
			trigger = "all_ready"
			fingerprint = "issues:all:" + strings.Join(statusParts, ",")
		} else if earlyBlocked {
			trigger = "blocked"
			fingerprint = "issues:blocked:" + strings.Join(blockedParts, ",")
		}
		observed := map[string]any{
			"total":          total,
			"ready":          readyCount,
			"remaining":      total - readyCount,
			"trigger":        trigger,
			"blocked_issues": blockedItems,
			"items":          items,
		}
		return allSatisfied || earlyBlocked, fingerprint, observed, nil
	case "children_done":
		parent, err := util.ParseUUID(c.IssueID)
		if err != nil {
			return false, "", nil, err
		}
		children, err := loadSubIssues(ctx, tx, q, parent, w.WorkspaceID, pgtype.UUID{})
		if err != nil {
			return false, "", nil, err
		}
		met, fingerprint, observed := childrenDone(WakeupCondition{Stage: c.Stage}, children)
		observed["issue"] = c.Identifier
		return met, fingerprint, observed, nil
	case "pull_request":
		met, fingerprint, observed, err := evaluatePRTarget(ctx, tx, w.WorkspaceID, c.Repo, c.Number, c.Event)
		if errors.Is(err, errPRTargetMissing) || errors.Is(err, errPRTargetSnapshotPending) {
			return false, "", observed, errChatConditionPending{err.Error()}
		}
		return met, fingerprint, observed, err
	case "run":
		var status string
		var issueID pgtype.UUID
		err := tx.QueryRow(ctx, "SELECT status, issue_id FROM agent_task_queue WHERE id=$1", c.TaskID).Scan(&status, &issueID)
		if errors.Is(err, pgx.ErrNoRows) {
			return true, "deleted", map[string]any{"run": c.TaskID, "deleted": true}, nil
		}
		if err != nil {
			return false, "", nil, err
		}
		observed := map[string]any{"run": c.TaskID, "status": status}
		if issueID.Valid {
			observed["issue_id"] = util.UUIDToString(issueID)
		}
		return slices.Contains([]string{"completed", "failed", "cancelled"}, status), "run:" + status, observed, nil
	case "issue_reply":
		since, err := time.Parse(time.RFC3339Nano, c.Since)
		if err != nil {
			return false, "", nil, err
		}
		var commentID pgtype.UUID
		var authorName, content string
		err = tx.QueryRow(ctx, `SELECT c.id, COALESCE(u.name,''), left(c.content, 500)
			FROM comment c LEFT JOIN "user" u ON u.id=c.author_id
			WHERE c.issue_id=$1 AND c.workspace_id=$2 AND c.deleted_at IS NULL
			  AND c.author_type='member' AND c.created_at > $3
			  AND ($4::text = '' OR c.author_id::text = $4::text)
			ORDER BY c.created_at ASC LIMIT 1`, c.IssueID, w.WorkspaceID, since, c.AuthorID).Scan(&commentID, &authorName, &content)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, "", nil, nil
		}
		if err != nil {
			return false, "", nil, err
		}
		id := util.UUIDToString(commentID)
		return true, "comment:" + id, map[string]any{"issue": c.Identifier, "comment_id": id, "author": authorName, "excerpt": content}, nil
	}
	return false, "", nil, fmt.Errorf("unknown chat wakeup condition %q", c.Type)
}

// describeChatCondition renders a condition for the woken agent.
func describeChatCondition(raw []byte) string {
	var c ChatWakeupCondition
	if json.Unmarshal(raw, &c) != nil {
		return ""
	}
	switch c.Type {
	case "issue":
		desc := fmt.Sprintf("%s is %s", c.Identifier, strings.ReplaceAll(c.State, "_", " "))
		switch {
		case c.Status != "":
			desc = fmt.Sprintf("%s reaches status %s", c.Identifier, c.Status)
		case c.State == "settled":
			desc = fmt.Sprintf("%s settles (leaves backlog, todo and in_progress, or stays in_progress with nobody working on it)", c.Identifier)
		case len(c.Enters) > 0 || len(c.Leaves) > 0:
			desc = fmt.Sprintf("%s %s", c.Identifier, describeChatTransitions(c))
		}
		if c.WakeOnBlocked {
			desc += " (or it becomes blocked)"
		}
		return desc + describeChatWatchTiming(c)
	case "issues":
		target := strings.ReplaceAll(c.State, "_", " ")
		if c.Status != "" {
			target = "status " + c.Status
		} else if c.State == "" || c.State == "ready" {
			target = "in review, done, or closed"
		}
		list := strings.Join(c.Identifiers, ", ")
		desc := fmt.Sprintf("all %d issues (%s) are %s", len(c.IssueIDs), list, target)
		switch {
		case c.State == "settled":
			desc = fmt.Sprintf("any of %d issues (%s) settles (leaves backlog, todo and in_progress, or stays in_progress with nobody working on it)", len(c.IssueIDs), list)
		case len(c.Enters) > 0 || len(c.Leaves) > 0:
			desc = fmt.Sprintf("any of %d issues (%s) %s", len(c.IssueIDs), list, describeChatTransitions(c))
		}
		if c.WakeOnBlocked {
			desc += " (or any becomes blocked)"
		}
		return desc + describeChatWatchTiming(c)
	case "children_done":
		if c.Stage != nil {
			return fmt.Sprintf("the sub-issues of %s up to stage %d are closed", c.Identifier, *c.Stage)
		}
		return fmt.Sprintf("every sub-issue of %s is closed", c.Identifier)
	case "pull_request":
		event := map[string]string{"merged": "merges", "closed": "is merged or closed", "checks_finished": "finishes its checks"}[c.Event]
		return fmt.Sprintf("pull request %s#%d %s", c.Repo, c.Number, event)
	case "run":
		return fmt.Sprintf("run %s ends", c.TaskID)
	case "issue_reply":
		if c.AuthorName != "" {
			return fmt.Sprintf("%s replies on %s", c.AuthorName, c.Identifier)
		}
		return fmt.Sprintf("a person replies on %s", c.Identifier)
	}
	return c.Type
}

func describeChatTransitions(c ChatWakeupCondition) string {
	var parts []string
	if len(c.Enters) > 0 {
		parts = append(parts, "enters "+strings.Join(c.Enters, " or "))
	}
	if len(c.Leaves) > 0 {
		parts = append(parts, "leaves "+strings.Join(c.Leaves, " or "))
	}
	return strings.Join(parts, ", or ")
}

func describeChatWatchTiming(c ChatWakeupCondition) string {
	var parts []string
	if c.Repeat {
		parts = append(parts, "repeats until every watched issue is done or closed")
	}
	if c.CoalesceSeconds != nil && *c.CoalesceSeconds > 0 {
		parts = append(parts, fmt.Sprintf("changes within %ds wake once", *c.CoalesceSeconds))
	}
	if len(parts) == 0 {
		return ""
	}
	return "; " + strings.Join(parts, "; ")
}

// chatIssueStatusBlocked reports the statuses that wake an issue or issues
// condition early when it asks to wake on blocked.
func chatIssueStatusBlocked(status string) bool {
	return status == "blocked" || status == "awaiting_decision"
}

func chatConditionStatusMatches(
	ctx context.Context,
	q *db.Queries,
	workspaceID pgtype.UUID,
	status string,
	state string,
	exactStatus string,
) (bool, error) {
	if exactStatus != "" {
		return status == exactStatus, nil
	}
	category, err := issuestatus.CategoryWithError(ctx, q, workspaceID, status)
	if err != nil {
		return false, err
	}
	switch state {
	case "", "ready":
		return status == "in_review" || category == "done" || category == "closed", nil
	case "done":
		return category == "done", nil
	case "ended":
		return category == "done" || category == "closed", nil
	case "in_review", "blocked":
		return status == state, nil
	case "settled":
		// The status alone: an in_progress issue counts once nobody works on
		// it, which only the watch evaluation reads (chat_wakeup_watch.go).
		return !chatIssueStatusInMotion(status), nil
	default:
		return false, nil
	}
}

// statusMatches reports whether one watched issue's status is what the
// condition waits for. Leaving a status is a change, not a status, so a
// leaves-only condition never matches a status by itself.
func (c ChatWakeupCondition) statusMatches(ctx context.Context, q *db.Queries, workspaceID pgtype.UUID, status string) (bool, error) {
	if len(c.Enters) > 0 || len(c.Leaves) > 0 {
		return slices.Contains(c.Enters, status), nil
	}
	return chatConditionStatusMatches(ctx, q, workspaceID, status, c.State, c.Status)
}

// chatIssueStatusInMotion reports the statuses a settled wait does not count
// as settled by themselves: work not started yet, or under way.
func chatIssueStatusInMotion(status string) bool {
	return status == "backlog" || status == "todo" || status == "in_progress"
}

// ComputeChatWakeupProgress returns live readiness progress for an active
// multi-issue (or single-issue) conditional chat wakeup using a single batch
// query. Every principal passed (requester, agent owner, and viewer) must be
// allowed to see every watched issue's project; if any watched issue is in a
// private project any principal cannot see, progress is omitted (nil) so
// private titles and statuses are never leaked after access revocation.
func (s *ChatWakeupService) ComputeChatWakeupProgress(
	ctx context.Context,
	workspaceID pgtype.UUID,
	rawCondition []byte,
	principals ...pgtype.UUID,
) (*ChatWakeupProgress, error) {
	if len(rawCondition) == 0 || s.Tasks == nil || s.Tasks.TxStarter == nil {
		return nil, nil
	}
	var c ChatWakeupCondition
	if err := json.Unmarshal(rawCondition, &c); err != nil {
		return nil, nil
	}
	var ids []string
	var idents []string
	switch c.Type {
	case "issues":
		ids = c.IssueIDs
		idents = c.Identifiers
	case "issue":
		if c.IssueID == "" {
			return nil, nil
		}
		ids = []string{c.IssueID}
		idents = []string{c.Identifier}
	default:
		return nil, nil
	}
	if len(ids) == 0 {
		return nil, nil
	}

	parsedIDs := make([]pgtype.UUID, 0, len(ids))
	for _, rawID := range ids {
		parsed, err := util.ParseUUID(rawID)
		if err != nil {
			continue
		}
		parsedIDs = append(parsedIDs, parsed)
	}
	if len(parsedIDs) == 0 {
		return nil, nil
	}

	filteredPrincipals := make([]pgtype.UUID, 0, len(principals))
	for _, p := range principals {
		if p.Valid {
			filteredPrincipals = append(filteredPrincipals, p)
		}
	}
	var hidden projectaccess.Hidden
	if len(filteredPrincipals) > 0 {
		var err error
		hidden, err = projectaccess.ForPrincipals(ctx, s.Tasks.Queries, workspaceID, filteredPrincipals...)
		if err != nil {
			return nil, err
		}
	}

	type issueRow struct {
		identifier string
		title      string
		status     string
		projectID  pgtype.UUID
	}
	found := make(map[string]issueRow, len(parsedIDs))
	err := s.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		rows, err := tx.Query(ctx, `
			SELECT i.id, ws.issue_prefix||'-'||i.number, i.title, i.status, i.project_id
			FROM issue i
			JOIN workspace ws ON ws.id = i.workspace_id
			WHERE i.workspace_id = $1 AND i.id = ANY($2::uuid[])`,
			workspaceID, parsedIDs,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id pgtype.UUID
			var r issueRow
			if err := rows.Scan(&id, &r.identifier, &r.title, &r.status, &r.projectID); err != nil {
				return err
			}
			found[util.UUIDToString(id)] = r
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	if !hidden.Empty() {
		for _, r := range found {
			if r.projectID.Valid && !hidden.CanSeeProject(r.projectID) {
				return nil, nil
			}
		}
	}

	items := make([]ChatWakeupIssueProgress, 0, len(ids))
	ready := 0
	for idx, rawID := range ids {
		fallbackIdent := rawID
		if idx < len(idents) && idents[idx] != "" {
			fallbackIdent = idents[idx]
		}
		r, ok := found[rawID]
		if !ok {
			ready++
			items = append(items, ChatWakeupIssueProgress{
				IssueID:    rawID,
				Identifier: fallbackIdent,
				Status:     "deleted",
				Satisfied:  true,
			})
			continue
		}
		satisfied, err := c.statusMatches(ctx, s.Tasks.Queries, workspaceID, r.status)
		if err != nil {
			return nil, err
		}
		isBlocked := !satisfied && (r.status == "blocked" || r.status == "awaiting_decision")
		if satisfied {
			ready++
		}
		items = append(items, ChatWakeupIssueProgress{
			IssueID:    rawID,
			Identifier: r.identifier,
			Title:      r.title,
			Status:     r.status,
			Satisfied:  satisfied,
			Blocked:    isBlocked,
		})
	}
	return &ChatWakeupProgress{
		Ready: ready,
		Total: len(items),
		Items: items,
	}, nil
}
