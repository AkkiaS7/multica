package middleware

import "net/http"

// A personal access token bound to a workspace acts only inside that
// workspace. Workspace-scoped routes enforce this in buildMiddleware, and
// handlers that resolve the workspace from a resource row check
// patBoundToOtherWorkspace. Account-level routes have no workspace to compare
// against: invitations and share links join another workspace, the token
// routes list and revoke the user's other credentials, and the profile,
// onboarding, integration bindings and billing belong to the person across
// all their workspaces. RejectWorkspaceBoundPAT guards those routes, so a
// token bound to workspace A can never reach workspace B or account-wide
// state through them.
//
// Bound tokens keep the reads that only describe themselves: GET /api/me,
// GET /api/workspaces (already filtered to the bound workspace) and
// POST /api/tokens/current/renew (the credential extending its own expiry).

const errWorkspaceBoundPATAccountRoute = "workspace-scoped tokens cannot access account-level resources"

// RejectWorkspaceBoundPAT refuses requests authenticated by a workspace-bound
// personal access token. Unbound tokens, sessions and other credentials pass
// through unchanged.
func RejectWorkspaceBoundPAT(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if IsWorkspaceBoundPAT(r) {
			writeError(w, http.StatusForbidden, errWorkspaceBoundPATAccountRoute)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// IsWorkspaceBoundPAT reports whether r was authenticated by a personal access
// token bound to a workspace.
func IsWorkspaceBoundPAT(r *http.Request) bool {
	pat, ok := PersonalAccessTokenFromContext(r.Context())
	return ok && pat.WorkspaceID != ""
}
