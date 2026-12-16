package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
)

const (
	signingSecretAutopilotID = "11111111-1111-4111-8111-111111111111"
	signingSecretTriggerID   = "22222222-2222-4222-8222-222222222222"
	// Synthetic fixture values; none of them is a real credential.
	signingSecretTestValue    = "synthetic-signing-secret-0123456789"
	signingSecretWebhookToken = "awt_synthetic-token-7890"
	signingSecretWebhookPath  = "/api/webhooks/autopilots/" + signingSecretWebhookToken
	signingSecretWebhookURL   = "https://hooks.example.com" + signingSecretWebhookPath
)

func newAutopilotTriggerSigningSecretTestCmd(stdin string, flags map[string]string) *cobra.Command {
	cmd := &cobra.Command{Use: "trigger-signing-secret"}
	cmd.Flags().Bool("secret-stdin", false, "")
	cmd.Flags().Bool("clear", false, "")
	cmd.Flags().String("output", "table", "")
	for k, v := range flags {
		_ = cmd.Flags().Set(k, v)
	}
	cmd.SetIn(strings.NewReader(stdin))
	return cmd
}

// signingSecretTestServer answers the PUT with a full trigger response that,
// like the real server, carries the webhook credential and secret hint.
func signingSecretTestServer(t *testing.T, hasSecret bool) (*httptest.Server, func() []map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wantPath := "/api/autopilots/" + signingSecretAutopilotID + "/triggers/" + signingSecretTriggerID + "/signing-secret"
		if r.Method != http.MethodPut || r.URL.Path != wantPath {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("request body is not JSON: %v", err)
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		resp := map[string]any{
			"id":                  signingSecretTriggerID,
			"autopilot_id":        signingSecretAutopilotID,
			"kind":                "webhook",
			"enabled":             true,
			"provider":            "generic",
			"webhook_token":       signingSecretWebhookToken,
			"webhook_path":        signingSecretWebhookPath,
			"webhook_url":         signingSecretWebhookURL,
			"has_signing_secret":  hasSecret,
			"signing_secret_hint": nil,
			"label":               "deploy hook",
		}
		if hasSecret {
			resp["signing_secret_hint"] = signingSecretTestValue[len(signingSecretTestValue)-4:]
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]any(nil), bodies...)
	}
}

func assertNoSigningSecretLeak(t *testing.T, out string) {
	t.Helper()
	for _, secret := range []string{
		signingSecretTestValue,
		signingSecretWebhookToken,
		signingSecretWebhookPath,
		signingSecretWebhookURL,
		signingSecretTestValue[len(signingSecretTestValue)-4:],
		"webhook_token", "webhook_path", "webhook_url", "signing_secret_hint", "label",
	} {
		if strings.Contains(out, secret) {
			t.Fatalf("output leaked %q:\n%s", secret, out)
		}
	}
}

func TestRunAutopilotTriggerSigningSecretStdinJSONIsAllowListed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stdin string
	}{
		{"no trailing newline", signingSecretTestValue},
		{"LF", signingSecretTestValue + "\n"},
		{"CRLF", signingSecretTestValue + "\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, bodies := signingSecretTestServer(t, true)
			setCLITestServerEnv(t, srv.URL)
			t.Setenv("MULTICA_TOKEN", "mat_test-token")

			cmd := newAutopilotTriggerSigningSecretTestCmd(tc.stdin, map[string]string{"secret-stdin": "true", "output": "json"})
			out, err := captureStdout(t, func() error {
				return runAutopilotTriggerSigningSecret(cmd, []string{signingSecretAutopilotID, signingSecretTriggerID})
			})
			if err != nil {
				t.Fatalf("runAutopilotTriggerSigningSecret: %v", err)
			}

			got := bodies()
			if len(got) != 1 {
				t.Fatalf("PUT count = %d, want 1", len(got))
			}
			if len(got[0]) != 1 || got[0]["signing_secret"] != signingSecretTestValue {
				t.Fatalf("request body = %#v, want only the stripped secret", got[0])
			}

			assertNoSigningSecretLeak(t, out)
			var view map[string]any
			if err := json.Unmarshal([]byte(out), &view); err != nil {
				t.Fatalf("output is not JSON: %v\n%s", err, out)
			}
			want := map[string]any{
				"id":                 signingSecretTriggerID,
				"kind":               "webhook",
				"provider":           "generic",
				"enabled":            true,
				"has_signing_secret": true,
			}
			if len(view) != len(want) {
				t.Fatalf("output keys = %v, want exactly %v", view, want)
			}
			for k, v := range want {
				if view[k] != v {
					t.Errorf("%s = %#v, want %#v", k, view[k], v)
				}
			}
		})
	}
}

func TestRunAutopilotTriggerSigningSecretTableIsAllowListed(t *testing.T) {
	srv, _ := signingSecretTestServer(t, true)
	setCLITestServerEnv(t, srv.URL)
	t.Setenv("MULTICA_TOKEN", "mat_test-token")

	cmd := newAutopilotTriggerSigningSecretTestCmd(signingSecretTestValue+"\n", map[string]string{"secret-stdin": "true"})
	out, err := captureStdout(t, func() error {
		return runAutopilotTriggerSigningSecret(cmd, []string{signingSecretAutopilotID, signingSecretTriggerID})
	})
	if err != nil {
		t.Fatalf("runAutopilotTriggerSigningSecret: %v", err)
	}
	assertNoSigningSecretLeak(t, out)
	for _, want := range []string{"HAS_SIGNING_SECRET", signingSecretTriggerID, "webhook", "generic", "yes"} {
		if !strings.Contains(out, want) {
			t.Errorf("table output missing %q:\n%s", want, out)
		}
	}
}

func TestRunAutopilotTriggerSigningSecretClearSendsEmptySecret(t *testing.T) {
	srv, bodies := signingSecretTestServer(t, false)
	setCLITestServerEnv(t, srv.URL)
	t.Setenv("MULTICA_TOKEN", "mat_test-token")

	// --clear must not consume stdin, even when something is piped in.
	cmd := newAutopilotTriggerSigningSecretTestCmd("ignored", map[string]string{"clear": "true", "output": "json"})
	out, err := captureStdout(t, func() error {
		return runAutopilotTriggerSigningSecret(cmd, []string{signingSecretAutopilotID, signingSecretTriggerID})
	})
	if err != nil {
		t.Fatalf("runAutopilotTriggerSigningSecret: %v", err)
	}
	got := bodies()
	if len(got) != 1 {
		t.Fatalf("PUT count = %d, want 1", len(got))
	}
	if v, ok := got[0]["signing_secret"]; !ok || v != "" {
		t.Fatalf("request body = %#v, want signing_secret \"\"", got[0])
	}
	assertNoSigningSecretLeak(t, out)
	var view map[string]any
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if view["has_signing_secret"] != false {
		t.Errorf("has_signing_secret = %#v, want false", view["has_signing_secret"])
	}
}

func TestRunAutopilotTriggerSigningSecretRejectsBadInputWithoutRequest(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stdin   string
		flags   map[string]string
		wantErr string
	}{
		{"no mode", signingSecretTestValue, nil, "one of --secret-stdin or --clear is required"},
		{"both modes", signingSecretTestValue, map[string]string{"secret-stdin": "true", "clear": "true"}, "cannot be combined"},
		{"bad output", signingSecretTestValue, map[string]string{"secret-stdin": "true", "output": "yaml"}, "--output must be table or json"},
		{"empty", "", map[string]string{"secret-stdin": "true"}, "empty input"},
		{"only newline", "\n", map[string]string{"secret-stdin": "true"}, "empty input"},
		{"too short", "short-secret\n", map[string]string{"secret-stdin": "true"}, "at least 16 characters"},
		{"two trailing newlines", signingSecretTestValue + "\n\n", map[string]string{"secret-stdin": "true"}, "single line"},
		{"multi line", signingSecretTestValue + "\n" + signingSecretTestValue, map[string]string{"secret-stdin": "true"}, "single line"},
		{"leading space", " " + signingSecretTestValue, map[string]string{"secret-stdin": "true"}, "whitespace"},
		{"trailing tab", signingSecretTestValue + "\t\n", map[string]string{"secret-stdin": "true"}, "whitespace"},
		{"invalid UTF-8", signingSecretTestValue + "\xff", map[string]string{"secret-stdin": "true"}, "UTF-8"},
		{"oversized", strings.Repeat("a", maxSigningSecretStdinBytes+1), map[string]string{"secret-stdin": "true"}, "exceeds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}))
			defer srv.Close()
			setCLITestServerEnv(t, srv.URL)
			t.Setenv("MULTICA_TOKEN", "mat_test-token")

			cmd := newAutopilotTriggerSigningSecretTestCmd(tc.stdin, tc.flags)
			out, err := captureStdout(t, func() error {
				return runAutopilotTriggerSigningSecret(cmd, []string{signingSecretAutopilotID, signingSecretTriggerID})
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), signingSecretTestValue) || strings.Contains(out, signingSecretTestValue) {
				t.Fatalf("error or output echoed the secret: %v\n%s", err, out)
			}
		})
	}
}

func TestReadSigningSecretAcceptsExactly16Characters(t *testing.T) {
	got, err := readSigningSecret(strings.NewReader("0123456789abcdef\n"))
	if err != nil || got != "0123456789abcdef" {
		t.Fatalf("readSigningSecret = %q, %v", got, err)
	}
}

// The secret must not be accepted as a command-line value: no flag of the
// registered command takes a string that could carry it.
func TestAutopilotTriggerSigningSecretHasNoSecretValueFlag(t *testing.T) {
	cmd := autopilotTriggerSigningSecretCmd
	for _, name := range []string{"secret", "signing-secret", "value"} {
		if cmd.Flags().Lookup(name) != nil {
			t.Errorf("unexpected flag --%s", name)
		}
	}
	for _, name := range []string{"secret-stdin", "clear"} {
		f := cmd.Flags().Lookup(name)
		if f == nil || f.Value.Type() != "bool" {
			t.Errorf("--%s must exist as a bool flag", name)
		}
	}
}

func TestRunAutopilotTriggerListShowsSigningSecretState(t *testing.T) {
	const (
		signedID   = "22222222-2222-2222-2222-222222222222"
		unsignedID = "33333333-3333-3333-3333-333333333333"
		scheduleID = "44444444-4444-4444-4444-444444444444"
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/autopilots/"+signingSecretAutopilotID {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"autopilot": map[string]any{"id": signingSecretAutopilotID, "status": "active"},
			"triggers": []map[string]any{
				{"id": signedID, "kind": "webhook", "enabled": true, "has_signing_secret": true, "webhook_token": signingSecretWebhookToken},
				{"id": unsignedID, "kind": "webhook", "enabled": true, "has_signing_secret": false},
				{"id": scheduleID, "kind": "schedule", "enabled": true, "has_signing_secret": false, "cron_expression": "0 9 * * *"},
			},
		})
	}))
	defer srv.Close()
	setCLITestServerEnv(t, srv.URL)
	t.Setenv("MULTICA_TOKEN", "mat_test-token")

	cmd := newAutopilotTriggerListTestCmd("table")
	_ = cmd.Flags().Set("full-id", "true")
	out, err := captureStdout(t, func() error {
		return runAutopilotTriggerList(cmd, []string{signingSecretAutopilotID})
	})
	if err != nil {
		t.Fatalf("runAutopilotTriggerList: %v", err)
	}
	if strings.Contains(out, signingSecretWebhookToken) {
		t.Fatalf("table leaked webhook token:\n%s", out)
	}
	if !strings.Contains(out, "SIGNED") {
		t.Fatalf("table missing SIGNED column:\n%s", out)
	}
	rowFields := map[string][]string{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 {
			rowFields[fields[0]] = fields
		}
	}
	if f := rowFields[signedID]; len(f) < 3 || f[len(f)-1] != "yes" {
		t.Errorf("signed webhook row = %v, want SIGNED yes", f)
	}
	if f := rowFields[unsignedID]; len(f) < 3 || f[len(f)-1] != "no" {
		t.Errorf("unsigned webhook row = %v, want SIGNED no", f)
	}
	if f := rowFields[scheduleID]; len(f) < 3 || f[len(f)-1] == "no" || f[len(f)-1] == "yes" {
		t.Errorf("schedule row = %v, want empty SIGNED", f)
	}

	out, err = captureStdout(t, func() error {
		return runAutopilotTriggerList(newAutopilotTriggerListTestCmd("json"), []string{signingSecretAutopilotID})
	})
	if err != nil {
		t.Fatalf("runAutopilotTriggerList (json): %v", err)
	}
	var got struct {
		Triggers []map[string]any `json:"triggers"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("json output is not valid JSON: %v\n%s", err, out)
	}
	if len(got.Triggers) != 3 || got.Triggers[0]["has_signing_secret"] != true || got.Triggers[1]["has_signing_secret"] != false {
		t.Fatalf("has_signing_secret not preserved: %#v", got.Triggers)
	}
}

func TestRunAutopilotGetShowsSigningSecretState(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/autopilots/"+signingSecretAutopilotID {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"autopilot": map[string]any{"id": signingSecretAutopilotID},
			"triggers": []map[string]any{
				{"id": signingSecretTriggerID, "kind": "webhook", "has_signing_secret": true,
					"webhook_token": signingSecretWebhookToken, "webhook_path": signingSecretWebhookPath, "webhook_url": signingSecretWebhookURL},
			},
		})
	}))
	defer srv.Close()
	setCLITestServerEnv(t, srv.URL)
	t.Setenv("MULTICA_TOKEN", "mat_test-token")

	out, err := captureStdout(t, func() error {
		return runAutopilotGet(newAutopilotGetTestCmd(), []string{signingSecretAutopilotID})
	})
	if err != nil {
		t.Fatalf("runAutopilotGet: %v", err)
	}
	for _, secret := range []string{signingSecretWebhookToken, signingSecretWebhookPath, signingSecretWebhookURL} {
		if strings.Contains(out, secret) {
			t.Fatalf("get leaked %q:\n%s", secret, out)
		}
	}
	var got struct {
		Triggers []map[string]any `json:"triggers"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if len(got.Triggers) != 1 || got.Triggers[0]["has_signing_secret"] != true {
		t.Fatalf("has_signing_secret = %#v, want true", got.Triggers)
	}
}
