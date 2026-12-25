---
id: index
title: Architecture decision records
sidebar_label: ADR index
slug: /
sidebar_position: 0
---

# Architecture decision records

The decisions of `customer-payments`, in the order they were taken. The ADR bodies are
immutable; a changed decision gets a new ADR that supersedes the old one. The
*Status* column is copied from each ADR's own status line.

| ADR | Title | Status |
| --- | --- | --- |
| [0001](/docs/adr/0001-customer-payments-bounded-context) | Customer Payments is a bounded context of the storefront domain | Accepted (bootstrap). Design source: warehouse-docs `storefront/model/model.yaml`, context `customer-payments`. |
| [0002](/docs/adr/0002-customer-payments-assumptions) | customer-payments assumptions | Accepted (2026-10-25). Where the frozen model and `model-gap-decisions.md` (H1-H12, S4) differ, the decisions win; everything else the model leaves open is recorded in the ADR. |
| [0003](/docs/adr/0003-cloudevents-envelope-and-type-catalogue) | CloudEvents envelope and type catalogue | Accepted (2026-10-25). |
| [0004](/docs/adr/0004-fleet-observability-standard) | Adopt the fleet observability standard (logs, metrics, traces) | Accepted (2026-10-26). |
| [0005](/docs/adr/0005-a2a-inbound-adapter) | A2A inbound adapter | Accepted (2026-10-30). Follows ADR 0003 (CloudEvents on every Kafka message) and ADR 0004 (the shared telemetry contract); modelled on the read-only MCP adapter of this context. |
| [0006](/docs/adr/0006-adopt-the-fleet-rest-api-guideline) | Adopt the fleet REST API guideline | Accepted (2026-11-01). Replaces the per-route Idempotency-Key store, the 422 answer for key reuse, the `:void` route and the bare list bodies of ADR 0002's contract. |
| [0007](/docs/adr/0007-agent-authority-levels-and-complete-mcp-surface) | Agent authority levels and complete MCP surface | Accepted (2026-11-02). Every MCP tool and A2A skill declares one authority level (all `L1`: the surface is read-only); the MCP handler is stateless (2026-07-28 `server/discover` answered, legacy `initialize` unaffected); the MCP server gains one scoped resource and one operator SOP prompt. |
| [0008](/docs/adr/0008-every-problem-type-has-a-replay-class) | Every problem type has a replay class; a retryable refusal is not stored | Accepted (2026-11-19). Narrows the "a 4xx is stored" sentence of ADR 0006; the fleet decision is the owner's of 2026-11-18. |
| [0009](/docs/adr/0009-release-the-hold-when-a-package-is-lost-before-its-shipment) | Release the hold when a package is lost before its shipment news arrived | Accepted (2026-12-13). Adds the `PaymentReleased` reason `LOST` and the policy `ReleaseOnLostBeforeShipment` (phase 1: a single pending group); additive to ADR 0002 and ADR 0003. |
| [0010](/docs/adr/0010-consumer-groups-wait-for-their-topics-before-joining) | Consumer groups wait for their topics before joining: each consumer builds its kafka-go reader only after a topic metadata poll (no upper bound, clean cancel; `/readyz` unchanged) | Accepted (2026-12-14). Additive; no older ADR recorded the limit, so there is no status note on another row. |
| [0011](/docs/adr/0011-fleet-observability-standard-v2) | Fleet observability standard v2 | Accepted (2026-12-25). Extends ADR 0004. |
