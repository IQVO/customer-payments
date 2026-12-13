package usecases_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/IQVO/customer-payments/internal/application/parked"
	"github.com/IQVO/customer-payments/internal/application/usecases"
)

// lostEnv binds ord-1, cancels group 2 so group 1 is the only pending group and
// parks a PackageLost fact for TRK1 whose shipment news never arrived.
func lostEnv(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	id := e.bound()
	if err := e.fact("evt-c2", usecases.Fact{Kind: parked.Cancelled, OrderID: "ord-1", GroupNo: 2}); err != nil {
		t.Fatal(err)
	}
	e.parkLost("evt-l1", "TRK1")
	return e, id
}

func (e *env) parkLost(eventID, tracking string) {
	e.t.Helper()
	if err := e.fact(eventID, usecases.Fact{Kind: parked.Lost, OrderID: "ord-1", TrackingNumbers: []string{tracking}}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) parkedCount() int {
	e.t.Helper()
	n, err := e.store.Parked().Count(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

func runLost(t *testing.T, e *env) int {
	t.Helper()
	n, err := usecases.ReleaseOnLostBeforeShipment{Deps: e.deps}.Execute(context.Background())
	if err != nil {
		t.Fatalf("policy: %v", err)
	}
	return n
}

func TestLostBeforeShipmentReleasesTheSinglePendingGroup(t *testing.T) {
	e, id := lostEnv(t)
	events := len(e.store.Events())
	e.clock.Advance(usecases.DefaultLostShipmentGrace)
	if n := runLost(t, e); n != 1 {
		t.Fatalf("handled = %d", n)
	}
	state, groups := e.get(id)
	if state != "RELEASED" || groups[0] != "RELEASED" || groups[1] != "RELEASED" {
		t.Fatalf("after policy: %s %v", state, groups)
	}
	wantEvents(t, e, events, "PaymentReleased")
	if e.parkedCount() != 0 {
		t.Errorf("the fact stays parked")
	}
	if refunds, _ := (usecases.ListRefunds{Deps: e.deps}).All(context.Background(), "ord-1"); len(refunds) != 0 {
		t.Errorf("a release is not a refund: %+v", refunds)
	}
	calls := e.provider.Calls()
	if last := calls[len(calls)-1]; last.Operation != "void" || last.Key != "void:pay-1:1:lost" {
		t.Errorf("provider call = %+v", last)
	}
	for _, c := range calls {
		if c.Operation == "capture" || c.Operation == "refund" {
			t.Errorf("nothing is captured or refunded: %+v", c)
		}
	}
}

func TestLostBeforeShipmentReducesTheHoldWhileAnotherGroupIsCaptured(t *testing.T) {
	e := newEnv(t)
	id := e.bound()
	if err := e.fact("evt-s1", shipped(1, "TRK1")); err != nil {
		t.Fatal(err)
	}
	if err := e.fact("evt-l2", usecases.Fact{Kind: parked.Lost, OrderID: "ord-1", TrackingNumbers: []string{"TRK2"}}); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(usecases.DefaultLostShipmentGrace)
	if n := runLost(t, e); n != 1 {
		t.Fatalf("handled = %d", n)
	}
	state, groups := e.get(id)
	if state != "CAPTURED" || groups[0] != "CAPTURED" || groups[1] != "RELEASED" {
		t.Fatalf("after policy: %s %v", state, groups)
	}
	calls := e.provider.Calls()
	if last := calls[len(calls)-1]; last.Operation != "void" || last.Key != "void:pay-1:2:lost" {
		t.Errorf("provider call = %+v", last)
	}
}

func TestLostBeforeShipmentKeepsTheFactWithinTheGrace(t *testing.T) {
	e, id := lostEnv(t)
	e.clock.Advance(usecases.DefaultLostShipmentGrace - time.Second)
	if n := runLost(t, e); n != 0 {
		t.Fatalf("handled = %d before the grace", n)
	}
	if state, groups := e.get(id); state != "AUTHORIZED" || groups[0] != "PENDING" {
		t.Errorf("state = %s %v", state, groups)
	}
	if e.parkedCount() != 1 {
		t.Errorf("fact was dropped")
	}
}

func TestLostBeforeShipmentHonoursAConfiguredGrace(t *testing.T) {
	e, _ := lostEnv(t)
	e.deps.LostShipmentGrace = time.Hour
	e.clock.Advance(time.Hour)
	if n := runLost(t, e); n != 1 {
		t.Fatalf("handled = %d", n)
	}
}

func TestLostBeforeShipmentWithSeveralPendingGroupsStaysForEscalation(t *testing.T) {
	e := newEnv(t)
	id := e.bound()
	e.parkLost("evt-l1", "TRK1")
	e.clock.Advance(usecases.DefaultLostShipmentGrace)
	if n := runLost(t, e); n != 0 {
		t.Fatalf("handled = %d with two pending groups", n)
	}
	if state, groups := e.get(id); state != "AUTHORIZED" || groups[0] != "PENDING" || groups[1] != "PENDING" {
		t.Errorf("state = %s %v", state, groups)
	}
	e.clock.Advance(parkedEscalateAfter)
	got, err := usecases.MaintainParkedFacts{Deps: e.deps}.Execute(context.Background())
	if err != nil || got.Escalated != 1 || len(e.esc.got) != 1 {
		t.Fatalf("escalation = %+v %v %v", got, err, e.esc.got)
	}
}

const parkedEscalateAfter = 24 * time.Hour

func TestLostBeforeShipmentLeavesAnUnboundOrderToTheEscalation(t *testing.T) {
	e := newEnv(t)
	e.authorized() // never bound
	e.parkLost("evt-l1", "TRK1")
	e.clock.Advance(usecases.DefaultLostShipmentGrace)
	if n := runLost(t, e); n != 0 || e.parkedCount() != 1 {
		t.Fatalf("handled = %d parked = %d", n, e.parkedCount())
	}
}

func TestLostBeforeShipmentSkipsAnAuthorizationThatIsNoLongerLive(t *testing.T) {
	e, id := lostEnv(t)
	e.clock.Advance(8 * 24 * time.Hour)
	if n, err := (usecases.ReauthorizeBeforeExpiry{Deps: e.deps}).Execute(context.Background()); err != nil || n != 1 {
		t.Fatalf("expire = %d %v", n, err)
	}
	if state, _ := e.get(id); state != "EXPIRED" {
		t.Fatalf("state = %s", state)
	}
	if n := runLost(t, e); n != 0 || e.parkedCount() != 1 {
		t.Fatalf("handled = %d parked = %d", n, e.parkedCount())
	}
}

func TestLostBeforeShipmentSkipsAFactACaptureAlreadyCarries(t *testing.T) {
	e := newEnv(t)
	e.bound()
	if err := e.fact("evt-c2", usecases.Fact{Kind: parked.Cancelled, OrderID: "ord-1", GroupNo: 2}); err != nil {
		t.Fatal(err)
	}
	// The fact is parked by hand: ApplyFact would have refunded it at once.
	if err := e.store.Parked().Park(context.Background(), parked.Fact{
		EventID: "evt-l1", Kind: parked.Lost, OrderID: "ord-1", TrackingNumbers: []string{"TRK1"}, ParkedAt: t0,
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.fact("evt-s1", shipped(1, "TRK1")); err != nil { // replays and refunds the parked fact
		t.Fatal(err)
	}
	e.clock.Advance(usecases.DefaultLostShipmentGrace)
	if n := runLost(t, e); n != 0 {
		t.Fatalf("handled = %d", n)
	}
}

func TestLostBeforeShipmentSurvivesAProviderOutageAndRetries(t *testing.T) {
	e, id := lostEnv(t)
	e.clock.Advance(usecases.DefaultLostShipmentGrace)
	e.provider.Fail("void", unavailable())
	if n := runLost(t, e); n != 0 {
		t.Fatalf("handled = %d during the outage", n)
	}
	if state, groups := e.get(id); state != "AUTHORIZED" || groups[0] != "PENDING" || e.parkedCount() != 1 {
		t.Fatalf("outage left %s %v parked=%d", state, groups, e.parkedCount())
	}
	e.provider.Fail("void", nil)
	if n := runLost(t, e); n != 1 {
		t.Fatalf("handled = %d after the outage", n)
	}
	if state, _ := e.get(id); state != "RELEASED" {
		t.Errorf("state = %s", state)
	}
}

func TestLostBeforeShipmentRerunIsIdempotent(t *testing.T) {
	e, _ := lostEnv(t)
	e.clock.Advance(usecases.DefaultLostShipmentGrace)
	if n := runLost(t, e); n != 1 {
		t.Fatalf("first run = %d", n)
	}
	events, voids := len(e.store.Events()), e.provider.Effects("void")
	if n := runLost(t, e); n != 0 {
		t.Fatalf("second run = %d", n)
	}
	if len(e.store.Events()) != events || e.provider.Effects("void") != voids {
		t.Errorf("a rerun repeated work: events %d->%d voids %d->%d", events, len(e.store.Events()), voids, e.provider.Effects("void"))
	}
}

func TestLateShipmentAfterALostReleaseIsALoggedNoOpNotAPoisonMessage(t *testing.T) {
	var buf bytes.Buffer
	e, id := lostEnv(t)
	e.deps.Log = slog.New(slog.NewTextHandler(&buf, nil))
	e.clock.Advance(usecases.DefaultLostShipmentGrace)
	runLost(t, e)
	captures := e.provider.Effects("capture")
	if err := e.fact("evt-late", shipped(1, "TRK1")); err != nil {
		t.Fatalf("late shipment = %v, want a no-op", err)
	}
	if state, groups := e.get(id); state != "RELEASED" || groups[0] != "RELEASED" {
		t.Errorf("state = %s %v", state, groups)
	}
	if e.provider.Effects("capture") != captures {
		t.Errorf("a released group was captured")
	}
	if !strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), "released before it shipped") {
		t.Errorf("no WARN logged: %s", buf.String())
	}
}

func TestLostFactReplayedOnAReleasedGroupIsAHarmlessNoOp(t *testing.T) {
	e, id := lostEnv(t)
	e.clock.Advance(usecases.DefaultLostShipmentGrace)
	runLost(t, e)
	if err := e.fact("evt-l-dup", usecases.Fact{Kind: parked.Lost, OrderID: "ord-1", TrackingNumbers: []string{"TRK1"}}); err != nil {
		t.Fatalf("second lost declaration = %v", err)
	}
	if n := runLost(t, e); n != 0 {
		t.Fatalf("handled = %d", n)
	}
	if state, _ := e.get(id); state != "RELEASED" {
		t.Errorf("state = %s", state)
	}
}
