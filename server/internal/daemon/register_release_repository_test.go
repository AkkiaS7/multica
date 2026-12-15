package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// The web UI checks a daemon's own release channel for CLI updates, so every
// register request carries the repository this CLI updates from.
func TestRegisterReportsReleaseRepository(t *testing.T) {
	var mu sync.Mutex
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/daemon/register" {
			w.WriteHeader(http.StatusOK)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		got = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(RegisterResponse{
			Runtimes: []Runtime{{ID: "rt-1", Name: "Codex", Provider: "codex", Status: "online"}},
		})
	}))
	t.Cleanup(srv.Close)

	d := freshDaemon(srv.URL)
	d.cfg.CLIVersion = "v0.15.0-selfhost.2"
	d.cfg.ReleaseRepository = "example-owner/multica"

	builtins := []map[string]string{{"name": "Codex", "type": "codex", "version": "1.0.0", "status": "online"}}
	if _, err := d.registerBuiltinRuntimesForWorkspaceLocked(context.Background(), "ws-1", builtins); err != nil {
		t.Fatalf("register: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if got == nil {
		t.Fatal("register request was not sent")
	}
	if got["release_repository"] != "example-owner/multica" {
		t.Errorf("release_repository = %#v, want %q", got["release_repository"], "example-owner/multica")
	}
	if got["cli_version"] != "v0.15.0-selfhost.2" {
		t.Errorf("cli_version = %#v, want %q", got["cli_version"], "v0.15.0-selfhost.2")
	}
}
