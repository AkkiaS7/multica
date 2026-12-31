package handler

import (
	"context"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Issue creation channels reported in IssueResponse.Origin.Channel.
const (
	// issueOriginManual: a member created the issue directly (web, desktop or
	// a CLI call made with a member's own credentials).
	issueOriginManual = "manual"
	// issueOriginProjectChat: an agent created it during a turn of a
	// project's lead chat.
	issueOriginProjectChat = "project_chat"
	// issueOriginProjectChannel: an agent created it while answering a
	// project's public discussion channel.
	issueOriginProjectChannel = "project_channel"
	// issueOriginChat: an agent created it during a turn of any other chat.
	issueOriginChat = "chat"
	// issueOriginIssueRun: an agent created it while running on another
	// issue, e.g. a sub-issue split off by the parent's assignee.
	issueOriginIssueRun = "issue_run"
	// issueOriginAutopilot: an autopilot created it, or an agent did during
	// an autopilot run.
	issueOriginAutopilot = "autopilot"
	// issueOriginQuickCreate: the quick-create flow created it.
	issueOriginQuickCreate = "quick_create"
	// issueOriginIM: an external messaging integration's /issue command
	// created it; Type names which one.
	issueOriginIM = "im"
	// issueOriginUnknown: the facts the channel is derived from are gone (a
	// deleted chat, a task that cannot be resolved) or never existed.
	issueOriginUnknown = "unknown"
)

// IssueOriginResponse says how an issue was created. It is derived on read
// from issue.origin_type / origin_id and the creating task, never stored, and
// never inherited: a sub-issue reports the channel of its own create call, so
// one an agent splits off during an issue run is "issue_run" even when the
// parent came from a project chat.
//
// Identifiers are only given where every reader of the issue may follow them:
// ChatSessionID only for a project's public discussion channel (every other
// chat, including each member's own project chat, is readable by its creator
// alone) and ProjectID only for project chats and channels the reader can
// see. No task ids and no chat content are included.
type IssueOriginResponse struct {
	// Type is issue.origin_type verbatim, omitted when the column is NULL.
	Type          string `json:"type,omitempty"`
	Channel       string `json:"channel"`
	ProjectID     string `json:"project_id,omitempty"`
	ChatSessionID string `json:"chat_session_id,omitempty"`
}

// issueOriginKey is what issueOrigins needs to know about each issue. The list
// row does not carry origin_type, so the origin itself is always read by
// ListIssueOriginFacts.
type issueOriginKey struct {
	ID          pgtype.UUID
	CreatorType string
}

// issueOrigins derives the creation origin of every issue in keys with one
// query, keyed by issue id string. It returns nil when that query fails, so a
// caller leaves Origin out rather than report "manual" for an issue whose
// origin could not be read.
func (h *Handler) issueOrigins(ctx context.Context, wsID pgtype.UUID, hidden projectaccess.Hidden, keys []issueOriginKey) map[string]*IssueOriginResponse {
	if len(keys) == 0 {
		return map[string]*IssueOriginResponse{}
	}
	ids := make([]pgtype.UUID, len(keys))
	for i, k := range keys {
		ids[i] = k.ID
	}
	rows, err := h.Queries.ListIssueOriginFacts(ctx, db.ListIssueOriginFactsParams{
		WorkspaceID: wsID,
		IssueIds:    ids,
	})
	if err != nil {
		slog.Warn("ListIssueOriginFacts failed", "workspace_id", uuidToString(wsID), "error", err)
		return nil
	}
	return issueOriginsFromFacts(rows, keys, hidden)
}

// issueOriginsFromFacts is issueOrigins for facts already read. Every key with
// an origin_type must have its row in rows.
func issueOriginsFromFacts(rows []db.ListIssueOriginFactsRow, keys []issueOriginKey, hidden projectaccess.Hidden) map[string]*IssueOriginResponse {
	facts := make(map[string]db.ListIssueOriginFactsRow, len(rows))
	for _, r := range rows {
		facts[uuidToString(r.IssueID)] = r
	}
	out := make(map[string]*IssueOriginResponse, len(keys))
	for _, k := range keys {
		id := uuidToString(k.ID)
		if row, ok := facts[id]; ok {
			out[id] = issueOriginFromFacts(row, hidden)
			continue
		}
		out[id] = issueOriginWithoutFacts(k.CreatorType)
	}
	return out
}

// issueOriginWithoutFacts is the origin of an issue whose origin_type is NULL.
// An agent's create always stamps its task (agent_create) when it runs inside
// one, so an agent-created issue without an origin has no channel to report.
func issueOriginWithoutFacts(creatorType string) *IssueOriginResponse {
	if creatorType == "member" {
		return &IssueOriginResponse{Channel: issueOriginManual}
	}
	return &IssueOriginResponse{Channel: issueOriginUnknown}
}

func issueOriginFromFacts(row db.ListIssueOriginFactsRow, hidden projectaccess.Hidden) *IssueOriginResponse {
	originType := row.OriginType.String
	origin := &IssueOriginResponse{Type: originType, Channel: issueOriginUnknown}
	switch {
	case originType == "autopilot":
		origin.Channel = issueOriginAutopilot
	case originType == "quick_create":
		origin.Channel = issueOriginQuickCreate
	case strings.HasSuffix(originType, "_chat"):
		// lark_chat, slack_chat, ...: origin_id is the integration's private
		// chat session, which is not exposed.
		origin.Channel = issueOriginIM
	case originType == "agent_create":
		fillAgentCreateOrigin(origin, row, hidden)
	}
	return origin
}

func fillAgentCreateOrigin(origin *IssueOriginResponse, row db.ListIssueOriginFactsRow, hidden projectaccess.Hidden) {
	switch {
	case !row.TaskID.Valid:
		// The creating task cannot be resolved: unknown.
	case row.TaskAutopilotRunID.Valid:
		// Checked before the chat: an autopilot can run as a turn of a
		// project's lead chat, and that task names both. It is automation,
		// not someone talking in the chat, so no session is reported.
		origin.Channel = issueOriginAutopilot
	case row.TaskChatSessionID.Valid:
		if !row.SessionID.Valid {
			// The chat was deleted; what kind it was is gone with it.
			return
		}
		switch {
		case row.SessionIsProjectChannel:
			origin.Channel = issueOriginProjectChannel
			origin.ChatSessionID = uuidToString(row.SessionID)
		case row.SessionIsProjectMain:
			origin.Channel = issueOriginProjectChat
		default:
			origin.Channel = issueOriginChat
			return
		}
		if row.SessionProjectID.Valid && hidden.CanSeeProject(row.SessionProjectID) {
			origin.ProjectID = uuidToString(row.SessionProjectID)
		} else {
			// A channel in a project the reader cannot see is not followed.
			origin.ChatSessionID = ""
		}
	case row.TaskIssueID.Valid:
		origin.Channel = issueOriginIssueRun
	}
}
