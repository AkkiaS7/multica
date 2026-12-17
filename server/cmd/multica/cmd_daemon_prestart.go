package main

// Prestart script wiring for `daemon start` and `config set
// prestart_script`. The script runner lives in internal/daemon/prestart.go.

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/multica-ai/multica/server/internal/cli"
	"github.com/multica-ai/multica/server/internal/daemon"
)

// resolveDaemonPrestartScript applies the usual env > config.json precedence.
func resolveDaemonPrestartScript(fileCfg cli.CLIConfig) string {
	if v := strings.TrimSpace(os.Getenv(daemon.PrestartScriptEnv)); v != "" {
		return v
	}
	return fileCfg.PrestartScript
}

// setupDaemonPrestart records the prestart script before LoadConfig probes
// agent CLIs, so those probes already run it (in probe context). A broken or
// missing script only warns for probes and fails agent runs.
func setupDaemonPrestart(fileCfg cli.CLIConfig, logger *slog.Logger) {
	script := resolveDaemonPrestartScript(fileCfg)
	daemon.ConfigurePrestartScript(script, logger)
	if script != "" {
		logger.Info("prestart script enabled", "script", script)
	}
}

// normalizePrestartScriptPath validates a `config set prestart_script` value.
// Empty clears the key.
func normalizePrestartScriptPath(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if runtime.GOOS == "windows" {
		return "", errors.New("prestart_script is not supported on Windows")
	}
	if value == "~" || strings.HasPrefix(value, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve prestart_script: %w", err)
		}
		value = filepath.Join(home, strings.TrimPrefix(value, "~"))
	}
	abs, err := filepath.Abs(value)
	if err != nil {
		return "", fmt.Errorf("resolve prestart_script: %w", err)
	}
	return abs, nil
}
