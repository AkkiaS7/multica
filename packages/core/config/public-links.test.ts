// @vitest-environment node
import { describe, expect, it } from "vitest";
import { AppConfigSchema } from "../api/schemas";
import {
  cliInstallCommands,
  DEFAULT_PUBLIC_LINKS,
  OFFICIAL_DOCS_URL,
  publicLinksFromConfig,
  resolveDocsBaseUrl,
} from "./public-links";

const FORK_SOURCE = {
  cli_release_repo: "example-org/multica",
  cli_install_script_url: "https://raw.githubusercontent.com/example-org/multica/main/scripts/install.sh",
  cli_install_ps1_url: "https://raw.githubusercontent.com/example-org/multica/main/scripts/install.ps1",
};

describe("publicLinksFromConfig", () => {
  it("keeps the official defaults when the server sends nothing", () => {
    expect(publicLinksFromConfig(AppConfigSchema.parse({}))).toEqual(DEFAULT_PUBLIC_LINKS);
  });

  it("reads every configured field", () => {
    const links = publicLinksFromConfig(
      AppConfigSchema.parse({
        docs_url: "https://docs.example.com/docs/",
        support_email: "help@example.com",
        feedback_url: "https://tracker.example.com/new",
        feedback_disabled: true,
        official_links_hidden: true,
        github_stars_disabled: true,
        ...FORK_SOURCE,
      }),
    );
    expect(links).toEqual({
      docsUrl: "https://docs.example.com/docs",
      supportEmail: "help@example.com",
      feedbackUrl: "https://tracker.example.com/new",
      feedbackDisabled: true,
      officialLinksHidden: true,
      githubStarsDisabled: true,
      cliInstall: {
        releaseRepo: "example-org/multica",
        scriptUrl: FORK_SOURCE.cli_install_script_url,
        ps1Url: FORK_SOURCE.cli_install_ps1_url,
      },
    });
  });

  it("accepts a same-origin docs path", () => {
    expect(publicLinksFromConfig({ docs_url: "/docs" }).docsUrl).toBe("/docs");
  });

  it.each([
    "javascript:alert(1)",
    "//evil.example.com/docs",
    "/docs/../admin",
    "/docs?x=1",
    "https://user:pass@docs.example.com",
    "docs",
  ])("drops the unsafe docs root %s", (docs_url) => {
    expect(publicLinksFromConfig({ docs_url }).docsUrl).toBe("");
  });

  it("drops malformed support email and feedback URLs", () => {
    const links = publicLinksFromConfig({
      support_email: "not-an-email",
      feedback_url: "javascript:alert(1)",
    });
    expect(links.supportEmail).toBe("");
    expect(links.feedbackUrl).toBe("");
  });

  it("falls back to the official CLI source for a partial or invalid set", () => {
    expect(publicLinksFromConfig({ cli_release_repo: FORK_SOURCE.cli_release_repo }).cliInstall).toBeNull();
    expect(
      publicLinksFromConfig({ ...FORK_SOURCE, cli_release_repo: "bad repo; rm -rf /" }).cliInstall,
    ).toBeNull();
    expect(
      publicLinksFromConfig({
        ...FORK_SOURCE,
        cli_install_script_url: "http://raw.githubusercontent.com/example-org/multica/main/scripts/install.sh",
      }).cliInstall,
    ).toBeNull();
  });

  it("ignores non-boolean switches", () => {
    const parsed = AppConfigSchema.parse({ official_links_hidden: "true", github_stars_disabled: 1 });
    const links = publicLinksFromConfig(parsed);
    expect(links.officialLinksHidden).toBe(false);
    expect(links.githubStarsDisabled).toBe(false);
  });
});

describe("resolveDocsBaseUrl", () => {
  it("uses the official docs when nothing is configured", () => {
    expect(resolveDocsBaseUrl("", "https://app.example.com")).toBe(OFFICIAL_DOCS_URL);
  });

  it("keeps an absolute configured root", () => {
    expect(resolveDocsBaseUrl("https://docs.example.com/docs", null)).toBe(
      "https://docs.example.com/docs",
    );
  });

  it("resolves a same-origin path against the app origin", () => {
    expect(resolveDocsBaseUrl("/docs", "https://app.example.com/")).toBe(
      "https://app.example.com/docs",
    );
  });

  it.each([null, "file://", "app://local"])(
    "falls back to the official docs without an http(s) origin (%s)",
    (origin) => {
      expect(resolveDocsBaseUrl("/docs", origin)).toBe(OFFICIAL_DOCS_URL);
    },
  );
});

describe("cliInstallCommands", () => {
  it("returns the official commands by default", () => {
    expect(cliInstallCommands(null)).toEqual({
      macosLinux:
        "curl -fsSL https://raw.githubusercontent.com/multica-ai/multica/main/scripts/install.sh | bash",
      windows: "irm https://raw.githubusercontent.com/multica-ai/multica/main/scripts/install.ps1 | iex",
    });
  });

  it("points both commands at a configured release repository", () => {
    const links = publicLinksFromConfig(FORK_SOURCE);
    expect(cliInstallCommands(links.cliInstall)).toEqual({
      macosLinux: `curl -fsSL ${FORK_SOURCE.cli_install_script_url} | MULTICA_RELEASE_REPO=example-org/multica bash`,
      windows: `$env:MULTICA_RELEASE_REPO="example-org/multica"; irm ${FORK_SOURCE.cli_install_ps1_url} | iex`,
    });
  });
});
