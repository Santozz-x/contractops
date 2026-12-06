# Testing

233 test functions across 30 packages; the suite is run with `-race`. Statement coverage (2026-12-06):
api 88%, config 96%, artifacts 97%, versions 100%, watcher 88%, registry 73%, executor 79%, reconciler 89%,
signer 89%, submitter 93%, simulator 85%, retry/breaker/idempotency/rpcguard 93-95%, postgres storage 75%,
cmd/api 51%, cmd/worker 67%. Coverage is a by-product here, not the goal; the layers below are what matter.

```bash
set -a; . ./.env.test; set +a     # CONTRACTOPS_TEST_DATABASE_URL: a throwaway PostgreSQL; tests skip without it
go vet ./... && go test ./... -race -count=1
```

## Layers

| Layer | Where | What it proves |
| --- | --- | --- |
| Unit | most `internal/*` packages | parsing, state machine table, builder, signer policy, retry/breaker maths with a fake clock |
| Database | `internal/storage/postgres` (+ `pgtest`: a fresh migrated database per test) | CAS transitions, SQL triggers CO001-CO004, `SKIP LOCKED` claims, advisory locks, idempotency, registry CAS; the Go and SQL transition tables agree over the whole state x state matrix |
| Component | executor, reconciler, intake, api tests (real PostgreSQL, `fakerpc`) | every row of the recovery table in `interfaces.md` 5.5; auth, ownership, replay, rate limits |
| Process | `tests/integration` | the real `api` and `worker` binaries, built by the test, against PostgreSQL and `fakerpc`: create, confirm, replay, **hot swap V1 to V2 without restarting either process**, ambiguous send, RPC outage, graceful SIGTERM, no secret in logs |
| Real network | `tests/e2e` (opt-in) | deploy V1 with Caatinga, deposit through the backend, `ctg upgrade` to V2 under it, deposit again, read the chain back |
| Fixtures | `tests/fixtures/artifacts` | hand-made valid and invalid artifacts, plus **real** Caatinga captures parsed with zero unknown fields |

## Failure injection (`internal/testutil/fakerpc`)

The fake node can hang until the client times out, close the connection without answering, **process the call and then close
the connection** (the nastiest case for a sender), answer HTTP 500, and answer `TRY_AGAIN_LATER`. Faults can be queued per method.
Scenarios covered, and where:

| Scenario | Expected | Test |
| --- | --- | --- |
| Send processed, answer lost | one transaction ever; reconciler confirms by hash | `TestAmbiguousSendIsNeverResentAndTheReconcilerSettlesIt`, integration |
| Worker dies between commit and send | the stored envelope goes out once on recovery; no second transaction | `TestWorkerDyingBetweenCommitAndSendIsRecoveredWithoutASecondTransaction` |
| `TRY_AGAIN_LATER` | the same stored envelope is re-sent after a delay, within a budget | `TestTryAgainLaterResendsTheExactStoredEnvelopeAfterTheDelay` |
| `tx_bad_seq` | a new transaction with a new hash, attempt + 1, bounded | `TestBadSequence*` |
| RPC down before send | breaker opens; the operation waits, never fails because of transport | `TestOutageBeforeSendOpensTheBreakerAndNeverFailsTheOperation`, integration |
| Breaker open while a send is pending | nothing is sent or failed; resolved later | `TestOpenBreakerNeverFailsOrReSendsAPendingOperation` |
| Registry changes before signing | `REGISTRY_CHANGED`, nothing signed | `TestRegistryChangeBeforeSigningFailsWithoutSending` |
| Two workers, one operation | sent once | `TestTwoWorkersNeverSendTheSameOperationTwice` |
| Same key twice / same key, other body | replay `200` / `422` | api tests, integration |
| Bad artifact / wrong network / hash mismatch | rejected, last good kept | watcher tests |

## What is not tested

* Failure injection against the real testnet (it was only exercised against the fake node).
* Load or soak behaviour; no benchmark was run.
* Docker builds are not part of the automated suite; the stack was brought up by hand once (`evidence/03-docker-stack.md`).
* Restore-footprint (archived ledger entry) handling: such a simulation fails the operation; no maintenance operation exists (X-06).

## Bugs the tests found in our own code (kept for the record)

* The first real e2e deployed the **V2** WASM as "V1" (Caatinga's `deploy` ships the file on disk); the test now builds V1 first and asserts the hash.
* A "connection dies" test killed every advisory-lock holder on the server, not just its own database's, and broke migrations of other
  packages running in parallel; the query is now scoped to the test's database.
* Weak assertions: a `Contains("1")` on CLI output passes because of the banner's version numbers; replaced by an exact compare of the last printed value.
