//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/IQVO/customer-payments/internal/adapters/outbound/postgres"
	"github.com/IQVO/customer-payments/internal/testing/pgtest"
)

// A failing statement's Postgres error quotes the value; the span keeps the
// SQLSTATE and not the text.
func TestFailedQuerySpanDoesNotCarryTheErrorText(t *testing.T) {
	url := pgtest.URL(t)
	rec := tracetest.NewSpanRecorder()
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(previous) })

	ctx, parent := otel.Tracer("test").Start(context.Background(), "parent")
	defer parent.End()
	pool, err := postgres.NewPool(ctx, url)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)

	var n int
	if err := pool.QueryRow(ctx, "SELECT CAST($1::text AS int)", "s3cret").Scan(&n); err == nil {
		t.Fatal("the cast must fail")
	}
	var dump string
	for _, s := range rec.Ended() {
		dump += s.Status().Description + fmt.Sprint(s.Attributes())
		for _, e := range s.Events() {
			for _, kv := range e.Attributes {
				dump += " " + kv.Value.String()
			}
		}
	}
	if strings.Contains(dump, "s3cret") {
		t.Errorf("span carries the error text: %s", dump)
	}
	if !strings.Contains(dump, "22P02") {
		t.Errorf("span lost the SQLSTATE: %s", dump)
	}
}

// The pool traces queries without their bound values and reports its
// statistics.
func TestNewPoolIsInstrumented(t *testing.T) {
	url := pgtest.URL(t)
	rec := tracetest.NewSpanRecorder()
	reader := sdkmetric.NewManualReader()
	previousTP, previousMP := otel.GetTracerProvider(), otel.GetMeterProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	t.Cleanup(func() { otel.SetTracerProvider(previousTP); otel.SetMeterProvider(previousMP) })

	// otelpgx only adds child spans, so the query runs under a parent.
	ctx, parent := otel.Tracer("test").Start(context.Background(), "parent")
	defer parent.End()
	pool, err := postgres.NewPool(ctx, url)
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(pool.Close)

	const secret = "bound-value-must-not-leak"
	var got string
	if err := pool.QueryRow(ctx, "SELECT $1::text", secret).Scan(&got); err != nil {
		t.Fatalf("query: %v", err)
	}

	var statement bool
	for _, s := range rec.Ended() {
		dump := s.Name() + fmt.Sprint(s.Events())
		for _, kv := range s.Attributes() {
			dump += " " + kv.Value.String()
		}
		statement = statement || strings.Contains(dump, "SELECT $1::text")
		if strings.Contains(dump, secret) {
			t.Errorf("span %q carries the bound value", s.Name())
		}
	}
	if !statement {
		t.Error("no span carries the statement")
	}

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatalf("collect: %v", err)
	}
	var names []string
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			names = append(names, m.Name)
		}
	}
	if !strings.Contains(strings.Join(names, " "), "pgxpool.") {
		t.Errorf("no pgxpool.* statistics reported, got %v", names)
	}
}
