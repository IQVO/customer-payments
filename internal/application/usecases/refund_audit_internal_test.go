package usecases

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/IQVO/customer-payments/internal/domain/refund"
)

// auditRecord is one logged record with every attribute kept as its typed value.
type auditRecord struct {
	msg   string
	attrs map[string]slog.Value
}

// auditRecorder keeps the typed value of every attribute of every record, so a
// test can tell a number from the string a text or JSON handler would print.
type auditRecorder struct{ records []auditRecord }

func (h *auditRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (h *auditRecorder) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *auditRecorder) WithGroup(string) slog.Handler            { return h }

func (h *auditRecorder) Handle(_ context.Context, r slog.Record) error {
	rec := auditRecord{msg: r.Message, attrs: map[string]slog.Value{}}
	r.Attrs(func(a slog.Attr) bool { rec.attrs[a.Key] = a.Value; return true })
	h.records = append(h.records, rec)
	return nil
}

// TestManualRefundAuditRecordKeepsNumbersTyped pins how the two CodeQL
// go/log-injection findings on auditManualRefund were triaged. CodeQL follows
// group_no and amount_minor from the decoded request body into the log call, but
// a Refund cannot hold anything but a bounded integer there (checkRequest:
// groupNo 0..MaxInt32, amountMinor 1..MaxMinor), so no line-control character
// can reach the record through them. They must stay NUMBERS: rendering them as
// strings for the scanner would change the typed audit trail the JSON handler
// emits (both unquoted). The string attributes of the same record are held to
// one line.
func TestManualRefundAuditRecordKeepsNumbersTyped(t *testing.T) {
	f, err := refund.Restore(refund.Snapshot{
		Request: refund.Request{
			ID: "rf-1", AuthorizationID: "pay-1", OrderID: "ord-1", GroupNo: 2,
			Currency: "BRL", AmountMinor: 2500, Reason: refund.ReasonManual,
		},
		State:     refund.StateRequested,
		CreatedAt: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC),
		Version:   1,
	})
	if err != nil {
		t.Fatalf("restore a valid refund: %v", err)
	}
	rec := &auditRecorder{}
	(Deps{Log: slog.New(rec)}).auditManualRefund(context.Background(), f)

	var record *auditRecord
	for i := range rec.records {
		if rec.records[i].msg == "AUDIT manual refund created" {
			record = &rec.records[i]
		}
	}
	if record == nil {
		t.Fatalf("no audit record was logged; got %d records", len(rec.records))
	}
	typed := map[string]slog.Value{"group_no": slog.IntValue(2), "amount_minor": slog.Int64Value(2500)}
	for key, want := range typed {
		got, ok := record.attrs[key]
		if !ok || got.Kind() != want.Kind() || got.String() != want.String() {
			t.Errorf("audit attribute %q = %v (kind %d), want the typed number %v (kind %d)",
				key, got, got.Kind(), want, want.Kind())
		}
	}
	for key, got := range record.attrs {
		if got.Kind() == slog.KindString && strings.ContainsAny(got.String(), "\r\n") {
			t.Errorf("audit attribute %q holds a line break: %q", key, got.String())
		}
	}
	if n := len(record.attrs); n != 11 {
		t.Errorf("the audit record has %d attributes, want the 11 who/what/when fields", n)
	}
}
