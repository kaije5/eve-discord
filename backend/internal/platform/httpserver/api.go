package httpserver

import "net/http"

func jsonError(w http.ResponseWriter, status int, code string) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":"` + code + `"}`))
}

// APIFallback answers every unmatched /api/ path with the JSON not-found error the browser
// client expects. Mount it only when the web shell is on, as the Rust application does.
func APIFallback() Mount {
	return Mount{Pattern: "/api/", Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		jsonError(w, http.StatusNotFound, "not_found")
	})}
}

// Decision is an administrator authorizer's answer.
type Decision int

const (
	Allowed Decision = iota
	Unauthenticated
	Denied
)

// Authorizer decides whether a request may read the private monitoring routes. No production
// authorizer exists yet (ADR 0026): the composition root mounts none, and the routes then fall
// through to the API fallback, as they do in the Rust application.
type Authorizer interface {
	Authorize(*http.Request) Decision
}

// MonitoringPrefix is the private monitoring API.
const MonitoringPrefix = "/api/v1/monitoring"

var monitoringRoutes = map[string]bool{"overview": true, "markets": true, "alerts": true, "notifications": true, "history": true, "incidents": true}

// Monitoring guards reads (one handler for the six GET routes, told apart by PathValue("route")):
// GET only, known route, then authorization. Every answer is private.
func Monitoring(auth Authorizer, reads http.Handler) Mount {
	return Mount{
		Pattern: MonitoringPrefix + "/{route...}",
		Aliases: []string{MonitoringPrefix},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			route := r.PathValue("route")
			switch {
			case r.URL.Path == MonitoringPrefix:
				jsonError(w, http.StatusNotFound, "not_found")
				return
			case r.Method != http.MethodGet:
				jsonError(w, http.StatusMethodNotAllowed, "method_not_allowed")
				return
			case !monitoringRoutes[route]:
				jsonError(w, http.StatusNotFound, "not_found")
				return
			}
			switch auth.Authorize(r) {
			case Allowed:
			case Unauthenticated:
				jsonError(w, http.StatusUnauthorized, "unauthenticated")
				return
			default:
				jsonError(w, http.StatusForbidden, "forbidden")
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			reads.ServeHTTP(w, r)
		}),
	}
}
