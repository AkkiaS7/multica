package handler

import (
	"context"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// A run that ends without posting a comment gets its final output posted for
// it (TaskService.CompleteTaskWithTransition), marked is_run_fallback and
// dispatched through DispatchSynthesizedCommentTriggers. That report is the
// run's reply, so it is routed the way the run's own comment would have been:
// a squad worker's report reaches its leader, in direct handoff mode as a
// hand-back to the leader. The helpers below judge such a report by the exact
// run that wrote it.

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
