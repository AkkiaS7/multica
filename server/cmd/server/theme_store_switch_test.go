package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/handler"
	"github.com/multica-ai/multica/server/internal/realtime"
	dbfx "github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/themestore"
)

// TestThemeStoreDisabledSwitchMakesNoRegistryRequests points the store at a
// local registry that counts every request, turns the store off with
// MULTICA_THEME_STORE_DISABLED, and drives every store route: each answers 404
// and the registry is never contacted.
func TestThemeStoreDisabledSwitchMakesNoRegistryRequests(t *testing.T) {
	var hits atomic.Int32
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "unexpected registry request", http.StatusTeapot)
	}))
	defer registry.Close()
	t.Setenv("MULTICA_THEME_REGISTRY_URL", registry.URL+"/index.json")

	for _, value := range []string{"true", "1", "TRUE", " true "} {
		t.Run(value, func(t *testing.T) {
			t.Setenv(themestore.DisabledEnv, value)
			store := themeStoreFromEnv()
			if store != nil {
				t.Fatalf("%s=%q: want no store", themestore.DisabledEnv, value)
			}
			h := &handler.Handler{ThemeStore: store}
			r := chi.NewRouter()
			r.Get("/api/theme-store/themes", h.ListStoreThemes)
			r.Get("/api/theme-store/themes/{themeId}/package", h.GetStoreThemePackage)
			r.Get("/api/theme-store/themes/{themeId}/screenshots/{mode}", h.GetStoreThemeScreenshot)
			for _, path := range []string{
				"/api/theme-store/themes",
				"/api/theme-store/themes/sample/package",
				"/api/theme-store/themes/sample/screenshots/light",
			} {
				w := httptest.NewRecorder()
				r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
				if w.Code != http.StatusNotFound {
					t.Errorf("%s: want 404 with the store disabled, got %d", path, w.Code)
				}
			}
		})
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("registry requests = %d, want 0 with the store disabled", n)
	}
}

// TestThemeStoreStaysOnByDefault keeps the existing behavior: with the switch
// unset or set to anything but true/1, the store is built.
func TestThemeStoreStaysOnByDefault(t *testing.T) {
	t.Setenv("MULTICA_THEME_REGISTRY_URL", "")
	for _, value := range []string{"", "false", "0", "no"} {
		t.Setenv(themestore.DisabledEnv, value)
		if themeStoreFromEnv() == nil {
			t.Errorf("%s=%q: want the store on", themestore.DisabledEnv, value)
		}
	}
}

// TestThemeStoreDisabledSwitchHidesTheStoreInConfig assembles the real router
// and checks the /api/config contract: theme_store_enabled is true by default
// and omitted when MULTICA_THEME_STORE_DISABLED turns the store off.
func TestThemeStoreDisabledSwitchHidesTheStoreInConfig(t *testing.T) {
	if testPool == nil {
		t.Skip("no database connection")
	}
	t.Setenv("MULTICA_THEME_REGISTRY_URL", "")
	check := func(t *testing.T, value string, want bool) {
		t.Helper()
		t.Setenv(themestore.DisabledEnv, value)
		router, _ := NewRouterWithOptions(testPool, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil, RouterOptions{})
		var config map[string]json.RawMessage
		dbfx.Call(t, router.ServeHTTP, dbfx.JSONRequest(http.MethodGet, "/api/config", nil)).Want(http.StatusOK).JSON(&config)
		raw, ok := config["theme_store_enabled"]
		if want && string(raw) != "true" {
			t.Fatalf("%s=%q: theme_store_enabled = %s, want true", themestore.DisabledEnv, value, raw)
		}
		if !want && ok {
			t.Fatalf("%s=%q: theme_store_enabled must be omitted, got %s", themestore.DisabledEnv, value, raw)
		}
	}
	check(t, "", true)
	check(t, "true", false)
}
