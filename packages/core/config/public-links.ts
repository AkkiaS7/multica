/**
 * Operator-configurable public links and entry-point switches, delivered by
 * `/api/config` on self-hosted deployments. The server validates every value;
 * the client re-checks the shapes it renders into `href`s and commands so a
 * malformed or hostile value degrades to the official default instead of
 * reaching the DOM.
 */

export const OFFICIAL_DOCS_URL = "https://multica.ai/docs";
export const OFFICIAL_SUPPORT_EMAIL = "support@multica.ai";
export const OFFICIAL_FEEDBACK_URL = "https://github.com/multica-ai/multica/issues";
export const OFFICIAL_CLI_RELEASE_REPO = "multica-ai/multica";
export const OFFICIAL_CLI_INSTALL_SCRIPT_URL =
  "https://raw.githubusercontent.com/multica-ai/multica/main/scripts/install.sh";
export const OFFICIAL_CLI_INSTALL_PS1_URL =
  "https://raw.githubusercontent.com/multica-ai/multica/main/scripts/install.ps1";

export interface CliInstallSource {
  releaseRepo: string;
  scriptUrl: string;
  ps1Url: string;
}

export interface PublicLinks {
  /** Configured docs root: an absolute http(s) URL or a same-origin path. Empty = official docs. */
  docsUrl: string;
  /** Empty = official support address. */
  supportEmail: string;
  /** Empty = official issue tracker. */
  feedbackUrl: string;
  feedbackDisabled: boolean;
  officialLinksHidden: boolean;
  githubStarsDisabled: boolean;
  /** Null = official install scripts and release repository. */
  cliInstall: CliInstallSource | null;
}

export const DEFAULT_PUBLIC_LINKS: PublicLinks = {
  docsUrl: "",
  supportEmail: "",
  feedbackUrl: "",
  feedbackDisabled: false,
  officialLinksHidden: false,
  githubStarsDisabled: false,
  cliInstall: null,
};

const RELEASE_REPO_RE = /^[A-Za-z0-9][A-Za-z0-9-]{0,38}\/[A-Za-z0-9._-]{1,100}$/;
const EMAIL_RE = /^[A-Za-z0-9._%+-]{1,64}@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}$/;

function trimTrailingSlash(value: string): string {
  return value.trim().replace(/\/+$/, "");
}

/** Absolute http(s) URL without credentials, normalized; otherwise "". */
export function cleanHttpUrl(raw: string | undefined, httpsOnly = false): string {
  if (!raw) return "";
  const value = trimTrailingSlash(raw);
  let url: URL;
  try {
    url = new URL(value);
  } catch {
    return "";
  }
  const schemeOk = httpsOnly ? url.protocol === "https:" : url.protocol === "http:" || url.protocol === "https:";
  if (!schemeOk || !url.host || url.username || url.password) return "";
  return value;
}

/** A clean same-origin absolute path ("/docs"); protocol-relative and dot segments are rejected. */
function cleanSameOriginPath(raw: string): string {
  const value = trimTrailingSlash(raw);
  if (!value.startsWith("/") || value.startsWith("//") || /[\\?#]/.test(value) || value.includes("..")) {
    return "";
  }
  return value;
}

function cleanDocsUrl(raw: string | undefined): string {
  if (!raw) return "";
  return cleanHttpUrl(raw) || cleanSameOriginPath(raw);
}

/** Normalizes the `/api/config` fields into the shape the store keeps. */
export function publicLinksFromConfig(cfg: {
  docs_url?: string;
  support_email?: string;
  feedback_url?: string;
  feedback_disabled?: boolean;
  official_links_hidden?: boolean;
  github_stars_disabled?: boolean;
  cli_release_repo?: string;
  cli_install_script_url?: string;
  cli_install_ps1_url?: string;
}): PublicLinks {
  const supportEmail = cfg.support_email?.trim() ?? "";
  const releaseRepo = cfg.cli_release_repo?.trim() ?? "";
  const scriptUrl = cleanHttpUrl(cfg.cli_install_script_url, true);
  const ps1Url = cleanHttpUrl(cfg.cli_install_ps1_url, true);
  return {
    docsUrl: cleanDocsUrl(cfg.docs_url),
    supportEmail: EMAIL_RE.test(supportEmail) ? supportEmail : "",
    feedbackUrl: cleanHttpUrl(cfg.feedback_url),
    feedbackDisabled: cfg.feedback_disabled === true,
    officialLinksHidden: cfg.official_links_hidden === true,
    githubStarsDisabled: cfg.github_stars_disabled === true,
    // The three travel together; a partial set falls back to the official source.
    cliInstall:
      RELEASE_REPO_RE.test(releaseRepo) && scriptUrl && ps1Url
        ? { releaseRepo, scriptUrl, ps1Url }
        : null,
  };
}

/**
 * The docs root links should use. A same-origin path resolves against the
 * app origin (the web origin, or the configured app URL on desktop); without a
 * usable http(s) origin it falls back to the official docs.
 */
export function resolveDocsBaseUrl(docsUrl: string, appOrigin: string | null | undefined): string {
  if (!docsUrl) return OFFICIAL_DOCS_URL;
  if (!docsUrl.startsWith("/")) return docsUrl;
  const origin = cleanHttpUrl(appOrigin ?? undefined);
  if (!origin) return OFFICIAL_DOCS_URL;
  try {
    return `${new URL(origin).origin}${docsUrl}`;
  } catch {
    return OFFICIAL_DOCS_URL;
  }
}

export interface CliInstallCommands {
  macosLinux: string;
  windows: string;
}

/** Copyable install commands for the official source or a configured fork release. */
export function cliInstallCommands(source: CliInstallSource | null): CliInstallCommands {
  if (!source) {
    return {
      macosLinux: `curl -fsSL ${OFFICIAL_CLI_INSTALL_SCRIPT_URL} | bash`,
      windows: `irm ${OFFICIAL_CLI_INSTALL_PS1_URL} | iex`,
    };
  }
  return {
    macosLinux: `curl -fsSL ${source.scriptUrl} | MULTICA_RELEASE_REPO=${source.releaseRepo} bash`,
    windows: `$env:MULTICA_RELEASE_REPO="${source.releaseRepo}"; irm ${source.ps1Url} | iex`,
  };
}
