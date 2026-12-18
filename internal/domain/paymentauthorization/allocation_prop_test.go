package paymentauthorization_test

import (
	"errors"
	"testing"
	"time"

	"pgregory.net/rapid"

	pa "github.com/IQVO/customer-payments/internal/domain/paymentauthorization"
)

// allocModel is the oracle for one allocation of the authorization.
type allocModel struct {
	amount   int64
	state    pa.AllocState
	captured int64
}

// authModel drives a PaymentAuthorization through Capture / Release / Void and checks it against
// the documented rules: a capture takes 1..allocation of a pending group once (a repeat is a
// no-op), a captured group never releases, a released group never captures, a refused command
// changes nothing, and the version rises by exactly the number of events a command raised.
type authModel struct {
	p      *pa.PaymentAuthorization
	allocs map[int]*allocModel
	groups []int
	total  int64
}

func (m *authModel) bumped(t *rapid.T, what string, before int64, events int) {
	if got := m.p.Version() - before; got != int64(events) {
		t.Fatalf("%s raised %d events but moved the version by %d", what, events, got)
	}
}

func (m *authModel) capture(t *rapid.T) {
	g := rapid.SampledFrom(append([]int{99}, m.groups...)).Draw(t, "group")
	// boundary-biased: 0, 1 and the allocation's own amount +-1 are where capture limits break
	edge := int64(50)
	if a := m.allocs[g]; a != nil {
		edge = a.amount
	}
	amt := rapid.OneOf(rapid.Int64Range(-1, 60), rapid.SampledFrom([]int64{0, 1, edge - 1, edge, edge + 1})).Draw(t, "amount")
	before := m.p.Version()
	events, err := m.p.Capture(g, amt, []string{"TRK"}, "cap", t0.Add(time.Hour))
	a, known := m.allocs[g]
	switch {
	case !known:
		if !errors.Is(err, pa.ErrUnknownGroup) {
			t.Fatalf("unknown group: err=%v", err)
		}
	case a.state == pa.AllocCaptured:
		if err != nil || len(events) != 0 {
			t.Fatalf("repeat capture: events=%v err=%v, want a no-op", events, err)
		}
	case a.state == pa.AllocReleased:
		if err == nil {
			t.Fatal("captured a released allocation")
		}
	case amt < 1 || amt > a.amount:
		if !errors.Is(err, pa.ErrOverCapture) {
			t.Fatalf("capture %d of %d: err=%v, want ErrOverCapture", amt, a.amount, err)
		}
	default:
		if err != nil || len(events) != 1 {
			t.Fatalf("capture %d of %d: events=%v err=%v", amt, a.amount, events, err)
		}
		a.state, a.captured = pa.AllocCaptured, amt
	}
	m.bumped(t, "Capture", before, len(events))
}

func (m *authModel) release(t *rapid.T) {
	g := rapid.SampledFrom(m.groups).Draw(t, "group")
	before := m.p.Version()
	events, err := m.p.Release(g, pa.ReasonCancelled, t0.Add(time.Hour))
	a := m.allocs[g]
	switch a.state {
	case pa.AllocReleased:
		if err != nil || len(events) != 0 {
			t.Fatalf("repeat release: events=%v err=%v, want a no-op", events, err)
		}
	case pa.AllocCaptured:
		if err == nil {
			t.Fatal("released a captured allocation")
		}
	default:
		if err == nil {
			a.state = pa.AllocReleased
		}
	}
	m.bumped(t, "Release", before, len(events))
}

func (m *authModel) void(t *rapid.T) {
	before := m.p.Version()
	pending := map[int]bool{}
	for g, a := range m.allocs {
		pending[g] = a.state == pa.AllocPending
	}
	events, err := m.p.Void(t0.Add(time.Hour))
	if err == nil {
		for g, was := range pending {
			if was {
				m.allocs[g].state = pa.AllocReleased
			}
		}
	}
	m.bumped(t, "Void", before, len(events))
}

// check holds after every step: the allocations equal the model, shares still sum to the total,
// and nothing captured exceeds what was authorized.
func (m *authModel) check(t *rapid.T) {
	var sum, captured int64
	for _, a := range m.p.Allocations() {
		want := m.allocs[a.GroupNo]
		if a.State != want.state || a.CapturedMinor != want.captured || a.AmountMinor != want.amount {
			t.Fatalf("group %d is %s/%d/%d, model %s/%d/%d", a.GroupNo, a.State, a.CapturedMinor, a.AmountMinor, want.state, want.captured, want.amount)
		}
		if a.CapturedMinor > a.AmountMinor {
			t.Fatalf("group %d captured %d of %d", a.GroupNo, a.CapturedMinor, a.AmountMinor)
		}
		sum += a.AmountMinor
		captured += a.CapturedMinor
	}
	if sum != m.total || sum != m.p.TotalMinor() || captured > m.total {
		t.Fatalf("shares sum %d, total %d, captured %d", sum, m.total, captured)
	}
}

// TestAuthorizationMoneyInvariantsProp: random Capture / Release / Void sequences over a random split
// of the total keep the authorization equal to its model.
func TestAuthorizationMoneyInvariantsProp(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		n := rapid.IntRange(1, 4).Draw(t, "groups")
		d := draft()
		d.Allocations, d.TotalMinor = nil, 0
		m := &authModel{allocs: map[int]*allocModel{}}
		for g := 1; g <= n; g++ {
			amt := rapid.Int64Range(1, 50).Draw(t, "amount")
			d.Allocations = append(d.Allocations, pa.AllocationInput{GroupNo: g, AmountMinor: amt})
			d.TotalMinor += amt
			m.allocs[g] = &allocModel{amount: amt, state: pa.AllocPending}
			m.groups = append(m.groups, g)
		}
		m.total = d.TotalMinor
		p, _, err := pa.New(d, approved(), t0)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		m.p = p
		t.Repeat(map[string]func(*rapid.T){"capture": m.capture, "release": m.release, "void": m.void, "": m.check})
	})
}
