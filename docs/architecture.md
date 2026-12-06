# ContractOps Architecture

> **As built (2026-12-06).** This document is the design. Differences in the delivered code: the agent tool layer
> (`internal/agents`) was not built, the REST API is the agent-facing surface; Redis is not used (rate limits are per
> process, in memory); the registry writer is the worker's watcher and both processes follow it by polling the revision.
> See `interfaces.md` section 9A and `README.md` "Honest limits".


Status: DRAFT v1, 2026-12-06. Companion to `docs/interfaces.md` (contracts), `docs/adr/` (decisions),
`docs/phase0-feasibility.md` (verified facts) and `docs/risks.md` (register).

## 1. Shape

Modular monolith, **one Go module, two executables built from the same packages**:

```
cmd/api      HTTP API + agent-facing tools. Stateless. Reads registry View, writes RECEIVED operations.
cmd/worker   Executes operations, runs the reconciler, runs the artifact watcher. Only process with signing keys.
cmd/migrate  Applies migrations. Run to completion before api/worker start.
```

```
            caatinga.artifacts.json                    Stellar RPC (testnet)
                    |                                        ^   |
                    v                                        |   |
  +---------------- worker --------------------+             |   |
  | watcher -> validate -> registry.Activator   |-- getLedgerEntries --+
  | executor: validate>build>simulate>sign>send |-- simulate/send ------+
  | reconciler (getTransaction by hash)         |-- getTransaction -----+
  | signer (keys)                               |
  +---------------------+-----------------------+
                        | reads/writes
                        v
                  PostgreSQL  <---- reads/writes ----  api (agents, clients)
                (source of truth)                         |
                        ^                                 v
                        .......... Redis (optional hints only) ..........
```

Why this and not microservices: the deadline is 2026-12-10 (risk R-11), one team, one deployable
language, and the only hard isolation we need (keys) is achievable with a process boundary plus a package
boundary. The modules keep microservice-shaped seams (interfaces in `interfaces.md`) so a package can be
moved out later without redesign.

### Package map (existing skeleton)

| Package | Responsibility | Imports allowed |
| --- | --- | --- |
| `internal/contracts/artifacts` | read + strictly parse artifact JSON | stdlib |
| `internal/contracts/versions` | classify in-place / new-instance / no-op | `registry` types |
| `internal/contracts/registry` | active-deployment view, activation, history | `storage` interfaces |
| `internal/contracts/watcher` | file change -> validated activation | `artifacts`, `registry`, `versions`, chain reader |
| `internal/execution/operation` (new) | state enum + transition table, pure | stdlib |
| `internal/execution/{builder,simulator,submitter,reconciler}` | pipeline steps | SDK, `resilience`, `operation` |
| `internal/execution/signer` | **only** package that touches key material | SDK `keypair`, `txnbuild`, `xdr` |
| `internal/resilience/{retry,circuitbreaker,idempotency}` | policies | stdlib (+ `storage` for idempotency) |
| `internal/storage` (+ `postgres`) | repository interfaces and PostgreSQL impl | `pgx` (to be chosen by storage agent) |
| `internal/agents/{tools,policies}` | agent-facing surface | `registry` (read), gateway interface |
| `internal/api` | HTTP handlers, authN | `agents`, `storage` interfaces |
| `internal/security` | redaction, secret loading helpers | stdlib |
| `internal/observability` | logging, metrics, tracing | stdlib / OTel |
| `internal/config` | typed config loading + validation | stdlib |

Import rules, enforced by a test that runs `go list -deps` (or `depguard`):

1. `internal/agents/...` and `internal/api/...` must **not** import `internal/execution/signer`, `.../submitter`, `.../simulator`, `.../builder`.
2. `cmd/api` must not link `internal/execution/signer` at all (so no key-loading code exists in the API binary).
3. SDK types (`xdr`, `txnbuild`, `rpcclient`) stay inside `internal/execution/*` and `internal/contracts/watcher`'s chain adapter. Everything else exchanges strings (base64 XDR, hex hashes, strkeys) and our own structs.

## 2. Data ownership

**PostgreSQL is the only source of truth.** Anything that matters after a crash is in PostgreSQL:
operations and their events, the persisted tx hash/envelope, attempts, deployments and registry
revisions, idempotency records, account leases, audit events.

**Redis is auxiliary and optional.** Allowed uses: wake-up hints (pub/sub "revision changed", "new operation"),
rate-limit counters, short-lived caches of read-only chain data. Not allowed: idempotency keys, leases, queue
contents, anything whose loss changes an outcome. Acceptance test: stop Redis -> system is slower (polling
intervals) but correct. If Redis is absent from the deployment, nothing breaks.

**Work queue** is the `operations` table itself: workers `ClaimNext` with `FOR UPDATE SKIP LOCKED` and a
lease (`leased_by`, `lease_until`); a crashed worker's lease expires and the row is reclaimed. No
separate broker.

## 3. Operation lifecycle (summary; normative table in interfaces.md section 9)

```
API/agent -> RECEIVED
worker    -> VALIDATING -> SIMULATING -> SIGNING -> SUBMITTED -> CONFIRMED | FAILED
                                                       |  \-> EXPIRED
                                                       v
                                            PENDING_RECONCILIATION -> CONFIRMED | FAILED | EXPIRED
```

Two properties carry the whole design:

1. `SUBMITTED` is committed together with `tx_hash`, the signed envelope, sequence and expiry bounds
   **before** the RPC call. The hash is a pure function of the unsigned content, so it exists and is
   knowable before sending.
2. Any outcome we cannot interpret (timeout, connection reset, 5xx, process crash after commit) means
   "unknown", and unknown is resolved by **asking the chain about that hash**, never by building another
   transaction. Every transaction carries finite time bounds (and, where useful, ledger bounds), so
   "unknown" always ends: either the hash appears (`CONFIRMED`/`FAILED`) or the bounds pass
   (`EXPIRED`).

Per source account only one transaction is in flight (`account_leases`), so sequence numbers are
never raced and an unresolved transaction blocks only its own account, not the system.

## 4. Registry and atomic hot-swap

Goal: when `caatinga.artifacts.json` changes, execution switches to the new contract version
atomically, with no request ever seeing a half-applied change, and a bad file never takes effect.

**Three layers, one writer**

1. *Persistent truth*: PostgreSQL tables `deployments` (immutable facts, one `ACTIVE` per `(network,name)`
   enforced by a partial unique index) and `registry_revisions` (single monotonic counter).
2. *Per-process view*: `registry.View`, an immutable struct held in an `atomic.Pointer[View]`.
   `Resolve` loads the pointer; no locks, no I/O. A request that needs a consistent multi-contract
   picture calls `Current()` once and uses that `*View`.
3. *Writer*: only the watcher (inside the worker) calls `Activator.Activate`. A PostgreSQL advisory
   lock makes it a cluster-wide singleton.

**Activation sequence** (inside `Activate`, one PostgreSQL transaction):

```
BEGIN
  SELECT revision FROM registry_revisions FOR UPDATE            -- serialises writers
  IF revision != candidate.BaseRevision THEN ROLLBACK (ErrStaleCandidate)
  UPDATE deployments SET status='SUPERSEDED', superseded_at=now WHERE network,name AND status='ACTIVE'
  INSERT deployments (... generation = prev+1, status='ACTIVE')
  UPDATE registry_revisions SET revision = revision+1
  INSERT audit_events (registry.activate ...)
COMMIT
-- only after COMMIT succeeded:
build new View(revision+1) from DB (or from old View + this row); atomic.Pointer.Store(newView)
```

If the process dies between COMMIT and pointer swap, nothing is lost: on restart the `Syncer` loads the
active set from PostgreSQL. The in-memory pointer is a cache of PostgreSQL, never the other way round.

**Propagation to other processes**: the `Syncer` in every process (api and worker) polls
`SELECT revision FROM registry_revisions` every ~1 s (cheap) and, if it changed, loads active rows and
swaps its own pointer. Redis pub/sub may trigger an immediate poll but is never required. Consequence: a
bounded staleness window (~1 s + load time) in the API process; execution re-checks the pinned deployment
against the **worker's** current View at SIGNING, so a stale API view can at worst create an operation
that is then failed with `REGISTRY_CHANGED` before anything is signed.

**In-flight operations**: pinned to a `deployment_id` at VALIDATING (contract id + wasm hash recorded).
They are not rewritten when the registry changes. Before SIGNING they are re-checked; after SUBMITTED the
registry is irrelevant (the tx is already fixed).

## 5. Watcher validation pipeline

The watcher never trusts the file alone (phase0 finding 4). For each detected change, per
`(network, contract)` of the configured network:

```
detect (fsnotify + periodic poll) -> debounce (default 500 ms, require stable content-hash on 2 reads)
 1. READ     artifacts.Reader.Read            -> bytes, change token
 2. PARSE    artifacts.Parser.Parse           -> *artifacts.Snapshot  (JSON strictness, schema v1/v2, strkey checksum, hex hash)
                 error ErrTruncated/ErrEmptyInput -> assume half-written: retry with backoff, keep last-good
                 any other error                  -> Rejected(PARSE_ERROR), audit, keep last-good
 3. SELECT   snapshot.Contract(networkName, name)  (wrong-network / missing contract -> Rejected)
 4. CLASSIFY versions.Classify(active, contractId, wasmHash) -> NoChange | Initial | InPlace | NewInstance
                 NoChange -> stop (and update change token)
 5. ON-CHAIN ChainReader.ExecutableWasmHash(contractId)
                 not found                         -> Deferred (maybe archived/not yet visible), bounded retry then Rejected(INSTANCE_NOT_FOUND)
                 executable is not Wasm            -> Rejected(NOT_WASM)
                 on-chain hash != artifact wasmHash -> Deferred (race with upgrade tx) then Rejected(ONCHAIN_HASH_MISMATCH)
 6. CROSS-CHECK history[] against classification (advisory, never decisive):
                 InPlace but history says 'new-contract' (or vice versa) -> Rejected(HISTORY_CONTRADICTS_CHAIN), alert
 7. ACTIVATE registry.Activator.Activate(candidate{BaseRevision})  (section 4)
```

Rules:

- **Fail closed, keep last-good.** Any rejection leaves the registry untouched, writes an audit event
  (`registry.reject`, code, artifact content hash) and increments a metric. The system keeps serving the
  previous version.
- **Deferred is bounded.** A mismatch between artifact and chain right around an upgrade is expected
  (the artifact is written by Caatinga after the on-chain tx, or the RPC lags). The watcher retries with
  backoff for a configured window (default 2 min), then rejects. It never activates on a mismatch.
- **Network check.** At startup the chain adapter compares `getNetwork().Passphrase` with the configured
  network; a mismatch is fatal, because a wrong passphrase makes every signature invalid and every
  hash wrong.
- **One bad contract does not block others.** Pipeline results are per contract in `watcher.Report`; a
  rejected contract keeps its last-good deployment while another contract in the same file activates.
  (This means the active set can be a mix of artifact versions; each `Deployment.ArtifactHash` records
  its source. Flagged as an open question in section 9.)
- **Retention of evidence.** The audit event stores the content hash and the parsed contract record,
  not the file path, so rejections are explainable after the file changes again.

### In-place upgrade vs new-instance

Facts (phase0): `ctg upgrade` keeps `contractId`, changes `wasmHash`, appends old hash to `history`
(`upgradeType: "in-place"`). `ctg deploy --force|--upgrade` creates a new instance (new `contractId`, empty
state), old goes to `history` (`upgradeType: "new-contract"`).

| | In-place | New instance |
| --- | --- | --- |
| Detected by | same `contractId`, different `wasmHash` vs active deployment | different `contractId` |
| Registry effect | new `Deployment` (generation+1), `Change=IN_PLACE`, `StateContinuity=true`; old row SUPERSEDED | new `Deployment`, `Change=NEW_INSTANCE`, `StateContinuity=false`; old row SUPERSEDED (old instance still exists on-chain) |
| Key check | on-chain hash == new `wasmHash` | on-chain hash of the **new** contractId == `wasmHash` |
| Operations in flight | pinned to old row; those not yet SUBMITTED fail with `REGISTRY_CHANGED` and must be re-issued; SUBMITTED ones are unaffected | same |
| Operator signal | audit `registry.activate` with `change=IN_PLACE` | audit with `change=NEW_INSTANCE`, **warning: state does not carry over**; surfaced to agents via `get_contract_history` |
| Risk | V2 may not read V1 storage (R-05): `StateContinuity=true` claims only "same instance", not "state compatible"; compatibility is proven by contract tests, not by the registry | balances/state on the new instance are empty: agents must not assume continuity |

The registry never merges the two ideas: continuity of state is a per-deployment boolean that is
`true` only for IN_PLACE. The decisive evidence is on-chain (contract id + executable hash); the artifact
`history[]` and `upgradeStrategy` are cross-checks only.

One window cannot be closed by the watcher: between the on-chain upgrade tx landing and the registry
activation, operations may be validated against the old pinned hash while the chain already runs the new
code. That is safe because simulation always runs against live chain state and an ABI break shows up as a
simulation failure (FAILED before signing), but it means the registry's wasm hash is "what we
verified", not "what is guaranteed at execution time".

## 6. Signer isolation (agents never see keys)

Layers, from outside in:

1. **No key in the request path.** `OperationRequest` has no key, account, fee, or contract-id fields.
   The agent names a *logical* contract and method. The signing identity (`KeyRef`) is chosen by
   `policies.Policy` from the authenticated principal.
2. **Agents and API cannot reach the signer in code.** Import rule 1-2 above, checked by a test.
   `cmd/api` does not link `internal/execution/signer`, so the API binary contains no code that reads a
   secret key.
3. **Keys exist only in the worker process**, loaded at start from a file path / env var named in config
   (`secrets/` and `*.key` are git-ignored; config stores the *path*, never the value), held in memory inside the
   `FileSigner`, never logged (redaction in `internal/security`), never persisted to PostgreSQL,
   never in the audit log.
4. **The signer re-validates, it does not blindly sign.** `Signer.Sign` receives the unsigned envelope
   and expected hash and checks, from the XDR itself: network passphrase matches config; recomputed hash == expected;
   exactly one operation, type `InvokeHostFunction`, `HostFunctionTypeHostFunctionTypeInvokeContract`
   (so no payment, no `UploadContractWasm`, no `CreateContract`, no `SetOptions`/signer changes);
   the invoked contract id and function name are on the signing allowlist derived from the registry
   View and policy; tx source account == the key's own account; auth credentials are
   source-account only; fee <= configured ceiling; time bounds within `now + max_tx_ttl`. Anything else
   -> `ErrPolicyRefused`.
5. **Audit**: every sign request (operation id, key ref, hash, decision) is an `audit_events` row; refusals
   alarm.
6. **Upgrade path.** The `Signer` interface takes data and returns a signature; swapping `FileSigner`
   for a KMS/HSM/remote-signer adapter changes no caller. The remote form puts the signer in its own
   process, which is the real isolation boundary. Not built in v1 (ADR-0004).

Residual risk, stated plainly: in v1 the worker holds the key in the same address space as the
executor, so a worker compromise is a key compromise. The mitigations are limited blast radius (testnet
keys, ceiling on fee, allowlist) and the narrow worker attack surface (no inbound agent traffic).

## 7. Resilience summary

| Concern | Mechanism |
| --- | --- |
| RPC timeouts | explicit `http.Client{Timeout}` (the SDK default client has none) + per-step context deadlines |
| Transient read failures | `retry.Do` with exponential backoff + full jitter, `Retryable` class only |
| Submit timeout | class `Ambiguous`: no retry, `PENDING_RECONCILIATION`, resolve by hash |
| Dead RPC | circuit breaker per endpoint; open breaker delays pre-submit work, pauses reconciler, never fails SUBMITTED operations |
| Duplicate requests | `(principal, idempotency_key)` unique + request fingerprint |
| Duplicate on-chain txs | persisted hash before send, per-account lease, no new tx without proof the old one is dead |
| Worker crash | operation lease expiry; stale SUBMITTED -> PENDING_RECONCILIATION |
| Bad artifact | fail-closed watcher, last-good kept |

## 8. Observability hooks (minimal, because OTel depth is cut-able per R-11)

Structured logs with `operation_id`, `tx_hash`, `state`; one metric per transition
(`operation_transitions_total{from,to}`), watcher outcomes, breaker state, reconciler backlog age.
Secrets and keys are redacted at the logger. Details belong to the observability agent.

## 9. Open questions (also in the final report)

1. Is the "mixed artifact versions across contracts" outcome of per-contract activation acceptable, or
   must a file activate all-or-nothing? Per-contract is implemented here; all-or-nothing is a stricter variant.
2. Source of the contract ABI for pre-simulation validation (interfaces.md X-09).
3. Whether to add an explicit `ABOUT_TO_SUBMIT` state (interfaces.md X-01) and whether re-sending the
   identical envelope after `TRY_AGAIN_LATER` is acceptable (X-02).
4. Restore-footprint handling (X-06): fail in v1, or add a maintenance operation type.
5. Who creates `internal/execution/operation`, and whether `cmd/api` can be genuinely free of the signer
   package given the import graph (to be proven by the first `go list -deps ./cmd/api` check).
