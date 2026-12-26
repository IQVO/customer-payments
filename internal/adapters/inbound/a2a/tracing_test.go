package a2a

import (
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestSkillSpansNeverCarryClientText(t *testing.T) {
	previous := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(previous) })
	rec := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	w := newWire(t, depsOver(seededStore(t)))

	w.skill(t, "tok_secret", nil)
	w.skill(t, skillGetRefundStatus, map[string]any{"refundId": "tok_secret"})

	spans := rec.Ended()
	if len(spans) != 2 || spans[0].Name() != "a2a.skill unknown" || spans[1].Name() != "a2a.skill get_refund_status" {
		t.Fatalf("spans = %v", spans)
	}
	for _, s := range spans {
		dump := s.Status().Description
		for _, a := range s.Attributes() {
			dump += a.Value.String()
		}
		if s.Status().Code != codes.Error || strings.Contains(dump, "tok_secret") {
			t.Errorf("%s: status %v, dump %q", s.Name(), s.Status(), dump)
		}
	}
}
