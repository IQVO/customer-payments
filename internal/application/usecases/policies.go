package usecases

import (
	"context"
	"errors"

	"github.com/IQVO/customer-payments/internal/application/parked"
	"github.com/IQVO/customer-payments/internal/application/ports"
	"github.com/IQVO/customer-payments/internal/application/provider"
	"github.com/IQVO/customer-payments/internal/domain/paymentauthorization"
	"github.com/IQVO/customer-payments/internal/domain/shared"
)

// skippable are the outcomes a policy tolerates per authorization: another
// writer got in, the row vanished or is no longer in a state the policy acts
// on. The next pass sees the authorization again if it still matters.
func skippable(err error) bool {
	return errors.Is(err, ports.ErrNotFound) || errors.Is(err, ports.ErrConcurrentUpdate) ||
		errors.Is(err, shared.ErrIllegalTransition) || errors.Is(err, provider.ErrUnavailable)
}

// ReauthorizeBeforeExpiry is the policy ReauthorizeBeforeExpiry (H2): a live
// authorization within ReauthLead of its expiresAt gets a fresh provider hold
// for its pending allocations (PaymentReauthorized). A provider decline moves
// it to EXPIRED and raises PaymentDeclined {reason: REAUTH_DECLINED}; a hold
// that already lapsed expires without asking the provider.
type ReauthorizeBeforeExpiry struct{ Deps }

// Execute handles one batch and returns how many authorizations it handled.
func (u ReauthorizeBeforeExpiry) Execute(ctx context.Context) (int, error) {
	ids, err := u.Authorizations.DueForReauthorization(ctx, u.now().Add(u.reauthLead()), batchSize)
	if err != nil {
		return 0, err
	}
	handled := 0
	for _, id := range ids {
		_, err := transact(ctx, u.UoW, commandAttempts, func(ctx context.Context) (struct{}, error) {
			p, err := u.Authorizations.Get(ctx, id)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, u.renew(ctx, p)
		})
		switch {
		case err == nil:
			handled++
		case skippable(err):
			u.logger().WarnContext(ctx, "re-authorization skipped", "authorization_id", sanitizeLog(string(id)), "error", sanitizeErr(err))
		default:
			return handled, err
		}
	}
	return handled, nil
}

func (u ReauthorizeBeforeExpiry) renew(ctx context.Context, p *pa) error {
	if !p.Live() {
		return nil
	}
	now := u.now()
	if !now.Before(p.ExpiresAt()) {
		events, err := p.Expire(false, now)
		if err != nil {
			return err
		}
		return u.save(ctx, p, events)
	}
	key := Key("reauthorize", string(p.ID()), 0, itoa(p.Reauthorizations()+1))
	hold, err := u.Provider.Reauthorize(ctx, key, p.ProviderAuthorizationID(), p.PendingMinor())
	var events []shared.Event
	switch {
	case errors.Is(err, provider.ErrDeclined):
		events, err = p.Expire(true, now)
	case err == nil:
		events, err = p.Reauthorize(hold.ID, hold.ExpiresAt, now)
	}
	if err != nil {
		return err
	}
	return u.save(ctx, p, events)
}

// VoidUnboundAuthorizations is the policy VoidUnboundAuthorizations: an
// AUTHORIZED authorization that no CheckoutCompleted bound within
// UnboundVoidAfter is voided, the backstop of checkout's own give-up.
type VoidUnboundAuthorizations struct{ Deps }

// Execute handles one batch and returns how many authorizations it voided.
func (u VoidUnboundAuthorizations) Execute(ctx context.Context) (int, error) {
	ids, err := u.Authorizations.DueForVoid(ctx, u.now().Add(-u.unboundVoidAfter()), batchSize)
	if err != nil {
		return 0, err
	}
	handled := 0
	for _, id := range ids {
		_, err := transact(ctx, u.UoW, commandAttempts, func(ctx context.Context) (struct{}, error) {
			p, err := u.Authorizations.Get(ctx, id)
			if err != nil || p.OrderID() != "" {
				return struct{}{}, err
			}
			_, err = u.voidLoaded(ctx, p)
			return struct{}{}, err
		})
		switch {
		case err == nil:
			handled++
		case skippable(err):
			u.logger().WarnContext(ctx, "void of unbound authorization skipped", "authorization_id", sanitizeLog(string(id)), "error", sanitizeErr(err))
		default:
			return handled, err
		}
	}
	return handled, nil
}

// ReleaseOnLostBeforeShipment is the policy ReleaseOnLostBeforeShipment (ADR
// 0009): a PackageLost fact whose shipment news never arrived within
// LostShipmentGrace means nothing was captured, so there is nothing to refund:
// the hold of the order's only pending allocation is let go (PaymentReleased
// {reason: LOST}) and the fact is deleted in the same unit of work. Anything
// it cannot resolve (unbound order, authorization no longer live, no or
// several pending groups) stays parked and keeps its 24 h escalation.
type ReleaseOnLostBeforeShipment struct{ Deps }

// Execute handles one batch and returns how many facts it resolved.
func (u ReleaseOnLostBeforeShipment) Execute(ctx context.Context) (int, error) {
	facts, err := u.Parked.LostWaiting(ctx, u.now().Add(-u.lostShipmentGrace()), batchSize)
	if err != nil {
		return 0, err
	}
	handled := 0
	for _, f := range facts {
		released, err := transact(ctx, u.UoW, commandAttempts, func(ctx context.Context) (bool, error) {
			return u.releaseLost(ctx, f)
		})
		switch {
		case err == nil:
			if released {
				handled++
			}
		case skippable(err):
			u.logger().WarnContext(ctx, "release of a lost package skipped", "order_id", sanitizeLog(f.OrderID),
				"event_id", sanitizeLog(f.EventID), "error", sanitizeErr(err))
		default:
			return handled, err
		}
	}
	return handled, nil
}

func (u ReleaseOnLostBeforeShipment) releaseLost(ctx context.Context, f parked.Fact) (bool, error) {
	p, err := u.Authorizations.FindByOrder(ctx, f.OrderID)
	if errors.Is(err, ports.ErrNotFound) || err == nil && !p.Live() {
		return false, nil // unbound or finished: the escalation stays the way out
	}
	if err != nil {
		return false, err
	}
	if len(f.TrackingNumbers) == 1 {
		if _, carried := p.GroupOfTracking(f.TrackingNumbers[0]); carried {
			return false, nil // a capture carries it: the refund replay handles it
		}
	}
	var pending []int
	for _, a := range p.Allocations() {
		if a.State == paymentauthorization.AllocPending {
			pending = append(pending, a.GroupNo)
		}
	}
	if len(pending) != 1 {
		return false, nil // phase 1 only resolves the single pending group
	}
	if err := u.releaseGroup(ctx, p, pending[0], paymentauthorization.ReasonLost); err != nil {
		return false, err
	}
	if err := u.Parked.Delete(ctx, f.EventID); err != nil {
		return false, err
	}
	u.logger().InfoContext(ctx, "hold released: package lost before its shipment news arrived",
		"order_id", sanitizeLog(f.OrderID), "group_no", pending[0], "event_id", sanitizeLog(f.EventID))
	return true, nil
}

// escalationText is the ALERT text of a fact dead-lettered after 24 h.
func escalationText(f parked.Fact) string {
	switch f.Kind {
	case parked.Lost, parked.Returned:
		return "ALERT package fact not applied after 24 h (order not bound, or no capture carries its tracking number); dead-lettered"
	}
	return "ALERT fact for an unbound order dead-lettered"
}

// MaintainParkedFacts is the housekeeping of ParkedFulfillmentFacts: facts
// still unbound after parked.EscalateAfter are dead-lettered WITH an alert,
// never dropped (S4); facts older than parked.Retention are purged (H10).
type MaintainParkedFacts struct{ Deps }

// Maintained is what one pass did.
type Maintained struct {
	Escalated int
	Purged    int
	// Parked is the gauge of H10: how many facts are parked after the pass.
	Parked int
}

// Execute runs one pass.
func (u MaintainParkedFacts) Execute(ctx context.Context) (Maintained, error) {
	var m Maintained
	now := u.now()
	facts, err := u.Parked.Unescalated(ctx, now.Add(-parked.EscalateAfter), batchSize)
	if err != nil {
		return m, err
	}
	for _, f := range facts {
		if err := u.escalate(ctx, f); err != nil {
			return m, err
		}
		m.Escalated++
	}
	if m.Purged, err = u.Parked.Purge(ctx, now.Add(-parked.Retention)); err != nil {
		return m, err
	}
	m.Parked, err = u.Parked.Count(ctx)
	return m, err
}

func (u MaintainParkedFacts) escalate(ctx context.Context, f parked.Fact) error {
	if err := u.Escalator.Escalate(ctx, f); err != nil {
		return err
	}
	u.logger().ErrorContext(ctx, escalationText(f),
		"order_id", sanitizeLog(f.OrderID), "kind", sanitizeLog(string(f.Kind)), "event_id", sanitizeLog(f.EventID))
	return u.Parked.MarkEscalated(ctx, f.EventID, u.now())
}
