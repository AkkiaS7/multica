package daemon

// Prestart script. Before every agent run the daemon
// runs an operator-owned shell script (arbitrary: it may print, report, export
// credentials, ...) in the task's workdir with the task's environment, reads
// back the environment that shell ended with, and layers the difference onto
// the agent environment at the same point — and under the same blocklist — as
// the agent's custom_env. custom_env still wins over the script.
//
// Every agent CLI spawn outside a run (version detection, model discovery,
// dsh probing) runs the same script in "probe" context and gets the
// difference applied to that one child's environment; a failure there only
// warns and falls back to the daemon's own environment.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/multica-ai/multica/server/internal/daemon/processtree"
	"github.com/multica-ai/multica/server/pkg/agent"
)

// prestartScriptTimeout bounds one script run; a var so tests can shrink it.
var prestartScriptTimeout = 10 * time.Second

const (
	// PrestartScriptEnv overrides the profile's prestart_script config key.
	PrestartScriptEnv = "MULTICA_DAEMON_PRESTART_SCRIPT"
	// PrestartContextEnv tells the script why it runs: "task" before an agent
	// run, "probe" before any other agent CLI spawn.
	PrestartContextEnv   = "MULTICA_PRESTART_CONTEXT"
	prestartContextTask  = "task"
	prestartContextProbe = "probe"

	prestartEnvLimit = 4 << 20

	// The EXIT trap fires however the script ends (falling off the end, `exit
	// N`, a failing `set -e` line), so the environment is captured from the
	// same shell the script mutated. It goes to fd 3, apart from the script's
	// own stdout/stderr. `command -p` finds env on the default PATH even if the
	// script rewrote PATH.
	prestartShellProgram = `trap 'command -p env -0 >&3' EXIT; . "$1"`
)

// prestartShellKeys are maintained by sh itself and are not the script's
// intent (the shell runs in the task workdir, one level deeper, ...).
var prestartShellKeys = map[string]bool{"PWD": true, "OLDPWD": true, "SHLVL": true, "_": true}

var (
	prestartMu     sync.RWMutex
	prestartScript string
	prestartLogger *slog.Logger
)

// ConfigurePrestartScript records the prestart script for this daemon process
// and installs the probe hook for agent CLI spawns outside runs. Empty
// disables both. A leading "~/" is expanded.
func ConfigurePrestartScript(script string, logger *slog.Logger) {
	prestartMu.Lock()
	defer prestartMu.Unlock()
	prestartScript = expandPrestartHome(strings.TrimSpace(script))
	prestartLogger = logger
	if prestartScript == "" || runtime.GOOS == "windows" {
		agent.SetProbeEnvPreparer(nil)
		return
	}
	agent.SetProbeEnvPreparer(prestartProbeDiff)
}

func configuredPrestartLogger() *slog.Logger {
	prestartMu.RLock()
	defer prestartMu.RUnlock()
	if prestartLogger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return prestartLogger
}

// prestartProbeDiff is the agent.ProbeEnvPreparer: it runs the script in
// probe context for one agent CLI operation outside a run (its result is shared
// by every process that operation starts). There is no task here:
// the script gets the daemon environment without any inherited MULTICA_*
// (a daemon started from a task shell must not hand that task's identity to
// the script) and runs in the user's home directory. ctx carries the caller's
// cancellation; the probe's own deadline starts only afterwards. Failures
// never block the probe: they are logged and the CLI keeps its environment.
func prestartProbeDiff(ctx context.Context, path string) (agent.ProbeEnvDiff, bool) {
	script := configuredPrestartScript()
	if script == "" {
		return agent.ProbeEnvDiff{}, false
	}
	logger := configuredPrestartLogger().With("prestart_context", prestartContextProbe, "command", path)
	input := append(prestartInputEnv(os.Environ(), nil), PrestartContextEnv+"="+prestartContextProbe)
	workDir, _ := os.UserHomeDir()
	output, err := runPrestartScript(ctx, script, workDir, input, prestartScriptTimeout, logger)
	if err != nil {
		logger.Warn("prestart script failed; agent CLI spawn continues with the daemon environment", "error", err)
		return agent.ProbeEnvDiff{}, false
	}
	set, unset := diffPrestartEnv(environMap(input), output)
	diff := agent.ProbeEnvDiff{Set: make(map[string]string, len(set))}
	var blocked []string
	for k, v := range set {
		if isBlockedEnvKey(k) {
			blocked = append(blocked, k)
			continue
		}
		diff.Set[k] = v
	}
	for _, k := range unset {
		if isBlockedEnvKey(k) {
			blocked = append(blocked, k)
			continue
		}
		diff.Unset = append(diff.Unset, k)
	}
	setNames := make([]string, 0, len(diff.Set))
	for k := range diff.Set {
		setNames = append(setNames, k)
	}
	sort.Strings(setNames)
	sort.Strings(blocked)
	logger.Info("prestart script applied", "script", script, "set", setNames, "unset", diff.Unset, "blocked", blocked)
	return diff, true
}

// prestartProbeEnv applies the probe-context result to env for the daemon's
// own direct agent CLI spawns (DSH). Call it before the spawn's deadline.
func prestartProbeEnv(ctx context.Context, path string, env []string) []string {
	diff, ok := prestartProbeDiff(ctx, path)
	if !ok {
		return env
	}
	return agent.ApplyProbeEnvDiff(env, diff)
}

func configuredPrestartScript() string {
	prestartMu.RLock()
	defer prestartMu.RUnlock()
	return prestartScript
}

// applyPrestartScript runs the configured prestart script for one task and
// returns the custom env to layer onto agentEnv: the script's additions and
// changes, overridden by the agent's own custom_env. Variables the script
// removed are dropped from agentEnv and recorded under
// agent.PrestartUnsetEnvKey so the backend also drops them from the inherited
// daemon environment. With no script configured customEnv is returned as is.
func applyPrestartScript(ctx context.Context, workDir string, agentEnv, customEnv map[string]string, logger *slog.Logger) (map[string]string, error) {
	script := configuredPrestartScript()
	if script == "" {
		return customEnv, nil
	}
	input := append(prestartInputEnv(os.Environ(), agentEnv), PrestartContextEnv+"="+prestartContextTask)
	output, err := runPrestartScript(ctx, script, workDir, input, prestartScriptTimeout, logger)
	if err != nil {
		return nil, fmt.Errorf("prestart script: %w", err)
	}

	set, unset := diffPrestartEnv(environMap(input), output)
	var blocked []string
	effective := make(map[string]string, len(set)+len(customEnv))
	for k, v := range set {
		if isBlockedEnvKey(k) {
			blocked = append(blocked, k)
			continue
		}
		effective[k] = v
	}
	var removed []string
	for _, k := range unset {
		if isBlockedEnvKey(k) {
			blocked = append(blocked, k)
			continue
		}
		delete(agentEnv, k)
		removed = append(removed, k)
	}
	if len(removed) > 0 {
		agentEnv[agent.PrestartUnsetEnvKey] = strings.Join(removed, "\n")
	}
	for k, v := range customEnv {
		effective[k] = v
	}

	if logger != nil {
		sort.Strings(blocked)
		setNames := make([]string, 0, len(effective))
		for k := range set {
			if _, ok := effective[k]; ok {
				setNames = append(setNames, k)
			}
		}
		sort.Strings(setNames)
		logger.Info("prestart script applied", "script", script, "set", setNames, "unset", removed, "blocked", blocked)
	}
	return effective, nil
}

// prestartInputEnv is the environment handed to the script: what the agent
// would inherit from the daemon (minus the daemon's own MULTICA_* namespace,
// which never reaches agents either) plus the task environment built so far.
func prestartInputEnv(environ []string, agentEnv map[string]string) []string {
	env := make([]string, 0, len(environ)+len(agentEnv))
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if _, overridden := agentEnv[k]; overridden || strings.HasPrefix(strings.ToUpper(k), "MULTICA_") {
			continue
		}
		env = append(env, kv)
	}
	keys := make([]string, 0, len(agentEnv))
	for k := range agentEnv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+agentEnv[k])
	}
	return env
}

// diffPrestartEnv returns the variables the script added or changed and the
// ones it removed, ignoring the shell's own bookkeeping.
func diffPrestartEnv(before, after map[string]string) (map[string]string, []string) {
	set := make(map[string]string)
	for k, v := range after {
		if prestartShellKeys[k] {
			continue
		}
		if old, ok := before[k]; !ok || old != v {
			set[k] = v
		}
	}
	var unset []string
	for k := range before {
		if prestartShellKeys[k] {
			continue
		}
		if _, ok := after[k]; !ok {
			unset = append(unset, k)
		}
	}
	sort.Strings(unset)
	return set, unset
}

func runPrestartScript(ctx context.Context, script, workDir string, env []string, timeout time.Duration, logger *slog.Logger) (map[string]string, error) {
	if runtime.GOOS == "windows" {
		return nil, errors.New("prestart_script is not supported on Windows; clear it with `multica config set prestart_script \"\"` and unset " + PrestartScriptEnv)
	}
	if !filepath.IsAbs(script) {
		return nil, fmt.Errorf("path %q must be absolute", script)
	}
	if info, err := os.Stat(script); err != nil {
		return nil, err
	} else if info.IsDir() {
		return nil, fmt.Errorf("%s is a directory", script)
	}

	envR, envW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create env pipe: %w", err)
	}
	defer envR.Close()

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.Command("/bin/sh", "-c", prestartShellProgram, "multica-prestart", script)
	cmd.Dir = workDir
	cmd.Env = env
	// The script's output is counted and discarded: it can contain
	// credentials, so it is never recorded anywhere (see prestartOutputHint).
	// It goes through an OS pipe drained here, not an io.Writer: with a
	// writer, cmd.Wait would also wait for the output to reach EOF, so a
	// child still holding stdout would delay the shell's exit status past
	// the deadline and turn a successful run into a timeout.
	outR, outW, err := os.Pipe()
	if err != nil {
		envW.Close()
		return nil, fmt.Errorf("create output pipe: %w", err)
	}
	defer outR.Close()
	output := &countingWriter{}
	outDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(output, outR)
		close(outDone)
	}()
	cmd.Stdout = outW
	cmd.Stderr = outW
	cmd.ExtraFiles = []*os.File{envW}

	dump := &cappedBuffer{limit: prestartEnvLimit}
	readDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(dump, envR)
		readDone <- err
	}()
	// processtree owns the script's whole process group: on timeout or
	// cancellation it stops every descendant, and when the shell exits it
	// stops any child the script left running in the group, so nothing it
	// started there outlives this preparation step. Its result is the
	// shell's own exit status, or the context cause if the deadline or the
	// caller stopped the script first.
	runErr := processtree.Run(runCtx, cmd, time.Second)
	envW.Close()
	outW.Close()
	select {
	case <-outDone:
	case <-time.After(time.Second):
		// Only a process that left the group can still hold the pipe; the
		// output is discarded anyway, so stop reading.
		outR.Close()
		<-outDone
	}
	var readErr error
	select {
	case readErr = <-readDone:
	case <-time.After(time.Second):
		envR.Close()
		<-readDone
		readErr = errors.New("environment read did not finish")
	}

	// Only an environment read to its end is used.
	var result map[string]string
	if readErr == nil && dump.Len() > 0 && !dump.overflow {
		result = parseNULEnviron(dump.Bytes())
	}
	if n := output.Len(); n > 0 && logger != nil {
		logger.Info("prestart script output discarded", "script", script, "output_bytes", n)
	}

	// The error is reported to the server with the failed run; like the log,
	// it carries only the outcome, never the script's output.
	switch {
	case ctx.Err() != nil:
		return nil, fmt.Errorf("cancelled: %w", context.Cause(ctx))
	case errors.Is(runErr, context.DeadlineExceeded):
		return nil, fmt.Errorf("timed out after %s%s", timeout, prestartOutputHint)
	case runErr != nil:
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			return nil, fmt.Errorf("exited with status %d%s", exitErr.ExitCode(), prestartOutputHint)
		}
		return nil, fmt.Errorf("could not run the script%s", prestartOutputHint)
	case dump.overflow:
		return nil, fmt.Errorf("left more than %d bytes of environment", prestartEnvLimit)
	case result == nil:
		return nil, errors.New("returned no environment (a script must not exec away from the shell)")
	}
	return result, nil
}

// prestartOutputHint tells the operator how to see what the script printed:
// the daemon never records it.
const prestartOutputHint = " (the daemon does not record the script's output; run the script yourself to see it)"

// countingWriter counts what is written to it and discards it. It is safe
// for concurrent writes: stdout and stderr share it.
type countingWriter struct{ n atomic.Int64 }

func (w *countingWriter) Write(p []byte) (int, error) {
	w.n.Add(int64(len(p)))
	return len(p), nil
}

func (w *countingWriter) Len() int64 { return w.n.Load() }

// parseNULEnviron parses `env -0` output. Values may contain newlines or any
// byte except NUL; entries without a name are dropped.
func parseNULEnviron(out []byte) map[string]string {
	env := make(map[string]string)
	for _, entry := range bytes.Split(out, []byte{0}) {
		k, v, ok := strings.Cut(string(entry), "=")
		if !ok || k == "" {
			continue
		}
		env[k] = v
	}
	return env
}

func environMap(environ []string) map[string]string {
	m := make(map[string]string, len(environ))
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		m[k] = v
	}
	return m
}

// expandPrestartHome expands a leading "~/" so an env override written as
// MULTICA_DAEMON_PRESTART_SCRIPT=~/.config/prestart.sh in a unit file works.
func expandPrestartHome(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~"))
}

// cappedBuffer keeps the first limit bytes and records whether more came.
type cappedBuffer struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.limit - b.buf.Len(); len(p) > room {
		b.overflow = true
		if room > 0 {
			b.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *cappedBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *cappedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Bytes()
}
