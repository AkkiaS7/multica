package taskfailure

import (
	"strings"
	"testing"
)

const claudeConnectionDropped = "API Error: Connection dropped (ECONNRESET). Check the gateway set in ANTHROPIC_BASE_URL, then try again."

const (
	claudeDirectConnectionDropped = "API Error: Connection dropped (ECONNRESET). A VPN, firewall, or security software can cause this. Check those or switch networks, then try again."
	claudeNoInternetRoute         = "API Error: No internet route — check your connection or VPN (ENETUNREACH)"
)

// Claude Code's connection errors, with and without a gateway, bare and inside
// the wrappers the Claude backend adds (exit status, stderr tail).
var claudeConnectionDroppedSamples = []struct {
	name string
	in   string
}{
	{"bare", claudeConnectionDropped},
	{"direct connection", claudeDirectConnectionDropped},
	{"no internet route", claudeNoInternetRoute},
	{"direct connection with exit wrapper", "claude exited with error: exit status 1\n" + claudeDirectConnectionDropped},
	{"exit wrapper", "claude exited with error: exit status 1\n" + claudeConnectionDropped},
	{"stderr tail", claudeConnectionDropped + "; claude stderr: [MCP] server ready"},
}

// Reset and connection errors printed by local tools: every backend that uses
// withAgentStderr appends the CLI's stderr tail to its error, so these reach
// the classifier next to an exit status without any model request having
// failed. Claude's own message starts a line and carries an errno field;
// "Connection dropped" mid-line or with any other parenthesis is not it.
var localConnectionResetSamples = []struct {
	name string
	in   string
	want Reason
}{
	{"mcp stderr errno", "claude exited with error: exit status 1; claude stderr: [MCP] read ECONNRESET", ReasonAgentProcessFailure},
	{"stderr go net error", "claude exited with error: exit status 1; claude stderr: read tcp 127.0.0.1:5000->127.0.0.1:6000: read: connection reset by peer", ReasonAgentProcessFailure},
	{"file name", "claude exited with error: exit status 1; claude stderr: cannot open fixtures/econnreset.log", ReasonAgentProcessFailure},
	{"mcp stderr connection dropped", "claude exited with error: exit status 1; claude stderr: [MCP] API Error: Connection dropped while fetching tool schema", ReasonAgentProcessFailure},
	{"mcp stderr claude sentence", "claude exited with error: exit status 1; claude stderr: [MCP] API Error: Connection dropped (ECONNRESET). Check those or switch networks", ReasonAgentProcessFailure},
	{"connection dropped without errno", "API Error: Connection dropped while fetching tool schema", ReasonAgentUnknown},
	{"zcode stderr no route", "zcode process exited before the turn completed; zcode stderr: [MCP] API Error: No internet route to the tool server", ReasonAgentProcessFailure},
	{"codex stderr claude sentence", "codex exited with error: exit status 1; codex stderr: API Error: Connection dropped (ECONNRESET). Check those or switch networks", ReasonAgentProcessFailure},
	{"cursor stderr claude sentence", "cursor-agent exited with error: exit status 1; cursor stderr: API Error: No internet route — check your connection or VPN (ENETUNREACH)", ReasonAgentProcessFailure},
	{"tool wording mid-line", "claude exited with error: exit status 1\nMCP tool initialization failed: API Error: Connection dropped (tool schema request)", ReasonAgentProcessFailure},
	{"bare open parenthesis", "claude exited with error: exit status 1\nAPI Error: Connection dropped (", ReasonAgentProcessFailure},
	{"non-errno parenthesis", "claude exited with error: exit status 1\nAPI Error: Connection dropped (tool schema request)", ReasonAgentProcessFailure},
}

func TestClassifyClaudeConnectionDroppedAsProviderNetwork(t *testing.T) {
	t.Parallel()
	for _, tc := range claudeConnectionDroppedSamples {
		for _, in := range []string{tc.in, strings.ToUpper(tc.in)} {
			if got := Classify(in); got != ReasonAgentProviderNetwork {
				t.Errorf("%s: Classify(%q) = %s, want %s", tc.name, in, got, ReasonAgentProviderNetwork)
			}
		}
	}
}

func TestClassifyLocalConnectionResetIsNotProviderNetwork(t *testing.T) {
	t.Parallel()
	for _, tc := range localConnectionResetSamples {
		if got := Classify(tc.in); got != tc.want {
			t.Errorf("%s: Classify(%q) = %s, want %s", tc.name, tc.in, got, tc.want)
		}
	}
}

// Provider evidence classified by an earlier rule still wins.
func TestClassifyClaudeConnectionDroppedKeepsSpecificReason(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		want Reason
	}{
		{"API Error: 401 unauthorized; " + claudeConnectionDropped, ReasonAgentProviderAuthOrAccess},
		{"API Error: 429 rate limit exceeded; " + claudeConnectionDropped, ReasonAgentProviderCapacityOrRateLimit},
		{"API Error: 502 Bad Gateway; " + claudeConnectionDropped, ReasonAgentProviderServerError},
	} {
		if got := Classify(tc.in); got != tc.want {
			t.Errorf("Classify(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

var legacyCatchallReasons = []string{string(ReasonAgentUnknown), string(ReasonAgentProcessFailure), "agent_error"}

// An installed daemon predating the witness files the gateway drop under a
// catchall, which is off the retry allowlist; the server upgrades it.
func TestNormalizeDaemonReasonUpgradesClaudeConnectionDropped(t *testing.T) {
	t.Parallel()
	for _, tc := range claudeConnectionDroppedSamples {
		for _, legacy := range legacyCatchallReasons {
			if got := NormalizeDaemonReason(legacy, tc.in); got != ReasonAgentProviderNetwork {
				t.Errorf("%s: NormalizeDaemonReason(%q) = %s, want %s", tc.name, legacy, got, ReasonAgentProviderNetwork)
			}
		}
	}
}

// A reset printed by a local tool keeps the legacy reason, so it is not
// retried as a provider cut.
func TestNormalizeDaemonReasonKeepsLocalConnectionReset(t *testing.T) {
	t.Parallel()
	for _, tc := range localConnectionResetSamples {
		for _, legacy := range legacyCatchallReasons {
			if got := NormalizeDaemonReason(legacy, tc.in); got.String() != legacy {
				t.Errorf("%s: NormalizeDaemonReason(%q) = %s, want unchanged", tc.name, legacy, got)
			}
		}
	}
}

// A specific reason the daemon already chose is not overridden, and neither is
// a co-occurring provider signal that Classify ranks higher.
func TestNormalizeDaemonReasonClaudeConnectionDroppedKeepsOtherReasons(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{string(ReasonAgentProviderAuthOrAccess), string(ReasonAgentTimeout)} {
		if got := NormalizeDaemonReason(reason, claudeConnectionDropped); got.String() != reason {
			t.Errorf("NormalizeDaemonReason(%q) = %s, want unchanged", reason, got)
		}
	}
	withAuth := "API Error: 401 unauthorized; " + claudeConnectionDropped
	if got := NormalizeDaemonReason(string(ReasonAgentUnknown), withAuth); got != ReasonAgentUnknown {
		t.Errorf("NormalizeDaemonReason(unknown, %q) = %s, want unchanged", withAuth, got)
	}
}

// A legacy preparation failure whose setup-CLI output carries the sentence
// died before any agent ran, so it stays environment_prepare_failed.
func TestNormalizeDaemonReasonKeepsEnvironmentPrepareOverClaudeConnectionDropped(t *testing.T) {
	t.Parallel()
	for _, prefix := range legacyEnvironmentPrepareWitnesses {
		in := prefix + " setup cli: exit status 1: " + claudeConnectionDropped
		for _, legacy := range legacyCatchallReasons {
			if got := NormalizeDaemonReason(legacy, in); got != ReasonEnvironmentPrepareFailed {
				t.Errorf("NormalizeDaemonReason(%q, %q) = %s, want %s", legacy, in, got, ReasonEnvironmentPrepareFailed)
			}
		}
	}
}
