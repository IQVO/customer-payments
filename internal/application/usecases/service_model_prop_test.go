package usecases_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/IQVO/customer-payments/internal/adapters/kafka/cloudevents"
	"github.com/IQVO/customer-payments/internal/adapters/outbound/kafka"
	"github.com/IQVO/customer-payments/internal/adapters/outbound/memory"
	"github.com/IQVO/customer-payments/internal/application/parked"
	"github.com/IQVO/customer-payments/internal/application/ports"
	"github.com/IQVO/customer-payments/internal/application/provider"
	"github.com/IQVO/customer-payments/internal/application/usecases"
	"github.com/IQVO/customer-payments/internal/application/views"
	pa "github.com/IQVO/customer-payments/internal/domain/paymentauthorization"
	"github.com/IQVO/customer-payments/internal/domain/refund"
	"github.com/IQVO/customer-payments/internal/domain/shared"
)

var smSessions = []string{"cs-1", "cs-2", "cs-3"}

// svcHarness drives the real use cases over the in-memory adapters (atomic unit of work,
// idempotent provider double) next to svcModel (service_model_test.go).
type svcHarness struct {
	ctx       context.Context
	clock     *memory.Clock
	store     *memory.Store
	prov      *memory.Provider
	deps      usecases.Deps
	m         *svcModel
	cov       *modelCoverage
	events    int // outbox events already decoded
	nextEvent int
	nextTrk   int
	delivered []func() error // consumed events that were claimed, to redeliver as they were
}

func newSvcHarness(cov *modelCoverage) *svcHarness {
	clock := memory.NewClock(t0)
	store := memory.NewStore(clock)
	prov := memory.NewProvider(clock)
	return &svcHarness{ctx: context.Background(), clock: clock, store: store, prov: prov, m: newSvcModel(), cov: cov,
		deps: usecases.Deps{
			Authorizations: store.Authorizations(), Refunds: store.Refunds(), Parked: store.Parked(), Inbox: store.Inbox(),
			Outbox: store.Outbox(), UoW: store.UnitOfWork(), Clock: clock, IDs: &memory.SequentialIDs{}, Provider: prov,
			Escalator: &escalator{},
		}}
}

// run checks one command: predict runs on a clone of the model, which replaces the model
// only when it predicts success, so a refused command must leave every table, the outbox
// and the provider-visible state unchanged.
func (h *svcHarness) run(t *rapid.T, got error, predict func(m *svcModel) (string, error)) (string, bool) {
	next := h.m.clone()
	next.pending = 0
	label, want := predict(next)
	h.cov.ran(label)
	switch {
	case want != nil && !errors.Is(got, want):
		t.Fatalf("%s: err = %v, want %v", label, got, want)
	case want == nil && got != nil:
		t.Fatalf("%s: unexpected error %v", label, got)
	case want == nil:
		h.m = next
	}
	h.resolve(t)
	h.compare(t, label)
	return label, want == nil
}

func (h *svcHarness) eventID() string {
	h.nextEvent++
	return fmt.Sprintf("evt-%04d", h.nextEvent)
}

func (h *svcHarness) tick() { h.clock.Advance(time.Second) }

func smSeq(id string) int {
	n, _ := strconv.Atoi(id[strings.LastIndex(id, "-")+1:])
	return n
}

// resolve binds the refunds this command opened ("?1", "?2", ... in creation order) to the
// ids the service minted: exactly that many refunds must be new in the store, each fresh.
func (h *svcHarness) resolve(t *rapid.T) {
	if h.m.pending == 0 {
		return
	}
	var fresh []string
	for order := range h.m.byOrder {
		list, err := usecases.ListRefunds{Deps: h.deps}.All(h.ctx, order)
		if err != nil {
			t.Fatalf("ListRefunds(%s): %v", order, err)
		}
		for _, r := range list {
			if _, known := h.m.refunds[r.RefundID]; !known && r.RefundID != "" {
				fresh = append(fresh, r.RefundID)
			}
		}
	}
	sort.Slice(fresh, func(i, j int) bool { return smSeq(fresh[i]) < smSeq(fresh[j]) })
	if len(fresh) != h.m.pending {
		t.Fatalf("the command opened %v, the model %d refunds", fresh, h.m.pending)
	}
	for k, id := range fresh {
		ph := "?" + strconv.Itoa(k+1)
		r := h.m.refunds[ph]
		delete(h.m.refunds, ph)
		r.id = id
		h.m.refunds[id] = r
		for i := range h.m.events {
			if h.m.events[i].subject == ph {
				h.m.events[i].subject = id
			}
		}
	}
	h.m.pending = 0
}

// compare checks the repositories, the parking lot, the inbox and the published CloudEvents
// against the model.
func (h *svcHarness) compare(t *rapid.T, label string) {
	c := h.store.Counts()
	if c.Authorizations != len(h.m.auths) || c.Refunds != len(h.m.refunds) || c.Parked != len(h.m.parked) ||
		c.Inbox != len(h.m.inbox) || c.OutboxEvents != len(h.m.events) {
		t.Fatalf("after %s: store %+v, model %d auths %d refunds %d parked %d claimed %d events", label, c,
			len(h.m.auths), len(h.m.refunds), len(h.m.parked), len(h.m.inbox), len(h.m.events))
	}
	for _, a := range h.m.auths {
		h.compareAuth(t, label, a)
	}
	for _, r := range h.m.refunds {
		v, err := usecases.GetRefund{Deps: h.deps}.Execute(h.ctx, r.id)
		if err != nil || !smSameRefund(v, r) {
			t.Fatalf("after %s: refund %s = %+v %v, model %+v", label, r.id, v, err, *r)
		}
	}
	h.compareEvents(t, label)
}

func smSameRefund(v views.Refund, r *smRefund) bool {
	return v.RefundID == r.id && v.AuthorizationID == r.auth && v.OrderID == r.order && v.GroupNo == r.group &&
		v.AmountMinor == r.amount && v.Reason == string(r.reason) && v.State == string(r.state) && v.Attempts == r.attempts
}

func (h *svcHarness) compareAuth(t *rapid.T, label string, a *smAuth) {
	v, err := usecases.GetAuthorization{Deps: h.deps}.Execute(h.ctx, a.id)
	if err != nil || v.State != a.state() || v.OrderID != a.order || v.CheckoutSessionID != a.session || len(v.Allocations) != len(a.groups) {
		t.Fatalf("after %s: authorization %s = %+v %v, model %+v (%s)", label, a.id, v, err, *a, a.state())
	}
	for i, no := range a.nos() {
		g, got := a.groups[no], v.Allocations[i]
		if got.GroupNo != no || got.AmountMinor != g.amount || got.State != g.state || !slices.Equal(got.TrackingNumbers, g.trackings) {
			t.Fatalf("after %s: %s group %d = %+v, model %+v", label, a.id, no, got, *g)
		}
	}
}

// compareEvents encodes the new outbox rows with the real Kafka encoder, decodes them as
// CloudEvents 1.0 and checks type and subject, in order, against the model.
func (h *svcHarness) compareEvents(t *rapid.T, label string) {
	all := h.store.Events()
	msgs, err := (&kafka.Encoder{NewID: func() string { return "id" }}).Encode(all[h.events:]...)
	if err != nil {
		t.Fatalf("after %s: Encode: %v", label, err)
	}
	for i, msg := range msgs {
		e, err := cloudevents.Decode(msg.Value)
		want := h.m.events[h.events+i]
		if err != nil || e.SpecVersion() != "1.0" || e.Type() != want.typ || e.Subject() != want.subject || msg.Subject != want.subject || string(msg.Key) != want.subject {
			t.Fatalf("after %s: event %d = %s/%s (%v), want %s/%s", label, h.events+i, e.Type(), e.Subject(), err, want.typ, want.subject)
		}
	}
	h.events = len(all)
}

func smInput(t *rapid.T, session string) usecases.AuthorizePaymentInput {
	in := usecases.AuthorizePaymentInput{CheckoutSessionID: session, PaymentMethodToken: "tok_visa", Currency: "BRL"}
	n := rapid.IntRange(1, 2).Draw(t, "groups")
	for g := 1; g <= n; g++ {
		amt := rapid.SampledFrom([]int64{1, 500, 7000}).Draw(t, "amount")
		in.Allocations = append(in.Allocations, pa.AllocationInput{GroupNo: g, AmountMinor: amt})
		in.TotalMinor += amt
	}
	return in
}

func smProviderErr(mode string) error {
	switch mode {
	case "declined":
		return provider.Declined("CARD_DECLINED")
	case "unavailable":
		return provider.ErrUnavailable
	}
	return nil
}

// doAuthorize is AuthorizePayment: one authorization per checkout session, so a session
// with a non-declined authorization gets it back (Created false, no provider call, no
// event), whatever the rest of the body says.
func (h *svcHarness) doAuthorize(t *rapid.T, in usecases.AuthorizePaymentInput, mode string) {
	h.tick()
	h.prov.Fail("authorize", smProviderErr(mode))
	res, err := usecases.AuthorizePayment{Deps: h.deps}.Execute(h.ctx, in)
	h.prov.Fail("authorize", nil)
	s := in.CheckoutSessionID
	h.run(t, err, func(m *svcModel) (string, error) {
		if id, ok := m.live[s]; ok {
			if res.Created || res.Authorization.AuthorizationID != id {
				t.Fatalf("replay of session %s = %+v, want %s back", s, res, id)
			}
			return "ok:authorize:replay", nil
		}
		switch {
		case !shared.ValidCurrency(in.Currency):
			return "err:authorize:invalid", shared.ErrValidation
		case mode == "unavailable":
			return "err:authorize:unavailable", provider.ErrUnavailable
		}
		id := res.Authorization.AuthorizationID
		if _, taken := m.auths[id]; taken || id == "" || !res.Created {
			t.Fatalf("authorize returned %+v, want a fresh authorization", res)
		}
		a := &smAuth{id: id, session: s, groups: map[int]*smGroup{}}
		for _, al := range in.Allocations {
			a.groups[al.GroupNo] = &smGroup{amount: al.AmountMinor, state: smPending}
		}
		m.auths[id], m.last[s] = a, id
		if mode == "declined" {
			a.terminal = smDeclined
			m.emit("paymentauthorization", "PaymentDeclined", id)
			return "ok:authorize:declined", nil
		}
		m.live[s] = id
		m.emit("paymentauthorization", "PaymentAuthorized", id)
		return "ok:authorize", nil
	})
}

func (h *svcHarness) authorize(t *rapid.T) {
	s := rapid.SampledFrom(smSessions).Draw(t, "session")
	in := smInput(t, s)
	if rapid.IntRange(0, 7).Draw(t, "badCurrency") == 0 {
		in.Currency = "brl"
	}
	h.doAuthorize(t, in, rapid.SampledFrom([]string{"ok", "ok", "ok", "declined", "unavailable"}).Draw(t, "mode"))
}

// authOf is the authorization a command about session s names: the live one, the latest
// (declined) one, or an id nobody holds.
func (h *svcHarness) authOf(t *rapid.T, s string) string {
	if rapid.IntRange(0, 7).Draw(t, "unknownAuth") == 0 {
		return "pay-404"
	}
	if id, ok := h.m.live[s]; ok && rapid.IntRange(0, 4).Draw(t, "declinedInstead") > 0 {
		return id
	}
	if id, ok := h.m.last[s]; ok {
		return id
	}
	return "pay-404"
}

// orderOf is the order a fact about session s names: the bound one, else the order the
// session will be bound to (parked until then).
func (h *svcHarness) orderOf(s string) (string, *smAuth) {
	if a, ok := h.m.auths[h.m.live[s]]; ok && a.order != "" {
		return a.order, a
	}
	return "ord-" + s, nil
}

func (h *svcHarness) doComplete(t *rapid.T, s, authID, order string) {
	h.tick()
	id, c := h.eventID(), usecases.Consumer{Deps: h.deps}
	e := usecases.CheckoutCompletedEvent{SessionID: s, OrderID: order, AuthorizationID: authID}
	send := func() error { return c.CheckoutCompleted(h.ctx, id, "CheckoutCompleted", e) }
	if _, ok := h.run(t, send(), func(m *svcModel) (string, error) { return m.complete(id, authID, order) }); ok {
		h.delivered = append(h.delivered, send)
	}
}

func (h *svcHarness) complete(t *rapid.T) {
	s := rapid.SampledFrom(smSessions).Draw(t, "session")
	order := rapid.SampledFrom([]string{"ord-" + s, "ord-" + s, "ord-" + s, "ord-" + s + "-b"}).Draw(t, "order")
	h.doComplete(t, s, h.authOf(t, s), order)
}

// redeliver sends a consumed event again with the same CloudEvents id: nothing changes and
// nothing is published (rule 4).
func (h *svcHarness) redeliver(t *rapid.T) {
	if len(h.delivered) == 0 {
		h.cov.ran("redeliver:none")
		return
	}
	send := rapid.SampledFrom(h.delivered).Draw(t, "delivery")
	h.tick()
	h.run(t, send(), func(*svcModel) (string, error) { return "ok:redeliver", nil })
}

func (h *svcHarness) doFact(t *rapid.T, f smFact) {
	h.tick()
	f.seq, f.eventID = h.nextEvent+1, h.eventID()
	in := usecases.Fact{Kind: f.kind, OrderID: f.order, GroupNo: f.group, OccurredAt: t0}
	if f.tracking != "" {
		in.TrackingNumbers = []string{f.tracking}
	}
	c := usecases.Consumer{Deps: h.deps}
	send := func() error { return c.ApplyFact(h.ctx, f.eventID, string(f.kind), in) }
	if _, ok := h.run(t, send(), func(m *svcModel) (string, error) { return m.fact(f) }); ok {
		h.delivered = append(h.delivered, send)
	}
}

func (h *svcHarness) factGroup(t *rapid.T, bound *smAuth) int {
	if bound != nil && rapid.IntRange(0, 7).Draw(t, "unknownGroup") == 0 {
		return 3
	}
	return rapid.IntRange(1, 2).Draw(t, "group")
}

func (h *svcHarness) ship(t *rapid.T) {
	order, a := h.orderOf(rapid.SampledFrom(smSessions).Draw(t, "session"))
	h.nextTrk++
	h.doFact(t, smFact{kind: parked.Shipped, order: order, group: h.factGroup(t, a), tracking: "TRK-" + strconv.Itoa(h.nextTrk)})
}

func (h *svcHarness) cancel(t *rapid.T) {
	order, a := h.orderOf(rapid.SampledFrom(smSessions).Draw(t, "session"))
	h.doFact(t, smFact{kind: parked.Cancelled, order: order, group: h.factGroup(t, a)})
}

// lost names a tracking number a capture carries, the one the next shipment will carry (the
// fact waits for it), or one no capture ever carries.
func (h *svcHarness) lost(t *rapid.T) {
	order, a := h.orderOf(rapid.SampledFrom(smSessions).Draw(t, "session"))
	trks := []string{"TRK-404", "TRK-" + strconv.Itoa(h.nextTrk+1)}
	if a != nil {
		for _, no := range a.nos() {
			trks = append(trks, a.groups[no].trackings...)
		}
	}
	h.doFact(t, smFact{kind: parked.Lost, order: order, tracking: rapid.SampledFrom(trks).Draw(t, "tracking")})
}

func (h *svcHarness) setRefundMode(mode string) {
	h.m.refundMode = mode
	h.prov.Fail("refund", smProviderErr(mode))
}

func (h *svcHarness) providerMode(t *rapid.T) {
	h.setRefundMode(rapid.SampledFrom([]string{"ok", "ok", "declined", "declined", "unavailable"}).Draw(t, "refundMode"))
	h.cov.ran("ok:provider:" + h.m.refundMode)
}

// doRefund is RequestRefund (POST /refunds): ErrNotFound for an order without an
// authorization, ErrOverRefund past the captured total of the scope or the order.
func (h *svcHarness) doRefund(t *rapid.T, order string, group int, amount int64) {
	h.tick()
	v, err := usecases.RequestRefund{Deps: h.deps}.Execute(h.ctx, usecases.RequestRefundInput{OrderID: order, GroupNo: group, AmountMinor: amount, Reason: "MANUAL"})
	_, ok := h.run(t, err, func(m *svcModel) (string, error) {
		a, bound := m.auths[m.byOrder[order]]
		switch {
		case !shared.ValidID(order) || amount < 1 && bound:
			return "err:refund:invalid", shared.ErrValidation
		case !bound:
			return "err:refund:notfound", ports.ErrNotFound
		case m.overRefund(a, group, amount):
			return "err:refund:over", refund.ErrOverRefund
		}
		return "ok:refund:" + m.openRefund(a, group, amount, refund.ReasonManual), nil
	})
	if r := h.m.refunds[v.RefundID]; ok && (r == nil || !smSameRefund(v, r)) {
		t.Fatalf("RequestRefund returned %+v, model %+v", v, r)
	}
}

// boundSession prefers a session whose authorization is bound (three draws in four).
func (h *svcHarness) boundSession(t *rapid.T) string {
	var bound []string
	for _, s := range smSessions {
		if a, ok := h.m.auths[h.m.live[s]]; ok && a.order != "" {
			bound = append(bound, s)
		}
	}
	if len(bound) > 0 && rapid.IntRange(0, 3).Draw(t, "preferBound") > 0 {
		return rapid.SampledFrom(bound).Draw(t, "session")
	}
	return rapid.SampledFrom(smSessions).Draw(t, "session")
}

func (h *svcHarness) requestRefund(t *rapid.T) {
	order, a := h.orderOf(h.boundSession(t))
	if rapid.IntRange(0, 9).Draw(t, "badOrder") == 0 {
		order = "a b"
	}
	group := rapid.IntRange(0, 3).Draw(t, "group")
	var left int64 = 100
	if a != nil {
		left = a.capturedTotal() - h.m.refunded(a.id, -1)
		if g, ok := a.groups[group]; ok {
			left = min(left, g.captured-h.m.refunded(a.id, group))
		}
	}
	h.doRefund(t, order, group, rapid.SampledFrom([]int64{0, 1, left, left, left + 1}).Draw(t, "amount"))
}

// retry is RetryRefund (H8): a FAILED refund with attempts left goes back to REQUESTED and
// is tried again.
func (h *svcHarness) retry(t *rapid.T) {
	h.doRetry(t, h.drawRefund(t))
}

func (h *svcHarness) drawRefund(t *rapid.T) string {
	ids := []string{"ref-404"}
	for _, id := range slices.Sorted(maps.Keys(h.m.refunds)) {
		ids = append(ids, id)
		if h.m.refunds[id].state == refund.StateFailed {
			ids = append(ids, id, id)
		}
	}
	return rapid.SampledFrom(ids).Draw(t, "refund")
}

func (h *svcHarness) doRetry(t *rapid.T, id string) {
	h.tick()
	v, err := usecases.RetryRefund{Deps: h.deps}.Execute(h.ctx, id)
	_, ok := h.run(t, err, func(m *svcModel) (string, error) {
		r, known := m.refunds[id]
		switch {
		case !known:
			return "err:retry:notfound", ports.ErrNotFound
		case r.state != refund.StateFailed:
			return "err:retry:state", shared.ErrIllegalTransition
		case r.attempts >= refund.MaxAttempts:
			return "err:retry:exhausted", shared.ErrIllegalTransition
		}
		r.state = refund.StateRequested
		return "ok:retry:" + m.settle(r), nil
	})
	if ok && !smSameRefund(v, h.m.refunds[id]) {
		t.Fatalf("RetryRefund returned %+v, model %+v", v, *h.m.refunds[id])
	}
}

// void is VoidAuthorization: only an AUTHORIZED hold voids, every pending group is
// released with one PaymentReleased each.
func (h *svcHarness) void(t *rapid.T) {
	id := h.authOf(t, rapid.SampledFrom(smSessions).Draw(t, "session"))
	if a, ok := h.m.auths[id]; ok && a.state() == string(pa.StateAuthorized) && rapid.IntRange(0, 2).Draw(t, "deferVoid") > 0 {
		h.advance(t)
		return
	}
	h.tick()
	_, err := usecases.VoidAuthorization{Deps: h.deps}.Execute(h.ctx, id)
	h.run(t, err, func(m *svcModel) (string, error) {
		a, ok := m.auths[id]
		switch {
		case !ok:
			return "err:void:notfound", ports.ErrNotFound
		case a.state() != string(pa.StateAuthorized):
			return "err:void:state", shared.ErrIllegalTransition
		}
		for _, no := range a.nos() {
			if a.groups[no].state == smPending {
				a.groups[no].state = smReleased
				m.emit("paymentauthorization", "PaymentReleased", a.id)
			}
		}
		a.terminal = smVoided
		return "ok:void", nil
	})
}

// advance runs the next step of a checkout's happy path through the same checked commands,
// so the deep states are reached at rapid's default 100 checks: retry a failed refund
// (mostly against a still-declining provider, so the attempt cap is reached; now and then an
// exhausted one), else authorize, bind, ship a pending group, refund part of a captured
// group or lose a captured package.
func (h *svcHarness) advance(t *rapid.T) {
	if h.advanceRefund(t) {
		return
	}
	s := rapid.SampledFrom(smSessions).Draw(t, "session")
	a, live := h.m.auths[h.m.live[s]]
	switch {
	case !live:
		h.doAuthorize(t, smInput(t, s), "ok")
	case a.order == "":
		h.doComplete(t, s, a.id, "ord-"+s)
	case !h.advanceShipment(t, a):
		h.cov.ran("advance:done")
	}
}

func (h *svcHarness) advanceRefund(t *rapid.T) bool {
	for _, id := range slices.Sorted(maps.Keys(h.m.refunds)) {
		r := h.m.refunds[id]
		if r.state == refund.StateFailed && r.attempts == refund.MaxAttempts && rapid.Bool().Draw(t, "retryExhausted") {
			h.doRetry(t, id)
			return true
		}
		if r.state == refund.StateFailed && r.attempts < refund.MaxAttempts && rapid.IntRange(0, 3).Draw(t, "retryFailed") > 0 {
			h.setRefundMode(rapid.SampledFrom([]string{"declined", "declined", "declined", "ok"}).Draw(t, "retryMode"))
			h.doRetry(t, id)
			return true
		}
	}
	return false
}

func (h *svcHarness) advanceShipment(t *rapid.T, a *smAuth) bool {
	for _, no := range a.nos() {
		if a.groups[no].state == smPending {
			h.nextTrk++
			h.doFact(t, smFact{kind: parked.Shipped, order: a.order, group: no, tracking: "TRK-" + strconv.Itoa(h.nextTrk)})
			return true
		}
	}
	for _, no := range a.nos() {
		g := a.groups[no]
		if g.state != smCaptured {
			continue
		}
		if g.captured > 1 && h.m.refunded(a.id, no) == 0 && rapid.Bool().Draw(t, "partialFirst") {
			h.doRefund(t, a.order, no, 1)
		} else {
			h.doFact(t, smFact{kind: parked.Lost, order: a.order, tracking: g.trackings[0]})
		}
		return true
	}
	return false
}

func runServiceModel(t *rapid.T, cov *modelCoverage) {
	h := newSvcHarness(cov)
	cov.repeat(t, map[string]func(*rapid.T){
		"authorize": h.authorize, "complete": h.complete, "redeliver": h.redeliver, "ship": h.ship, "cancel": h.cancel,
		"lost": h.lost, "provider": h.providerMode, "refund": h.requestRefund, "retry": h.retry, "void": h.void, "advance": h.advance,
	}, func(t *rapid.T) { h.compare(t, "check") }, func() string { return strconv.Itoa(len(h.m.auths)) })
}

// TestPaymentServiceModelProp: AuthorizePayment, CheckoutCompleted, ApplyFact (shipped,
// cancelled, lost), RequestRefund, RetryRefund and VoidAuthorization in any order against
// an independent model: a session's replay returns its authorization without a second
// event, a redelivered CloudEvent id changes nothing, facts for an unbound order are parked
// and applied on bind, refused commands roll everything back, and every published
// CloudEvent (type, subject, count) is the one the model predicts.
func TestPaymentServiceModelProp(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) { runServiceModel(t, nil) })
}

// TestPaymentServiceModelPropCoverage: the generator reaches every accepted and refused
// outcome of every use case at rapid's default 100 checks (four pooled runs: about 40
// outcomes, the attempt cap of a refund five provider answers deep).
func TestPaymentServiceModelPropCoverage(t *testing.T) {
	cov := newModelCoverage()
	for range 4 {
		rapid.Check(t, func(t *rapid.T) { runServiceModel(t, cov) })
	}
	cov.require(t, nil, []string{
		"ok:authorize", "ok:authorize:declined", "ok:authorize:replay", "err:authorize:invalid", "err:authorize:unavailable",
		"ok:complete:bind", "ok:complete:bind+replay", "ok:complete:same", "err:complete:unknown", "err:complete:other",
		"err:complete:declined", "ok:redeliver", "ok:ship", "ok:ship:noop", "ok:ship:parked", "err:ship:unknown",
		"ok:cancel", "ok:cancel:noop", "ok:cancel:parked", "err:cancel:captured", "err:cancel:unknown", "ok:lost:succeeded",
		"ok:lost:failed", "ok:lost:requested", "ok:lost:noop", "ok:lost:parked", "ok:refund:succeeded", "ok:refund:failed",
		"err:refund:over", "err:refund:invalid", "err:refund:notfound", "ok:retry:succeeded", "ok:retry:failed",
		"err:retry:state", "err:retry:exhausted", "err:retry:notfound", "ok:void", "err:void:state", "err:void:notfound",
	})
	t.Logf("outcomes %v", cov.outcomes)
}
