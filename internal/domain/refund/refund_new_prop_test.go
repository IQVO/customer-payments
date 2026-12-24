package refund_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/IQVO/customer-payments/internal/domain/refund"
	"github.com/IQVO/customer-payments/internal/domain/shared"
)

// rnFaults breaks one rule of the request (or none); the "ok:" entries are the accepted
// boundary next to a rule.
var rnFaults = []struct {
	name  string
	apply func(*refund.Request)
}{
	{"ok", func(*refund.Request) {}},
	{"ok:group-0", func(q *refund.Request) { q.GroupNo = 0 }},
	{"ok:group-max", func(q *refund.Request) { q.GroupNo = shared.MaxInt32 }},
	{"ok:amount-1", func(q *refund.Request) { q.AmountMinor = 1 }},
	{"ok:amount-max", func(q *refund.Request) { q.AmountMinor = shared.MaxMinor }},
	{"ok:id-64", func(q *refund.Request) { q.ID = refund.ID("r" + strings.Repeat("e", 63)) }},
	{"refund-id", func(q *refund.Request) { q.ID = "" }},
	{"authorization-id", func(q *refund.Request) { q.AuthorizationID = "a b" }},
	{"order-id", func(q *refund.Request) { q.OrderID = "-ord" }},
	{"group-negative", func(q *refund.Request) { q.GroupNo = -1 }},
	{"group-above-int32", func(q *refund.Request) { q.GroupNo = shared.MaxInt32 + 1 }},
	{"currency", func(q *refund.Request) { q.Currency = "BR" }},
	{"amount-0", func(q *refund.Request) { q.AmountMinor = 0 }},
	{"amount-above-max", func(q *refund.Request) { q.AmountMinor = shared.MaxMinor + 1 }},
	{"reason", func(q *refund.Request) { q.Reason = "WHIM" }},
}

// rnLimit draws a captured figure around refunded+amount: one short, exact, or ample.
func rnLimit(t *rapid.T, name string, refunded, amount int64) int64 {
	return refunded + amount + rapid.SampledFrom([]int64{-1, 0, 0, 1, 1000}).Draw(t, name)
}

// TestRefundNewProp: New refuses a request that breaks one rule with ErrValidation, refuses
// a refund that would take the scope (group or order) or the order past its captured total
// with ErrOverRefund (exactly at the total is allowed), and otherwise creates a REQUESTED
// refund with version 1, no attempts and the request's fields.
func TestRefundNewProp(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		f := rapid.SampledFrom(rnFaults).Draw(t, "fault")
		q := rmDrawRequest(t)
		f.apply(&q)
		var l refund.Limits
		l.RefundedMinor = rapid.Int64Range(0, 50).Draw(t, "refunded")
		l.CapturedMinor = rnLimit(t, "scopeSlack", l.RefundedMinor, q.AmountMinor)
		l.OrderRefundedMinor = l.RefundedMinor + rapid.Int64Range(0, 50).Draw(t, "orderRefundedExtra")
		l.OrderCapturedMinor = rnLimit(t, "orderSlack", l.OrderRefundedMinor, q.AmountMinor)
		now := t0.Add(time.Duration(rapid.Int64Range(0, 999_999).Draw(t, "ns"))).In(rmZone)
		r, err := refund.New(q, l, now)
		switch over := l.RefundedMinor+q.AmountMinor > l.CapturedMinor || l.OrderRefundedMinor+q.AmountMinor > l.OrderCapturedMinor; {
		case !strings.HasPrefix(f.name, "ok"):
			if !errors.Is(err, shared.ErrValidation) || r != nil {
				t.Fatalf("%s: New = %v %v, want ErrValidation", f.name, r, err)
			}
		case over:
			if !errors.Is(err, refund.ErrOverRefund) || r != nil {
				t.Fatalf("%s: New(%+v) = %v %v, want ErrOverRefund", f.name, l, r, err)
			}
		case err != nil:
			t.Fatalf("%s: New(%+v, %+v) = %v", f.name, q, l, err)
		default:
			want := (&rmModel{req: q, state: refund.StateRequested, createdAt: rmPG(now), version: 1}).view()
			if got := rmViewOf(r); got != want {
				t.Fatalf("created:\n got %+v\nwant %+v", got, want)
			}
		}
	})
}

// TestRefundRestorePropRefusesCorruptSnapshots: a snapshot with one broken invariant is
// ErrInvalidSnapshot; the attempt bounds 0 and MaxAttempts restore.
func TestRefundRestorePropRefusesCorruptSnapshots(t *testing.T) {
	faults := map[string]func(*refund.Snapshot){
		"ok": func(*refund.Snapshot) {}, "ok:attempts-0": func(s *refund.Snapshot) { s.Attempts = 0 },
		"ok:attempts-max": func(s *refund.Snapshot) { s.Attempts = refund.MaxAttempts },
		"attempts-above":  func(s *refund.Snapshot) { s.Attempts = refund.MaxAttempts + 1 },
		"attempts-below":  func(s *refund.Snapshot) { s.Attempts = -1 },
		"version-0":       func(s *refund.Snapshot) { s.Version = 0 },
		"request":         func(s *refund.Snapshot) { s.Request.AmountMinor = 0 },
		"state":           func(s *refund.Snapshot) { s.State = "DONE" },
		"no-provider-ref": func(s *refund.Snapshot) { s.State, s.ProviderRefundID = refund.StateSucceeded, "" },
		"no-failure-code": func(s *refund.Snapshot) { s.State, s.FailureCode = refund.StateFailed, "" },
	}
	names := []string{"ok", "ok:attempts-0", "ok:attempts-max", "attempts-above", "attempts-below", "version-0", "request", "state", "no-provider-ref", "no-failure-code"}
	rapid.Check(t, func(t *rapid.T) {
		name := rapid.SampledFrom(names).Draw(t, "fault")
		s := refund.Snapshot{
			Request: rmDrawRequest(t), State: rapid.SampledFrom([]refund.State{refund.StateRequested, refund.StateSucceeded, refund.StateFailed}).Draw(t, "state"),
			Attempts: rapid.IntRange(1, refund.MaxAttempts).Draw(t, "attempts"), FailureCode: "X", ProviderRefundID: "prf-1",
			CreatedAt: t0.In(rmZone), Version: rapid.Int64Range(1, 12).Draw(t, "version"),
		}
		faults[name](&s)
		r, err := refund.Restore(s)
		if !strings.HasPrefix(name, "ok") {
			if !errors.Is(err, shared.ErrInvalidSnapshot) || r != nil {
				t.Fatalf("%s: Restore(%+v) = %v %v, want ErrInvalidSnapshot", name, s, r, err)
			}
			return
		}
		if err != nil || r.Attempts() != s.Attempts || r.State() != s.State || r.Version() != s.Version || r.LoadedVersion() != s.Version || r.CreatedAt() != t0 {
			t.Fatalf("%s: Restore(%+v) = %+v %v", name, s, r, err)
		}
	})
}
