package requestlog

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestUseKeepsProbesOutOfSpansMetricsAndLogs(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	reader := sdkmetric.NewManualReader()
	tp, mp := otel.GetTracerProvider(), otel.GetMeterProvider()
	t.Cleanup(func() { otel.SetTracerProvider(tp); otel.SetMeterProvider(mp) })
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))

	var logs bytes.Buffer
	r := chi.NewRouter()
	Use(r, "svc", slog.New(slog.NewJSONHandler(&logs, nil)))
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	for _, p := range []string{"/healthz", "/readyz", "/things"} {
		r.Get(p, ok)
	}
	get := func(path string) {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}
	durations := func() uint64 { return durationCount(t, reader) }

	get("/healthz")
	get("/readyz")
	if len(rec.Ended()) != 0 || logs.Len() != 0 || durations() != 0 {
		t.Fatalf("probes were observed: spans=%d logs=%q durations=%d", len(rec.Ended()), logs.String(), durations())
	}
	get("/things")
	if len(rec.Ended()) != 1 || logs.Len() == 0 || durations() != 1 {
		t.Fatalf("request not observed: spans=%d logs=%q durations=%d", len(rec.Ended()), logs.String(), durations())
	}
}

// durationCount sums the request-duration histogram's observations.
func durationCount(t *testing.T, reader sdkmetric.Reader) uint64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var n uint64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if h, ok := m.Data.(metricdata.Histogram[float64]); ok && m.Name == "http.server.request.duration" {
				for _, p := range h.DataPoints {
					n += p.Count
				}
			}
		}
	}
	return n
}
