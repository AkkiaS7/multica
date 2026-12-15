package handler

import (
	"context"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// A run that ends without posting a comment gets its final output posted for
// it (TaskService.CompleteTaskWithTransition). That report is the run's reply,
// so it is routed the way the run's own comment would have been: a squad
// worker's report reaches its leader, in direct handoff mode as a hand-back to
// the leader. Mentions quoted in the report start nothing (see
// commentTriggerComputeOptions.IsRunFallback).

// dispatchRunFallbackComment routes the report a completion just synthesized.
// The run is already terminal, so its originator comes from the task itself,
// as a live run's CLI comment would get it from its task token.
func (h *Handler) dispatchRunFallbackComment(ctx context.Context, task *db.AgentTaskQueue, comment *db.Comment) {
	if task == nil || comment == nil || !comment.IsRunFallback || comment.SourceTaskID != task.ID {
		return
	}
	issue, err := h.Queries.GetIssue(ctx, comment.IssueID)
	if err != nil {
		return
	}
	var parent *db.Comment
	if comment.ParentID.Valid {
		if row, err := h.Queries.GetCommentInWorkspace(ctx, db.GetCommentInWorkspaceParams{
			ID:          comment.ParentID,
			WorkspaceID: issue.WorkspaceID,
		}); err == nil {
			parent = &row
		}
	}
	// The no-agent-route result is a hint for the agent that posts a comment
	// from a live run; this run has ended, so there is nobody to tell.
	_, _ = h.triggerTasksForComment(ctx, issue, *comment, parent, "agent", uuidToString(comment.AuthorID), uuidToString(task.OriginatorUserID), nil, commentSteerRequest{})
}

// runCommentMentions is the mentions a comment routes by. A synthesized run
// report routes by none.
func runCommentMentions(content string, opts commentTriggerComputeOptions) []util.Mention {
	if opts.IsRunFallback {
		return nil
	}
	return util.ParseMentions(content)
}

// commentHandoffAuthor is directSquadHandoffAuthor, except that a run report
// of the leader agent's worker run in its own direct squad speaks as that
// member: its hand-back to the leader is recorded like any member's.
func (h *Handler) commentHandoffAuthor(ctx context.Context, issue db.Issue, actorType, actorID string, opts commentTriggerComputeOptions) *squadHandoffAuthor {
	author := h.directSquadHandoffAuthor(ctx, issue, actorType, actorID, opts.AuthoringTaskID)
	if author != nil || !opts.IsRunFallback || actorType != "agent" ||
		!issue.AssigneeType.Valid || issue.AssigneeType.String != "squad" {
		return author
	}
	squad, err := h.Queries.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{ID: issue.AssigneeID, WorkspaceID: issue.WorkspaceID})
	if err != nil || squad.ArchivedAt.Valid || squad.HandoffMode != service.SquadHandoffModeDirect ||
		uuidToString(squad.LeaderID) != actorID || !h.isSquadWorkerTask(ctx, issue.ID, squad, opts.AuthoringTaskID) {
		return nil
	}
	return &squadHandoffAuthor{squad: squad, agentID: squad.LeaderID}
}

// isSquadWorkerTask reports whether taskID is a worker (non-leader) run of
// this squad on the issue — the run a leader agent's report must come from to
// wake itself as leader.
func (h *Handler) isSquadWorkerTask(ctx context.Context, issueID pgtype.UUID, squad db.Squad, taskID pgtype.UUID) bool {
	if !taskID.Valid {
		return false
	}
	task, err := h.Queries.GetAgentTask(ctx, taskID)
	return err == nil && task.IssueID == issueID && task.AgentID == squad.LeaderID &&
		!task.IsLeaderTask && task.SquadID == squad.ID
}
