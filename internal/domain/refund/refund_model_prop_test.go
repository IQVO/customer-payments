package refund_test

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/IQVO/customer-payments/internal/domain/refund"
	"github.com/IQVO/customer-payments/internal/domain/shared"
)

// The model of TestRefundModelProp, written from the package documentation (H8, H12):
// REQUESTED -> SUCCEEDED | FAILED, a FAILED refund retries back to REQUESTED until
// MaxAttempts provider attempts were used, and every change adds one version.

var rmZone = time.FixedZone("BRT", -3*60*60)

// rmPG is an instant as the aggregate stores it (ADR 0002, A8): UTC, microsecond precision.
func rmPG(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return t.UTC().Truncate(time.Microsecond)
}

type rmModel struct {
	req             refund.Request
	state           refund.State
	attempts        int
	code, provRef   string
	createdAt       time.Time
	version, loaded int64
}

func (m *rmModel) exhausted() bool {
	return m.state == refund.StateFailed && m.attempts >= refund.MaxAttempts
}

func (m *rmModel) label() string {
	if m.exhausted() {
		return "FAILED-EXHAUSTED"
	}
	return string(m.state)
}

type rmView struct {
	ID                    refund.ID
	Auth, Order, Currency string
	Group                 int
	Amount                int64
	Reason                refund.Reason
	State                 refund.State
	Attempts              int
	Code, ProvRef         string
	CreatedAt             time.Time
	Version, Loaded       int64
	Exhausted             bool
}

func rmViewOf(r *refund.Refund) rmView {
	return rmView{
		ID: r.ID(), Auth: r.AuthorizationID(), Order: r.OrderID(), Currency: r.Currency(), Group: r.GroupNo(),
		Amount: r.AmountMinor(), Reason: r.Reason(), State: r.State(), Attempts: r.Attempts(), Code: r.FailureCode(),
		ProvRef: r.ProviderRefundID(), CreatedAt: r.CreatedAt(), Version: r.Version(), Loaded: r.LoadedVersion(),
		Exhausted: r.Exhausted(),
	}
}

func (m *rmModel) view() rmView {
	q := m.req
	return rmView{
		ID: q.ID, Auth: q.AuthorizationID, Order: q.OrderID, Currency: q.Currency, Group: q.GroupNo, Amount: q.AmountMinor,
		Reason: q.Reason, State: m.state, Attempts: m.attempts, Code: m.code, ProvRef: m.provRef, CreatedAt: m.createdAt,
		Version: m.version, Loaded: m.loaded, Exhausted: m.exhausted(),
	}
}

func (m *rmModel) header(now time.Time) shared.Header {
	return shared.Header{Version: m.version, At: rmPG(now)}
}

type rmHarness struct {
	r   *refund.Refund
	m   *rmModel
	now time.Time
	seq int
	cov *modelCoverage
}

// rmDrawRequest draws a valid request: order-level or group refunds, every reason, the
// amount bounds.
func rmDrawRequest(t *rapid.T) refund.Request {
	return refund.Request{
		ID: "ref-1", AuthorizationID: "pay-1", OrderID: "ord-1",
		GroupNo:     rapid.SampledFrom([]int{0, 1, 2, shared.MaxInt32}).Draw(t, "group"),
		Currency:    rapid.SampledFrom([]string{"BRL", "USD"}).Draw(t, "currency"),
		AmountMinor: rapid.SampledFrom([]int64{1, 2, 700, shared.MaxMinor}).Draw(t, "amount"),
		Reason:      rapid.SampledFrom([]refund.Reason{refund.ReasonLost, refund.ReasonReturnedToSender, refund.ReasonManual}).Draw(t, "reason"),
	}
}

func newRMHarness(t *rapid.T, cov *modelCoverage) *rmHarness {
	q := rmDrawRequest(t)
	now := t0.Add(time.Duration(rapid.Int64Range(0, 999_999).Draw(t, "ns"))).In(rmZone)
	lim := refund.Limits{CapturedMinor: q.AmountMinor, OrderCapturedMinor: q.AmountMinor}
	r, err := refund.New(q, lim, now)
	if err != nil {
		t.Fatalf("New(%+v): %v", q, err)
	}
	h := &rmHarness{r: r, now: now, cov: cov, m: &rmModel{req: q, state: refund.StateRequested, createdAt: rmPG(now), version: 1}}
	h.compare(t, "new")
	return h
}

func (h *rmHarness) compare(t *rapid.T, label string) {
	if got, want := rmViewOf(h.r), h.m.view(); got != want {
		t.Fatalf("after %s:\n got %+v\nwant %+v", label, got, want)
	}
}

// expect: want is the documented refusal (nil = accepted); a refusal changes nothing and
// raises nothing, an acceptance raises exactly the events apply predicts.
func (h *rmHarness) expect(t *rapid.T, label string, want error, events []shared.Event, err error, apply func() []shared.Event) {
	h.cov.ran(label)
	switch {
	case want != nil && !errors.Is(err, want):
		t.Fatalf("%s: err = %v, want %v", label, err, want)
	case want != nil && len(events) != 0:
		t.Fatalf("%s: a refused command raised %#v", label, events)
	case want == nil && err != nil:
		t.Fatalf("%s: unexpected error %v", label, err)
	case want == nil:
		if wantEv := apply(); !reflect.DeepEqual(events, wantEv) {
			t.Fatalf("%s: events = %#v\nwant %#v", label, events, wantEv)
		}
	}
	h.compare(t, label)
}

func (h *rmHarness) outcomeGuard(name, arg string) (string, error) {
	switch {
	case h.m.state != refund.StateRequested:
		return "err:" + name + ":state", shared.ErrIllegalTransition
	case arg == "":
		return "err:" + name + ":empty", shared.ErrValidation
	}
	return "ok:" + name, nil
}

// success sends a provider reference only in one draw in four, so failed attempts pile up
// to the cap within rapid's default 100 checks.
func (h *rmHarness) success(t *rapid.T) {
	h.seq++
	ref := rapid.SampledFrom([]string{"", "", "", fmt.Sprintf("prf-%d", h.seq)}).Draw(t, "providerRefundId")
	events, err := h.r.RecordSuccess(ref, h.now)
	label, want := h.outcomeGuard("success", ref)
	h.expect(t, label, want, events, err, func() []shared.Event {
		h.m.state, h.m.provRef, h.m.code = refund.StateSucceeded, ref, ""
		h.m.attempts++
		h.m.version++
		q := h.m.req
		return []shared.Event{refund.RefundIssued{
			Header: h.m.header(h.now), RefundID: q.ID, OrderID: q.OrderID, AuthorizationID: q.AuthorizationID,
			GroupNo: q.GroupNo, AmountMinor: q.AmountMinor, Reason: q.Reason,
		}}
	})
}

func (h *rmHarness) failure(t *rapid.T) {
	code := rapid.SampledFrom([]string{"", "INSUFFICIENT_FUNDS", "PROVIDER_REFUSED"}).Draw(t, "code")
	events, err := h.r.RecordFailure(code, h.now)
	label, want := h.outcomeGuard("failure", code)
	if want == nil && h.m.attempts+1 == refund.MaxAttempts {
		label = "ok:failure:final"
	}
	h.expect(t, label, want, events, err, func() []shared.Event {
		h.m.state, h.m.code = refund.StateFailed, code
		h.m.attempts++
		h.m.version++
		q := h.m.req
		return []shared.Event{refund.RefundFailed{
			Header: h.m.header(h.now), RefundID: q.ID, OrderID: q.OrderID, AuthorizationID: q.AuthorizationID,
			GroupNo: q.GroupNo, Code: code, Attempts: h.m.attempts, Final: h.m.attempts == refund.MaxAttempts,
		}}
	})
}

func (h *rmHarness) retry(t *rapid.T) {
	err := h.r.Retry()
	label, want := "ok:retry", error(nil)
	switch {
	case h.m.state != refund.StateFailed:
		label, want = "err:retry:state", shared.ErrIllegalTransition
	case h.m.attempts >= refund.MaxAttempts:
		label, want = "err:retry:exhausted", shared.ErrIllegalTransition
	}
	h.expect(t, label, want, nil, err, func() []shared.Event {
		h.m.state = refund.StateRequested
		h.m.version++
		return nil
	})
}

func (h *rmHarness) tick(t *rapid.T) {
	h.now = h.now.Add(rapid.SampledFrom([]time.Duration{0, time.Nanosecond, time.Microsecond, time.Hour}).Draw(t, "step"))
	if rapid.Bool().Draw(t, "utc") {
		h.now = h.now.UTC()
	} else {
		h.now = h.now.In(rmZone)
	}
}

func (h *rmHarness) persist(_ *rapid.T) {
	h.r.MarkPersisted()
	h.m.loaded = h.m.version
	h.cov.ran("ok:persist")
}

// restore swaps the refund for Restore(Snapshot()) with the instant re-zoned.
func (h *rmHarness) restore(t *rapid.T) {
	s := h.r.Snapshot()
	s.CreatedAt = s.CreatedAt.In(rmZone)
	r, err := refund.Restore(s)
	if err != nil {
		t.Fatalf("Restore refused a state the commands accepted: %v (%+v)", err, s)
	}
	h.r, h.m.loaded = r, h.m.version
	h.cov.ran("ok:restore")
	h.compare(t, "restore")
}

// check: getters equal the model, attempts stay within 0..MaxAttempts, a SUCCEEDED refund
// has a provider reference, and Restore(Snapshot()) is the same refund.
func (h *rmHarness) check(t *rapid.T) {
	h.compare(t, "check")
	if a := h.r.Attempts(); a < 0 || a > refund.MaxAttempts {
		t.Fatalf("attempts %d outside 0..%d", a, refund.MaxAttempts)
	}
	r, err := refund.Restore(h.r.Snapshot())
	if err != nil {
		t.Fatalf("Restore(Snapshot()) refused: %v", err)
	}
	want := h.m.view()
	want.Loaded = want.Version
	if got := rmViewOf(r); got != want {
		t.Fatalf("Restore(Snapshot()):\n got %+v\nwant %+v", got, want)
	}
}

func runRefundModel(t *rapid.T, cov *modelCoverage) {
	h := newRMHarness(t, cov)
	cov.repeat(t, map[string]func(*rapid.T){
		"success": h.success, "failure": h.failure, "retry": h.retry, "tick": h.tick, "persist": h.persist, "restore": h.restore,
	}, h.check, h.m.label)
}

// TestRefundModelProp: RecordSuccess, RecordFailure, Retry, MarkPersisted and
// Snapshot/Restore in any order, legal or not, against an independent model.
func TestRefundModelProp(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) { runRefundModel(t, nil) })
}

// TestRefundModelPropCoverage: the generator reaches every state (the exhausted FAILED one
// too) and every accepted and refused outcome at rapid's default 100 checks (three pooled runs).
func TestRefundModelPropCoverage(t *testing.T) {
	cov := newModelCoverage()
	for range 3 {
		rapid.Check(t, func(t *rapid.T) { runRefundModel(t, cov) })
	}
	cov.require(t, []string{
		string(refund.StateRequested), string(refund.StateSucceeded), string(refund.StateFailed), "FAILED-EXHAUSTED",
	}, []string{
		"ok:success", "err:success:state", "err:success:empty", "ok:failure", "ok:failure:final", "err:failure:state",
		"err:failure:empty", "ok:retry", "err:retry:state", "err:retry:exhausted", "ok:persist", "ok:restore",
	})
	t.Logf("outcomes %v", cov.outcomes)
}
