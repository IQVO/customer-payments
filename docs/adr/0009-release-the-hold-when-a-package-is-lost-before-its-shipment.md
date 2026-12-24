---
id: 0009-release-the-hold-when-a-package-is-lost-before-its-shipment
title: 0009. Release the hold when a package is lost before its shipment news arrived
sidebar_label: 0009. Release on lost before shipment
sidebar_position: 9
description: "ADR 0009: a PackageLost fact whose FulfillmentShipped never arrived means nothing was captured, so after a grace the hold of the order's single pending group is released (PaymentReleased reason LOST) instead of the fact waiting 24 h and being dead-lettered."
---

# ADR 0009: Release the hold when a package is lost before its shipment news arrived

## Status

Accepted (2026-12-13). Additive to [ADR 0002](./0002-customer-payments-assumptions.md) (release reasons) and to
[ADR 0003](./0003-cloudevents-envelope-and-type-catalogue.md): `PaymentReleased` gains one `reason` value
(`LOST`); no event type, schema URN or envelope field changes. Phase 1 only (see *Phase 2*).

## Context

Hotspot 3 of the EventStorming page: "A lost package whose shipment news never arrived is never refunded
automatically. Its fact waits 24 hours, then is escalated."

`PackageLost` carries `orderId`, `trackingNumber` and `declaredAt`, no group. `refundPackage` finds the group
by the tracking number a **capture** stored (`GroupOfTracking`). When `FulfillmentShipped` never reached this
context, the group is still `PENDING`, no capture carries the number, the fact is parked again and, after
`parked.EscalateAfter` (24 h), dead-lettered with an ERROR whose text blamed an order that "never bound" (wrong:
the order is bound, the shipment is missing).

The refund framing is the mistake. If the shipment news never arrived, **nothing was captured**: there is no
money to give back, only a provider hold that would lapse at expiry (or be captured by a late shipment for goods
that are gone). The right outcome is to **release** the hold, not to refund it.

## Decision

- **A new release reason `LOST`.** `Release` accepts `CANCELLED`, `UNSOURCEABLE` and `LOST`. `PaymentReleased`
  `reason` gains the enum value `LOST` (`apis/asyncapi.yaml`, encoder golden `PaymentReleasedLost`). The CloudEvents
  type (`...paymentauthorization.PaymentReleased`) and dataschema are unchanged. No `RefundIssued` is raised.
  `PaymentReleased` has no consumer today (analytics only), so the new value breaks nobody.
- **A clock-driven policy `ReleaseOnLostBeforeShipment`** (`release-on-lost-before-shipment`, run before
  `maintain-parked-facts`). New port method `ParkedFacts.LostWaiting(ctx, parkedBy, limit)`: facts of kind `LOST`,
  not escalated, parked at or before `now - LOST_SHIPMENT_GRACE` (default 6 h, must be positive and below the 24 h
  escalation, else a WARN and the default). New `ParkedFacts.Delete(ctx, eventID)`.
- For each fact, in ONE unit of work: find the authorization of the order; leave the fact alone (so the escalation
  stays the way out) when the order is unbound, the authorization is not live, a capture already carries the
  tracking number, or the order does not have **exactly one `PENDING` allocation** (Phase 1); otherwise release that
  group with reason `LOST`, shrink or void the provider hold with keys `reduce|void:<id>:<group>:lost`, save, append
  `PaymentReleased` to the outbox and delete the fact. Provider outage, concurrent update and illegal transition
  are skipped with a WARN and retried at the next tick.
- **A shipment that shows up after the release is a no-op.** `captureGroup` on a `RELEASED` group logs a WARN
  (`shipment ignored: the group was released before it shipped`) instead of failing `check()` with an illegal
  transition, which `classify` would have turned into a poison dead letter. A release is irreversible, no retry
  can change that, and the WARN carries order and group. This holds for any released group, not only `LOST` ones:
  an allocation records its state, not why it was released.
- **Idempotency.** The release and the deletion of the fact commit together, so a rerun finds neither the fact nor
  a pending group; releasing a released group is a no-op in the domain; the provider keys are deterministic.
- The escalation ERROR text of a `LOST`/`RETURNED` fact now says what is true: the order is not bound, or no capture
  carries the tracking number.

### Rejected: capture, then refund

Capture the pending group when the package is declared lost, then refund it through the existing path. Rejected:
it charges the customer for goods that never reached them and costs provider fees on both legs; it needs a
capture inside the hold window; and it needs a group-to-tracking guess the facts do not support (with several
pending groups, which one was lost?). A hold that is released never touches the customer's money.

### Phase 2 (left for later)

With several pending groups the policy cannot tell which group the lost package belonged to and keeps today's
escalation (documented residual). Resolving it needs the group-to-tracking mapping from before the shipment:
a read model of `LabelIssued` (shipping-and-tracking) joined with `FulfillmentLocked` (order-sourcing), as
migration `0002_lost_manifest`. Not built here.

Returned packages (`PackageReturned`) share the gap; `ReasonLost` is a parameter of the release path so the same
policy can serve them later.

## Consequences

- **A release is irreversible.** A capture after a release is illegal. A false lost declaration leaves the
  merchant uncharged for goods that did ship: tune `LOST_SHIPMENT_GRACE` (chart `config.lostShipmentGrace`) to
  what shipping-and-tracking needs to be sure; a late `FulfillmentShipped` only logs a WARN.
- A cancelled-then-shipped group is now a WARN too, where it used to dead-letter. The discrepancy is logged, no
  longer alerted.
- Another policy with the same grace sits between the lost fact and the 24 h escalation: facts the policy cannot
  resolve still escalate exactly as before.
- delivery-promise consumes `PackageLost` independently; nothing changes for it.
- `handlers.go` and `policies.go` are touched by other waves: rebase before merging.
