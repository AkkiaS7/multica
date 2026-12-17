package handler

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// The workspace view of MCP call logs hides the
// target of a call that the reader cannot see now, through the real Auth and
// workspace middleware the route runs behind.
func TestMCPCallLogsHideTargetsReaderCannotSee(t *testing.T) {
	ctx := context.Background()
	ws := dbfx.Workspace(t, "mcp log redaction", "mcp-log-redact-"+uuid.NewString())
	alice := dbfx.User(t, "Alice", "alice-mcplog-"+uuid.NewString()+"@example.test")
	admin := dbfx.User(t, "Admin", "admin-mcplog-"+uuid.NewString()+"@example.test")
	dbfx.Member(t, ws, alice, "member")
	dbfx.Member(t, ws, admin, "admin")
	reqAs := func(user, method, path string, body any) *http.Request {
		r := newRequestAs(user, method, path, body)
		r.Header.Set("X-Workspace-ID", ws)
		return r
	}

	// Alice's targets: a private doc, a workspace doc, a doc she deletes,
	// a private project she is in with an issue and a comment, and a doc that
	// was workspace when she read it and is private to her now.
	newDoc := func(title, vis string) string {
		var d DocResponse
		testutil.Call(t, testHandler.CreateDoc, reqAs(alice, "POST", "/api/docs", map[string]any{"title": title, "visibility": vis})).
			Want(http.StatusCreated).JSON(&d)
		t.Cleanup(func() {
			dbfx.Exec(t, "DELETE FROM doc_version WHERE doc_id=$1", d.ID)
			dbfx.Exec(t, "DELETE FROM doc WHERE id=$1", d.ID)
		})
		return d.ID
	}
	privDoc := newDoc("Alice private plan", "private")
	wsDoc := newDoc("Shared runbook", "workspace")
	gone := newDoc("Deleted private notes", "private")
	dbfx.Exec(t, "DELETE FROM doc WHERE id=$1", gone)
	reclaimed := newDoc("Later reclaimed", "workspace")
	dbfx.Exec(t, "UPDATE doc SET visibility='private', owner_id=$2 WHERE id=$1", reclaimed, alice)
	project := dbfx.Project(t, "Secret project", testutil.Cols{"workspace_id": ws, "visibility": "private"})
	dbfx.InsertNoID(t, "project_member", testutil.Cols{"workspace_id": ws, "project_id": project, "user_id": alice},
		"project_id = $1 AND user_id = $2", project, alice)
	issue := dbfx.Issue(t, "Secret issue", testutil.Cols{"workspace_id": ws, "project_id": project})

	comment := dbfx.Comment(t, issue, "secret comment", testutil.Cols{"workspace_id": ws, "author_id": alice})
	// An issue outside any private project, with a live comment and a deleted
	// one, and an issue in another workspace.
	openIssue := dbfx.Issue(t, "Open issue", testutil.Cols{"workspace_id": ws})
	liveComment := dbfx.Comment(t, openIssue, "live comment", testutil.Cols{"workspace_id": ws, "author_id": alice})
	goneComment := dbfx.Comment(t, openIssue, "deleted comment", testutil.Cols{"workspace_id": ws, "author_id": alice})
	dbfx.Exec(t, "DELETE FROM comment WHERE id=$1", goneComment)
	softComment := dbfx.Comment(t, openIssue, "soft-deleted comment", testutil.Cols{"workspace_id": ws, "author_id": alice})
	dbfx.Exec(t, "UPDATE comment SET deleted_at = now() WHERE id=$1", softComment)
	otherWS := dbfx.Workspace(t, "mcp log other", "mcp-log-other-"+uuid.NewString())
	otherIssue := dbfx.Issue(t, "Other workspace issue", testutil.Cols{"workspace_id": otherWS})

	type entry struct {
		tool, targetType, targetID, issueID, summary string
		adminSees                                    bool
		identifier, errMsg, status                   string
	}
	entries := []entry{
		// Failed or denied calls that never resolved their target.
		{tool: "get_issue", targetType: "issue", summary: "", identifier: "SEC-7", errMsg: "issue SEC-7 not found", status: "error"},
		{tool: "add_comment", targetType: "comment", summary: "secret reply", identifier: "SEC-7", errMsg: "denied", status: "denied"},
		{tool: "get_project_context", targetType: "project", summary: "Secret project", errMsg: `project "Secret project" not found`, status: "error"},
		{tool: "create_doc", targetType: "doc", summary: "Private plan title", errMsg: "failed", status: "error"},
		{"add_comment", "comment", comment, issue, "secret comment", false, "", "", ""},
		{"get_doc", "doc", privDoc, "", "Alice private plan", false, "", "", ""},
		{"get_doc", "doc", wsDoc, "", "Shared runbook", true, "", "", ""},
		{"get_doc", "doc", gone, "", "Deleted private notes", false, "", "", ""},
		{"get_doc", "doc", reclaimed, "", "Later reclaimed", false, "", "", ""},
		{"get_project_context", "project", project, "", "Secret project", false, "", "", ""},
		{"get_issue", "issue", issue, issue, "Secret issue", false, "", "", ""},
		{"create_comment", "comment", uuid.NewString(), issue, "comment body", false, "", "", ""},
		{"add_comment", "comment", liveComment, openIssue, "live comment", true, "", "", ""},
		{"add_comment", "comment", goneComment, openIssue, "deleted comment", false, "", "", ""},
		{"add_comment", "comment", softComment, openIssue, "soft-deleted comment", false, "", "", ""},
		// A comment call that failed before the comment was created still
		// records the (visible) issue it named.
		{tool: "add_comment", targetType: "comment", issueID: openIssue, summary: "unsent reply", errMsg: "failed", status: "error"},
		{"get_issue", "issue", otherIssue, otherIssue, "Other workspace issue", false, "", "", ""},
		{"resources/read", "resource", "multica://ws/docs/" + privDoc, "", "multica://ws/docs/" + privDoc, false, "", "", ""},
	}
	ids := map[string]entry{}
	for _, e := range entries {
		id := dbid.NewV7()
		var issueID = parseUUIDOrInvalid(e.issueID)
		status := e.status
		if status == "" {
			status = "ok"
		}
		if _, err := testHandler.Queries.InsertMCPCallLog(ctx, db.InsertMCPCallLogParams{
			ID: id, WorkspaceID: parseUUID(ws), UserID: parseUUID(alice), AuthType: "pat",
			TokenName: "t", TokenPrefix: "mul_x", ClientName: "client", ToolName: e.tool, ActionKind: "read",
			Status: status, TargetType: e.targetType, TargetID: e.targetID, IssueID: issueID, Summary: e.summary,
			IssueIdentifier: e.identifier, ErrorMessage: e.errMsg,
		}); err != nil {
			t.Fatal(err)
		}
		ids[uuidToString(id)] = e
	}
	t.Cleanup(func() { dbfx.Exec(t, "DELETE FROM mcp_call_log WHERE workspace_id=$1", ws) })

	list := func(user, scope string) []MCPCallLogResponse {
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": user, "exp": time.Now().Add(time.Hour).Unix()}).SignedString(auth.JWTSecret())
		if err != nil {
			t.Fatal(err)
		}
		req := testutil.WithHeaders(testutil.JSONRequest(http.MethodGet, "/api/mcp/logs?scope="+scope, nil),
			"X-Workspace-ID", ws, "Authorization", "Bearer "+token)
		serve := middleware.Auth(testHandler.Queries, nil, nil)(middleware.RequireWorkspaceMember(testHandler.Queries)(http.HandlerFunc(testHandler.ListMCPCallLogs)))
		var resp ListMCPCallLogsResponse
		testutil.Call(t, serve.ServeHTTP, req).Want(http.StatusOK).JSON(&resp)
		if len(resp.Logs) != len(entries) {
			t.Fatalf("%s logs = %d, want %d", scope, len(resp.Logs), len(entries))
		}
		return resp.Logs
	}

	for _, l := range list(admin, "workspace") {
		e := ids[l.ID]
		redacted := l.TargetID == "" && l.IssueID == nil && l.Summary == "" && l.IssueIdentifier == "" && l.ErrorMessage == ""
		if e.adminSees == redacted {
			t.Errorf("admin view of %s %s: target=%q issue=%v summary=%q, want visible=%v", e.tool, e.targetType, l.TargetID, l.IssueID, l.Summary, e.adminSees)
		}
		if l.ToolName != e.tool || l.Status == "" {
			t.Errorf("call metadata lost: %+v", l)
		}
	}
	// Alice still sees her own calls, including the deleted doc and the
	// failed ones.
	for _, l := range list(alice, "me") {
		e := ids[l.ID]
		if l.Summary != e.summary || l.TargetID != e.targetID || l.IssueIdentifier != e.identifier || l.ErrorMessage != e.errMsg {
			t.Errorf("own log %s %s redacted: %+v", l.ToolName, l.TargetType, l)
		}
	}
	// The comment_id filter matches nothing for a reader who cannot see the
	// comment, and still works for one who can.
	byComment := func(user, scope string, commentIDs ...string) int {
		target := comment
		if len(commentIDs) > 0 {
			target = commentIDs[0]
		}
		token, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": user, "exp": time.Now().Add(time.Hour).Unix()}).SignedString(auth.JWTSecret())
		req := testutil.WithHeaders(testutil.JSONRequest(http.MethodGet, "/api/mcp/logs?scope="+scope+"&comment_id="+target, nil),
			"X-Workspace-ID", ws, "Authorization", "Bearer "+token)
		serve := middleware.Auth(testHandler.Queries, nil, nil)(middleware.RequireWorkspaceMember(testHandler.Queries)(http.HandlerFunc(testHandler.ListMCPCallLogs)))
		var resp ListMCPCallLogsResponse
		testutil.Call(t, serve.ServeHTTP, req).Want(http.StatusOK).JSON(&resp)
		return len(resp.Logs)
	}
	if n := byComment(admin, "workspace"); n != 0 {
		t.Errorf("admin found %d logs by a hidden comment id", n)
	}
	if n := byComment(alice, "me"); n != 1 {
		t.Errorf("alice found %d logs by her comment id, want 1", n)
	}
	// The filter follows the list's rule: a deleted comment matches nothing,
	// while a live one on a visible issue still does.
	if n := byComment(admin, "workspace", softComment); n != 0 {
		t.Errorf("admin found %d logs by a soft-deleted comment id, want 0", n)
	}
	if n := byComment(admin, "workspace", liveComment); n != 1 {
		t.Errorf("admin found %d logs by a live comment id, want 1", n)
	}
}
