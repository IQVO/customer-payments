---
id: 0010-consumer-groups-wait-for-their-topics-before-joining
title: 0010. Consumer groups wait for their topics before joining
sidebar_label: 0010. Consumers wait for their topics
sidebar_position: 10
description: "ADR 0010: the checkout, order-sourcing and shipping-and-tracking consumers wait for their topic to exist before the kafka-go reader is built, because kafka-go joins the group at construction and never rebalances when a missing topic appears."
---

# ADR 0010: Consumer groups wait for their topics before joining

## Status

Accepted (2026-12-14). Additive: no contract, schema, environment variable or readiness change. Applies the fleet fix first
made in inbound-receiving (its ADR 0028) to the three group consumers of this repository. It leaves
[ADR 0003](./0003-cloudevents-envelope-and-type-catalogue.md) (the consumed contracts and the dispatch) as it is; only
WHEN the kafka-go reader is built changes.

## Context

`cmd/api` runs three consumers (`checkout`, `order-sourcing`, `shipping-and-tracking`), all built by `newConsumer` in
`internal/adapters/inbound/kafka/consumer.go`, over topics that sibling contexts create with their first write
(`retailnetwork.checkout.events`, `retailnetwork.order-sourcing.events`, `retailnetwork.shipping-and-tracking.events`; the
broker auto-creates on write and this service never creates a topic). On a fresh cluster any of them can be missing when the
pod boots. On kafka-go v0.4.51 that is unrecoverable without a restart:

- `kafkago.NewReader` starts the consumer-group join at **construction**, not at the first fetch.
- kafka-go's group leader tolerates a missing topic and returns a generation with **empty assignments**.
- `WatchPartitionChanges` is off (the default, and this repository's reader), so nothing triggers the rebalance when the
  topic later appears: the heartbeat keeps the empty generation alive and the reader stays silent.

The consumer stays silent until a restart (the old comment on `readerConfig` and the integration page said a topic whose
producer has not published yet "is simply silent", and the troubleshooting table blamed the producer). No ADR recorded the
limit.

Red-first evidence: `TestEveryConsumerPicksUpItsTopicCreatedAfterStart`
(`internal/adapters/inbound/kafka/topic_wait_integration_test.go`) starts the three real consumers against a dedicated
testcontainers Kafka (`confluentinc/confluent-local:7.6.1`, `auto.create.topics.enable=false`; the shared `kafkatest`
broker auto-creates topics and would mask the defect) before any of their topics exist, creates the topics 3 s later and
publishes one valid event each. On unmodified `develop` it fails: `timed out waiting for the consumers to pick their topics
up after they appeared: inbox = 0, want 3` (after the 90 s deadline); with the wait it passes.

Two near-misses hide the defect on other setups, and the test is built around them:

- On a broker with `auto.create.topics.enable=true` the consumer's own metadata round trips create the topic, so the
  missing-topic window never exists.
- On a fresh cluster the FIRST group join fails for several seconds with `[15] Group Coordinator Not Available` while the
  internal offsets topic bootstraps; a topic appearing inside that window beats the first successful join and masks the
  defect. The test bootstraps the coordinator with a throwaway group first.

## Decision

1. `Consumer.Run` waits (`topicWait`) until the consumed topic exists with a leader, polling the broker metadata, and only
   then builds its reader (`lazyReader`): the join starts inside `kafkago.NewReader`, so the reader must not exist before
   the wait ends. `newConsumer` no longer builds the reader; `Run` does, exactly once. A `Reader` injected on the struct
   (unit-test fakes) is used as-is, so the existing unit tests are unchanged. Each consumer waits for ITS topic only, in its
   own goroutine.
2. Wait semantics: capped exponential backoff (250 ms doubling to 5 s), **no upper bound**, one INFO log per ~10 s naming
   the missing topics (`consumed topics do not exist yet; the consumer group has not joined`), and a cancelled context
   returns the context error (a clean stop). A probe error (broker down at boot) is retried exactly like a missing topic.
3. The probe never creates a topic. Each poll uses a FRESH `kafkago.Transport` (a shared transport serves metadata from its
   cached layout and keeps answering "does not exist" after the topic appeared); the transport's own discovery request asks
   for all topics and never names, or auto-creates, a missing one.
4. Topics stay OUT of `/readyz`: readiness keeps checking the broker with a topic-less metadata request. The wait sits in the
   consumer start path only.

## Sites

One production `kafkago.NewReader` site (`newConsumer`), feeding the three consumers. Not sites: the group-less partition
readers of `kafkatest.ReadN` and `kafkatest.ReadKeyed` (test helpers) and the architecture fitness fixtures that only name
`ReaderConfig` in their text.

## Consequences

- A fresh cluster converges without a pod restart: the sibling's first event creates the topic, the wait ends, the group
  joins, the consumer starts applying facts.
- A Kafka outage at boot no longer produces reader dial errors: the wait retries (logging at most every ~10 s). A broker going
  away AFTER a successful join is unchanged: the fetch error handling of the run loop (ten transient retries, then the worker
  exits and the process with it) stays as it was.
- `Close()` before `Run`, or during the wait, releases only the dead-letter writer.
- The dead-letter writer is untouched and keeps `AllowAutoTopicCreation`.
- The wait is a local copy (no shared module across repositories), as in the other fleet repositories that adopt it.

## Out of scope

- A `/readyz` change (readiness checks the broker, not the topics).
- kafka-go's `WatchPartitionChanges` as the alternative: a broader behavioural change than waiting once at startup, not
  verified against this defect.
- Topic creation by the service.
