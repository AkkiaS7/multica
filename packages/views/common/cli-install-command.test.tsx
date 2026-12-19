import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it } from "vitest";
import { configStore, DEFAULT_PUBLIC_LINKS } from "@multica/core/config";
import {
  CLI_INSTALL_COMMANDS,
  CliInstallCommand,
} from "./cli-install-command";

const LABELS = {
  group: "Choose your platform",
  macosLinux: "macOS / Linux",
  windows: "Windows",
};

function renderSwitch() {
  return render(
    <CliInstallCommand labels={LABELS}>
      {(command) => <code>{command}</code>}
    </CliInstallCommand>,
  );
}

describe("CliInstallCommand", () => {
  it("defaults to the macOS / Linux installer", () => {
    renderSwitch();

    expect(
      screen.getByRole("tablist", { name: LABELS.group }),
    ).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "macOS / Linux" })).toHaveAttribute(
      "aria-selected",
      "true",
    );
    expect(
      screen.getByText(CLI_INSTALL_COMMANDS.macosLinux),
    ).toBeInTheDocument();
    expect(screen.queryByText(CLI_INSTALL_COMMANDS.windows)).toBeNull();
  });

  it("hands the Windows command to the row when that tab is picked", async () => {
    const user = userEvent.setup();
    renderSwitch();

    await user.click(screen.getByRole("tab", { name: "Windows" }));

    expect(screen.getByRole("tab", { name: "Windows" })).toHaveAttribute(
      "aria-selected",
      "true",
    );
    expect(screen.getByText(CLI_INSTALL_COMMANDS.windows)).toBeInTheDocument();
    expect(screen.queryByText(CLI_INSTALL_COMMANDS.macosLinux)).toBeNull();
  });

  // A real tablist: arrow keys move between platforms without a click.
  it("switches platform with the arrow keys", async () => {
    const user = userEvent.setup();
    renderSwitch();

    await user.click(screen.getByRole("tab", { name: "macOS / Linux" }));
    await user.keyboard("{ArrowRight}");

    expect(screen.getByText(CLI_INSTALL_COMMANDS.windows)).toBeInTheDocument();
  });
});

describe("CliInstallCommand with a configured release repository", () => {
  afterEach(() => {
    configStore.getState().setPublicLinks(DEFAULT_PUBLIC_LINKS);
  });

  it("renders install commands for the configured source", async () => {
    configStore.getState().setPublicLinks({
      ...DEFAULT_PUBLIC_LINKS,
      cliInstall: {
        releaseRepo: "example-org/multica",
        installRef: "main",
        scriptUrl: "https://raw.githubusercontent.com/example-org/multica/main/scripts/install.sh",
        ps1Url: "https://raw.githubusercontent.com/example-org/multica/main/scripts/install.ps1",
      },
    });
    renderSwitch();

    expect(
      screen.getByText(
        "curl -fsSL https://raw.githubusercontent.com/example-org/multica/main/scripts/install.sh | MULTICA_RELEASE_REPO=example-org/multica bash",
      ),
    ).toBeInTheDocument();
    await userEvent.click(screen.getByRole("tab", { name: "Windows" }));
    expect(
      screen.getByText(
        '$env:MULTICA_RELEASE_REPO="example-org/multica"; irm https://raw.githubusercontent.com/example-org/multica/main/scripts/install.ps1 | iex',
      ),
    ).toBeInTheDocument();
  });
});
