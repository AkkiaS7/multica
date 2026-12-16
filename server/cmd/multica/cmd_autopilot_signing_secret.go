package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

const (
	// minSigningSecretLen mirrors the server's floor for a non-empty secret
	// (SetAutopilotTriggerSigningSecret); checking it locally fails fast
	// before any request is made.
	minSigningSecretLen = 16
	// maxSigningSecretStdinBytes bounds how much stdin is read. A signing
	// secret is a short single line; anything larger is a wrong pipe.
	maxSigningSecretStdinBytes = 4096
)

// signingSecretOutputFields is the allow-list of trigger fields the
// trigger-signing-secret command prints. The server response also carries
// webhook_token / webhook_path / webhook_url (each enough to fire the
// autopilot) and signing_secret_hint; none of them are echoed here.
var signingSecretOutputFields = []string{"id", "kind", "provider", "enabled", "has_signing_secret"}

func runAutopilotTriggerSigningSecret(cmd *cobra.Command, args []string) error {
	fromStdin, _ := cmd.Flags().GetBool("secret-stdin")
	clearSecret, _ := cmd.Flags().GetBool("clear")
	switch {
	case fromStdin && clearSecret:
		return fmt.Errorf("--secret-stdin and --clear cannot be combined")
	case !fromStdin && !clearSecret:
		return fmt.Errorf("one of --secret-stdin or --clear is required")
	}
	output, _ := cmd.Flags().GetString("output")
	if output != "table" && output != "json" {
		return fmt.Errorf("--output must be table or json")
	}

	secret := ""
	if fromStdin {
		var err error
		secret, err = readSigningSecret(cmd.InOrStdin())
		if err != nil {
			return err
		}
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	autopilotRef, err := resolveAutopilotID(ctx, client, args[0])
	if err != nil {
		return fmt.Errorf("resolve autopilot: %w", err)
	}
	triggerRef, err := resolveAutopilotTriggerID(ctx, client, autopilotRef.ID, args[1])
	if err != nil {
		return fmt.Errorf("resolve trigger: %w", err)
	}

	var result map[string]any
	path := "/api/autopilots/" + autopilotRef.ID + "/triggers/" + triggerRef.ID + "/signing-secret"
	if err := client.PutJSON(ctx, path, map[string]string{"signing_secret": secret}, &result); err != nil {
		return autopilotWriteRequestError("set signing secret", err)
	}

	view := signingSecretResultView(result)
	if output == "json" {
		return cli.PrintJSON(os.Stdout, view)
	}
	enabled := "no"
	if v, _ := view["enabled"].(bool); v {
		enabled = "yes"
	}
	signed := "no"
	if v, _ := view["has_signing_secret"].(bool); v {
		signed = "yes"
	}
	cli.PrintTable(os.Stdout,
		[]string{"ID", "KIND", "PROVIDER", "ENABLED", "HAS_SIGNING_SECRET"},
		[][]string{{strVal(view, "id"), strVal(view, "kind"), strVal(view, "provider"), enabled, signed}},
	)
	return nil
}

// signingSecretResultView projects the server response onto the output
// allow-list. Fields missing from the response are left out rather than
// invented.
func signingSecretResultView(result map[string]any) map[string]any {
	view := make(map[string]any, len(signingSecretOutputFields))
	for _, field := range signingSecretOutputFields {
		if v, ok := result[field]; ok {
			view[field] = v
		}
	}
	return view
}

// readSigningSecret reads a signing secret from r. Exactly one trailing "\n"
// or "\r\n" is stripped (what `echo` or a text file adds); everything else
// must already be the exact secret, because the server trims surrounding
// whitespace and a sender signing with the untrimmed value would never match.
// Error messages never include the input.
func readSigningSecret(r io.Reader) (string, error) {
	if f, ok := r.(*os.File); ok {
		if info, err := f.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
			return "", errors.New("--secret-stdin refuses to read from a terminal (input would be echoed); pipe or redirect the secret instead")
		}
	}
	buf, err := io.ReadAll(io.LimitReader(r, maxSigningSecretStdinBytes+1))
	if err != nil {
		return "", fmt.Errorf("read --secret-stdin: %w", err)
	}
	if len(buf) > maxSigningSecretStdinBytes {
		return "", fmt.Errorf("--secret-stdin: input exceeds %d bytes", maxSigningSecretStdinBytes)
	}
	secret := string(buf)
	if strings.HasSuffix(secret, "\r\n") {
		secret = strings.TrimSuffix(secret, "\r\n")
	} else {
		secret = strings.TrimSuffix(secret, "\n")
	}
	switch {
	case secret == "":
		return "", errors.New("--secret-stdin: empty input; use --clear to remove the signing secret")
	case !utf8.ValidString(secret):
		return "", errors.New("--secret-stdin: input is not valid UTF-8")
	case strings.ContainsAny(secret, "\r\n"):
		return "", errors.New("--secret-stdin: secret must be a single line")
	case strings.TrimSpace(secret) != secret:
		return "", errors.New("--secret-stdin: secret must not start or end with whitespace")
	case len(secret) < minSigningSecretLen:
		return "", fmt.Errorf("--secret-stdin: secret must be at least %d characters", minSigningSecretLen)
	}
	return secret, nil
}
