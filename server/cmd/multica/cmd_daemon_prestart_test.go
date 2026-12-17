//go:build !windows

package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon"
)

func TestRunConfigSetPrestartScript(t *testing.T) {
	home := t.TempDir()
	redirectTestHome(t, home)
	cmd := newConfigTestCmd()
	_ = cmd.Flags().Set("profile", "dev")
	stderr := captureStderr(t)
	defer stderr.restore()

	if err := runConfigSet(cmd, []string{"prestart_script", "~/.config/prestart.sh"}); err != nil {
		t.Fatalf("set prestart_script: %v", err)
	}
	cfg, err := cli.LoadCLIConfigForProfile("dev")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, ".config", "prestart.sh"); cfg.PrestartScript != want {
		t.Fatalf("prestart_script = %q, want %q", cfg.PrestartScript, want)
	}

	out, err := captureStdout(t, func() error { return runConfigShow(cmd, nil) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "prestart_script:") || !strings.Contains(out, cfg.PrestartScript) {
		t.Fatalf("config show missing prestart_script:\n%s", out)
	}

	if err := runConfigSet(cmd, []string{"prestart_script", ""}); err != nil {
		t.Fatalf("clear prestart_script: %v", err)
	}
	cfg, _ = cli.LoadCLIConfigForProfile("dev")
	if cfg.PrestartScript != "" {
		t.Fatalf("prestart_script after clear = %q", cfg.PrestartScript)
	}
	_ = stderr.read()
}

func TestNormalizePrestartScriptPathMakesRelativeAbsolute(t *testing.T) {
	got, err := normalizePrestartScriptPath("prestart.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(got) || filepath.Base(got) != "prestart.sh" {
		t.Fatalf("normalized = %q", got)
	}
}

func TestResolveDaemonPrestartScriptPrecedence(t *testing.T) {
	cfg := cli.CLIConfig{PrestartScript: "/from/config.sh"}
	t.Setenv(daemon.PrestartScriptEnv, "")
	if got := resolveDaemonPrestartScript(cfg); got != "/from/config.sh" {
		t.Fatalf("config fallback = %q", got)
	}
	t.Setenv(daemon.PrestartScriptEnv, "/from/env.sh")
	if got := resolveDaemonPrestartScript(cfg); got != "/from/env.sh" {
		t.Fatalf("env override = %q", got)
	}
}
