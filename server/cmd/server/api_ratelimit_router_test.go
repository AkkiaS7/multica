package main

import (
	"net/http"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/realtime"
)

// authClosureName matches the closure middleware.Auth returns, under both of
// the names the compiler gives it: "middleware.Auth.func1" when Auth is
// compiled on its own, and "<caller>.Auth.<n>" when Auth is inlined into the
// router, which depends on inlining budgets rather than on the routes.
var authClosureName = regexp.MustCompile(`(/middleware|\.NewRouter[A-Za-z]*(\.func\d+)*)\.Auth\.(func)?\d+$`)

func middlewareName(mw func(http.Handler) http.Handler) string {
	return runtime.FuncForPC(reflect.ValueOf(mw).Pointer()).Name()
}

// TestAPIRateLimitCoversRESTRoutes holds that every route behind the regular
// Auth middleware passes the API rate limiter (MUL-11336), so a route added
// to the REST group or the plugin bridge is limited without extra
// configuration.
func TestAPIRateLimitCoversRESTRoutes(t *testing.T) {
	router := NewRouter(nil, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil)

	checked := 0
	err := chi.Walk(router.(chi.Routes), func(method, route string, _ http.Handler, mws ...func(http.Handler) http.Handler) error {
		var authAt, limitAt, failuresAt = -1, -1, -1
		for i, mw := range mws {
			name := middlewareName(mw)
			switch {
			case authClosureName.MatchString(name):
				authAt = i
			case strings.HasSuffix(name, "(*APIRateLimiter).Middleware-fm"):
				limitAt = i
			case strings.HasSuffix(name, "(*APIRateLimiter).AuthFailures-fm"):
				failuresAt = i
			}
		}
		if authAt < 0 {
			return nil
		}
		checked++
		if limitAt != authAt+1 || failuresAt != authAt-1 {
			t.Errorf("%s %s: Auth at %d, AuthFailures at %d, rate limit at %d; want the limiter around Auth", method, route, authAt, failuresAt, limitAt)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	if checked < 200 {
		t.Fatalf("checked %d routes behind Auth, want the whole REST group", checked)
	}
}
