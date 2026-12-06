# Risk Register

Probability / Impact: L = low, M = medium, H = high. State: OPEN, MITIGATING, CLOSED.

| ID | Risk | Prob | Impact | Mitigation | Owner | State |
| --- | --- | --- | --- | --- | --- | --- |
| R-01 | Caatinga (Node/TS CLI) vs Go backend: no shared library, only the JSON artifact | L | M | Parse the documented schema v1/v2 ourselves; reject unknown versions; fixtures generated from real Caatinga output | Backend | CLOSED |
| R-02 | Stellar CLI 30.x newer than Caatinga's last-tested 28.0.0; output parsing may break | M | H | Try 30.x first; fall back to pinning 28.x; record any breakage in `caatinga-friction.md`. Verified 2026-12-06: build, deploy, upgrade, invoke and read all work on 30.0.1 (warnings only) | Contract | MITIGATING |
| R-03 | Artifact structure changes between Caatinga versions | L | H | Pin `@caatinga/cli` exact version; strict parser with version gate; fixture tests | Backend | CLOSED |
| R-04 | In-place upgrade needs an `upgrade()` entrypoint absent from the original V1 spec | H | H | V1 ships admin-gated `upgrade(new_wasm_hash)`; covered by contract tests | Contract | CLOSED |
| R-05 | V2 storage layout incompatible with V1 state after upgrade | M | H | Keep identical storage keys; test state survives upgrade on testnet, not only in unit tests | Contract | CLOSED |
| R-06 | Stellar RPC failures / timeouts / rate limits | M | M | Timeouts, retry with exponential backoff + jitter, circuit breaker; failure tests with a controllable fake RPC plus real-testnet runs | Resilience | MITIGATED |
| R-07 | Duplicate on-chain transactions after timeout post-submit | M | H | Persist tx hash before submit; reconcile by hash via `getTransaction`; never resubmit a possibly-sent tx; DB unique idempotency key | Resilience | MITIGATED |
| R-08 | Signing errors (sequence numbers, auth entries, fee bumps) | M | M | Simulate, assemble with `minResourceFee`, per-account sequence serialization, bounded retry on `tx_bad_seq` | Backend | MITIGATED |
| R-09 | Registry swapped to a bad/partial artifact mid-update | M | H | Validate JSON + schema + on-chain WASM hash before atomic swap; keep last-good; audit log of rejections | Backend | MITIGATED |
| R-10 | Half-written artifact file read by the watcher | M | M | Debounce, parse-validate, retry on invalid; behaviour of Caatinga's writer to be measured | Backend | MITIGATED |
| R-11 | Deadline: 2026-12-10 20:00 (edital; reconfirm on the platform) | H | H | Phase gates, cut optional work (x402/MPP, OTel depth) before required items | Lead | OPEN |
| R-12 | Local RAM is tight (~3.6 GiB free) for Rust + Docker + Go together | M | M | `-j 4`, run Postgres/Redis only when needed, no parallel cargo builds | Lead | OPEN |
| R-13 | Testnet resets or Friendbot unavailable | L | H | Keep deploy + upgrade scripted and repeatable; capture evidence as soon as obtained | Lead | OPEN |
| R-14 | Secret leakage (keys in logs, git, API) | L | H | Keys only via secret files/env at runtime; redaction in logger; `.gitignore`; leak scan test | Security | MITIGATED |
| R-15 | Stale SDK path (`stellar/go`) used by mistake | L | M | Use `github.com/stellar/go-stellar-sdk` v0.9.0 only; documented in feasibility report | Lead | CLOSED |
| R-16 | Caatinga CLI 3.14.1 pulls a vulnerable `tar` (npm audit: 2 high) | M | L | Dev-time tool only, never in the backend image; pinned project-local; recorded in `caatinga-friction.md` | Lead | OPEN |
| R-17 | Backend signer key is the same testnet identity as a Stellar CLI identity (ADR 0004 says keep them apart) | H | L (testnet) | Documented in `security.md`; separate keys before any real use | Security | ACCEPTED (testnet) |
| R-18 | `ctg deploy` publishes the WASM on disk, not the configured version (friction F-09) | M | M | `ctg build` first and assert the WASM hash; the e2e test does both | Lead | CLOSED (in tests) |
| R-19 | Docker images never built in this environment | M | M | Built and run on 2026-12-06: migrate applied, api healthy, worker started, one real operation confirmed (`evidence/03-docker-stack.md`) | Lead | CLOSED |
| R-20 | Failure injection never run against the real testnet | M | L | Fake RPC covers hang/drop/process-then-drop/500/TRY_AGAIN_LATER; real network is exercised only on the happy path | Resilience | ACCEPTED |

Status key: MITIGATED = control built and tested; residual risk remains (see `security.md` and `testing.md`). Updated 2026-12-06 after T-005.
