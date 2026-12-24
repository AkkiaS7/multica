package handler

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// DispatchSynthesizedCommentTriggers runs the comment trigger pipeline for a
// comment TaskService wrote from a run's final output. No request carried that
// comment, so without this an @mention in it would be saved but wake nobody.
//
// A comment with an explicit @agent / @squad mention is routed exactly like
// the same comment posted by the agent, including self-mention suppression and
// the fallback for refused mentions. That also means A and B mentioning each
// other in their final outputs is no more bounded here than it is for posted
// comments.
//
// Fork divergence: a run's final report (is_run_fallback) without such a
// mention is still routed by the implicit routes, like the comment the run did
// not post, so a squad worker's report reaches its leader (in direct handoff
// mode as a hand-back). Any other synthesized comment without an agent or
// squad mention starts nobody.
func (h *Handler) DispatchSynthesizedCommentTriggers(ctx context.Context, issue db.Issue, comment db.Comment) {
	if isNoteComment(comment.Content) {
		return
	}
	if !comment.IsRunFallback && !hasAgentOrSquadMention(util.ParseMentions(comment.Content)) {
		return
	}
	var parentComment *db.Comment
	if comment.ParentID.Valid {
		parent, err := h.Queries.GetCommentInWorkspace(ctx, db.GetCommentInWorkspaceParams{
			ID:          comment.ParentID,
			WorkspaceID: issue.WorkspaceID,
		})
		switch {
		case err == nil:
			parentComment = &parent
		case !errors.Is(err, pgx.ErrNoRows):
			// The parent decides whether refused mentions fall back to a guest
			// squad's leader. Routing without it could wake the assigned
			// squad's leader instead, so start nobody.
			slog.Error("synthesized comment trigger: load parent comment failed",
				"issue_id", uuidToString(issue.ID),
				"comment_id", uuidToString(comment.ID),
				"parent_id", uuidToString(comment.ParentID),
				"error", err)
			return
		}
	}
	// As for a posted agent comment, the human at the top of the trigger chain
	// authorizes the mentions. A chain with no human stays empty (MUL-3963).
	originatorUserID := uuidToString(h.TaskService.ResolveOriginatorFromTriggerComment(ctx, issue.WorkspaceID, comment.ID))
	h.triggerTasksForComment(ctx, issue, comment, parentComment, "agent", uuidToString(comment.AuthorID), originatorUserID, nil, commentSteerRequest{})
}
