//go:build !windows

package daemon

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/pkg/agent"
	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

// Prestart tests. They set the package-level prestart script,
// so none of them run in parallel.

func usePrestartScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "prestart.sh")
	writePrestartScript(t, path, body)
	ConfigurePrestartScript(path, nil)
	t.Cleanup(func() { ConfigurePrestartScript("", nil) })
	return path
}

func writePrestartScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func prestartTestLogger() *slog.Logger { return slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)) }

func TestPrestartUnsetLeavesEnvironmentAlone(t *testing.T) {
	ConfigurePrestartScript("", nil)
	agentEnv := map[string]string{"MULTICA_TASK_ID": "t1"}
	custom := map[string]string{"FOO": "bar"}
	got, err := applyPrestartScript(context.Background(), t.TempDir(), agentEnv, custom, prestartTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["FOO"] != "bar" || len(agentEnv) != 1 {
		t.Fatalf("custom = %v, agentEnv = %v; want both untouched", got, agentEnv)
	}
}

func TestPrestartArbitraryScriptRunsWithTaskContext(t *testing.T) {
	usePrestartScript(t, `
echo 1 && export AA=bb
export SEEN_TASK="$MULTICA_TASK_ID"
export SEEN_DIR="$(pwd)"
if read -r line; then export STDIN=open; else export STDIN=null; fi
export MULTI='line1
line2'
NOT_EXPORTED=1
`)
	workDir := t.TempDir()
	agentEnv := map[string]string{"MULTICA_TASK_ID": "task-123"}
	got, err := applyPrestartScript(context.Background(), workDir, agentEnv, nil, prestartTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	realWorkDir, _ := filepath.EvalSymlinks(workDir)
	want := map[string]string{"AA": "bb", "SEEN_TASK": "task-123", "STDIN": "null", "MULTI": "line1\nline2"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if d, _ := filepath.EvalSymlinks(got["SEEN_DIR"]); d != realWorkDir {
		t.Errorf("script ran in %q, want the task workdir %q", got["SEEN_DIR"], workDir)
	}
	for _, k := range []string{"NOT_EXPORTED", "PWD", "SHLVL", "MULTICA_TASK_ID"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s must not be layered onto the agent", k)
		}
	}
}

func TestPrestartCapturesEnvironmentOnMidScriptExit(t *testing.T) {
	usePrestartScript(t, "export EARLY=1\nexit 0\nexport LATE=1\n")
	got, err := applyPrestartScript(context.Background(), t.TempDir(), map[string]string{}, nil, prestartTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	if got["EARLY"] != "1" || got["LATE"] != "" {
		t.Fatalf("env = %v", got)
	}
}

func TestPrestartDiffUnsetBlocklistAndCustomEnvPrecedence(t *testing.T) {
	t.Setenv("PRESTART_TEST_INHERITED", "daemon")
	t.Setenv("PRESTART_TEST_DROPPED", "daemon")
	usePrestartScript(t, `
export PRESTART_TEST_INHERITED=script
unset PRESTART_TEST_DROPPED
export BOTH=script
export PATH=/nowhere HOME=/nowhere MULTICA_TOKEN=forged
unset MULTICA_TASK_ID
`)
	agentEnv := map[string]string{"MULTICA_TASK_ID": "t1", "MULTICA_TOKEN": "mat_real"}
	custom := map[string]string{"BOTH": "custom"}
	got, err := applyPrestartScript(context.Background(), t.TempDir(), agentEnv, custom, prestartTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	if got["PRESTART_TEST_INHERITED"] != "script" {
		t.Errorf("changed inherited value = %q", got["PRESTART_TEST_INHERITED"])
	}
	if got["BOTH"] != "custom" {
		t.Errorf("custom_env must override the script, got %q", got["BOTH"])
	}
	for _, k := range []string{"PATH", "HOME", "MULTICA_TOKEN"} {
		if _, ok := got[k]; ok {
			t.Errorf("blocked key %s leaked into the layered env", k)
		}
	}
	if agentEnv["MULTICA_TASK_ID"] != "t1" || agentEnv["MULTICA_TOKEN"] != "mat_real" {
		t.Errorf("daemon-set values were changed: %v", agentEnv)
	}
	if agentEnv[agent.PrestartUnsetEnvKey] != "PRESTART_TEST_DROPPED" {
		t.Errorf("unset marker = %q, want only the non-blocked removed key", agentEnv[agent.PrestartUnsetEnvKey])
	}
}

func TestPrestartReloadsEveryRun(t *testing.T) {
	path := usePrestartScript(t, "export TOKEN=v1\nexport GONE=1\n")
	run := func() map[string]string {
		got, err := applyPrestartScript(context.Background(), t.TempDir(), map[string]string{}, nil, prestartTestLogger())
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := run(); got["TOKEN"] != "v1" || got["GONE"] != "1" {
		t.Fatalf("first run = %v", got)
	}
	writePrestartScript(t, path, "export TOKEN=v2\n")
	if got := run(); got["TOKEN"] != "v2" || got["GONE"] != "" {
		t.Fatalf("after edit = %v, want TOKEN=v2 and GONE gone", got)
	}
}

func TestPrestartFailuresAreExplicit(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name, body, want string
		path             string
	}{
		{name: "non-zero exit with output", body: "echo cannot reach token service >&2\nexit 3\n", want: "exited with status 3" + prestartOutputHint},
		{name: "failing line under set -e", body: "set -e\nfalse\nexport X=1\n", want: "exited with status 1"},
		{name: "timeout", body: "sleep 5\n", want: "timed out after"},
		{name: "exec away", body: "exec true\n", want: "returned no environment"},
		{name: "missing", path: filepath.Join(dir, "nope.sh"), want: "no such file"},
		{name: "relative", path: "prestart.sh", want: "must be absolute"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path
			if path == "" {
				path = filepath.Join(t.TempDir(), "s.sh")
				writePrestartScript(t, path, tc.body)
			}
			_, err := runPrestartScript(context.Background(), path, t.TempDir(), os.Environ(), 300*time.Millisecond, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "token service") {
				t.Fatalf("err carries the script's output: %v", err)
			}
		})
	}
}

// The script's output is never recorded: neither the error reported to the
// server nor the local daemon log carries any of it, whatever the outcome;
// the log only says how many bytes were discarded.
func TestPrestartNeverRecordsOutput(t *testing.T) {
	const secret = "custom-credential-7f3a91"
	body := "export MY_TOKEN=" + secret + "\necho \"token is $MY_TOKEN\"\necho \"stderr $MY_TOKEN\" >&2\nMY_TOKEN=changed\n"
	for _, tc := range []struct {
		name    string
		tail    string
		timeout time.Duration
		cancel  bool
		wantErr string
	}{
		{name: "success", tail: "", timeout: 10 * time.Second},
		{name: "non-zero exit", tail: "exit 4\n", timeout: 10 * time.Second, wantErr: "exited with status 4" + prestartOutputHint},
		{name: "timeout", tail: "sleep 30\n", timeout: 300 * time.Millisecond, wantErr: "timed out after"},
		{name: "cancelled", tail: "sleep 30\n", timeout: 30 * time.Second, cancel: true, wantErr: "cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "s.sh")
			writePrestartScript(t, path, body+tc.tail)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				time.AfterFunc(300*time.Millisecond, cancel)
			}
			var logs bytes.Buffer
			_, err := runPrestartScript(ctx, path, t.TempDir(), os.Environ(), tc.timeout, slog.New(slog.NewTextHandler(&logs, nil)))
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("err = %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("err = %v, want it to mention %q", err, tc.wantErr)
			}
			l := logs.String()
			if err != nil {
				l += err.Error()
			}
			for _, leaked := range []string{secret, "token is", "stderr"} {
				if strings.Contains(l, leaked) {
					t.Fatalf("output %q was recorded:\n%s", leaked, l)
				}
			}
			if !strings.Contains(logs.String(), "prestart script output discarded") || !strings.Contains(logs.String(), "output_bytes=") {
				t.Fatalf("daemon log should note the discarded output size:\n%s", logs.String())
			}
		})
	}
}

// A timeout or a cancelled task stops everything the script started, not
// just the shell: a background child must never get to run its next step.
func TestPrestartStopsScriptDescendants(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		cancel  bool
		want    string
	}{
		{name: "timeout", timeout: 300 * time.Millisecond, want: "timed out after"},
		{name: "cancelled", timeout: 30 * time.Second, cancel: true, want: "cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mark := filepath.Join(dir, "mark")
			path := filepath.Join(dir, "s.sh")
			writePrestartScript(t, path, "(sleep 1; echo late > '"+mark+"') &\nsleep 30\n")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				time.AfterFunc(300*time.Millisecond, cancel)
			}
			start := time.Now()
			_, err := runPrestartScript(ctx, path, dir, os.Environ(), tc.timeout, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Fatalf("script took %s to stop", d)
			}
			time.Sleep(1500 * time.Millisecond)
			if _, err := os.Stat(mark); err == nil {
				t.Fatal("a background child of the script kept running")
			}
		})
	}
}

// A script that exits normally does not leave children running either.
func TestPrestartStopsChildrenLeftAfterExit(t *testing.T) {
	dir := t.TempDir()
	mark := filepath.Join(dir, "mark")
	path := filepath.Join(dir, "s.sh")
	writePrestartScript(t, path, "(sleep 1; echo late > '"+mark+"') >/dev/null 2>&1 &\nexport X=1\n")
	got, err := runPrestartScript(context.Background(), path, dir, os.Environ(), 10*time.Second, nil)
	if err != nil || got["X"] != "1" {
		t.Fatalf("got %v, %v", got["X"], err)
	}
	time.Sleep(1500 * time.Millisecond)
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("a background child outlived the script")
	}
}

func TestPrestartFailureFailsRunAsEnvironmentSetup(t *testing.T) {
	usePrestartScript(t, "exit 7\n")
	_, err := applyPrestartScript(context.Background(), t.TempDir(), map[string]string{}, nil, prestartTestLogger())
	if err == nil {
		t.Fatal("want an error")
	}
	if got := taskRunFailureReason(asEnvironmentSetupFailure(err)); got != taskfailure.ReasonEnvironmentPrepareFailed.String() {
		t.Fatalf("failure reason = %q", got)
	}
}

func TestPrestartLogsNamesNeverValuesOrOutput(t *testing.T) {
	usePrestartScript(t, "echo reported-usage\nexport SECRET_TOKEN=s3cr3t-value\n")
	var buf bytes.Buffer
	if _, err := applyPrestartScript(context.Background(), t.TempDir(), map[string]string{}, nil, slog.New(slog.NewTextHandler(&buf, nil))); err != nil {
		t.Fatal(err)
	}
	logs := buf.String()
	if !strings.Contains(logs, "SECRET_TOKEN") {
		t.Errorf("daemon log missing the variable name:\n%s", logs)
	}
	if strings.Contains(logs, "reported-usage") {
		t.Fatalf("daemon log recorded the script's output:\n%s", logs)
	}
	if strings.Contains(logs, "s3cr3t") {
		t.Fatalf("daemon log leaked an exported value:\n%s", logs)
	}
}

// Review round 1: the script must only shape the env of the run it belongs to.
func TestPrestartIsTaskScopedAndNeverTouchesDaemonEnv(t *testing.T) {
	t.Setenv("PRESTART_TEST_DAEMON_VAR", "daemon")
	usePrestartScript(t, `
export PATH=/nowhere HOME=/nowhere
unset PRESTART_TEST_DAEMON_VAR
export PER_TASK="$MULTICA_TASK_ID"
`)
	before := os.Environ()
	envA := map[string]string{"MULTICA_TASK_ID": "task-a"}
	envB := map[string]string{"MULTICA_TASK_ID": "task-b"}
	gotA, err := applyPrestartScript(context.Background(), t.TempDir(), envA, nil, prestartTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	gotB, err := applyPrestartScript(context.Background(), t.TempDir(), envB, nil, prestartTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	if gotA["PER_TASK"] != "task-a" || gotB["PER_TASK"] != "task-b" {
		t.Fatalf("per-task values leaked across runs: a=%v b=%v", gotA, gotB)
	}
	if !slices.Equal(before, os.Environ()) {
		t.Fatal("prestart changed the daemon process environment")
	}
	if os.Getenv("PRESTART_TEST_DAEMON_VAR") != "daemon" {
		t.Fatal("an unset in the script removed the variable from the daemon itself")
	}
}

// Review round 1: a failing script applies nothing, even what it exported first.
func TestPrestartNonZeroExitAppliesNothing(t *testing.T) {
	usePrestartScript(t, "export HALF=1\nexit 2\n")
	agentEnv := map[string]string{"MULTICA_TASK_ID": "t1"}
	if _, err := applyPrestartScript(context.Background(), t.TempDir(), agentEnv, nil, prestartTestLogger()); err == nil || !strings.Contains(err.Error(), "exited with status 2") {
		t.Fatalf("err = %v", err)
	}
	if len(agentEnv) != 1 {
		t.Fatalf("failed script changed agentEnv: %v", agentEnv)
	}
}

func TestPrestartContextValues(t *testing.T) {
	usePrestartScript(t, `export SEEN_CTX="$MULTICA_PRESTART_CONTEXT" SEEN_TASK="${MULTICA_TASK_ID-none}" SEEN_DIR="$(pwd)"`+"\n")
	got, err := applyPrestartScript(context.Background(), t.TempDir(), map[string]string{"MULTICA_TASK_ID": "t1"}, nil, prestartTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	if got["SEEN_CTX"] != "task" {
		t.Fatalf("task context = %q", got["SEEN_CTX"])
	}
	diff, ok := prestartProbeDiff(context.Background(), "/usr/bin/fake-agent")
	if !ok {
		t.Fatal("probe preparation failed")
	}
	home, _ := os.UserHomeDir()
	if diff.Set["SEEN_CTX"] != "probe" || diff.Set["SEEN_TASK"] != "none" || diff.Set["SEEN_DIR"] != home {
		t.Fatalf("probe saw %v, want ctx=probe task=none dir=%s", diff.Set, home)
	}
	if _, ok := diff.Set[PrestartContextEnv]; ok {
		t.Fatal("the context marker must not leak into the probed child")
	}
}

// Review round 3: a daemon started from inside a task shell inherits that
// task's identity; a probe-context script must not see any of it.
func TestPrestartProbeDropsInheritedTaskContext(t *testing.T) {
	t.Setenv("MULTICA_TASK_ID", "stale-task")
	t.Setenv("MULTICA_WORKSPACE_ID", "stale-ws")
	t.Setenv("MULTICA_TOKEN", "mat_stale")
	usePrestartScript(t, `export SEEN="ctx=$MULTICA_PRESTART_CONTEXT task=${MULTICA_TASK_ID-none} ws=${MULTICA_WORKSPACE_ID-none} token=${MULTICA_TOKEN-none}"`+"\n")
	diff, ok := prestartProbeDiff(context.Background(), "/usr/bin/fake-agent")
	if !ok {
		t.Fatal("probe preparation failed")
	}
	if want := "ctx=probe task=none ws=none token=none"; diff.Set["SEEN"] != want {
		t.Fatalf("probe script saw %q, want %q", diff.Set["SEEN"], want)
	}
}

func TestPrestartProbeAppliesDiffWithBlocklist(t *testing.T) {
	t.Setenv("PRESTART_TEST_PROBE_DROP", "daemon")
	usePrestartScript(t, `
export MODEL_ENDPOINT=https://models.example
unset PRESTART_TEST_PROBE_DROP
export PATH=/nowhere MULTICA_TOKEN=forged
`)
	before := os.Environ()
	got := environMap(prestartProbeEnv(context.Background(), "/usr/bin/fake-agent", os.Environ()))
	if got["MODEL_ENDPOINT"] != "https://models.example" {
		t.Fatalf("MODEL_ENDPOINT = %q", got["MODEL_ENDPOINT"])
	}
	if _, ok := got["PRESTART_TEST_PROBE_DROP"]; ok {
		t.Fatal("unset variable still reaches the probe")
	}
	if got["PATH"] != os.Getenv("PATH") {
		t.Fatal("blocked PATH was changed for the probe")
	}
	if !slices.Equal(before, os.Environ()) {
		t.Fatal("probe changed the daemon process environment")
	}
}

func TestPrestartProbeFailureFallsBackToDaemonEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prestart.sh")
	writePrestartScript(t, path, "export LEAKED=s3cr3t-value\necho model registry down >&2\nexit 5\n")
	var logs bytes.Buffer
	ConfigurePrestartScript(path, slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { ConfigurePrestartScript("", nil) })

	env := []string{"A=1", "B=2"}
	if got := prestartProbeEnv(context.Background(), "/usr/bin/fake-agent", env); !slices.Equal(got, env) {
		t.Fatalf("failed probe env = %v, want the daemon env unchanged", got)
	}
	out := logs.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "exited with status 5") {
		t.Fatalf("want a warning with the exit status:\n%s", out)
	}
	if strings.Contains(out, "s3cr3t") || strings.Contains(out, "model registry down") {
		t.Fatalf("warning leaked an exported value:\n%s", out)
	}
}

func writeFakeAgentCLI(t *testing.T) string {
	t.Helper()
	cli := filepath.Join(t.TempDir(), "fake-agent")
	writePrestartScript(t, cli, "#!/bin/sh\nprintf 'fake-agent 1.2.3 probe=%s\\n' \"${PROBE_ONLY-UNSET}\"\n")
	if err := os.Chmod(cli, 0o700); err != nil {
		t.Fatal(err)
	}
	return cli
}

// End to end through pkg/agent's real probe entry point: editing the script
// changes the next probe without any reconfiguration.
func TestPrestartProbeReachesAgentCLISpawns(t *testing.T) {
	t.Setenv("MULTICA_TASK_ID", "")
	path := filepath.Join(t.TempDir(), "prestart.sh")
	writePrestartScript(t, path, "export PROBE_ONLY=v1\n")
	ConfigurePrestartScript(path, nil)
	t.Cleanup(func() { ConfigurePrestartScript("", nil) })
	cli := writeFakeAgentCLI(t)

	if got, err := agent.DetectVersion(context.Background(), agent.NewCommand(cli, nil)); err != nil || !strings.Contains(got, "probe=v1") {
		t.Fatalf("first probe = %q, %v; want probe=v1", got, err)
	}
	writePrestartScript(t, path, "export PROBE_ONLY=v2\n")
	if got, err := agent.DetectVersion(context.Background(), agent.NewCommand(cli, nil)); err != nil || !strings.Contains(got, "probe=v2") {
		t.Fatalf("probe after editing the script = %q, %v; want probe=v2", got, err)
	}
}

// Review round 3: a script that times out must not cost the CLI its probe:
// the fake CLI still runs, with the daemon environment, and reports its version.
func TestPrestartProbeTimeoutStillRunsCLI(t *testing.T) {
	t.Setenv("MULTICA_TASK_ID", "")
	old := prestartScriptTimeout
	prestartScriptTimeout = 300 * time.Millisecond
	t.Cleanup(func() { prestartScriptTimeout = old })
	usePrestartScript(t, "export PROBE_ONLY=late\nsleep 5\n")
	cli := writeFakeAgentCLI(t)

	got, err := agent.DetectVersion(context.Background(), agent.NewCommand(cli, nil))
	if err != nil || !strings.Contains(got, "1.2.3") || !strings.Contains(got, "probe=UNSET") {
		t.Fatalf("DetectVersion after a script timeout = %q, %v; want the version with the daemon env", got, err)
	}
}

func withoutEnvKey(env []string, key string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, key+"=") {
			out = append(out, kv)
		}
	}
	return out
}

// A cancelled caller stops the script at every probe entry point and the
// spawn falls back to the daemon environment.
func TestPrestartProbeStopsWhenCallerIsCancelled(t *testing.T) {
	t.Setenv("MULTICA_TASK_ID", "")
	usePrestartScript(t, "export PROBE_ONLY=late\nsleep 30\n")
	cancelSoon := func() (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(200*time.Millisecond, cancel)
		return ctx, cancel
	}

	t.Run("daemon probe", func(t *testing.T) {
		ctx, cancel := cancelSoon()
		defer cancel()
		start := time.Now()
		env := []string{"A=1"}
		if got := prestartProbeEnv(ctx, "/usr/bin/fake-agent", env); !slices.Equal(got, env) {
			t.Fatalf("env = %v, want it unchanged", got)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("probe waited %s for a cancelled script", d)
		}
	})
	t.Run("agent probe entry point", func(t *testing.T) {
		ctx, cancel := cancelSoon()
		defer cancel()
		start := time.Now()
		_, _ = agent.DetectVersion(ctx, agent.NewCommand(writeFakeAgentCLI(t), nil))
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("DetectVersion waited %s for a cancelled script", d)
		}
	})
	t.Run("RunCollectQuiet", func(t *testing.T) {
		ctx, cancel := cancelSoon()
		defer cancel()
		start := time.Now()
		_, _, _, _ = agent.RunCollectQuiet(ctx, os.Environ(), 0, nil, writeFakeAgentCLI(t))
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("spawn waited %s for a cancelled script", d)
		}
	})
	t.Run("dsh install", func(t *testing.T) {
		dshPath, record := fakeDsh(t)
		t.Setenv(dshProfileBundleEnv, "@multica-ai/dsh-runtime")
		t.Setenv(dshPluginPathEnv, "")
		ctx, cancel := cancelSoon()
		defer cancel()
		start := time.Now()
		if err := provisionDshMulticaProfile(ctx, dshPath, prestartTestLogger()); err == nil {
			t.Fatal("want the cancelled install to fail")
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("install waited %s for a cancelled script", d)
		}
		if got := readRecord(t, record); got != "" {
			t.Fatalf("cancelled install still ran dsh: %q", got)
		}
	})
}

// A script that exits 0 shortly before its deadline while a child still holds
// its output succeeds: the deadline is measured against the shell's exit, not
// against the output reaching EOF.
func TestPrestartSuccessNearDeadlineWithChildHoldingOutput(t *testing.T) {
	dir := t.TempDir()
	mark := filepath.Join(dir, "mark")
	path := filepath.Join(dir, "s.sh")
	writePrestartScript(t, path, "(sleep 3; echo late > '"+mark+"') &\nsleep 0.7\nexport X=kept\n")
	start := time.Now()
	got, err := runPrestartScript(context.Background(), path, dir, os.Environ(), time.Second, nil)
	if err != nil || got["X"] != "kept" {
		t.Fatalf("got X=%q, err %v; want a successful run with its environment", got["X"], err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("run took %s", d)
	}
	time.Sleep(3500*time.Millisecond - time.Since(start))
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("the child holding the output outlived the script")
	}
}

// A script that exits 0 while a child it started still holds its stdout and
// stderr succeeds, keeps its environment, and the child is stopped.
func TestPrestartSuccessWithChildHoldingOutput(t *testing.T) {
	dir := t.TempDir()
	mark := filepath.Join(dir, "mark")
	path := filepath.Join(dir, "s.sh")
	writePrestartScript(t, path, "(sleep 3; echo late > '"+mark+"') &\nexport X=kept\n")
	start := time.Now()
	got, err := runPrestartScript(context.Background(), path, dir, os.Environ(), 10*time.Second, nil)
	if err != nil || got["X"] != "kept" {
		t.Fatalf("got X=%q, err %v; want a successful run with its environment", got["X"], err)
	}
	if d := time.Since(start); d > 2500*time.Millisecond {
		t.Fatalf("run waited %s for the child", d)
	}
	time.Sleep(3500*time.Millisecond - time.Since(start))
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("the child holding the output outlived the script")
	}
}
