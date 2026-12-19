package paymentauthorization_test

import (
	"reflect"
	"slices"
	"time"

	pa "github.com/IQVO/customer-payments/internal/domain/paymentauthorization"
	"github.com/IQVO/customer-payments/internal/domain/shared"
)

// The model of TestPaymentAuthorizationModelProp: maps, counters and the state enum,
// written from the package documentation (H1-H7, ADR 0002), never from the aggregate.

// amZone re-zones instants: the aggregate must hand everything back in UTC.
var amZone = time.FixedZone("BRT", -3*60*60)

// amGroupPool is where allocation group numbers come from (1, small, the int32 ceiling).
// amUnknownGroups are never in an authorization.
var (
	amGroupPool     = []int{1, 2, 3, 7, shared.MaxInt32}
	amUnknownGroups = []int{0, 4, 99, -1}
)

// amPG is an instant as the aggregate stores it (ADR 0002, A8): UTC, microsecond
// precision, the zero time kept zero.
func amPG(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return t.UTC().Truncate(time.Microsecond)
}

type amAlloc struct {
	amount    int64
	state     pa.AllocState
	captured  int64
	trackings []string
	captureID string
}

type amModel struct {
	id                       pa.ID
	session, token, currency string
	total                    int64
	groups                   []int // ascending
	allocs                   map[int]*amAlloc
	terminal                 pa.State
	decline, order, provRef  string
	expiresAt, createdAt     time.Time
	reauths                  int
	version, loaded          int64
}

// state is H3: derived from the allocations unless a terminal outcome was recorded.
func (m *amModel) state() pa.State {
	if m.terminal != "" {
		return m.terminal
	}
	pending, captured := 0, 0
	for _, a := range m.allocs {
		if a.state == pa.AllocPending {
			pending++
		}
		if a.state == pa.AllocCaptured {
			captured++
		}
	}
	switch {
	case captured > 0 && pending > 0:
		return pa.StatePartiallyCaptured
	case captured > 0:
		return pa.StateCaptured
	case pending > 0:
		return pa.StateAuthorized
	}
	return pa.StateReleased
}

func (m *amModel) live() bool {
	s := m.state()
	return s == pa.StateAuthorized || s == pa.StatePartiallyCaptured
}

func (m *amModel) header(now time.Time) shared.Header {
	return shared.Header{Version: m.version, At: amPG(now)}
}

// amView is everything the aggregate shows through its getters.
type amView struct {
	ID                              pa.ID
	Session, Order, Token, Currency string
	Total                           int64
	State                           pa.State
	Valid, Live                     bool
	Pending, Captured               int64
	Decline, ProvRef                string
	ExpiresAt, CreatedAt            time.Time
	Reauths                         int
	Version, Loaded                 int64
	Allocs                          []pa.Allocation
}

func amNormal(allocs []pa.Allocation) []pa.Allocation {
	for i := range allocs {
		if len(allocs[i].TrackingNumbers) == 0 {
			allocs[i].TrackingNumbers = nil
		}
	}
	return allocs
}

func amViewOf(p *pa.PaymentAuthorization) amView {
	return amView{
		ID: p.ID(), Session: p.CheckoutSessionID(), Order: p.OrderID(), Token: p.PaymentMethodToken(), Currency: p.Currency(),
		Total: p.TotalMinor(), State: p.State(), Valid: p.State().Valid(), Live: p.Live(), Pending: p.PendingMinor(),
		Captured: p.CapturedMinor(), Decline: p.DeclineReason(), ProvRef: p.ProviderAuthorizationID(), ExpiresAt: p.ExpiresAt(),
		CreatedAt: p.CreatedAt(), Reauths: p.Reauthorizations(), Version: p.Version(), Loaded: p.LoadedVersion(),
		Allocs: amNormal(p.Allocations()),
	}
}

func (m *amModel) view() amView {
	v := amView{
		ID: m.id, Session: m.session, Order: m.order, Token: m.token, Currency: m.currency, Total: m.total,
		State: m.state(), Valid: true, Live: m.live(), Decline: m.decline, ProvRef: m.provRef, ExpiresAt: m.expiresAt,
		CreatedAt: m.createdAt, Reauths: m.reauths, Version: m.version, Loaded: m.loaded,
	}
	for _, g := range m.groups {
		a := m.allocs[g]
		if a.state == pa.AllocPending {
			v.Pending += a.amount
		}
		v.Captured += a.captured
		v.Allocs = append(v.Allocs, pa.Allocation{
			GroupNo: g, AmountMinor: a.amount, State: a.state, CapturedMinor: a.captured,
			TrackingNumbers: slices.Clone(a.trackings), ProviderCaptureID: a.captureID,
		})
	}
	return v
}

func amSameEvents(got, want []shared.Event) bool {
	if len(got) == 0 && len(want) == 0 {
		return true
	}
	return reflect.DeepEqual(got, want)
}

// The predictions: the documented refusal of each command, checked in the documented order.

func (m *amModel) predictCapture(g int, amt int64, now time.Time) (string, error) {
	a, ok := m.allocs[g]
	switch {
	case !ok:
		return "err:capture:unknown", pa.ErrUnknownGroup
	case a.state == pa.AllocCaptured:
		return "ok:capture:repeat", nil
	case m.terminal == pa.StateDeclined || m.terminal == pa.StateVoided:
		return "err:capture:terminal", shared.ErrIllegalTransition
	case m.terminal == pa.StateExpired || !now.Before(m.expiresAt):
		return "err:capture:expired", pa.ErrCaptureAfterExpiry
	case a.state == pa.AllocReleased:
		return "err:capture:released", shared.ErrIllegalTransition
	case amt < 1 || amt > a.amount:
		return "err:capture:amount", pa.ErrOverCapture
	}
	return "ok:capture", nil
}

var amReleaseReasons = map[string]bool{pa.ReasonCancelled: true, pa.ReasonUnsourceable: true, pa.ReasonLost: true}

func (m *amModel) predictRelease(g int, reason string) (string, error) {
	a, ok := m.allocs[g]
	switch {
	case !amReleaseReasons[reason]:
		return "err:release:reason", shared.ErrValidation
	case !ok:
		return "err:release:unknown", pa.ErrUnknownGroup
	case a.state == pa.AllocReleased:
		return "ok:release:repeat", nil
	case a.state == pa.AllocCaptured:
		return "err:release:captured", shared.ErrIllegalTransition
	case m.terminal != "":
		return "err:release:terminal", shared.ErrIllegalTransition
	}
	return "ok:release", nil
}

var amValidOrders = map[string]bool{"ord-1": true, "ord-2": true}

func (m *amModel) predictBind(order string) (string, error) {
	switch {
	case !amValidOrders[order]:
		return "err:bind:invalid", shared.ErrValidation
	case m.order == order:
		return "ok:bind:same", nil
	case m.order != "":
		return "err:bind:other", pa.ErrOrderAlreadyBound
	case m.terminal == pa.StateDeclined:
		return "err:bind:declined", shared.ErrIllegalTransition
	}
	return "ok:bind", nil
}

func (m *amModel) predictReauth(ref string, exp time.Time) (string, error) {
	switch {
	case !m.live():
		return "err:reauth:state", shared.ErrIllegalTransition
	case ref == "" || !amPG(exp).After(m.expiresAt):
		return "err:reauth:invalid", shared.ErrValidation
	}
	return "ok:reauth", nil
}

// releasePending lets every pending allocation go, one PaymentReleased (and one version) each.
func (m *amModel) releasePending(reason string, now time.Time) []shared.Event {
	var out []shared.Event
	for _, g := range m.groups {
		a := m.allocs[g]
		if a.state != pa.AllocPending {
			continue
		}
		a.state = pa.AllocReleased
		m.version++
		out = append(out, pa.PaymentReleased{Header: m.header(now), AuthorizationID: m.id, OrderID: m.order, GroupNo: g, AmountMinor: a.amount, Reason: reason})
	}
	return out
}
