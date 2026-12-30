package handler

// Routing for member replies inside agent-started threads, and the stored
// routing inputs (reply_source, only_agent_ids) every routing path applies.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/dispatch"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// commentReplySourceThreadInput marks a reply typed into a thread's own input
// box. The web client sends it only when the author did not aim the reply at a
// specific comment (the comment's Reply action or a quoted selection), so the
// stored parent_id — the thread root — says where the reply lives, not whom it
// addresses.
const commentReplySourceThreadInput = "thread_input"

// parseCommentReplySource validates the optional reply_source field. Only
// replies can carry one; an unknown value is refused rather than stored, so a
// typo cannot silently fall back to parent-author routing.
func parseCommentReplySource(w http.ResponseWriter, raw *string, hasParent bool) (pgtype.Text, bool) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return pgtype.Text{}, true
	}
	if *raw != commentReplySourceThreadInput {
		writeError(w, http.StatusBadRequest, "invalid reply_source")
		return pgtype.Text{}, false
	}
	if !hasParent {
		writeError(w, http.StatusBadRequest, "reply_source requires parent_id")
		return pgtype.Text{}, false
	}
	return pgtype.Text{String: *raw, Valid: true}, true
}

// routeAgentThreadReplyToAssignee routes a member's plain reply (no agent,
// squad or member mention) inside a thread whose root an agent wrote. Such a
// root is usually a notice from another issue, a patrol or an automation, so
// the issue's owner — not the root's author — is who should act on the reply:
//
//   - a reply from the thread's input box wakes the assignee (the squad leader
//     for a squad assignee). Only an issue with no assignee at all falls back
//     to the replied-to agent; an assignee that cannot run (a member, Triage, an
//     unavailable agent) means nobody is woken, never an unrelated root author;
//   - a reply aimed at a member comment in that thread wakes the assignee as
//     well; previously it woke nobody.
//
// An agent assignee the member may not invoke starts nothing and is reported
// as a refused target, as the other implicit routes report it (MUL-11526).
//
// A deleted root or parent keeps only the thread's shape (#8296, #8323): a
// plain reply under it starts nothing, so such threads are not handled here
// and keep their existing routing. So are replies aimed at an agent comment
// (Reply action, quoted selection, or an API client without reply_source) and
// every reply in a member-started thread.
//
// A reply directly under an open agent question card is not handled here
// either: it continues the asking agent through the thread-parent route, as
// upstream routes replies under open questions (MUL-11773).
func (h *Handler) routeAgentThreadReplyToAssignee(ctx context.Context, issue db.Issue, parent *db.Comment, actorID string, opts commentTriggerComputeOptions) ([]commentAgentTrigger, []commentMentionTarget, bool) {
	if parent == nil || !parent.ID.Valid {
		return nil, nil, false
	}
	if parent.DeletedAt.Valid {
		return nil, nil, false
	}
	if isOpenAgentQuestion(parent) {
		return nil, nil, false
	}
	threadInput := opts.ReplySource == commentReplySourceThreadInput
	repliesToMember := parent.AuthorType == "member"
	if !threadInput && !repliesToMember {
		return nil, nil, false
	}
	// A parent without its own parent is the root; skip the lookup.
	root := *parent
	if parent.ParentID.Valid {
		var err error
		root, err = h.Queries.GetThreadRoot(ctx, db.GetThreadRootParams{
			CommentID:   parent.ID,
			WorkspaceID: issue.WorkspaceID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, false
		}
		if err != nil {
			// Fail closed: without the root it is unknown whether this rule
			// applies, and falling through would wake the parent's agent
			// author instead of the assignee. Starting nobody is the safe
			// outcome; a durable replay sees the read error and retries.
			slog.Warn("resolve thread root for reply routing failed", "issue_id", uuidToString(issue.ID), "parent_id", uuidToString(parent.ID), "error", err)
			return nil, nil, true
		}
	}
	if !root.ID.Valid || root.AuthorType != "agent" || root.DeletedAt.Valid {
		return nil, nil, false
	}
	if !issue.AssigneeType.Valid || !issue.AssigneeID.Valid {
		// No owner: a thread-input reply still reaches the agent it sits under;
		// a reply to a member comment keeps waking nobody.
		return nil, nil, repliesToMember
	}
	trigger, ok, refused := h.routeAssigneeFallback(ctx, issue, "member", actorID, opts)
	if refused {
		return nil, h.implicitRefusalTargets(ctx, issue, issue.AssigneeID, commentTriggerSourceIssueAssignee, actorID), true
	}
	if ok {
		return []commentAgentTrigger{trigger}, nil, true
	}
	return nil, nil, true
}

// isOpenAgentQuestion reports an agent question card that is still waiting
// for its answer: not answered, not dismissed and not deleted.
func isOpenAgentQuestion(c *db.Comment) bool {
	return c != nil && c.AuthorType == "agent" && c.Question != nil &&
		!c.QuestionAnsweredAt.Valid && !c.DeletedAt.Valid
}

// withStoredRouting copies a comment's stored routing inputs (reply_source,
// only_agent_ids) into the options. Every path that routes a stored comment —
// creation, edit, cancelled-batch retrigger, completion replay, edit preview —
// sets them through here, and computeCommentAgentTriggers applies both, so no
// path can route the comment without them.
func (o commentTriggerComputeOptions) withStoredRouting(c db.Comment) commentTriggerComputeOptions {
	o.ReplySource = c.ReplySource.String
	o.OnlyAgentIDs = c.OnlyAgentIds
	return o
}

// routeWithinOnlyAgents applies only_agent_ids to computeCommentAgentTriggers:
// it computes the routing without the limit, then drops every trigger for an
// agent outside the list. Explicit-mention targets are kept so their blocked
// outcomes still reach the author.
func (h *Handler) routeWithinOnlyAgents(ctx context.Context, issue db.Issue, content string, parentComment *db.Comment, actorType, actorID string, opts commentTriggerComputeOptions) ([]commentAgentTrigger, []commentMentionTarget) {
	only := opts.OnlyAgentIDs
	opts.OnlyAgentIDs = nil
	triggers, targets := h.computeCommentAgentTriggers(ctx, issue, content, parentComment, actorType, actorID, opts)
	allowed := make(map[string]struct{}, len(only))
	for _, id := range only {
		allowed[uuidToString(id)] = struct{}{}
	}
	filtered := make([]commentAgentTrigger, 0, len(triggers))
	for _, trigger := range triggers {
		if _, ok := allowed[uuidToString(trigger.Agent.ID)]; ok {
			filtered = append(filtered, trigger)
		}
	}
	return filtered, targets
}

// appendOnlyAgentOutcomes reports, for a comment limited by only_agent_ids,
// whether each named agent was actually started, so a resend can tell the
// author it did not reach the agent (for example after a reassignment). An
// agent the routing no longer selects is reported blocked/target_unavailable.
// Agents already reported as explicit mentions are not repeated.
func appendOnlyAgentOutcomes(outcomes []CommentTriggerOutcome, c db.Comment, enqueued map[string]commentEnqueueResult) []CommentTriggerOutcome {
	for _, id := range c.OnlyAgentIds {
		agentID := uuidToString(id)
		reported := false
		for _, o := range outcomes {
			if o.TargetType == "agent" && o.TargetID == agentID {
				reported = true
				break
			}
		}
		if reported {
			continue
		}
		outcome := CommentTriggerOutcome{TargetType: "agent", TargetID: agentID, Status: DispatchBlocked, ReasonCode: dispatch.ReasonTargetUnavailable}
		if res, ok := enqueued[agentID]; ok {
			outcome.Status, outcome.ReasonCode = res.status, res.reason
		}
		outcomes = append(outcomes, outcome)
	}
	return outcomes
}
