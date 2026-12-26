package kafka

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	kafkago "github.com/segmentio/kafka-go"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"
)

// A handler's Postgres error quotes row values; neither the consumer span nor
// the dead letter repeats them.
func TestHandlerPostgresErrorIsNotQuoted(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(noop.NewTracerProvider()) })
	cause := &pgconn.PgError{Severity: "ERROR", Code: "22P02", Message: `invalid input syntax: "s3cret"`}
	dlq := &captureDLQ{}
	if err := publishDeadLetter(context.Background(), dlq, "t.dlq", kafkago.Message{Topic: "t"}, errors.Join(cause)); err != nil {
		t.Fatal(err)
	}
	out := sanitizeErr(cause)
	for _, h := range dlq.msgs[0].Headers {
		out += " " + string(h.Value)
	}
	for _, s := range rec.Ended() {
		out += s.Status().Description
	}
	if strings.Contains(out, "s3cret") || !strings.Contains(out, "22P02") {
		t.Errorf("telemetry = %s", out)
	}
}
