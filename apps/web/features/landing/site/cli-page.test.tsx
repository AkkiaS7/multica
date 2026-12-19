import { render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { configStore, DEFAULT_PUBLIC_LINKS } from "@multica/core/config";
import { CliPage } from "./cli-page";

vi.mock("./site-page", () => ({
  SitePage: ({ children }: { children: React.ReactNode }) => <>{children}</>,
  CtaBand: () => null,
}));
vi.mock("./demo/cli-visuals", () => ({ AgentSessionVisual: () => null, CliScene: () => null }));
vi.mock("../i18n", () => ({
  useLocale: () => ({ locale: "en" }),
  docsHrefForLocale: () => "/docs",
}));
vi.mock("./surface-kit", () => ({
  SurfaceHero: () => null,
  CheckList: () => null,
  CodeBlock: ({ variants }: { variants: { label: string; code: string }[] }) => (
    <ul>
      {variants.map((v) => (
        <li key={v.label}>
          <span>{v.label}</span>
          <code>{v.code}</code>
        </li>
      ))}
    </ul>
  ),
}));

afterEach(() => {
  configStore.getState().setPublicLinks(DEFAULT_PUBLIC_LINKS);
});

describe("CliPage install step", () => {
  it("shows the official installers and Homebrew by default", () => {
    render(<CliPage />);
    expect(
      screen.getByText(
        "curl -fsSL https://raw.githubusercontent.com/multica-ai/multica/main/scripts/install.sh | bash",
      ),
    ).toBeInTheDocument();
    expect(screen.getByText("brew install multica-ai/tap/multica")).toBeInTheDocument();
    expect(screen.getByText(/Homebrew works too/)).toBeInTheDocument();
  });

  it("uses the configured release source and drops the official tap", () => {
    const base = "https://raw.githubusercontent.com/example-org/multica/selfhost/scripts/";
    configStore.getState().setPublicLinks({
      ...DEFAULT_PUBLIC_LINKS,
      cliInstall: {
        releaseRepo: "example-org/multica",
        installRef: "selfhost",
        scriptUrl: `${base}install.sh`,
        ps1Url: `${base}install.ps1`,
      },
    });
    render(<CliPage />);
    expect(
      screen.getByText(
        `curl -fsSL ${base}install.sh | MULTICA_RELEASE_REPO=example-org/multica MULTICA_INSTALL_REF=selfhost bash`,
      ),
    ).toBeInTheDocument();
    expect(
      screen.getByText(
        `$env:MULTICA_RELEASE_REPO="example-org/multica"; $env:MULTICA_INSTALL_REF="selfhost"; irm ${base}install.ps1 | iex`,
      ),
    ).toBeInTheDocument();
    expect(screen.queryByText(/brew install/)).toBeNull();
    expect(screen.queryByText(/Homebrew/)).toBeNull();
  });
});
