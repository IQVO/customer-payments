package paymentprovider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestProviderCallIsTracedWithoutHoldIDOrBody(t *testing.T) {
	tp, prop := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() { otel.SetTracerProvider(tp); otel.SetTextMapPropagator(prop) })
	rec := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	otel.SetTextMapPropagator(propagation.TraceContext{})

	var path, traceparent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, traceparent = r.URL.Path, r.Header.Get("traceparent")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("echoed tok_secret"))
	}))
	defer srv.Close()
	client, err := New(srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}

	_, err = client.Capture(context.Background(), "key", "hold-secret", 100)

	if err == nil || strings.Contains(err.Error(), "tok_secret") {
		t.Fatalf("error = %v, want one without the response body", err)
	}
	if path != "/authorizations/hold-secret/captures" || traceparent == "" {
		t.Fatalf("wire path = %q traceparent = %q", path, traceparent)
	}
	spans := rec.Ended()
	if len(spans) != 1 || spans[0].Name() != "POST /authorizations/{id}/captures" {
		t.Fatalf("spans = %v", spans)
	}
	for _, a := range spans[0].Attributes() {
		if strings.Contains(a.Value.String(), "hold-secret") || strings.Contains(a.Value.String(), "tok_secret") {
			t.Errorf("attribute %s leaks: %s", a.Key, a.Value.String())
		}
	}
}

func TestTransportFailureDoesNotCarryTheHoldID(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	client, err := New(srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Capture(context.Background(), "key", "hold-secret", 100)
	if err == nil || strings.Contains(err.Error(), "hold-secret") {
		t.Fatalf("error = %v, want a transport error without the hold id", err)
	}
}
