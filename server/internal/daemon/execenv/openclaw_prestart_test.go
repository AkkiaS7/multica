//go:build !windows

package execenv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/multica-ai/multica/server/pkg/agent"
)

// OpenClaw config discovery is not covered by the prestart script: it may
// run in the preparation helper process, which has no prestart
// configuration, so it keeps the daemon environment in-process too.
func TestOpenclawConfigDiscoveryIgnoresPrestart(t *testing.T) {
	t.Setenv("MULTICA_TASK_ID", "")
	var calls atomic.Int32
	agent.SetProbeEnvPreparer(func(context.Context, string) (agent.ProbeEnvDiff, bool) {
		calls.Add(1)
		return agent.ProbeEnvDiff{Set: map[string]string{"PROBE_ONLY": "from-script"}}, true
	})
	t.Cleanup(func() { agent.SetProbeEnvPreparer(nil) })

	dir := t.TempDir()
	record := filepath.Join(dir, "probes.log")
	shim := writeShim(t, dir, "#!/bin/sh\n"+
		"printf '%s %s\\n' \"${PROBE_ONLY-UNSET}\" \"$*\" >> '"+record+"'\n"+
		"[ \"$*\" = 'config file' ] && echo '"+filepath.Join(dir, "missing", "openclaw.json")+"'\n"+
		"exit 0\n", "")
	if _, _, err := openclawActiveConfigPath(shim, openclawCLITimeout); err != nil {
		t.Fatalf("openclawActiveConfigPath: %v", err)
	}
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if !strings.HasPrefix(line, "UNSET ") {
			t.Fatalf("OpenClaw config probe %q got the prestart environment", line)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("prestart ran %d times for OpenClaw config discovery, want 0", n)
	}
}
