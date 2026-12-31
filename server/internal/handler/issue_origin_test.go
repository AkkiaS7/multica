package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/testutil"
)

// TestIssueOriginChannels covers how IssueResponse.Origin is derived for each
// creation path, read through both the list (one batched query for the page)
// and the detail endpoint, and which identifiers each reader may see.
func TestIssueOriginChannels(t *testing.T) {
	f := newPrivateProjectFixture(t)
	marker := fmt.Sprintf("origin%d", time.Now().UnixNano())
	runtimeID := handlerTestRuntimeID(t)
	agentID := createHandlerTestAgent(t, marker+"-lead", []byte("[]"))
	otherAgentID := createHandlerTestAgent(t, marker+"-other", []byte("[]"))

	// Every fixture issue lives in this project, so the list can be filtered to
	// exactly them.
	listProject := dbfx.Project(t, marker+" list project")
	chatProject := dbfx.Project(t, marker+" chat project")

	session := func(cols testutil.Cols) string {
		return dbfx.ChatSession(t, agentID, cols)
	}
	task := func(agent string, cols testutil.Cols) string {
		base := testutil.Cols{"runtime_id": runtimeID, "status": "completed"}
		for k, v := range cols {
			base[k] = v
		}
		return dbfx.Task(t, agent, base)
	}
	issue := func(name string, cols testutil.Cols) string {
		base := testutil.Cols{"project_id": listProject, "creator_type": "agent", "creator_id": agentID}
		for k, v := range cols {
			base[k] = v
		}
		return dbfx.Issue(t, marker+" "+name, base)
	}
	agentCreated := func(name string, taskID string, cols testutil.Cols) string {
		base := testutil.Cols{"origin_type": "agent_create", "origin_id": taskID}
		for k, v := range cols {
			base[k] = v
		}
		return issue(name, base)
	}

	projectChat := session(testutil.Cols{"project_id": chatProject, "is_project_main": true})
	projectChannel := session(testutil.Cols{"project_id": chatProject, "is_project_main": true, "is_project_channel": true})
	privateChannel := session(testutil.Cols{"project_id": f.projectID, "is_project_main": true, "is_project_channel": true})
	plainChat := session(testutil.Cols{"project_id": chatProject})

	parent := agentCreated("project chat parent", task(agentID, testutil.Cols{"chat_session_id": projectChat, "trigger_evidence_kind": "chat"}), nil)

	type want struct {
		typ, channel, projectID, sessionID string
	}
	cases := []struct {
		name string
		id   string
		want want
	}{
		{"manual", issue("manual", testutil.Cols{"creator_type": "member", "creator_id": testUserID}),
			want{channel: "manual"}},
		{"agent without origin", issue("agent without origin", nil),
			want{channel: "unknown"}},
		{"project chat", parent,
			want{typ: "agent_create", channel: "project_chat", projectID: chatProject}},
		{"project channel", agentCreated("project channel", task(agentID, testutil.Cols{"chat_session_id": projectChannel}), nil),
			want{typ: "agent_create", channel: "project_channel", projectID: chatProject, sessionID: projectChannel}},
		{"private chat with project context", agentCreated("plain chat", task(agentID, testutil.Cols{"chat_session_id": plainChat}), nil),
			want{typ: "agent_create", channel: "chat"}},
		{"deleted chat", agentCreated("deleted chat", task(agentID, testutil.Cols{"chat_session_id": "00000000-0000-7000-8000-0000000000aa"}), nil),
			want{typ: "agent_create", channel: "unknown"}},
		// A sub-issue reports its own create call, not its parent's channel.
		{"sub-issue from issue run", agentCreated("sub-issue", task(agentID, testutil.Cols{"issue_id": parent}), testutil.Cols{"parent_issue_id": parent}),
			want{typ: "agent_create", channel: "issue_run"}},
		// An autopilot running as a project chat turn names both the chat and
		// its run; it is reported as automation, without the session.
		{"autopilot run in a project chat", agentCreated("autopilot chat turn", task(agentID, testutil.Cols{"chat_session_id": projectChat, "autopilot_run_id": "00000000-0000-7000-8000-0000000000ac"}), nil),
			want{typ: "agent_create", channel: "autopilot"}},
		{"autopilot run in a project channel", agentCreated("autopilot channel turn", task(agentID, testutil.Cols{"chat_session_id": projectChannel, "autopilot_run_id": "00000000-0000-7000-8000-0000000000ad"}), nil),
			want{typ: "agent_create", channel: "autopilot"}},
		{"task of another agent", agentCreated("foreign task", task(otherAgentID, testutil.Cols{"chat_session_id": projectChat}), nil),
			want{typ: "agent_create", channel: "unknown"}},
		{"autopilot", issue("autopilot", testutil.Cols{"creator_type": "member", "creator_id": testUserID, "origin_type": "autopilot", "origin_id": "00000000-0000-7000-8000-0000000000ab"}),
			want{typ: "autopilot", channel: "autopilot"}},
		{"im", issue("im", testutil.Cols{"creator_type": "member", "creator_id": testUserID, "origin_type": "lark_chat", "origin_id": projectChat}),
			want{typ: "lark_chat", channel: "im"}},
	}

	check := func(t *testing.T, label string, got *IssueOriginResponse, w want) {
		t.Helper()
		if got == nil {
			t.Fatalf("%s: origin missing", label)
		}
		if got.Type != w.typ || got.Channel != w.channel || got.ProjectID != w.projectID || got.ChatSessionID != w.sessionID {
			t.Fatalf("%s: origin = %+v, want %+v", label, *got, w)
		}
	}

	var list struct {
		Issues []IssueResponse `json:"issues"`
	}
	testutil.Call(t, testHandler.ListIssues, newRequest("GET", "/api/issues?limit=100&project_id="+listProject, nil)).Want(http.StatusOK).JSON(&list)
	byID := map[string]IssueResponse{}
	for _, row := range list.Issues {
		byID[row.ID] = row
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row, ok := byID[tc.id]
			if !ok {
				t.Fatalf("issue %s missing from list", tc.id)
			}
			check(t, "list", row.Origin, tc.want)

			var detail IssueResponse
			testutil.Call(t, testHandler.GetIssue, withURLParam(newRequest("GET", "/api/issues/"+tc.id, nil), "id", tc.id)).Want(http.StatusOK).JSON(&detail)
			check(t, "detail", detail.Origin, tc.want)
		})
	}

	t.Run("channel in a private project", func(t *testing.T) {
		id := agentCreated("private channel", task(agentID, testutil.Cols{"chat_session_id": privateChannel}), nil)
		var insider IssueResponse
		testutil.Call(t, testHandler.GetIssue, withURLParam(newRequestAs(f.insider, "GET", "/api/issues/"+id, nil), "id", id)).Want(http.StatusOK).JSON(&insider)
		check(t, "insider", insider.Origin, want{typ: "agent_create", channel: "project_channel", projectID: f.projectID, sessionID: privateChannel})

		var outsider IssueResponse
		testutil.Call(t, testHandler.GetIssue, withURLParam(newRequestAs(f.outsider, "GET", "/api/issues/"+id, nil), "id", id)).Want(http.StatusOK).JSON(&outsider)
		check(t, "outsider", outsider.Origin, want{typ: "agent_create", channel: "project_channel"})
	})

	t.Run("fields projection", func(t *testing.T) {
		raw := testutil.Call(t, testHandler.GetIssue, withURLParam(newRequest("GET", "/api/issues/"+parent+"?fields=id,title", nil), "id", parent)).Want(http.StatusOK).Body
		var m map[string]any
		if err := json.Unmarshal(raw.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		if _, ok := m["origin"]; ok {
			t.Fatalf("origin returned without being asked for: %v", m)
		}
		raw = testutil.Call(t, testHandler.GetIssue, withURLParam(newRequest("GET", "/api/issues/"+parent+"?fields=id,origin", nil), "id", parent)).Want(http.StatusOK).Body
		m = nil
		if err := json.Unmarshal(raw.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		origin, _ := m["origin"].(map[string]any)
		if origin["channel"] != "project_chat" {
			t.Fatalf("fields=origin: %v", m)
		}

		var list struct {
			Issues []map[string]any `json:"issues"`
		}
		testutil.Call(t, testHandler.ListIssues, newRequest("GET", "/api/issues?limit=100&fields=id,origin&project_id="+listProject, nil)).Want(http.StatusOK).JSON(&list)
		if len(list.Issues) == 0 {
			t.Fatal("empty list")
		}
		for _, row := range list.Issues {
			if _, ok := row["origin"].(map[string]any); !ok {
				t.Fatalf("list fields=origin row without origin: %v", row)
			}
		}
	})
}
