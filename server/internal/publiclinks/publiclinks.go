// Package publiclinks resolves the operator-configurable public links and
// entry-point switches a self-hosted deployment exposes: the documentation
// root, the support email, the CLI install source, the feedback destination,
// and the switches that hide official community / commercial entry points.
//
// Every value is read from the environment on each call so operators can
// change them with a restart-free secret/config refresh, and every value
// falls back to the upstream default when unset or invalid, so a deployment
// that configures nothing behaves exactly as before.
package publiclinks

import (
	"net/url"
	"os"
	"regexp"
	"strings"
)

const (
	// OfficialDocsURL is the public Multica documentation root.
	OfficialDocsURL = "https://multica.ai/docs"
	// OfficialSupportEmail is the upstream support address.
	OfficialSupportEmail = "support@multica.ai"
	// SameOriginDocsPath is where the web frontend serves the docs site when
	// it proxies to a self-hosted docs service (DOCS_URL).
	SameOriginDocsPath = "/docs"

	defaultInstallRef = "main"
)

var (
	// GitHub owner names: alphanumerics and single hyphens, at most 39 chars.
	// Repository names: alphanumerics, '.', '_' and '-'.
	releaseRepoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$`)
	installRefPattern  = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)
	emailPattern       = regexp.MustCompile(`^[A-Za-z0-9._%+-]{1,64}@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}$`)
)

// envBool reports whether an env var is set to "true" or "1".
func envBool(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "true", "1":
		return true
	}
	return false
}

func trimURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

// httpURL returns raw normalized when it is an absolute http(s) URL with a
// host and no credentials, query, or fragment; otherwise "".
func httpURL(raw string) string {
	raw = trimURL(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return ""
	}
	return raw
}

// sameOriginPath returns raw when it is a clean absolute path ("/docs"),
// otherwise "". Protocol-relative values ("//host") are rejected.
func sameOriginPath(raw string) string {
	raw = trimURL(raw)
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") ||
		strings.ContainsAny(raw, "\\?#") || strings.Contains(raw, "..") {
		return ""
	}
	return raw
}

// appURL is the operator-configured frontend origin (MULTICA_APP_URL, then
// FRONTEND_ORIGIN), normalized.
func appURL() string {
	if v := httpURL(os.Getenv("MULTICA_APP_URL")); v != "" {
		return v
	}
	return httpURL(os.Getenv("FRONTEND_ORIGIN"))
}

// DocsURL is the documentation root clients should link to, or "" to keep
// the official docs.
//
//   - MULTICA_DOCS_URL, when it is an absolute http(s) URL or a same-origin
//     path such as "/docs", wins.
//   - Otherwise a configured DOCS_URL (the frontend proxies /docs to a
//     self-hosted docs service) implies the same-origin "/docs".
//
// A same-origin path is returned absolute when the frontend origin is known
// (MULTICA_APP_URL / FRONTEND_ORIGIN), so clients that are not served from
// that origin (desktop, CLI) can still open it.
func DocsURL() string {
	raw := strings.TrimSpace(os.Getenv("MULTICA_DOCS_URL"))
	var docs string
	if raw != "" {
		if v := httpURL(raw); v != "" {
			return v
		}
		docs = sameOriginPath(raw)
	}
	if docs == "" && strings.TrimSpace(os.Getenv("DOCS_URL")) != "" {
		docs = SameOriginDocsPath
	}
	if docs == "" {
		return ""
	}
	if app := appURL(); app != "" {
		return app + docs
	}
	return docs
}

// ResolvedDocsURL is the absolute documentation root for links the server
// writes itself (error messages, emails). It falls back to the official docs
// when the configured root is unset or cannot be made absolute.
func ResolvedDocsURL() string {
	if docs := DocsURL(); strings.HasPrefix(docs, "http://") || strings.HasPrefix(docs, "https://") {
		return docs
	}
	return OfficialDocsURL
}

// DocsPage joins a docs-relative page ("auth-tokens#rate-limits") onto
// ResolvedDocsURL.
func DocsPage(page string) string {
	return ResolvedDocsURL() + "/" + strings.TrimLeft(page, "/")
}

// ConfiguredSupportEmail is MULTICA_SUPPORT_EMAIL when it is a plain, valid
// address, otherwise "".
func ConfiguredSupportEmail() string {
	v := strings.TrimSpace(os.Getenv("MULTICA_SUPPORT_EMAIL"))
	if v == "" || !emailPattern.MatchString(v) {
		return ""
	}
	return v
}

// SupportEmail is the support address used in server-written copy.
func SupportEmail() string {
	if v := ConfiguredSupportEmail(); v != "" {
		return v
	}
	return OfficialSupportEmail
}

// CLIInstall describes where the CLI install commands fetch from. The zero
// value means "use the official source".
type CLIInstall struct {
	ReleaseRepo string
	ScriptURL   string
	PS1URL      string
}

// ValidReleaseRepo reports whether repo is a GitHub "<owner>/<repo>" name.
func ValidReleaseRepo(repo string) bool {
	if !releaseRepoPattern.MatchString(repo) {
		return false
	}
	name := repo[strings.Index(repo, "/")+1:]
	return name != "." && name != ".."
}

// ValidInstallRef reports whether ref is a safe branch or tag name.
func ValidInstallRef(ref string) bool {
	return installRefPattern.MatchString(ref) && !strings.Contains(ref, "..") &&
		!strings.HasPrefix(ref, "/") && !strings.HasPrefix(ref, "-")
}

// CLIInstallSource reads MULTICA_CLI_RELEASE_REPO and MULTICA_CLI_INSTALL_REF.
// Both are validated because clients paste them into shell commands; an
// invalid value yields the zero value (official source).
func CLIInstallSource() CLIInstall {
	repo := strings.TrimSpace(os.Getenv("MULTICA_CLI_RELEASE_REPO"))
	if repo == "" || !ValidReleaseRepo(repo) {
		return CLIInstall{}
	}
	ref := strings.TrimSpace(os.Getenv("MULTICA_CLI_INSTALL_REF"))
	if ref == "" {
		ref = defaultInstallRef
	}
	if !ValidInstallRef(ref) {
		return CLIInstall{}
	}
	base := "https://raw.githubusercontent.com/" + repo + "/" + ref + "/scripts/"
	return CLIInstall{
		ReleaseRepo: repo,
		ScriptURL:   base + "install.sh",
		PS1URL:      base + "install.ps1",
	}
}

// FeedbackURL is MULTICA_FEEDBACK_URL when it is an absolute http(s) URL.
func FeedbackURL() string {
	return httpURL(os.Getenv("MULTICA_FEEDBACK_URL"))
}

// FeedbackDisabled mirrors MULTICA_FEEDBACK_DISABLED.
func FeedbackDisabled() bool { return envBool("MULTICA_FEEDBACK_DISABLED") }

// OfficialLinksHidden mirrors MULTICA_HIDE_OFFICIAL_LINKS: hide the official
// pricing, download, changelog and community (Discord) entry points.
func OfficialLinksHidden() bool { return envBool("MULTICA_HIDE_OFFICIAL_LINKS") }

// GitHubStarsDisabled mirrors MULTICA_GITHUB_STARS_DISABLED: clients must not
// query the GitHub API for the star count and hide the star prompts.
func GitHubStarsDisabled() bool { return envBool("MULTICA_GITHUB_STARS_DISABLED") }
