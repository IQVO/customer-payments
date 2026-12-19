package paymentauthorization_test

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"

	pa "github.com/IQVO/customer-payments/internal/domain/paymentauthorization"
	"github.com/IQVO/customer-payments/internal/domain/shared"
)

// amHarness drives one PaymentAuthorization next to its model (authorization_model_test.go).
type amHarness struct {
	p    *pa.PaymentAuthorization
	m    *amModel
	now  time.Time
	seq  int
	last int64
	cov  *modelCoverage
}

// newAMHarness creates the aggregate from a drawn draft (groups in any order, amounts
// including 0 and the per-total ceiling) and an approved or declined outcome, and checks
// New against the model.
func newAMHarness(t *rapid.T, cov *modelCoverage) *amHarness {
	n := rapid.IntRange(1, 4).Draw(t, "groups")
	groups := rapid.Permutation(amGroupPool).Draw(t, "groupOrder")[:n]
	m := &amModel{id: "pay-1", session: "cs-1", token: "tok_visa", currency: "BRL", allocs: map[int]*amAlloc{}, version: 1}
	d := pa.Draft{ID: m.id, CheckoutSessionID: m.session, PaymentMethodToken: m.token, Currency: m.currency}
	for _, g := range groups {
		amt := rapid.SampledFrom([]int64{0, 1, 2, 5, 50, 50, 50, shared.MaxMinor / 4}).Draw(t, "amount")
		d.Allocations = append(d.Allocations, pa.AllocationInput{GroupNo: g, AmountMinor: amt})
		d.TotalMinor += amt
		m.allocs[g] = &amAlloc{amount: amt, state: pa.AllocPending}
		m.groups = append(m.groups, g)
	}
	slices.Sort(m.groups)
	m.total = d.TotalMinor
	h := &amHarness{m: m, cov: cov, now: t0.Add(time.Duration(rapid.Int64Range(0, 999_999).Draw(t, "ns")))}
	if rapid.Bool().Draw(t, "zoned") {
		h.now = h.now.In(amZone)
	}
	m.createdAt = amPG(h.now)
	out := pa.Outcome{DeclineReason: "DO_NOT_HONOR"}
	if rapid.IntRange(0, 5).Draw(t, "declined") > 0 {
		off := rapid.SampledFrom([]time.Duration{time.Microsecond, time.Hour, 7 * 24 * time.Hour}).Draw(t, "validity")
		out = pa.Outcome{ProviderAuthorizationID: "hold-0", ExpiresAt: h.now.Add(off)}
	}
	p, events, err := pa.New(d, out, h.now)
	if err != nil {
		t.Fatalf("New(%+v, %+v): %v", d, out, err)
	}
	h.p = p
	if want := h.m.created(out); !amSameEvents(events, want) {
		t.Fatalf("New raised %#v, want %#v", events, want)
	}
	h.compare(t, "new")
	return h
}

// created records the outcome of the authorize call in the model (H7).
func (m *amModel) created(out pa.Outcome) []shared.Event {
	if out.DeclineReason != "" {
		m.terminal, m.decline = pa.StateDeclined, out.DeclineReason
		return []shared.Event{pa.PaymentDeclined{Header: m.header(m.createdAt), AuthorizationID: m.id, CheckoutSessionID: m.session, Reason: out.DeclineReason}}
	}
	m.provRef, m.expiresAt = out.ProviderAuthorizationID, amPG(out.ExpiresAt)
	e := pa.PaymentAuthorized{
		Header: m.header(m.createdAt), AuthorizationID: m.id, CheckoutSessionID: m.session, Currency: m.currency,
		TotalMinor: m.total, ExpiresAt: m.expiresAt,
	}
	for _, g := range m.groups {
		e.Allocations = append(e.Allocations, pa.AllocationAmount{GroupNo: g, AmountMinor: m.allocs[g].amount})
	}
	return []shared.Event{e}
}

func (h *amHarness) compare(t *rapid.T, label string) {
	if got, want := amViewOf(h.p), h.m.view(); !reflect.DeepEqual(got, want) {
		t.Fatalf("after %s:\n got %+v\nwant %+v", label, got, want)
	}
}

// expect compares one command's outcome with the model's prediction: want is the documented
// refusal (nil = accepted). A refusal must raise nothing and change nothing; on acceptance
// apply updates the model and returns the events the model predicts.
func (h *amHarness) expect(t *rapid.T, label string, want error, events []shared.Event, err error, apply func() []shared.Event) {
	h.cov.ran(label)
	switch {
	case want != nil && !errors.Is(err, want):
		t.Fatalf("%s: err = %v, want %v", label, err, want)
	case want != nil && len(events) != 0:
		t.Fatalf("%s: a refused command raised %#v", label, events)
	case want == nil && err != nil:
		t.Fatalf("%s: unexpected error %v", label, err)
	case want == nil:
		if wantEv := apply(); !amSameEvents(events, wantEv) {
			t.Fatalf("%s: events = %#v\nwant %#v", label, events, wantEv)
		}
	}
	h.compare(t, label)
}

func (h *amHarness) drawGroup(t *rapid.T) int {
	if rapid.IntRange(0, 5).Draw(t, "unknownGroup") == 0 {
		return rapid.SampledFrom(amUnknownGroups).Draw(t, "group")
	}
	return rapid.SampledFrom(h.m.groups).Draw(t, "group")
}

// captureWith runs Capture with fresh tracking numbers and then edits the caller's slice:
// the aggregate must have kept its own copy.
func (h *amHarness) captureWith(t *rapid.T, g int, amt int64) {
	h.seq++
	var tr []string
	for i := range rapid.IntRange(0, 2).Draw(t, "trackings") {
		tr = append(tr, fmt.Sprintf("TRK-%d-%d", h.seq, i))
	}
	capID := fmt.Sprintf("cap-%d", h.seq)
	events, err := h.p.Capture(g, amt, tr, capID, h.now)
	label, want := h.m.predictCapture(g, amt, amPG(h.now))
	h.expect(t, label, want, events, err, func() []shared.Event {
		if label != "ok:capture" {
			return nil
		}
		a := h.m.allocs[g]
		a.state, a.captured, a.trackings, a.captureID = pa.AllocCaptured, amt, slices.Clone(tr), capID
		h.m.version++
		return []shared.Event{pa.PaymentCaptured{Header: h.m.header(h.now), AuthorizationID: h.m.id, OrderID: h.m.order, GroupNo: g, AmountMinor: amt}}
	})
	if len(tr) > 0 {
		tr[0] = "EDITED"
		h.compare(t, "capture (caller edited its trackings)")
	}
}

func (h *amHarness) capture(t *rapid.T) {
	g := h.drawGroup(t)
	edge := int64(50)
	if a := h.m.allocs[g]; a != nil {
		edge = a.amount
	}
	amt := rapid.SampledFrom([]int64{-1, 0, 1, edge - 1, edge, edge, edge + 1}).Draw(t, "amount")
	h.captureWith(t, g, amt)
}

func (h *amHarness) releaseWith(t *rapid.T, g int, reason string) {
	events, err := h.p.Release(g, reason, h.now)
	label, want := h.m.predictRelease(g, reason)
	h.expect(t, label, want, events, err, func() []shared.Event {
		if label != "ok:release" {
			return nil
		}
		a := h.m.allocs[g]
		a.state = pa.AllocReleased
		h.m.version++
		return []shared.Event{pa.PaymentReleased{Header: h.m.header(h.now), AuthorizationID: h.m.id, OrderID: h.m.order, GroupNo: g, AmountMinor: a.amount, Reason: reason}}
	})
}

func (h *amHarness) release(t *rapid.T) {
	reasons := []string{pa.ReasonCancelled, pa.ReasonUnsourceable, pa.ReasonLost, pa.ReasonCancelled, pa.ReasonVoided, pa.ReasonExpired, ""}
	h.releaseWith(t, h.drawGroup(t), rapid.SampledFrom(reasons).Draw(t, "reason"))
}

// advance runs the next real happy-path command on a pending group (capture the whole or a
// part, or release it), so deep states are reached at rapid's default 100 checks.
func (h *amHarness) advance(t *rapid.T) {
	var pending []int
	for _, g := range h.m.groups {
		if h.m.allocs[g].state == pa.AllocPending {
			pending = append(pending, g)
		}
	}
	if len(pending) == 0 {
		h.cov.ran("advance:none")
		return
	}
	g := rapid.SampledFrom(pending).Draw(t, "pendingGroup")
	if a := h.m.allocs[g]; a.amount > 0 && rapid.IntRange(0, 3).Draw(t, "advanceKind") > 0 {
		h.captureWith(t, g, rapid.Int64Range(1, a.amount).Draw(t, "partOrAll"))
		return
	}
	h.releaseWith(t, g, rapid.SampledFrom([]string{pa.ReasonCancelled, pa.ReasonUnsourceable, pa.ReasonLost}).Draw(t, "reason"))
}

// deferTerminal keeps absorbing commands (Void, Expire) from ending most runs early: while
// the authorization is live, two in three draws run advance instead.
func (h *amHarness) deferTerminal(t *rapid.T) bool {
	if h.m.live() && rapid.IntRange(0, 2).Draw(t, "deferTerminal") > 0 {
		h.advance(t)
		return true
	}
	return false
}

func (h *amHarness) void(t *rapid.T) {
	if h.deferTerminal(t) {
		return
	}
	events, err := h.p.Void(h.now)
	label, want := "ok:void", error(nil)
	if h.m.state() != pa.StateAuthorized {
		label, want = "err:void", shared.ErrIllegalTransition
	}
	h.expect(t, label, want, events, err, func() []shared.Event {
		out := h.m.releasePending(pa.ReasonVoided, h.now)
		h.m.terminal = pa.StateVoided
		return out
	})
}

func (h *amHarness) expire(t *rapid.T) {
	if h.deferTerminal(t) {
		return
	}
	declined := rapid.Bool().Draw(t, "reauthDeclined")
	events, err := h.p.Expire(declined, h.now)
	label, want := "ok:expire", error(nil)
	switch {
	case !h.m.live():
		label, want = "err:expire", shared.ErrIllegalTransition
	case declined:
		label = "ok:expire:declined"
	}
	h.expect(t, label, want, events, err, func() []shared.Event {
		out := h.m.releasePending(pa.ReasonExpired, h.now)
		h.m.terminal = pa.StateExpired
		h.m.version++
		out = append(out, pa.PaymentAuthorizationExpired{Header: h.m.header(h.now), AuthorizationID: h.m.id, OrderID: h.m.order, ExpiredAt: amPG(h.now)})
		if declined {
			out = append(out, pa.PaymentDeclined{Header: h.m.header(h.now), AuthorizationID: h.m.id, CheckoutSessionID: h.m.session, Reason: pa.ReasonReauthDeclined})
		}
		return out
	})
}

func (h *amHarness) reauthorize(t *rapid.T) {
	base := h.m.expiresAt
	if base.IsZero() {
		base = h.now
	}
	off := rapid.SampledFrom([]time.Duration{-time.Microsecond, 0, time.Nanosecond, time.Microsecond, time.Hour, 7 * 24 * time.Hour, 7 * 24 * time.Hour}).Draw(t, "extension")
	exp := base.Add(off)
	if rapid.Bool().Draw(t, "zonedExpiry") {
		exp = exp.In(amZone)
	}
	h.seq++
	ref := rapid.SampledFrom([]string{"", fmt.Sprintf("hold-%d", h.seq), fmt.Sprintf("hold-%d", h.seq)}).Draw(t, "ref")
	events, err := h.p.Reauthorize(ref, exp, h.now)
	label, want := h.m.predictReauth(ref, exp)
	h.expect(t, label, want, events, err, func() []shared.Event {
		h.m.provRef, h.m.expiresAt = ref, amPG(exp)
		h.m.reauths++
		h.m.version++
		return []shared.Event{pa.PaymentReauthorized{Header: h.m.header(h.now), AuthorizationID: h.m.id, OrderID: h.m.order, ExpiresAt: amPG(exp), ProviderAuthorizationID: ref}}
	})
}

func (h *amHarness) bind(t *rapid.T) {
	order := rapid.SampledFrom([]string{"ord-1", "ord-2", "ord-1", "", "bad id"}).Draw(t, "order")
	changed, err := h.p.BindOrder(order)
	label, want := h.m.predictBind(order)
	if err == nil && changed != (label == "ok:bind") {
		t.Fatalf("%s: BindOrder reported changed=%v", label, changed)
	}
	h.expect(t, label, want, nil, err, func() []shared.Event {
		if label == "ok:bind" {
			h.m.order = order
			h.m.version++
		}
		return nil
	})
}

// tick moves the clock, onto and across the expiry instant too (no capture at or after
// expiresAt), sometimes into another zone.
func (h *amHarness) tick(t *rapid.T) {
	steps := []time.Duration{0, time.Nanosecond, time.Microsecond, time.Hour, 24 * time.Hour}
	if left := h.m.expiresAt.Sub(h.now); left > time.Microsecond {
		steps = append(steps, left-time.Microsecond, left, left, left+time.Microsecond)
	}
	h.now = h.now.Add(rapid.SampledFrom(steps).Draw(t, "step"))
	if rapid.Bool().Draw(t, "zoneClock") {
		h.now = h.now.In(amZone)
	} else {
		h.now = h.now.UTC()
	}
}

func (h *amHarness) persist(_ *rapid.T) {
	h.p.MarkPersisted()
	h.m.loaded = h.m.version
	h.cov.ran("ok:persist")
}

// restore swaps the aggregate for Restore(Snapshot()) with every instant re-zoned: the
// restored aggregate must equal the model (UTC instants, loaded = version), and editing the
// snapshot's slices afterwards must change neither aggregate.
func (h *amHarness) restore(t *rapid.T) {
	s := h.p.Snapshot()
	s.ExpiresAt, s.CreatedAt = s.ExpiresAt.In(amZone), s.CreatedAt.In(amZone)
	r, err := pa.Restore(s)
	if err != nil {
		t.Fatalf("Restore refused a state the commands accepted: %v (%+v)", err, s)
	}
	old, oldLoaded := h.p, h.m.loaded
	h.p, h.m.loaded = r, h.m.version
	for i := range s.Allocations {
		s.Allocations[i].State, s.Allocations[i].CapturedMinor = "EDITED", -1
		if len(s.Allocations[i].TrackingNumbers) > 0 {
			s.Allocations[i].TrackingNumbers[0] = "EDITED"
		}
	}
	h.cov.ran("ok:restore")
	h.compare(t, "restore")
	h.m.loaded, h.p = oldLoaded, old
	h.compare(t, "snapshot (edited after the call)")
	h.p, h.m.loaded = r, h.m.version
}

// check is the invariant: getters equal the model, the money adds up, lookups agree with the
// allocations, versions never go back, and Restore(Snapshot()) is the same aggregate.
func (h *amHarness) check(t *rapid.T) {
	h.compare(t, "check")
	h.checkLookups(t)
	if v := h.p.Version(); v < h.last {
		t.Fatalf("version went back from %d to %d", h.last, v)
	}
	h.last = h.p.Version()
	var sum int64
	for _, a := range h.p.Allocations() {
		if a.CapturedMinor > a.AmountMinor || a.CapturedMinor < 0 {
			t.Fatalf("group %d captured %d of %d", a.GroupNo, a.CapturedMinor, a.AmountMinor)
		}
		sum += a.AmountMinor
	}
	if sum != h.p.TotalMinor() || h.p.CapturedMinor() > h.p.TotalMinor() {
		t.Fatalf("allocations sum %d, captured %d, total %d", sum, h.p.CapturedMinor(), h.p.TotalMinor())
	}
	r, err := pa.Restore(h.p.Snapshot())
	if err != nil {
		t.Fatalf("Restore(Snapshot()) refused: %v", err)
	}
	want := h.m.view()
	want.Loaded = want.Version
	if got := amViewOf(r); !reflect.DeepEqual(got, want) {
		t.Fatalf("Restore(Snapshot()):\n got %+v\nwant %+v", got, want)
	}
}

func (h *amHarness) checkLookups(t *rapid.T) {
	view := h.m.view()
	for i, g := range h.m.groups {
		got, ok := h.p.Allocation(g)
		if !ok || !reflect.DeepEqual(amNormal([]pa.Allocation{got})[0], view.Allocs[i]) {
			t.Fatalf("Allocation(%d) = %+v %v, want %+v", g, got, ok, view.Allocs[i])
		}
		want := ""
		if trs := h.m.allocs[g].trackings; len(trs) > 0 {
			want = trs[0]
		}
		if got.TrackingNumber() != want {
			t.Fatalf("group %d TrackingNumber = %q, want %q", g, got.TrackingNumber(), want)
		}
		for _, tr := range h.m.allocs[g].trackings {
			if owner, ok := h.p.GroupOfTracking(tr); !ok || owner != g {
				t.Fatalf("GroupOfTracking(%s) = %d %v, want %d", tr, owner, ok, g)
			}
		}
	}
	for _, g := range amUnknownGroups {
		if a, ok := h.p.Allocation(g); ok || !reflect.DeepEqual(a, pa.Allocation{}) {
			t.Fatalf("Allocation(%d) of an unknown group = %+v %v", g, a, ok)
		}
	}
	if g, ok := h.p.GroupOfTracking("TRK-NONE"); ok || g != 0 {
		t.Fatalf("GroupOfTracking of an unknown tracking number = %d %v", g, ok)
	}
}

func runAuthorizationModel(t *rapid.T, cov *modelCoverage) {
	h := newAMHarness(t, cov)
	cov.repeat(t, map[string]func(*rapid.T){
		"capture": h.capture, "release": h.release, "advance": h.advance, "void": h.void, "expire": h.expire,
		"reauthorize": h.reauthorize, "bind": h.bind, "tick": h.tick, "persist": h.persist, "restore": h.restore,
	}, h.check, func() string { return string(h.m.state()) })
}

// TestPaymentAuthorizationModelProp: every command of the aggregate (Capture, Release, Void,
// Expire, Reauthorize, BindOrder, MarkPersisted, Snapshot/Restore), legal or not, against an
// independent model: the documented error for every refusal with nothing changed and nothing
// raised, the exact events and getters for every acceptance, and Restore(Snapshot()) == x.
func TestPaymentAuthorizationModelProp(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) { runAuthorizationModel(t, nil) })
}

// TestPaymentAuthorizationModelPropCoverage: the generator of the model test reaches every
// state and every accepted and refused outcome of every command at rapid's default 100
// checks (three pooled runs).
func TestPaymentAuthorizationModelPropCoverage(t *testing.T) {
	cov := newModelCoverage()
	for range 3 {
		rapid.Check(t, func(t *rapid.T) { runAuthorizationModel(t, cov) })
	}
	cov.require(t, []string{
		string(pa.StateAuthorized), string(pa.StatePartiallyCaptured), string(pa.StateCaptured), string(pa.StateReleased),
		string(pa.StateVoided), string(pa.StateExpired), string(pa.StateDeclined),
	}, []string{
		"ok:capture", "ok:capture:repeat", "err:capture:unknown", "err:capture:terminal", "err:capture:expired",
		"err:capture:released", "err:capture:amount", "ok:release", "ok:release:repeat", "err:release:reason",
		"err:release:unknown", "err:release:captured", "err:release:terminal", "ok:void", "err:void", "ok:expire",
		"ok:expire:declined", "err:expire", "ok:reauth", "err:reauth:state", "err:reauth:invalid", "ok:bind",
		"ok:bind:same", "err:bind:invalid", "err:bind:other", "err:bind:declined", "ok:persist", "ok:restore",
	})
	t.Logf("outcomes %v", cov.outcomes)
}
