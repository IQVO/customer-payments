package mcp_test

import (
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestToolCallsAndResourceReadsAreSpansWithErrors(t *testing.T) {
	previous := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(previous) })
	rec := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	h := newHarness(t)

	if _, err := h.session.CallTool(t.Context(), &sdk.CallToolParams{Name: "get_refund", Arguments: map[string]any{"refundId": "missing"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.session.ReadResource(t.Context(), &sdk.ReadResourceParams{URI: orderStatusURI("ord-none")}); err != nil {
		t.Fatal(err)
	}

	spans := rec.Ended()
	if len(spans) != 2 || spans[0].Name() != "mcp.tool get_refund" || spans[1].Name() != "mcp.resource order_payment_status" {
		t.Fatalf("spans = %v", spans)
	}
	if spans[0].Status().Code != codes.Error || spans[1].Status().Code == codes.Error {
		t.Errorf("statuses = %v / %v", spans[0].Status(), spans[1].Status())
	}
}
