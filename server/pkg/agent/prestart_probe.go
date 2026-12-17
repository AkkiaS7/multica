package agent

// The daemon's prestart script for runtime CLI spawns
// outside an agent run (version detection, model discovery, ...).
//
// The script must not run inside a probe's own deadline: a probe sets its
// timeout first and builds the *exec.Cmd with it, and RPC-style discoveries
// keep checking that context afterwards, so time spent in the script would
// come straight out of the CLI's budget. The probe entry points therefore
// prepare the environment change first and carry it in the context; the
// command built from that context picks it up and startOwnedProcessTree only
// applies it.

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"weak"
)

// ProbeEnvDiff is what the prestart script changed: variables to set and
// variables to remove.
type ProbeEnvDiff struct {
	Set   map[string]string
	Unset []string
}

// ProbeEnvPreparer runs the prestart script for one probe of the CLI at path.
// ok=false (no script, or it failed) means the CLI keeps its environment.
// ctx carries the caller's cancellation but no probe deadline.
type ProbeEnvPreparer func(ctx context.Context, path string) (diff ProbeEnvDiff, ok bool)

var probeEnvPreparer atomic.Pointer[ProbeEnvPreparer]

// SetProbeEnvPreparer installs the preparer; nil removes it.
func SetProbeEnvPreparer(p ProbeEnvPreparer) {
	if p == nil {
		probeEnvPreparer.Store(nil)
		return
	}
	probeEnvPreparer.Store(&p)
}

// ApplyProbeEnvDiff returns env with diff applied.
func ApplyProbeEnvDiff(env []string, diff ProbeEnvDiff) []string {
	drop := make(map[string]bool, len(diff.Set)+len(diff.Unset))
	for _, k := range diff.Unset {
		drop[k] = true
	}
	keys := make([]string, 0, len(diff.Set))
	for k := range diff.Set {
		drop[k] = true
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(env)+len(keys))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if !drop[k] {
			out = append(out, kv)
		}
	}
	for _, k := range keys {
		out = append(out, k+"="+diff.Set[k])
	}
	return out
}

type preparedProbeEnvKey struct{}

type preparedProbeEnv struct {
	diff ProbeEnvDiff
	ok   bool
}

// prepareProbeEnv runs the preparer before a probe entry point sets its own
// deadline. A context that already carries a prepared environment is
// returned unchanged, so nested entry points run the script once.
func prepareProbeEnv(ctx context.Context, path string) context.Context {
	p := probeEnvPreparer.Load()
	if p == nil {
		return ctx
	}
	if _, done := ctx.Value(preparedProbeEnvKey{}).(*preparedProbeEnv); done {
		return ctx
	}
	diff, ok := (*p)(ctx, path)
	return context.WithValue(ctx, preparedProbeEnvKey{}, &preparedProbeEnv{diff: diff, ok: ok})
}

// WithoutProbeEnv marks probes started from ctx as not covered by the
// prestart script: they keep the daemon environment and the script does not
// run for them.
func WithoutProbeEnv(ctx context.Context) context.Context {
	return context.WithValue(ctx, preparedProbeEnvKey{}, &preparedProbeEnv{})
}

type modelProbePathKey struct{}

// withModelProbePath records, for ListModels, which CLI a discovery would
// spawn. The prestart script runs only where a discovery actually starts (see
// prepareModelProbeEnv): a static catalog, a fresh cache hit, or a stale hit
// whose refresh is already in flight spawns nothing and runs nothing.
func withModelProbePath(ctx context.Context, path string) context.Context {
	if probeEnvPreparer.Load() == nil {
		return ctx
	}
	return context.WithValue(ctx, modelProbePathKey{}, path)
}

// prepareModelProbeEnv runs the prestart script for a model discovery that
// is about to run, before its deadline is set.
func prepareModelProbeEnv(ctx context.Context) context.Context {
	path, ok := ctx.Value(modelProbePathKey{}).(string)
	if !ok {
		return ctx
	}
	return prepareProbeEnv(ctx, path)
}

// boundProbeEnv is what a command built by Command.exec/execVia carries to
// its start: the environment prepared by an entry point, or, when there was
// none, the context the command was built with.
type boundProbeEnv struct {
	prepared *preparedProbeEnv
	ctx      context.Context
}

var preparedByCmd sync.Map // weak.Pointer[exec.Cmd] -> *boundProbeEnv

// bindPreparedProbeEnv attaches the environment prepared on ctx, or ctx
// itself, to the command built from it. The entry disappears with the
// command if it is never started.
func bindPreparedProbeEnv(ctx context.Context, cmd *exec.Cmd) {
	prepared, ok := ctx.Value(preparedProbeEnvKey{}).(*preparedProbeEnv)
	if !ok && probeEnvPreparer.Load() == nil {
		return
	}
	key := weak.Make(cmd)
	preparedByCmd.Store(key, &boundProbeEnv{prepared: prepared, ctx: ctx})
	runtime.AddCleanup(cmd, func(k weak.Pointer[exec.Cmd]) { preparedByCmd.Delete(k) }, key)
}

// applyProbeEnvHook runs at the single start point of every runtime process.
// Task launches are left alone: they carry the task env, with the task-context
// prestart result already layered in by the daemon.
func applyProbeEnvHook(cmd *exec.Cmd) {
	var prepared *preparedProbeEnv
	ctx := context.Background()
	if v, ok := preparedByCmd.LoadAndDelete(weak.Make(cmd)); ok {
		bound := v.(*boundProbeEnv)
		prepared, ctx = bound.prepared, bound.ctx
	}
	p := probeEnvPreparer.Load()
	if prepared == nil && p == nil {
		return
	}
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	if isTaskLaunchEnv(env) {
		return
	}
	if prepared == nil {
		// Not reached through a preparing entry point: the script runs now,
		// with the command's own context, so it shares the caller's deadline
		// and stops when the caller is cancelled.
		diff, ok := (*p)(ctx, cmd.Path)
		prepared = &preparedProbeEnv{diff: diff, ok: ok}
	}
	if prepared.ok {
		cmd.Env = ApplyProbeEnvDiff(env, prepared.diff)
	}
}

// taskLaunchEnvKeys mark an environment the daemon assembled for a task: a
// cold launch carries MULTICA_TASK_ID directly, while a pooled (warm) provider
// child gets its per-task values through TaskEnvFileEnv instead, because
// PreparePooledChildEnv strips the volatile task keys from its static env.
var taskLaunchEnvKeys = []string{"MULTICA_TASK_ID", TaskEnvFileEnv}

// isTaskLaunchEnv reports an env the daemon assembled for a task. A value
// equal to the daemon's own inherited one (a daemon started from inside a
// task shell) does not count.
func isTaskLaunchEnv(env []string) bool {
	for _, key := range taskLaunchEnvKeys {
		inherited, hasInherited := os.LookupEnv(key)
		prefix := key + "="
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, prefix); ok && (!hasInherited || v != inherited) {
				return true
			}
		}
	}
	return false
}
