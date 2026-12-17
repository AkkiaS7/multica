package handler

import (
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// redactHiddenMCPCallLogTargets clears the target, issue and summary of every
// log whose target the reader cannot see now: a private doc owned by someone
// else, an issue (or a comment's issue) in a private project the reader is not
// in, or a private project the reader is not in. Targets are resolved within
// the log's workspace. A target that no longer exists there, that the call
// never resolved (failed and denied calls), or whose kind is not checked here
// (such as a resource URI) is kept only on the reader's own logs, since it may
// have been private. Hiding a target also hides the error text, which can
// name it. The call itself (tool, status, client, time) stays, as a restricted
// run does in an agent's history.
//
// Logs are written once with the metadata the caller could see then, and the
// workspace view reads them by workspace, so visibility is decided here at
// read time.
func (h *Handler) redactHiddenMCPCallLogTargets(w http.ResponseWriter, r *http.Request, workspaceID string, rows []db.ListMCPCallLogsForUserInWorkspaceRow, logs []MCPCallLogResponse) bool {
	if len(rows) == 0 {
		return true
	}
	ctx := r.Context()
	wsUUID := parseUUID(workspaceID)
	viewerID := requestUserID(r)
	docViewer := h.docViewerID(r)

	parse := func(s string) (pgtype.UUID, bool) {
		id, err := uuid.Parse(s)
		if err != nil {
			return pgtype.UUID{}, false
		}
		return pgtype.UUID{Bytes: id, Valid: true}, true
	}

	var docIDs, issueIDs, projectIDs, commentIDs []pgtype.UUID
	seen := map[pgtype.UUID]bool{}
	add := func(list *[]pgtype.UUID, id pgtype.UUID) {
		if id.Valid && !seen[id] {
			seen[id] = true
			*list = append(*list, id)
		}
	}
	for _, row := range rows {
		switch row.TargetType {
		case "doc":
			if id, ok := parse(row.TargetID); ok {
				add(&docIDs, id)
			}
		case "project":
			if id, ok := parse(row.TargetID); ok {
				add(&projectIDs, id)
			}
		case "comment":
			if id, ok := parse(row.TargetID); ok {
				add(&commentIDs, id)
			}
		}
		add(&issueIDs, row.IssueID)
	}

	// commentIssue maps each comment target that still exists in this
	// workspace to its issue, whose visibility then decides the comment's.
	commentIssue := map[pgtype.UUID]pgtype.UUID{}
	if len(commentIDs) > 0 {
		comments, err := h.Queries.ListCommentIssueIDsInWorkspace(ctx, db.ListCommentIssueIDsInWorkspaceParams{WorkspaceID: wsUUID, Ids: commentIDs})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load MCP logs")
			return false
		}
		for _, c := range comments {
			commentIssue[c.ID] = c.IssueID
			add(&issueIDs, c.IssueID)
		}
	}

	hidden, ok := h.requestHiddenProjects(w, r, workspaceID)
	if !ok {
		return false
	}

	visibleDocs := map[pgtype.UUID]bool{}
	if len(docIDs) > 0 {
		docs, err := h.Queries.ListDocVisibilityByIDs(ctx, db.ListDocVisibilityByIDsParams{WorkspaceID: wsUUID, Ids: docIDs})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load MCP logs")
			return false
		}
		for _, d := range docs {
			visibleDocs[d.ID] = canAccessDoc(d.Visibility, d.OwnerID, docViewer)
		}
	}
	visibleIssues := map[pgtype.UUID]bool{}
	if len(issueIDs) > 0 {
		issues, err := h.Queries.ListIssueProjectIDsInWorkspace(ctx, db.ListIssueProjectIDsInWorkspaceParams{WorkspaceID: wsUUID, Ids: issueIDs})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to load MCP logs")
			return false
		}
		for _, is := range issues {
			visibleIssues[is.ID] = hidden.CanSeeProject(is.ProjectID)
		}
	}
	visibleProjects := map[pgtype.UUID]bool{}
	for _, id := range projectIDs {
		p, err := h.Queries.GetProjectInWorkspace(ctx, db.GetProjectInWorkspaceParams{ID: id, WorkspaceID: wsUUID})
		if err != nil {
			if isNotFound(err) {
				continue
			}
			writeError(w, http.StatusInternalServerError, "failed to load MCP logs")
			return false
		}
		visibleProjects[p.ID] = hidden.CanSeeProject(p.ID)
	}

	for i, row := range rows {
		own := viewerID != "" && uuidToString(row.UserID) == viewerID
		// visible reports whether the reader may see id; a missing entry is a
		// deleted target, visible only on the reader's own logs.
		visible := func(m map[pgtype.UUID]bool, id pgtype.UUID) bool {
			v, exists := m[id]
			if !exists {
				return own
			}
			return v
		}
		// A target whose visibility cannot be checked (a call that failed or
		// was denied before resolving it, so the log holds only what the
		// caller typed: an identifier, a project selector, a title) is shown
		// only on the reader's own logs.
		show := true
		switch row.TargetType {
		case "doc":
			if id, ok := parse(row.TargetID); ok {
				show = visible(visibleDocs, id)
			} else {
				show = own
			}
		case "project":
			if id, ok := parse(row.TargetID); ok {
				show = visible(visibleProjects, id)
			} else {
				show = own
			}
		case "issue":
			if !row.IssueID.Valid {
				show = own
			}
		case "comment":
			if id, ok := parse(row.TargetID); ok {
				if issueID, exists := commentIssue[id]; exists {
					show = visible(visibleIssues, issueID)
				} else {
					show = own
				}
			} else {
				// Not resolved to a comment (a failed or denied call): the
				// summary is what the caller wrote, whatever its issue.
				show = own
			}
		case "":
			// No target: the summary describes the request (a search
			// query, list filters, counts), not a workspace object.
		default:
			// Kinds not resolved here (a resource URI) cannot be checked.
			show = own
		}
		if show && row.IssueID.Valid {
			show = visible(visibleIssues, row.IssueID)
		}
		if show && !row.IssueID.Valid && row.IssueIdentifier != "" {
			show = own
		}
		if !show {
			logs[i].TargetID = ""
			logs[i].IssueID = nil
			logs[i].IssueIdentifier = ""
			logs[i].Summary = ""
			// Error text can name the target (a not-found selector).
			logs[i].ErrorMessage = ""
		}
	}
	return true
}

// mcpCallLogCommentVisible reports whether the reader may look up logs by
// comment_id: the comment must still exist (not deleted) in the workspace on
// an issue the reader can see, the same rule the list applies to comment
// targets. Otherwise the filter matches nothing.
func (h *Handler) mcpCallLogCommentVisible(w http.ResponseWriter, r *http.Request, workspaceID, commentID string) (visible, ok bool) {
	commentUUID, err := uuid.Parse(commentID)
	if err != nil {
		return false, true
	}
	comments, err := h.Queries.ListCommentIssueIDsInWorkspace(r.Context(), db.ListCommentIssueIDsInWorkspaceParams{
		WorkspaceID: parseUUID(workspaceID),
		Ids:         []pgtype.UUID{{Bytes: commentUUID, Valid: true}},
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load MCP logs")
		return false, false
	}
	if len(comments) == 0 {
		return false, true
	}
	comment := comments[0]
	hidden, ok := h.requestHiddenProjects(w, r, workspaceID)
	if !ok {
		return false, false
	}
	hiddenIssues, err := h.hiddenIssueIDs(r, hidden, []pgtype.UUID{comment.IssueID})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load MCP logs")
		return false, false
	}
	_, isHidden := hiddenIssues[comment.IssueID]
	return !isHidden, true
}
