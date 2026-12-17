//go:build !windows

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Tests for the probe environment preparer.

func installTestPreparer(t *testing.T, p ProbeEnvPreparer) {
	t.Helper()
	SetProbeEnvPreparer(p)
	t.Cleanup(func() { SetProbeEnvPreparer(nil) })
}

func fakeVersionCLI(t *testing.T) string {
	t.Helper()
	cli := filepath.Join(t.TempDir(), "fake-agent")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\nprintf 'fake 1.2.3 probe=%s\\n' \"${PROBE_ONLY-UNSET}\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return cli
}

func TestProbeEnvAppliesOnlyOutsideTaskRuns(t *testing.T) {
	var calls atomic.Int32
	installTestPreparer(t, func(context.Context, string) (ProbeEnvDiff, bool) {
		calls.Add(1)
		return ProbeEnvDiff{Set: map[string]string{"HOOKED": "1"}}, true
	})
	run := func(env []string) string {
		cmd := NewCommand("/bin/sh", nil).exec(context.Background(), "-c", `printf %s "$HOOKED"`)
		cmd.Env = env
		out, err := outputOwned(cmd, nil)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	t.Setenv("MULTICA_TASK_ID", "")
	os.Unsetenv("MULTICA_TASK_ID")
	if got := run(nil); got != "1" {
		t.Fatalf("probe spawn HOOKED = %q, want 1", got)
	}
	if got := run(append(os.Environ(), "MULTICA_TASK_ID=t1")); got != "" {
		t.Fatalf("task spawn must not be rewritten, HOOKED = %q", got)
	}
	// A daemon started from inside a task shell inherits a task id of its
	// own; that alone does not make a spawn a task launch.
	t.Setenv("MULTICA_TASK_ID", "daemon-own")
	if got := run(nil); got != "1" {
		t.Fatalf("probe with the daemon's inherited task id HOOKED = %q, want 1", got)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("preparer calls = %d, want 2", n)
	}
}

// A pooled (warm) Codex/Claude child carries its task values through the task
// env file: PreparePooledChildEnv moves MULTICA_TASK_ID out of the static env
// and leaves MULTICA_TASK_ENV_FILE. Its start must still count as a task
// launch, or the probe hook would run the script again in probe context and
// overwrite the assembled task env (including same-named custom_env).
func TestProbeEnvSkipsColdAndWarmTaskLaunches(t *testing.T) {
	var calls atomic.Int32
	installTestPreparer(t, func(context.Context, string) (ProbeEnvDiff, bool) {
		calls.Add(1)
		return ProbeEnvDiff{Set: map[string]string{"HOOKED": "probe"}}, true
	})
	for _, key := range []string{"MULTICA_TASK_ID", TaskEnvFileEnv, "HOOKED"} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	run := func(env []string) string {
		t.Helper()
		cmd := NewCommand("/bin/sh", nil).exec(context.Background(), "-c", `printf %s "${HOOKED-UNSET}"`)
		cmd.Env = env
		out, err := outputOwned(cmd, nil)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	taskEnv := map[string]string{"MULTICA_TASK_ID": "t1", "HOOKED": "task"}

	if got := run(buildEnv(taskEnv)); got != "task" {
		t.Fatalf("cold task launch HOOKED = %q, want task", got)
	}
	warm := PreparePooledChildEnv(taskEnv, filepath.Join(t.TempDir(), "task-env.json"), "")
	if _, ok := warm["MULTICA_TASK_ID"]; ok {
		t.Fatal("pooled child env unexpectedly kept MULTICA_TASK_ID; test no longer covers the warm path")
	}
	if got := run(buildEnv(warm)); got != "task" {
		t.Fatalf("warm task launch HOOKED = %q, want task", got)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("preparer ran %d times for task launches, want 0", n)
	}
	if got := run(nil); got != "probe" {
		t.Fatalf("probe spawn HOOKED = %q, want probe", got)
	}
	// A daemon started from a warm task shell inherits a task env file path
	// of its own; that alone does not make a spawn a task launch.
	t.Setenv(TaskEnvFileEnv, "/inherited/task-env.json")
	if got := run(nil); got != "probe" {
		t.Fatalf("probe with the daemon's inherited task env file HOOKED = %q, want probe", got)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("preparer calls = %d, want 2", n)
	}
}

// Review round 3: the script runs before the probe's own deadline exists, so
// a script slower than the whole version budget still leaves the CLI its
// full budget — both when it succeeds and when it times out.
func TestDetectVersionPreparesEnvOutsideProbeDeadline(t *testing.T) {
	t.Setenv("MULTICA_TASK_ID", "")
	old := detectVersionTimeout
	detectVersionTimeout = 300 * time.Millisecond
	t.Cleanup(func() { detectVersionTimeout = old })
	cli := fakeVersionCLI(t)

	for _, tc := range []struct {
		name string
		ok   bool
		want string
	}{
		{"slow script succeeds", true, "probe=prepared"},
		{"slow script times out", false, "probe=UNSET"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			installTestPreparer(t, func(ctx context.Context, path string) (ProbeEnvDiff, bool) {
				calls.Add(1)
				if _, hasDeadline := ctx.Deadline(); hasDeadline {
					t.Error("preparer ran inside a probe deadline")
				}
				time.Sleep(2 * detectVersionTimeout)
				return ProbeEnvDiff{Set: map[string]string{"PROBE_ONLY": "prepared"}}, tc.ok
			})
			got, err := DetectVersion(context.Background(), NewCommand(cli, nil))
			if err != nil || !strings.Contains(got, "1.2.3") || !strings.Contains(got, tc.want) {
				t.Fatalf("DetectVersion = %q, %v; want version with %s", got, err, tc.want)
			}
			if n := calls.Load(); n != 1 {
				t.Fatalf("preparer calls = %d, want exactly 1 (prepared, not re-run at start)", n)
			}
		})
	}
}

func TestPrepareProbeEnvKeepsCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var sawCanceled bool
	installTestPreparer(t, func(ctx context.Context, _ string) (ProbeEnvDiff, bool) {
		sawCanceled = ctx.Err() != nil
		return ProbeEnvDiff{}, false
	})
	prepareProbeEnv(ctx, "/bin/true")
	if !sawCanceled {
		t.Fatal("the preparer must see the caller's cancellation")
	}
}

// A command built without a preparing entry point runs the script when it
// starts, with the context it was built with: a cancelled caller stops the
// script too.
func TestProbeEnvFallbackKeepsCommandContext(t *testing.T) {
	t.Setenv("MULTICA_TASK_ID", "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var sawCanceled atomic.Bool
	var calls atomic.Int32
	installTestPreparer(t, func(ctx context.Context, _ string) (ProbeEnvDiff, bool) {
		calls.Add(1)
		sawCanceled.Store(ctx.Err() != nil)
		return ProbeEnvDiff{}, false
	})
	cmd := NewCommand("/bin/true", nil).exec(ctx)
	_ = startOwnedProcessTree(cmd, nil)
	if calls.Load() != 1 || !sawCanceled.Load() {
		t.Fatalf("fallback preparer calls = %d, saw cancellation = %v; want 1, true", calls.Load(), sawCanceled.Load())
	}
}

func setModelCacheEntry(t *testing.T, key string, fresh, stale time.Duration) {
	t.Helper()
	now := time.Now()
	modelCacheMu.Lock()
	modelCache[key] = modelCacheEntry{models: []Model{{ID: "m"}}, freshUntil: now.Add(fresh), staleUntil: now.Add(stale)}
	modelCacheMu.Unlock()
	t.Cleanup(func() {
		modelCacheMu.Lock()
		delete(modelCache, key)
		delete(modelCacheInflight, key)
		modelCacheMu.Unlock()
	})
}

// Model listing runs the script only where a discovery actually starts.
func TestListModelsPreparesOnlyForRealDiscovery(t *testing.T) {
	t.Setenv("MULTICA_TASK_ID", "")
	var calls atomic.Int32
	var sawDeadline atomic.Bool
	installTestPreparer(t, func(ctx context.Context, _ string) (ProbeEnvDiff, bool) {
		calls.Add(1)
		if _, ok := ctx.Deadline(); ok {
			sawDeadline.Store(true)
		}
		return ProbeEnvDiff{}, false
	})
	cmd := NewCommand("/nonexistent/prestart-test-agent", nil)
	key := discoveryCacheKey("claude", cmd)
	list := func() {
		t.Helper()
		if _, err := ListModels(context.Background(), "claude", cmd); err != nil {
			t.Fatalf("ListModels: %v", err)
		}
	}

	t.Run("static catalog", func(t *testing.T) {
		calls.Store(0)
		if _, err := ListModels(context.Background(), "amp", cmd); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 0 {
			t.Fatal("a static catalog spawns nothing, so the script must not run")
		}
	})
	t.Run("fresh cache hit", func(t *testing.T) {
		calls.Store(0)
		setModelCacheEntry(t, key, time.Minute, time.Minute)
		list()
		if calls.Load() != 0 {
			t.Fatal("a fresh cached catalog spawns nothing, so the script must not run")
		}
	})
	t.Run("stale hit with a refresh in flight", func(t *testing.T) {
		calls.Store(0)
		setModelCacheEntry(t, key, -time.Minute, time.Minute)
		modelCacheMu.Lock()
		modelCacheInflight[key] = true
		modelCacheMu.Unlock()
		list()
		time.Sleep(100 * time.Millisecond)
		if calls.Load() != 0 {
			t.Fatal("no new refresh starts, so the script must not run")
		}
	})
	t.Run("stale hit starting a refresh", func(t *testing.T) {
		calls.Store(0)
		setModelCacheEntry(t, key, -time.Minute, time.Minute)
		list()
		deadline := time.Now().Add(5 * time.Second)
		for calls.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if calls.Load() != 1 {
			t.Fatalf("background refresh preparer calls = %d, want 1", calls.Load())
		}
	})
	t.Run("cache miss", func(t *testing.T) {
		for {
			modelCacheMu.Lock()
			busy := modelCacheInflight[key]
			delete(modelCache, key)
			modelCacheMu.Unlock()
			if !busy {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		calls.Store(0)
		list()
		if calls.Load() != 1 {
			t.Fatalf("cache miss preparer calls = %d, want 1", calls.Load())
		}
	})
	if sawDeadline.Load() {
		t.Fatal("the script ran inside a discovery deadline")
	}
}

func TestApplyProbeEnvDiff(t *testing.T) {
	got := ApplyProbeEnvDiff([]string{"KEEP=1", "DROP=1", "CHANGE=old"}, ProbeEnvDiff{
		Set:   map[string]string{"CHANGE": "new", "ADD": "x"},
		Unset: []string{"DROP"},
	})
	want := []string{"KEEP=1", "ADD=x", "CHANGE=new"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("ApplyProbeEnvDiff = %v, want %v", got, want)
	}
}

// The script runs once per probe operation, at its
// entry point; every spawn inside that operation shares the result. OpenCode
// discovery is one such operation: `--version`, then `models --verbose`, then
// the bare `models` fallback when the catalog is empty.
func TestProbeOperationPreparesOnceForAllItsSpawns(t *testing.T) {
	t.Setenv("MULTICA_TASK_ID", "")
	dir := t.TempDir()
	logPath := filepath.Join(dir, "spawns.log")
	cli := filepath.Join(dir, "opencode")
	script := "#!/bin/sh\n" +
		"printf '%s %s\\n' \"${PROBE_ONLY-UNSET}\" \"$*\" >> '" + logPath + "'\n" +
		"[ \"$1\" = --version ] && echo 'opencode 1.0.0'\n" +
		"exit 0\n"
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	installTestPreparer(t, func(context.Context, string) (ProbeEnvDiff, bool) {
		calls.Add(1)
		return ProbeEnvDiff{Set: map[string]string{"PROBE_ONLY": "from-script"}}, true
	})

	if _, err := ListModels(context.Background(), "opencode", NewCommand(cli, nil)); err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	spawns := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(spawns) < 2 {
		t.Fatalf("want one operation with several spawns, got %d: %q", len(spawns), spawns)
	}
	for _, line := range spawns {
		if !strings.HasPrefix(line, "from-script ") {
			t.Errorf("spawn %q did not get the script's export", line)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("script runs = %d for %d spawns of one operation, want 1", n, len(spawns))
	}
}
