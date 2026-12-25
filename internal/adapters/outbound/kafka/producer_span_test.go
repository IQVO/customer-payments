package kafka

import (
	"context"
	"testing"

	kafkago "github.com/segmentio/kafka-go"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/IQVO/customer-payments/internal/application/outbox"
	"github.com/IQVO/customer-payments/internal/application/parked"
)

type discardWriter struct{}

func (discardWriter) WriteMessages(context.Context, ...kafkago.Message) error { return nil }

func TestRelayAndEscalationWritesHaveProducerSpans(t *testing.T) {
	previous := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(previous) })
	rec := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))

	if err := (Sink{W: discardWriter{}}).Send(context.Background(), outbox.Message{Topic: "events"}); err != nil {
		t.Fatal(err)
	}
	if err := (Escalator{W: discardWriter{}}).Escalate(context.Background(), parked.Fact{EventID: "e"}); err != nil {
		t.Fatal(err)
	}

	spans := rec.Ended()
	if len(spans) != 2 || spans[0].Name() != "events publish" || spans[1].Name() != UnboundFactsDLQ+" publish" {
		t.Fatalf("spans = %v", spans)
	}
}
