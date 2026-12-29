package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/realtime"
	dbfx "github.com/multica-ai/multica/server/internal/testutil"
)

// A full personal access token bound to workspace A
// must not reach workspace B or account-level resources through routes that
// resolve the workspace themselves (invitations, share links) or have none
// (token management, profile, integration bindings, billing). It keeps its own
// renewal and the reads that describe itself.
func TestWorkspaceBoundPATStaysInsideItsWorkspace(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	ctx := context.Background()
	fx := dbfx.New(testPool, testWorkspaceID, testUserID)

	email := "bound-pat-" + uuid.NewString()[:8] + "@example.test"
	user := fx.User(t, "Bound PAT User", email)
	wsA := fx.Workspace(t, "Bound PAT A", "bound-pat-a-"+uuid.NewString()[:8])
	wsB := fx.Workspace(t, "Bound PAT B", "bound-pat-b-"+uuid.NewString()[:8])
	wsC := fx.Workspace(t, "Bound PAT C", "bound-pat-c-"+uuid.NewString()[:8])
	fx.Member(t, wsA, user, "owner")
	fx.Member(t, wsB, user, "owner")
	inviter := fx.User(t, "Bound PAT Inviter", "bound-pat-inviter-"+uuid.NewString()[:8]+"@example.test")
	fx.Member(t, wsC, inviter, "owner")
	invitation := fx.Insert(t, "workspace_invitation", dbfx.Cols{
		"workspace_id":    wsC,
		"inviter_id":      inviter,
		"invitee_email":   email,
		"invitee_user_id": user,
		"role":            "member",
	})

	router, _ := NewRouterWithOptions(testPool, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil, RouterOptions{})

	boundA := mintNamedScopedPATDirect(t, user, "bound-a", nil, wsA)
	boundB := mintNamedScopedPATDirect(t, user, "bound-b", nil, wsB)
	unbound := mintNamedScopedPATDirect(t, user, "unbound", nil, "")
	tokenID := func(name string) string {
		var id string
		fx.QueryRow(t, `SELECT id FROM personal_access_token WHERE user_id = $1 AND name = $2`, user, name).Scan(&id)
		return id
	}
	boundAID, boundBID := tokenID("bound-a"), tokenID("bound-b")
	_ = boundB

	do := func(token, method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Account-level and self-resolving routes refuse the bound token.
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/invitations", nil},
		{http.MethodGet, "/api/invitations/" + invitation, nil},
		{http.MethodPost, "/api/invitations/" + invitation + "/accept", nil},
		{http.MethodPost, "/api/invitations/" + invitation + "/decline", nil},
		{http.MethodPost, "/api/share-links/join", map[string]any{"token": "x"}},
		{http.MethodGet, "/api/tokens", nil},
		{http.MethodPost, "/api/tokens", map[string]any{"name": "minted"}},
		{http.MethodDelete, "/api/tokens/" + boundBID, nil},
		{http.MethodDelete, "/api/tokens/" + boundAID, nil},
		{http.MethodPatch, "/api/me", map[string]any{"name": "renamed"}},
		{http.MethodPost, "/api/me/layout-tour/seen", nil},
		{http.MethodGet, "/api/me/desktop-clients", nil},
		{http.MethodPost, "/api/me/browser-push", map[string]any{}},
		{http.MethodGet, "/api/me/two-factor", nil},
		{http.MethodPost, "/api/me/two-factor/disable", map[string]any{}},
		{http.MethodPost, "/api/workspaces", map[string]any{"name": "New", "slug": "bound-pat-new-" + uuid.NewString()[:8]}},
		{http.MethodPost, "/api/lark/binding/redeem", map[string]any{"token": "x"}},
		{http.MethodGet, "/api/integrations/composio/connections", nil},
		{http.MethodGet, "/api/oauth/mcp/grants", nil},
		{http.MethodGet, "/api/cloud-billing/balance", nil},
		{http.MethodPost, "/api/cli-token", nil},
		{http.MethodPost, "/api/cli-login-code", map[string]any{}},
		{http.MethodPost, "/api/feedback", map[string]any{"message": "from a bound token", "workspace_id": wsB}},
	} {
		rec := do(boundA, tc.method, tc.path, tc.body)
		if rec.Code != http.StatusForbidden {
			t.Errorf("bound PAT %s %s: status = %d, want 403 (body: %s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Nothing changed behind the refusals.
	if n := fx.Count(t, `SELECT count(*) FROM workspace_invitation WHERE id = $1 AND status = 'pending'`, invitation); n != 1 {
		t.Fatalf("invitation left pending = %d, want 1", n)
	}
	if n := fx.Count(t, `SELECT count(*) FROM member WHERE workspace_id = $1 AND user_id = $2`, wsC, user); n != 0 {
		t.Fatalf("bound PAT joined workspace C (%d memberships)", n)
	}
	if n := fx.Count(t, `SELECT count(*) FROM personal_access_token WHERE user_id = $1 AND revoked = FALSE`, user); n != 3 {
		t.Fatalf("active tokens = %d, want 3 (none revoked)", n)
	}
	if n := fx.Count(t, `SELECT count(*) FROM "user" WHERE id = $1 AND name = 'renamed'`, user); n != 0 {
		t.Fatal("bound PAT renamed the account")
	}

	// The bound token still reads itself and renews itself.
	if rec := do(boundA, http.MethodGet, "/api/me", nil); rec.Code != http.StatusOK {
		t.Fatalf("bound PAT GET /api/me: %d %s", rec.Code, rec.Body.String())
	}
	rec := do(boundA, http.MethodGet, "/api/workspaces", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bound PAT GET /api/workspaces: %d %s", rec.Code, rec.Body.String())
	}
	var workspaces []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &workspaces); err != nil || len(workspaces) != 1 || workspaces[0].ID != wsA {
		t.Fatalf("bound PAT workspaces = %s, want only %s", rec.Body.String(), wsA)
	}
	if _, err := testPool.Exec(ctx, `UPDATE personal_access_token SET expires_at = now() + interval '1 day' WHERE id = $1`, boundAID); err != nil {
		t.Fatalf("shorten expiry: %v", err)
	}
	rec = do(boundA, http.MethodPost, "/api/tokens/current/renew", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("bound PAT renew: %d %s", rec.Code, rec.Body.String())
	}
	var renewed struct {
		Renewed bool `json:"renewed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &renewed); err != nil || !renewed.Renewed {
		t.Fatalf("bound PAT renew body = %s, want renewed", rec.Body.String())
	}

	// Inside its workspace the bound token works as before.
	req := httptest.NewRequest(http.MethodGet, "/api/workspaces/"+wsA+"/members", nil)
	req.Header.Set("Authorization", "Bearer "+boundA)
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bound PAT in its workspace: %d %s", rec.Code, rec.Body.String())
	}

	// The cross-workspace unread summary lists only the bound workspace, and
	// the account-wide auto-archive answer is refused.
	fx.Insert(t, "inbox_item", dbfx.Cols{"workspace_id": wsA, "recipient_type": "member", "recipient_id": user, "type": "mentioned", "title": "a"})
	fx.Insert(t, "inbox_item", dbfx.Cols{"workspace_id": wsB, "recipient_type": "member", "recipient_id": user, "type": "mentioned", "title": "b"})
	for _, ws := range []string{wsA, wsB} {
		fx.InsertNoID(t, "notification_preference", dbfx.Cols{"workspace_id": ws, "user_id": user, "preferences": `{"auto_archive_prompt": true}`},
			"workspace_id = $1 AND user_id = $2", ws, user)
	}
	doIn := func(token, ws, method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-ID", ws)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	summary := func(token string) map[string]bool {
		t.Helper()
		rec := doIn(token, wsA, http.MethodGet, "/api/inbox/unread-summary", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("unread summary: %d %s", rec.Code, rec.Body.String())
		}
		var rows []struct {
			WorkspaceID string `json:"workspace_id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
			t.Fatalf("decode summary: %v", err)
		}
		got := map[string]bool{}
		for _, row := range rows {
			got[row.WorkspaceID] = true
		}
		return got
	}
	if got := summary(boundA); !got[wsA] || got[wsB] || len(got) != 1 {
		t.Errorf("bound PAT unread summary = %v, want only %s", got, wsA)
	}
	if got := summary(unbound); !got[wsA] || !got[wsB] {
		t.Errorf("unbound PAT unread summary = %v, want both workspaces", got)
	}
	if rec := doIn(boundA, wsA, http.MethodPost, "/api/notification-preferences/auto-archive-prompt", map[string]any{"preferences": map[string]any{"auto_archive_on_comment": "muted"}}); rec.Code != http.StatusForbidden {
		t.Errorf("bound PAT auto-archive prompt: %d %s, want 403", rec.Code, rec.Body.String())
	}
	if n := fx.Count(t, `SELECT count(*) FROM notification_preference WHERE user_id = $1 AND preferences ? 'auto_archive_prompt'`, user); n != 2 {
		t.Errorf("pending auto-archive prompts = %d, want 2 (unchanged)", n)
	}

	// An unbound token keeps account-level access.
	for _, path := range []string{"/api/tokens", "/api/invitations"} {
		if rec := do(unbound, http.MethodGet, path, nil); rec.Code != http.StatusOK {
			t.Errorf("unbound PAT GET %s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
}

// CloudFront signed cookies cover the whole CDN
// domain (every workspace's objects), so a workspace-bound PAT never gets
// them, while a browser session still does.
func TestWorkspaceBoundPATGetsNoCloudFrontCookies(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	t.Setenv("CLOUDFRONT_KEY_PAIR_ID", "KTEST")
	t.Setenv("CLOUDFRONT_DOMAIN", "cdn.example.test")
	t.Setenv("COOKIE_DOMAIN", ".example.test")
	t.Setenv("CLOUDFRONT_PRIVATE_KEY_SECRET", "")
	t.Setenv("CLOUDFRONT_PRIVATE_KEY", base64.StdEncoding.EncodeToString(pemKey))

	fx := dbfx.New(testPool, testWorkspaceID, testUserID)
	email := "bound-pat-cf-" + uuid.NewString()[:8] + "@example.test"
	user := fx.User(t, "Bound PAT CF", email)
	wsA := fx.Workspace(t, "Bound PAT CF A", "bound-pat-cf-"+uuid.NewString()[:8])
	fx.Member(t, wsA, user, "owner")
	router, _ := NewRouterWithOptions(testPool, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil, RouterOptions{})

	bound := mintNamedScopedPATDirect(t, user, "bound-cf", nil, wsA)
	unbound := mintNamedScopedPATDirect(t, user, "unbound-cf", nil, "")
	session, err := generateTestJWT(user, email, "Bound PAT CF")
	if err != nil {
		t.Fatal(err)
	}
	hasCFCookie := func(token string) bool {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/me", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/me: %d %s", rec.Code, rec.Body.String())
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == "CloudFront-Policy" {
				return true
			}
		}
		return false
	}
	if hasCFCookie(bound) {
		t.Error("workspace-bound PAT received CloudFront cookies")
	}
	if !hasCFCookie(unbound) {
		t.Error("unbound PAT did not receive CloudFront cookies")
	}
	if !hasCFCookie(session) {
		t.Error("session did not receive CloudFront cookies")
	}
}
