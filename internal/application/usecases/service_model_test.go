package usecases_test

import (
	"maps"
	"slices"
	"strconv"

	"github.com/IQVO/customer-payments/internal/application/parked"
	"github.com/IQVO/customer-payments/internal/application/ports"
	pa "github.com/IQVO/customer-payments/internal/domain/paymentauthorization"
	"github.com/IQVO/customer-payments/internal/domain/refund"
	"github.com/IQVO/customer-payments/internal/domain/shared"
)

// The model of TestPaymentServiceModelProp: what the use cases should do over the in-memory
// adapters, written from CLAUDE.md (rules 3-6), the use-case doc comments and ADR 0009, never
// from their code. Every command is all-or-nothing (one unit of work), so the harness applies
// it to a clone of the model and keeps the clone only when the model predicts success.

const (
	smPending  = "PENDING"
	smCaptured = "CAPTURED"
	smReleased = "RELEASED"
	smDeclined = "DECLINED"
	smVoided   = "VOIDED"
	smCEPrefix = "com.retailnetwork.storefront.customer-payments."
)

type smGroup struct {
	amount, captured int64
	state            string
	trackings        []string
}

type smAuth struct {
	id, session, order, terminal string
	groups                       map[int]*smGroup
}

func (a *smAuth) nos() []int { return slices.Sorted(maps.Keys(a.groups)) }

// state is H3: derived from the allocations unless DECLINED or VOIDED was recorded.
func (a *smAuth) state() string {
	if a.terminal != "" {
		return a.terminal
	}
	pending, captured := 0, 0
	for _, g := range a.groups {
		switch g.state {
		case smPending:
			pending++
		case smCaptured:
			captured++
		}
	}
	switch {
	case captured > 0 && pending > 0:
		return string(pa.StatePartiallyCaptured)
	case captured > 0:
		return string(pa.StateCaptured)
	case pending > 0:
		return string(pa.StateAuthorized)
	}
	return string(pa.StateReleased)
}

func (a *smAuth) capturedTotal() int64 {
	var n int64
	for _, g := range a.groups {
		n += g.captured
	}
	return n
}

func (a *smAuth) groupOfTracking(trk string) (int, bool) {
	for _, no := range a.nos() {
		if slices.Contains(a.groups[no].trackings, trk) {
			return no, true
		}
	}
	return 0, false
}

type smRefund struct {
	id, auth, order string
	group           int
	amount          int64
	reason          refund.Reason
	state           refund.State
	attempts        int
}

type smFact struct {
	seq      int
	eventID  string
	kind     parked.Kind
	order    string
	group    int
	tracking string
}

type smEvent struct{ typ, subject string }

type svcModel struct {
	auths   map[string]*smAuth
	live    map[string]string // session -> its one non-declined authorization
	last    map[string]string // session -> its latest authorization
	byOrder map[string]string
	refunds map[string]*smRefund
	parked  []smFact
	inbox   map[string]bool
	events  []smEvent
	// pending counts the refunds this command opened whose id the service minted ("?1"...).
	pending    int
	refundMode string // ok, declined or unavailable: how the provider answers refunds
}

func newSvcModel() *svcModel {
	return &svcModel{auths: map[string]*smAuth{}, live: map[string]string{}, last: map[string]string{}, byOrder: map[string]string{},
		refunds: map[string]*smRefund{}, inbox: map[string]bool{}, refundMode: "ok"}
}

func (m *svcModel) clone() *svcModel {
	c := *m
	c.auths = make(map[string]*smAuth, len(m.auths))
	for id, a := range m.auths {
		b := *a
		b.groups = make(map[int]*smGroup, len(a.groups))
		for no, g := range a.groups {
			h := *g
			h.trackings = slices.Clone(g.trackings)
			b.groups[no] = &h
		}
		c.auths[id] = &b
	}
	c.refunds = make(map[string]*smRefund, len(m.refunds))
	for id, r := range m.refunds {
		s := *r
		c.refunds[id] = &s
	}
	c.live, c.last, c.byOrder, c.inbox = maps.Clone(m.live), maps.Clone(m.last), maps.Clone(m.byOrder), maps.Clone(m.inbox)
	c.parked, c.events = slices.Clone(m.parked), slices.Clone(m.events)
	return &c
}

func (m *svcModel) emit(entity, name, subject string) {
	m.events = append(m.events, smEvent{typ: smCEPrefix + entity + "." + name, subject: subject})
}

// refunded sums the REQUESTED and SUCCEEDED refunds of an authorization (FAILED never
// count, H8); group < 0 means every group, the order-level ones included.
func (m *svcModel) refunded(authID string, group int) int64 {
	var n int64
	for _, r := range m.refunds {
		if r.auth == authID && r.state != refund.StateFailed && (group < 0 || r.group == group) {
			n += r.amount
		}
	}
	return n
}

// settle is one provider attempt of a REQUESTED refund: issued, failed (one attempt used)
// or, with the provider unreachable, left REQUESTED with nothing raised.
func (m *svcModel) settle(r *smRefund) string {
	switch m.refundMode {
	case "declined":
		r.state = refund.StateFailed
		r.attempts++
		m.emit("refund", "RefundFailed", r.id)
		return "failed"
	case "unavailable":
		return "requested"
	}
	r.state = refund.StateSucceeded
	r.attempts++
	m.emit("refund", "RefundIssued", r.id)
	return "succeeded"
}

// openRefund creates a REQUESTED refund under a placeholder id (the service mints it) and
// tries the provider once.
func (m *svcModel) openRefund(a *smAuth, group int, amount int64, reason refund.Reason) string {
	m.pending++
	r := &smRefund{id: "?" + strconv.Itoa(m.pending), auth: a.id, order: a.order, group: group, amount: amount, reason: reason, state: refund.StateRequested}
	m.refunds[r.id] = r
	return m.settle(r)
}

// overRefund is the ErrOverRefund rule: the scope (the group, or the order for group 0) and
// the order never refund more than they captured.
func (m *svcModel) overRefund(a *smAuth, group int, amount int64) bool {
	orderOver := m.refunded(a.id, -1)+amount > a.capturedTotal()
	if group == 0 {
		return orderOver
	}
	var captured int64
	if g, ok := a.groups[group]; ok {
		captured = g.captured
	}
	return orderOver || m.refunded(a.id, group)+amount > captured
}

// capture is CaptureOnShipment: the whole allocation of a pending group; a captured or
// released group is left alone.
func (m *svcModel) capture(a *smAuth, group int, trk string) (string, error) {
	g, ok := a.groups[group]
	switch {
	case !ok:
		return "err:ship:unknown", pa.ErrUnknownGroup
	case g.state != smPending:
		return "ok:ship:noop", nil
	}
	g.state, g.captured, g.trackings = smCaptured, g.amount, []string{trk}
	m.emit("paymentauthorization", "PaymentCaptured", a.id)
	return "ok:ship", nil
}

// release is ReleaseOnCancellation: a released group is left alone, a captured one refuses.
func (m *svcModel) release(a *smAuth, group int) (string, error) {
	g, ok := a.groups[group]
	switch {
	case ok && g.state == smReleased:
		return "ok:cancel:noop", nil
	case !ok:
		return "err:cancel:unknown", pa.ErrUnknownGroup
	case g.state == smCaptured:
		return "err:cancel:captured", shared.ErrIllegalTransition
	}
	g.state = smReleased
	m.emit("paymentauthorization", "PaymentReleased", a.id)
	return "ok:cancel", nil
}

// lost is RefundOnLostPackage: what the group captured, less what was refunded or
// requested, goes back; an unknown tracking number waits for its capture.
func (m *svcModel) lost(a *smAuth, trk string) (wait bool, label string) {
	group, ok := a.groupOfTracking(trk)
	if !ok {
		return true, "ok:lost:parked"
	}
	left := a.groups[group].captured - m.refunded(a.id, group)
	switch {
	case left <= 0:
		return false, "ok:lost:noop"
	case m.overRefund(a, group, left):
		return false, "ok:lost:over"
	}
	return false, "ok:lost:" + m.openRefund(a, group, left, refund.ReasonLost)
}

// applyFact applies one fact to the authorization bound to its order.
func (m *svcModel) applyFact(a *smAuth, f smFact) (wait bool, label string, err error) {
	switch f.kind {
	case parked.Shipped:
		label, err = m.capture(a, f.group, f.tracking)
	case parked.Cancelled:
		label, err = m.release(a, f.group)
	default:
		wait, label = m.lost(a, f.tracking)
	}
	return wait, label, err
}

// replay applies the parked facts of a's order in parking order; facts that still wait go
// back with their place kept, and the first refusal fails the whole command.
func (m *svcModel) replay(a *smAuth) error {
	var keep, take []smFact
	for _, f := range m.parked {
		if f.order == a.order {
			take = append(take, f)
		} else {
			keep = append(keep, f)
		}
	}
	for _, f := range take {
		wait, _, err := m.applyFact(a, f)
		if err != nil {
			return err
		}
		if wait {
			keep = append(keep, f)
		}
	}
	slices.SortFunc(keep, func(x, y smFact) int { return x.seq - y.seq })
	m.parked = keep
	return nil
}

// fact is ApplyFact: the fact is claimed once, parked while its order has no authorization,
// applied otherwise; a shipment then replays the facts that waited for it.
func (m *svcModel) fact(f smFact) (string, error) {
	if m.inbox[f.eventID] {
		return "ok:redeliver", nil
	}
	m.inbox[f.eventID] = true
	a, ok := m.auths[m.byOrder[f.order]]
	if !ok {
		m.parked = append(m.parked, f)
		return "ok:" + factVerb(f.kind) + ":parked", nil
	}
	wait, label, err := m.applyFact(a, f)
	if err != nil {
		return label, err
	}
	if wait {
		m.parked = append(m.parked, f)
	}
	if f.kind == parked.Shipped {
		return label, m.replay(a)
	}
	return label, nil
}

func factVerb(k parked.Kind) string {
	switch k {
	case parked.Shipped:
		return "ship"
	case parked.Cancelled:
		return "cancel"
	}
	return "lost"
}

// complete is BindOrderOnCheckoutCompleted: bind (same order again = no change), then
// apply the facts parked for the order.
func (m *svcModel) complete(eventID, authID, order string) (string, error) {
	if m.inbox[eventID] {
		return "ok:redeliver", nil
	}
	m.inbox[eventID] = true
	a, ok := m.auths[authID]
	switch {
	case !ok:
		return "err:complete:unknown", ports.ErrNotFound
	case a.order == order:
		return "ok:complete:same", m.replay(a)
	case a.order != "":
		return "err:complete:other", pa.ErrOrderAlreadyBound
	case a.terminal == smDeclined:
		return "err:complete:declined", shared.ErrIllegalTransition
	}
	a.order, m.byOrder[order] = order, a.id
	before := len(m.events) + len(m.refunds)
	if err := m.replay(a); err != nil {
		return "err:complete:replay", err
	}
	if len(m.events)+len(m.refunds) > before {
		return "ok:complete:bind+replay", nil
	}
	return "ok:complete:bind", nil
}
