package requestlog

import (
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/riandyrn/otelchi"
	otelchimetric "github.com/riandyrn/otelchi/metric"
)

// Use installs the fleet's standard HTTP chain on r, in this order: RequestID,
// otelchi span, request duration and active-request metrics, request log, panic
// recovery. /healthz and /readyz are kept out of all of it. Call it before
// registering routes, and after telemetry.Setup (the metrics bind the global
// MeterProvider here).
func Use(r chi.Router, serviceName string, logger *slog.Logger) {
	cfg := otelchimetric.NewBaseConfig(serviceName)
	r.Use(
		middleware.RequestID,
		otelchi.Middleware(serviceName, otelchi.WithChiRoutes(r),
			otelchi.WithFilter(func(r *http.Request) bool { return !quietPaths[r.URL.Path] })),
		skipProbes(otelchimetric.NewServerRequestDuration(cfg)),
		skipProbes(otelchimetric.NewServerActiveRequests(cfg)),
		RequestLogger(logger),
		middleware.Recoverer,
	)
}

// skipProbes applies mw to every request except the probe paths.
func skipProbes(mw func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		wrapped := mw(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if quietPaths[r.URL.Path] {
				next.ServeHTTP(w, r)
				return
			}
			wrapped.ServeHTTP(w, r)
		})
	}
}
