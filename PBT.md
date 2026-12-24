# Property-based and fuzz tests

> Fleet rule: `.claude/rules/fleet/property-and-fuzz-testing.md`. Run: `make prop` (rapid, 1000 checks), `make fuzz-smoke` (every `Fuzz*`, 10s each).

## Fuzz targets (Go native fuzzing)

| Target | Package | Contract |
|---|---|---|
| `FuzzDecodeStrictAcceptsOnlyOneJSONValue` | `internal/adapters/inbound/a2a` | FuzzDecodeStrictAcceptsOnlyOneJSONValue: any bytes either decode or are rejected; an accepted document is one JSON value (trailing data, including a stray closing bracket, is never accepted), or empty (documented: an absent docume |
| `FuzzDecodeJSONAcceptsOnlyOneJSONValue` | `internal/adapters/inbound/http` | FuzzDecodeJSONAcceptsOnlyOneJSONValue: any request body either decodes or is rejected; an accepted body is exactly one JSON value (trailing data, including a stray closing bracket, is never accepted). |
| `FuzzContainsNULAgreesWithJSONStrings` | `internal/adapters/inbound/http` | FuzzContainsNULAgreesWithJSONStrings: containsNUL never panics on any bytes, and for a JSON string it agrees with the string itself (raw NUL byte or the \u0000 escape found; an escaped backslash followed by "u0000" is not a NUL). |
| `FuzzDecodeCursor` | `internal/adapters/inbound/http/page` | FuzzDecodeCursor: any string is either rejected with ErrInvalidCursor or decodes to a position with a non-empty id that re-encodes to a cursor decoding to the same position. |
| `FuzzLimitAndCursorQuery` | `internal/adapters/inbound/http/page` | FuzzLimitAndCursorQuery: any raw query string never panics the query readers, and Limit only ever returns a value inside 1..MaxLimit. |
| `FuzzConsumersEventData` | `internal/adapters/inbound/kafka` | FuzzConsumersEventData drives the real use cases (in-memory store, one live authorization) with a well-formed CloudEvent around ANY data payload: it never panics, and the outcome is either handled (nil) or classified as poison (de |
| `FuzzConsumersRawMessage` | `internal/adapters/inbound/kafka` | FuzzConsumersRawMessage: any bytes on the topic never panic a consumer and are skipped (nil). |

## Properties (pgregory.net/rapid)

| Test | Package | Property |
|---|---|---|
| `TestCursorRoundTripProp` | `internal/adapters/inbound/http/page` | TestCursorRoundTripProp: Decode(Encode(p)) == p for every position with a non-empty id. |
| `TestPagesConcatenateToTheFullListProp` | `internal/adapters/inbound/http/page` | TestPagesConcatenateToTheFullListProp: walking a keyset-ordered collection page by page returns every row once, in order, never more than `limit` per page, and ends on a page without a cursor. |
| `TestLimitProp` | `internal/adapters/inbound/http/page` | TestLimitProp: Limit accepts exactly the integers 1..MaxLimit and rejects everything else. |
| `TestPaymentAuthorizationModelProp` (+ `...PropCoverage`) | `internal/domain/paymentauthorization` | Model-based: every command, legal or not, against an independent model (replaces wave 1's `TestAuthorizationMoneyInvariantsProp`; see "Model-based coverage"). |
| `TestNewAndCheckPropRefuseExactlyTheBrokenRule` | `internal/domain/paymentauthorization` | A draft with one broken rule is refused by Check and New with that rule's error; the boundary next to each rule is accepted; an accepted draft becomes a sorted, all-PENDING authorization with the one event of its outcome. |
| `TestRefundModelProp` (+ `...PropCoverage`) | `internal/domain/refund` | Model-based: RecordSuccess / RecordFailure / Retry / MarkPersisted / Snapshot-Restore against an independent model. |
| `TestRefundNewProp` | `internal/domain/refund` | One broken request rule = ErrValidation; scope or order past its captured total = ErrOverRefund (exactly at the total is allowed); else a REQUESTED refund with the request's fields. |
| `TestRefundRestorePropRefusesCorruptSnapshots` | `internal/domain/refund` | One broken snapshot invariant = ErrInvalidSnapshot; attempts 0 and MaxAttempts restore. |
| `TestValidIDPropAgreesWithTheOracle`, `TestValidCurrencyPropAgreesWithTheOracle` | `internal/domain/shared` | Reference oracles (regular expressions written from the doc comments) agree with ValidID (incl. the 64/65 boundary) and ValidCurrency. |
| `TestCheckAmountProp`, `TestUTCProp` | `internal/domain/shared` | CheckAmount classifies negative / above MaxMinor / valid; UTC is idempotent, lands in UTC on a whole microsecond, moves the instant by less than 1 us and never forward, keeps zero zero. |
| `TestPaymentServiceModelProp` (+ `...PropCoverage`) | `internal/application/usecases` | Model-based test of the use-case service over the in-memory adapters (see "Model-based coverage"). |

## Not covered, and why

- The policies (ReauthorizeExpiring, VoidUnboundAuthorizations, ReleaseOnLostBeforeShipment, parked-fact maintenance, ProcessRequestedRefunds) are not in the service model; they keep their example tests. The aggregate commands they call (Reauthorize, Expire, Void, Release LOST) are in the domain model.
- Projector replay and database-backed behaviour: integration tests (testcontainers) cover them.

## Findings

- decodeJSON and the A2A decodeStrict accepted a body with a stray closing bracket (`{}}`); fixed, seeds in the fuzz targets.

## Observations (behaviour kept; not changed by this PR)

- `CheckoutCompleted` naming an authorization this service does not hold returns `ports.ErrNotFound`, which the consumer treats as transient: capped-backoff retries up to `domainMaxHandlerAttempts`, then dead-letter. Facts for an unbound order are parked instead (S4), so only this event type can occupy the partition for the retry window with an id that will never resolve. Found by `FuzzConsumersEventData` (seed `5aaf728d7ec1a72e`); the fuzz oracle allows exactly this one retryable error. Classifying it as poison is a behaviour decision for the owner.

- cloudevents.Decode tolerates member order and numbers beyond float64 inside `data` (harness-template decision 0003): the SDK failed the envelope, dropped the members after `data` or cut `data` short, so a valid event was rejected as not-a-CloudEvent. `cloudevents_order_test.go` pins it.

- A 0-minor allocation (Check accepts `AmountMinor` 0; only the total and the sum are checked) can never be captured: `Capture` needs 1..allocation, so its `FulfillmentShipped` fails with `ErrOverCapture`, which `classify` does not list as poison: the consumer retries it with backoff, then dead-letters it, and the authorization stays PARTIALLY_CAPTURED until the group is released. Found while writing the domain model (amounts drawn from 0); reproduced through `Consumer.ApplyFact`. Refusing zero allocations, capturing them as a no-op, or classifying ErrOverCapture as poison is a contract decision for the owner (OPEN DECISION).

- A parked fact that contradicts another parked fact of the same order makes the bind fail: `replayParked` returns the first refusal (a FulfillmentCancelled parked after a FulfillmentShipped of the same group: `ErrIllegalTransition`; a shipment for a group the authorization does not have: `ErrUnknownGroup`), so the whole CheckoutCompleted unit rolls back, the order stays unbound, the facts stay parked, and `classify` dead-letters the CheckoutCompleted as poison; VoidUnboundAuthorizations can then void the hold after 24 h although a shipment arrived. Applied directly (order already bound), the same contradictory fact only fails itself. `TestPaymentServiceModelProp` pins the current behaviour (outcome `err:complete:replay`). Skipping (logging) a refused parked fact during replay is a behaviour decision for the owner (OPEN DECISION).

- AuthorizePayment answers any request for a session that already holds a non-DECLINED authorization (VOIDED and EXPIRED included) with that authorization (`Created` false, no provider call, no event) before it validates the body, so an invalid body for such a session is not a 422. This is the documented "one authorization per checkout session" replay; the service model pins it.

- `New` compares the provider's expiry with `now` truncated to the microsecond and stores the expiry truncated too, so an expiry less than 1 us after `now` is accepted and stored equal to `createdAt` (a hold that has already lapsed). Not reachable with a real provider; noted only.

## Model-based coverage

Wave 2 (fleet standard sections 1-2). Every package under `internal/domain/*` and the main use-case service, by class:

| Package | Class | What it holds | Tests |
|---|---|---|---|
| `internal/domain/paymentauthorization` | **A** | `PaymentAuthorization`: New (+ Check), Capture, Release, Void, Expire, Reauthorize, BindOrder, MarkPersisted, Snapshot/Restore, the derived state (H3), Allocation / GroupOfTracking | new: `TestPaymentAuthorizationModelProp` + `...PropCoverage` (upgrade of wave 1's `TestAuthorizationMoneyInvariantsProp`, removed), `TestNewAndCheckPropRefuseExactlyTheBrokenRule` |
| `internal/domain/refund` | **A** | `Refund`: New (limits), RecordSuccess, RecordFailure, Retry, MarkPersisted, Snapshot/Restore | new: `TestRefundModelProp` + `...PropCoverage`, `TestRefundNewProp`, `TestRefundRestorePropRefusesCorruptSnapshots` |
| `internal/domain/shared` | B (+ E) | B: ValidID, ValidCurrency, CheckAmount, UTC. E: Event interface, Header, error sentinels, constants (pinned by `shared_test.go`) | new: `TestValidIDPropAgreesWithTheOracle`, `TestValidCurrencyPropAgreesWithTheOracle`, `TestCheckAmountProp`, `TestUTCProp` |
| `internal/application/usecases` (main service) | application model | AuthorizePayment, Consumer.CheckoutCompleted / ApplyFact (shipped, cancelled, lost), RequestRefund, RetryRefund, VoidAuthorization over the memory store, unit of work and provider double | new: `TestPaymentServiceModelProp` + `...PropCoverage` |

Class A count: 2 (`paymentauthorization`, `refund`). Both, and `shared`, are mutated on every PR by `mutation-fast` (MUTATION.md). No domain package is class C or D; the decoders live in the inbound adapters and keep their wave-1 fuzz targets.

### What the model tests check (standard section 2)

- **PaymentAuthorization** (`authorization_model_test.go` model, `authorization_model_prop_test.go` harness). Model: per-group amount, state, captured amount, tracking numbers and capture id; terminal outcome, order, provider reference, expiry, created-at, re-authorization count, version, loaded version. The state is derived from the H3 rules in the model, not read from `State()`. New builds the start state from 1-4 groups in any order (group numbers up to MaxInt32, amounts 0..MaxMinor/4), DECLINED in one run in six, and its event is checked. Commands: capture (unknown groups; amounts -1, 0, 1, allocation +-1; fresh tracking numbers the caller edits afterwards), release (every reason, also VOIDED / EXPIRED / ""), void, expire (with and without a declined re-authorization), reauthorize (empty reference; expiry -1 us, equal, +1 ns that truncates to equal, +1 us, later; zoned), bind (invalid, same, other, on DECLINED), tick (onto, just before and across the expiry instant; other zone), persist, restore. Every command runs in every state, so the illegal ones (capture after expiry, of a released group, of a VOIDED or DECLINED hold; release of a captured group or of a terminal hold; void after a capture; expire or reauthorize of a non-live hold; a second order) are checked with `errors.Is`, no event, and a full getter view equal to the unchanged model. Postconditions: the exact events (`reflect.DeepEqual` with events built from the model: version, UTC microsecond instant, ids, order, group, amounts, reasons, expiry), BindOrder's `changed`, every getter. Invariant: getters == model, Allocation / TrackingNumber / GroupOfTracking for every group and for unknown ones, money adds up, version never goes back, `Restore(Snapshot())` == model with loaded = version. The restore action re-zones the snapshot and edits its slices after the call (Restore must copy and return UTC). `advance` runs the real next capture or release of a pending group, and Void / Expire run only one draw in three while the hold is live, so deep states are reached. Coverage twin: 7 states, 28 outcomes, 3 pooled runs; 200 x `-count` without a miss.
- **Refund** (`refund_model_prop_test.go`). Model: state, attempts, failure code, provider reference, created-at, version, loaded. Commands: success (empty reference in three draws in four), failure (empty / two codes), retry, tick, persist, restore (re-zoned). Illegal: an outcome on a non-REQUESTED refund, a retry of a non-FAILED or exhausted refund, empty arguments. Postconditions: the exact RefundIssued / RefundFailed (incl. `Attempts`, and `Final` on the fifth attempt). Invariant: getters == model, attempts in 0..MaxAttempts, `Restore(Snapshot())`. Coverage: REQUESTED, SUCCEEDED, FAILED, FAILED-exhausted and 12 outcomes, 3 pooled runs; 300 x `-count` without a miss.
- **Payment service** (`internal/application/usecases/service_model_test.go` model, `service_model_prop_test.go` harness). Model: authorizations per checkout session (the non-declined one, the latest), per-group state and tracking numbers, bound orders, refunds (scope, amount, reason, state, attempts), the parking lot in parking order, claimed CloudEvents ids, published events. Each command runs against a clone of the model that replaces it only when the model predicts success, so a refused command must leave every table, the parking lot, the inbox and the outbox unchanged (the memory unit of work is atomic, like Postgres). Commands: authorize (three sessions; provider ok / declined / unavailable; invalid body), complete (CheckoutCompleted naming the live, a declined or an unknown authorization; the session's order or another one), redeliver (an already claimed CloudEvent again, same id: nothing changes, nothing published), ship / cancel / lost facts (bound orders; unbound orders are parked; unknown groups; the tracking number the next shipment carries, so the fact waits), provider (refund answers ok / declined / unavailable), refund (RequestRefund: invalid order, unbound order, amounts 0, 1, the exact remainder, remainder + 1; order level and per group), retry (unknown, not FAILED, exhausted), void, advance (next happy-path step: authorize, bind, ship, refund part of a group, lose a package, retry a failed refund up to the cap). Idempotency: the session replay returns the same authorization with `Created` false and no second event; a redelivered CloudEvents id is a no-op. The service mints refund ids, so the model opens placeholders and the harness binds them to the new rows in creation order, each asserted fresh. Postconditions after every command: table counts, every authorization (state, order, groups, tracking numbers), every refund, and every new outbox event encoded by the real `kafka.Encoder`, decoded by `cloudevents.Decode` and compared in order (specversion 1.0, `type` `com.retailnetwork.storefront.customer-payments.<entity>.<Event>`, `subject` and Kafka key = aggregate id). Coverage: 39 outcomes, 4 pooled runs; 300 x `-count` without a miss.

### Hand mutations (each property failed and shrank, then reverted)

Applied with `go test -overlay` (the worktree never changed); 24 of 24 killed.

| Mutation | Caught by |
|---|---|
| Capture of a captured group is not a no-op | `TestPaymentAuthorizationModelProp` |
| Release ignores a terminal hold | `TestPaymentAuthorizationModelProp` |
| Expire drops the REAUTH_DECLINED PaymentDeclined | `TestPaymentAuthorizationModelProp` |
| Void allowed while partially captured (`!Live()`) | `TestPaymentAuthorizationModelProp` |
| Restore drops the order id | `TestPaymentAuthorizationModelProp` (round trip) |
| PaymentCaptured without the order id | `TestPaymentAuthorizationModelProp` |
| `Allocations()` shares the tracking-number slices | `TestPaymentAuthorizationModelProp` (snapshot edited after the call) |
| Reauthorize accepts an equal expiry | `TestPaymentAuthorizationModelProp` |
| New keeps the draft's group order | `TestPaymentAuthorizationModelProp` |
| Token length check off by one | `TestNewAndCheckPropRefuseExactlyTheBrokenRule` |
| RecordSuccess keeps the old failure code | `TestRefundModelProp` |
| `Final` set one attempt late | `TestRefundModelProp` |
| Retry ignores the attempt cap | `TestRefundModelProp` |
| Restore keeps the snapshot's zone | `TestRefundModelProp` |
| Order-level over-refund ignored | `TestRefundNewProp` |
| ValidID lets an id start with a separator | `TestValidIDPropAgreesWithTheOracle` |
| ValidCurrency accepts `[`..`z` | `TestValidCurrencyPropAgreesWithTheOracle` |
| AuthorizePayment does not return the session's authorization | `TestPaymentServiceModelProp` |
| FAILED refunds count towards over-refund | `TestPaymentServiceModelProp` |
| A shipment for a released group is captured anyway | `TestPaymentServiceModelProp` |
| A shipment does not replay the facts parked for it | `TestPaymentServiceModelProp` |
| The consumer ignores an already claimed CloudEvents id | `TestPaymentServiceModelProp` (redeliver) |
| VoidAuthorization publishes nothing | `TestPaymentServiceModelProp` |
| A lost package refunds the whole capture, ignoring earlier refunds | `TestPaymentServiceModelProp` |
