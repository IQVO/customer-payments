---
id: 0011-fleet-observability-standard-v2
title: "ADR 0011: Fleet observability standard v2"
---

# ADR 0011: Fleet observability standard v2

## Status

Accepted (2026-12-25). Extends ADR 0004; where the two differ, this one wins.

## Context

ADR 0004 gave the three binaries telemetry setup, correlated logs, server spans, consumer spans,
`traceparent` through the outbox and one business counter. An audit against the fleet's standard v2
found gaps: Postgres queries, payment-provider calls, published messages and MCP tool calls had no
spans; `/readyz` was traced and measured; some log lines lost their trace id; a client-chosen A2A
skill id reached the span name; the A2A deployment rendered an empty `ENVIRONMENT`; and a rejected
provider request copied the answer body into an error that is logged.

## Decision

- **HTTP servers.** One chain, `requestlog.Use`: RequestID, `otelchi`, request duration and active
  requests, request log, Recoverer. `/healthz` and `/readyz` are excluded from all of it.
- **Payment provider.** The client's transport is `otelhttp`. The hold id is replaced by `{id}` in
  span names and URLs, and is stripped from transport errors. The provider's answer body is never
  part of an error.
- **Postgres.** Every pool has the `otelpgx` tracer (statement text, never argument values) and
  reports pool statistics. `otelpgx` only adds child spans.
- **Kafka.** Every message written (outbox relay, dead letters, unbound-fact escalations) gets a
  `<topic> publish` producer span, whose context replaces `traceparent` on that message. Failed
  consumer attempts log, and dead-letter, inside the attempt's trace.
- **Agent surfaces.** One span per MCP tool call (`mcp.tool <name>`), resource read
  (`mcp.resource order_payment_status`) and A2A skill (`a2a.skill <id>`, `unknown` for any id that
  is not advertised). Errors mark the span.
- **Never in logs or spans:** payment method tokens, card data, provider hold ids, request or
  response bodies.
- **Fitness.** `TestLoggersCarryTraceContextAndPoolsAreTraced` fails the build on an unwrapped JSON
  log handler or an untraced pool.

The business counter stays `payments.authorizations.decided` (ADR 0004): renaming it would break
dashboards.

## Consequences

- The relay no longer publishes the stored `traceparent` byte for byte: a consumer's parent is the
  publish span, itself a child of the span that enqueued the event.
- Policy passes and the relay have no parent span, so their queries are not traced; their provider
  calls and publishes start their own traces.
- A provider rejection is diagnosed from its status code and the provider's own logs.
