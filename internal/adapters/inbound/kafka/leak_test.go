package kafka

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	kafkago "github.com/segmentio/kafka-go"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/IQVO/customer-payments/internal/application/usecases"
)

type captureDLQ struct{ msgs []kafkago.Message }

func (c *captureDLQ) WriteMessages(_ context.Context, m ...kafkago.Message) error {
	c.msgs = append(c.msgs, m...)
	return nil
}
func (c *captureDLQ) Close() error { return nil }

// telemetryOf consumes value the way Run does and returns everything it put in
// the logs, the spans and the dead-letter headers.
func telemetryOf(t *testing.T, value string) string {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(noop.NewTracerProvider()) })
	var logs bytes.Buffer
	dlq := &captureDLQ{}
	c := &Consumer{
		Name: "probe", Topic: "t", DLQ: dlq, DeadLetterInvalid: true,
		Handlers: checkoutHandlers(usecases.Consumer{}),
		Logger:   slog.New(slog.NewJSONHandler(&logs, nil)),
	}
	loop := &consumeLoop{
		logger: c.Logger, name: c.Name, maxAttempts: 1, handle: c.handleTraced,
		deadLetter: func(ctx context.Context, msg kafkago.Message, cause error) error {
			return publishDeadLetter(ctx, dlq, "t.dlq", msg, cause)
		},
	}
	msg := kafkago.Message{Topic: "t", Value: []byte(value)}
	if err := loop.handleWithDeadLetter(context.Background(), RetryPolicy{}, nil, msg); err != nil {
		t.Fatalf("handle: %v", err)
	}
	out := logs.String()
	for _, s := range rec.Ended() {
		out += " span " + s.Status().Description
		for _, e := range s.Events() {
			for _, kv := range e.Attributes {
				out += " " + kv.Value.String()
			}
		}
	}
	for _, m := range dlq.msgs {
		for _, h := range m.Headers {
			out += " header " + string(h.Value)
		}
	}
	return out
}

// A rejected message's values never reach the logs, the consumer span or the
// x-dlq-error header.
func TestRejectedMessagesAreNotQuotedInTelemetry(t *testing.T) {
	const envelope = `{"specversion":"1.0","id":"e1","source":"s","subject":"x","type":"com.retailnetwork.storefront.checkout.checkoutsession.CheckoutCompleted",`
	cases := map[string]string{
		"data of the wrong kind":  envelope + `"datacontenttype":"application/json","data":"s3cret"}`,
		"field of the wrong type": envelope + `"datacontenttype":"application/json","data":{"sessionId":987654321}}`,
		"data not JSON":           envelope + `"datacontenttype":"text/plain","data":"s3cret"}`,
		"bad event time":          envelope + `"time":"s3cret","data":{}}`,
		"bad specversion":         `{"specversion":"s3cret","id":"e1","source":"s","type":"t"}`,
		"bad JSON":                `{"specversion":s3cret}`,
	}
	for name, value := range cases {
		t.Run(name, func(t *testing.T) {
			out := telemetryOf(t, value)
			if strings.Contains(out, "s3cret") || strings.Contains(out, "987654321") {
				t.Errorf("value leaked: %s", out)
			}
		})
	}
}
