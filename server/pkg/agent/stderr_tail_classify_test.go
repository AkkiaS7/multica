package agent

import (
	"testing"

	"github.com/multica-ai/multica/server/pkg/taskfailure"
)

// The classifier recognises Claude Code's connection errors only in a
// backend's own error, never in the stderr tail withAgentStderr appends, where
// a local MCP server or tool can print the same sentence. This ties the
// classifier's stderr marker to the wrapper's real format for every label.
func TestClaudeConnectionErrorIgnoredInAgentStderr(t *testing.T) {
	t.Parallel()
	tails := []string{
		"[MCP] API Error: Connection dropped (ECONNRESET). Check those or switch networks, then try again.",
		"[MCP] API Error: No internet route — check your connection or VPN (ENETUNREACH)",
		// On a later line of the tail the sentence starts a line, so only the
		// stderr cut keeps it out.
		"[MCP] tool server failed\nAPI Error: Connection dropped (ECONNRESET). Check those or switch networks, then try again.",
		"[MCP] tool server failed\nAPI Error: No internet route — check your connection or VPN (ENETUNREACH)",
	}
	for _, label := range []string{"amp", "codebuddy", "agy", "copilot", "droid", "claude", "devin", "codex", "dsh", "cursor", "zcode", "qwen", "OpenClaw"} {
		for _, tail := range tails {
			raw := withAgentStderr(label+" process exited before the turn completed", label, tail)
			if got := taskfailure.Classify(raw); got == taskfailure.ReasonAgentProviderNetwork {
				t.Errorf("Classify(%q) = %s, want a non-network reason", raw, got)
			}
			for _, legacy := range []string{"agent_error.unknown", "agent_error.process_failure", "agent_error"} {
				if got := taskfailure.NormalizeDaemonReason(legacy, raw); got == taskfailure.ReasonAgentProviderNetwork {
					t.Errorf("NormalizeDaemonReason(%q, %q) = %s, want unchanged", legacy, raw, got)
				}
			}
		}
	}
	// The same sentence as the backend's own error is still a provider cut.
	raw := withAgentStderr("API Error: Connection dropped (ECONNRESET). A VPN, firewall, or security software can cause this.", "claude", "[MCP] server ready")
	if got := taskfailure.Classify(raw); got != taskfailure.ReasonAgentProviderNetwork {
		t.Errorf("Classify(%q) = %s, want %s", raw, got, taskfailure.ReasonAgentProviderNetwork)
	}
}
