package producespan

import (
	"context"
	"errors"
	"testing"

	kafkago "github.com/segmentio/kafka-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

const (
	storedTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	stored      = "00-" + storedTrace + "-00f067aa0ba902b7-01"
)

func record(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	tp, prop := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() { otel.SetTracerProvider(tp); otel.SetTextMapPropagator(prop) })
	rec := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	return rec
}

func TestOneProducerSpanPerMessageContinuesTheStoredTrace(t *testing.T) {
	rec := record(t)
	in := []kafkago.Message{
		{Topic: "a", Headers: []kafkago.Header{{Key: "content-type", Value: []byte("x")}, {Key: "traceparent", Value: []byte(stored)}}},
		{Topic: "b"},
	}

	out, end := Start(context.Background(), in...)
	end(nil)

	spans := rec.Ended()
	if len(spans) != 2 || spans[0].Name() != "a publish" || spans[0].SpanKind() != trace.SpanKindProducer {
		t.Fatalf("spans = %v", spans)
	}
	if got := spans[0].Parent().SpanID().String(); got != "00f067aa0ba902b7" {
		t.Errorf("parent = %s, want the stored span", got)
	}
	want := "00-" + storedTrace + "-" + spans[0].SpanContext().SpanID().String() + "-01"
	if got := (headerCarrier{headers: &out[0].Headers}).Get("traceparent"); got != want || len(out[0].Headers) != 2 {
		t.Errorf("headers = %v, want one traceparent %s", out[0].Headers, want)
	}
	if string(in[0].Headers[1].Value) != stored {
		t.Error("the caller's headers were mutated")
	}
}

func TestActiveSpanIsTheParentAndAFailedWriteMarksIt(t *testing.T) {
	rec := record(t)
	ctx, parent := otel.Tracer("t").Start(context.Background(), "consume")

	_, end := Start(ctx, kafkago.Message{Topic: "a.dlq", Headers: []kafkago.Header{{Key: "traceparent", Value: []byte(stored)}}})
	end(errors.New("broker down"))

	span := rec.Ended()[0]
	if span.Parent().SpanID() != parent.SpanContext().SpanID() || span.Status().Code != codes.Error {
		t.Errorf("parent = %v status = %v", span.Parent().SpanID(), span.Status())
	}
}
