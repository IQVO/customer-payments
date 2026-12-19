package paymentauthorization_test

import (
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	pa "github.com/IQVO/customer-payments/internal/domain/paymentauthorization"
	"github.com/IQVO/customer-payments/internal/domain/shared"
)

// cpDraftFault is one rule of Check broken on purpose, or none.
type cpDraftFault struct {
	name  string
	want  error
	apply func(d *pa.Draft, out *pa.Outcome, now time.Time)
}

// cpDraftFaults lists every documented refusal of New, each with the edit that causes it and
// the boundary value next to it that must still be accepted (the "ok:" entries).
var cpDraftFaults = []cpDraftFault{
	{"ok", nil, func(*pa.Draft, *pa.Outcome, time.Time) {}},
	{"ok:id-64", nil, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { d.ID = pa.ID("p" + strings.Repeat("a", 63)) }},
	{"ok:token-max", nil, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) {
		d.PaymentMethodToken = strings.Repeat("t", pa.MaxTokenLen)
	}},
	{"ok:group-max", nil, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { d.Allocations[0].GroupNo = shared.MaxInt32 }},
	{"ok:max-groups", nil, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { cpGroups(d, pa.MaxGroups) }},
	{"ok:zero-total", nil, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { cpZero(d) }},
	{"ok:expiry-1us", nil, func(_ *pa.Draft, out *pa.Outcome, now time.Time) {
		if out.DeclineReason == "" {
			out.ExpiresAt = amPG(now).Add(time.Microsecond)
		}
	}},
	{"id", shared.ErrValidation, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { d.ID = "-pay" }},
	{"id-65", shared.ErrValidation, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { d.ID = pa.ID(strings.Repeat("a", 65)) }},
	{"session", shared.ErrValidation, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { d.CheckoutSessionID = "" }},
	{"token-empty", shared.ErrValidation, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { d.PaymentMethodToken = "" }},
	{"token-long", shared.ErrValidation, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) {
		d.PaymentMethodToken = strings.Repeat("t", pa.MaxTokenLen+1)
	}},
	{"currency", shared.ErrValidation, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { d.Currency = "brl" }},
	{"total-negative", shared.ErrNegativeAmount, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { d.TotalMinor = -1 }},
	{"total-huge", shared.ErrValidation, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { d.TotalMinor = shared.MaxMinor + 1 }},
	{"no-allocations", shared.ErrValidation, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { d.Allocations, d.TotalMinor = nil, 0 }},
	{"too-many-groups", shared.ErrValidation, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { cpGroups(d, pa.MaxGroups+1) }},
	{"group-zero", shared.ErrValidation, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { d.Allocations[0].GroupNo = 0 }},
	{"group-above-int32", shared.ErrValidation, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { d.Allocations[0].GroupNo = shared.MaxInt32 + 1 }},
	{"allocation-negative", shared.ErrNegativeAmount, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) {
		d.Allocations[0].AmountMinor = -1
		d.TotalMinor--
	}},
	{"allocation-huge", shared.ErrValidation, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { d.Allocations[0].AmountMinor = shared.MaxMinor + 1 }},
	{"duplicate-group", pa.ErrAllocationMismatch, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) {
		d.Allocations = append(d.Allocations, pa.AllocationInput{GroupNo: d.Allocations[0].GroupNo})
	}},
	{"sum-above", pa.ErrAllocationMismatch, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { d.TotalMinor++ }},
	{"sum-below", pa.ErrAllocationMismatch, func(d *pa.Draft, _ *pa.Outcome, _ time.Time) { d.TotalMinor-- }},
	{"no-provider-ref", shared.ErrValidation, func(_ *pa.Draft, out *pa.Outcome, _ time.Time) { *out = pa.Outcome{ExpiresAt: out.ExpiresAt} }},
	{"expiry-now", shared.ErrValidation, func(_ *pa.Draft, out *pa.Outcome, now time.Time) {
		*out = pa.Outcome{ProviderAuthorizationID: "hold-1", ExpiresAt: amPG(now)}
	}},
	{"expiry-past", shared.ErrValidation, func(_ *pa.Draft, out *pa.Outcome, now time.Time) {
		*out = pa.Outcome{ProviderAuthorizationID: "hold-1", ExpiresAt: now.Add(-time.Hour)}
	}},
}

// cpGroups replaces the allocations by n groups of 1 each.
func cpGroups(d *pa.Draft, n int) {
	d.Allocations, d.TotalMinor = nil, int64(n)
	for g := 1; g <= n; g++ {
		d.Allocations = append(d.Allocations, pa.AllocationInput{GroupNo: g, AmountMinor: 1})
	}
}

func cpZero(d *pa.Draft) {
	for i := range d.Allocations {
		d.Allocations[i].AmountMinor = 0
	}
	d.TotalMinor = 0
}

// TestNewAndCheckPropRefuseExactlyTheBrokenRule: a draft with at most one broken rule is
// refused by Check and New with that rule's error (and New returns nothing); the boundary
// next to each rule is accepted, Check agrees with New, and an accepted draft becomes an
// authorization whose groups are sorted, all PENDING, with the one event of its outcome.
func TestNewAndCheckPropRefuseExactlyTheBrokenRule(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		f := rapid.SampledFrom(cpDraftFaults).Draw(t, "fault")
		d := pa.Draft{ID: "pay-1", CheckoutSessionID: "cs-1", PaymentMethodToken: "tok", Currency: "BRL"}
		for _, g := range rapid.Permutation([]int{1, 2, 3}).Draw(t, "groups")[:rapid.IntRange(1, 3).Draw(t, "n")] {
			amt := rapid.Int64Range(1, 100).Draw(t, "amount")
			d.Allocations = append(d.Allocations, pa.AllocationInput{GroupNo: g, AmountMinor: amt})
			d.TotalMinor += amt
		}
		now := t0.Add(time.Duration(rapid.Int64Range(0, 999_999).Draw(t, "ns"))).In(amZone)
		out := pa.Outcome{ProviderAuthorizationID: "hold-1", ExpiresAt: now.Add(time.Hour)}
		if rapid.IntRange(0, 4).Draw(t, "declined") == 0 {
			out = pa.Outcome{DeclineReason: "DO_NOT_HONOR"}
		}
		f.apply(&d, &out, now)
		checkErr := pa.Check(d)
		p, events, err := pa.New(d, out, now)
		if f.want != nil {
			if !errors.Is(err, f.want) || p != nil || events != nil {
				t.Fatalf("%s: New = %v %v %v, want %v", f.name, p, events, err, f.want)
			}
			return
		}
		if err != nil || checkErr != nil {
			t.Fatalf("%s: New = %v, Check = %v", f.name, err, checkErr)
		}
		cpCheckCreated(t, d, out, now, p, events)
	})
}

// cpCheckCreated compares a fresh authorization with what the draft and the outcome ask for.
func cpCheckCreated(t *rapid.T, d pa.Draft, out pa.Outcome, now time.Time, p *pa.PaymentAuthorization, events []shared.Event) {
	m := &amModel{id: d.ID, session: d.CheckoutSessionID, token: d.PaymentMethodToken, currency: d.Currency, total: d.TotalMinor,
		allocs: map[int]*amAlloc{}, version: 1, createdAt: amPG(now)}
	for _, a := range d.Allocations {
		m.allocs[a.GroupNo] = &amAlloc{amount: a.AmountMinor, state: pa.AllocPending}
	}
	m.groups = slices.Sorted(maps.Keys(m.allocs))
	if want := m.created(out); !amSameEvents(events, want) {
		t.Fatalf("events = %#v, want %#v", events, want)
	}
	if got, want := amViewOf(p), m.view(); !reflect.DeepEqual(got, want) {
		t.Fatalf("created:\n got %+v\nwant %+v", got, want)
	}
}
