# Mutation testing

gremlins v0.6.0 with `.gremlins.yaml` (1 worker, timeout coefficient 30, thresholds
efficacy 99 / mutant-coverage 99; gremlins fails when a value is `<=` its threshold).

- PRs: the `mutation-fast` CI job and `make mutation` run `gremlins unleash` once per domain
  package (`./internal/domain/*/`: paymentauthorization, refund, shared), stopping at the first
  package below a threshold. Both class-A aggregates are therefore mutated on every PR. Timeout 30
  minutes.
- Scheduled / manual: the `mutation` job and `make mutation-full`, the same packages.

## The thresholds were not gating before

Until this change both thresholds were quoted (`efficacy: "85"`). gremlins reads a quoted value as
0, so the gate passed whatever the score. They are plain numbers now, with the same values; every
package was measured first and clears both.

## Per package (local, `go clean -testcache`, private GOCACHE)

| Package | Before (develop): killed / lived / not covered, efficacy / mutator coverage | After: killed / lived / not covered, efficacy / mutator coverage |
|---|---|---|
| `internal/domain/paymentauthorization` | 71 / 7 / 11, 91.03 % / 87.64 % | 77 / 1 / 11, 98.72 % / 87.64 % |
| `internal/domain/refund` | 37 / 6 / 0, 86.05 % / 100 % | 43 / 0 / 0, 100 % / 100 % |
| `internal/domain/shared` | 36 / 0 / 0, 100 % / 100 % | 36 / 0 / 0, 100 % / 100 % |

The mutants that lived before and are killed now: the version increments of BindOrder, Release and
Reauthorize (commands.go:41, 139, 164), the token-length and group-number boundaries of Check
(create.go:29, 48), the captured-amount boundary of Restore (restore.go:108), Retry's version
increment (refund commands.go:60), the order-level over-refund boundary, the group, amount and
attempt bounds of New and Restore (refund.go:100, 111, 117; restore.go:50).

## What stays

- `paymentauthorization` restore.go:103:35 CONDITIONALS_BOUNDARY (`allocs[i-1].GroupNo >= a.GroupNo`
  to `>`): equivalent. `checkSnapshot` runs `Check` before `checkAllocStates`, and `Check` already
  refuses two allocations with the same group (ErrAllocationMismatch), so equal neighbours never
  reach this line; only the strictly-descending case does, and both operators refuse it.
- `paymentauthorization` used to report 11 NOT COVERED: the `case` expressions of the tagless
  switches in `State()` and `Release` (the coverage-profile artefact in HARNESS.md: cover does not
  instrument `case` expressions). That capped mutator coverage at 87.64 % and held the floor at 85.
  Both switches are now if-chains (create.go, commands.go), so the artefact is gone and every
  package measures 100 / 100 (2026-12-19, `make mutation-full`): the floor is 99 / 99.
  The restore.go:103:35 mutant above did not appear as LIVED in that run (0 lived); the
  equivalence argument is kept in case a gremlins upgrade reports it again.
