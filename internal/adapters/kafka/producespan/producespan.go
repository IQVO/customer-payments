// Package producespan is the producer span of every Kafka message this service
// writes (outbox relay, dead letters, escalations), ADR 0011.
package producespan

import (
	"context"
	"slices"

	kafkago "github.com/segmentio/kafka-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

const tracerName = "customer-payments/kafka/producer"

// Start opens one "<topic> publish" producer span per message and returns
// copies of the messages carrying that span in their W3C headers, plus the
// func that records the write's outcome and ends the spans.
//
// A span is a child of the span active on ctx (a dead letter written while
// consuming); without one it is a child of the context already stored in the
// message headers (the outbox relay). Only trace headers change: key, value and
// every other header are the caller's.
func Start(ctx context.Context, msgs ...kafkago.Message) ([]kafkago.Message, func(error)) {
	propagator := otel.GetTextMapPropagator()
	out := slices.Clone(msgs)
	spans := make([]trace.Span, len(out))
	for i := range out {
		headers := slices.Clone(out[i].Headers)
		carrier := headerCarrier{headers: &headers}
		parent := ctx
		if !trace.SpanContextFromContext(ctx).IsValid() {
			parent = propagator.Extract(ctx, carrier)
		}
		spanCtx, span := otel.Tracer(tracerName).Start(parent, out[i].Topic+" publish",
			trace.WithSpanKind(trace.SpanKindProducer),
			trace.WithAttributes(
				semconv.MessagingSystemKafka,
				semconv.MessagingDestinationName(out[i].Topic),
				semconv.MessagingOperationName("publish"),
			),
		)
		propagator.Inject(spanCtx, carrier)
		out[i].Headers, spans[i] = headers, span
	}
	return out, func(err error) {
		for _, span := range spans {
			if err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, "kafka write failed")
			}
			span.End()
		}
	}
}

// headerCarrier adapts a kafka-go header slice to propagation.TextMapCarrier.
type headerCarrier struct{ headers *[]kafkago.Header }

func (c headerCarrier) Get(key string) string {
	for _, h := range *c.headers {
		if h.Key == key {
			return string(h.Value)
		}
	}
	return ""
}

func (c headerCarrier) Set(key, value string) {
	for i := range *c.headers {
		if (*c.headers)[i].Key == key {
			(*c.headers)[i].Value = []byte(value)
			return
		}
	}
	*c.headers = append(*c.headers, kafkago.Header{Key: key, Value: []byte(value)})
}

func (c headerCarrier) Keys() []string {
	keys := make([]string, 0, len(*c.headers))
	for _, h := range *c.headers {
		keys = append(keys, h.Key)
	}
	return keys
}
