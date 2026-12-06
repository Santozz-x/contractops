# ContractOps — Soroban Agent Gateway

A Go backend that lets agents and services call Soroban contracts on **Stellar testnet** safely,
without ever holding keys, and keeps working while the contract is upgraded underneath it.
Built for Caatinga Bounties 2026. Testnet only: mainnet names and the public passphrase are refused at start-up.

**What it does**

* Resolves contract IDs from `caatinga.artifacts.json` (the file the Caatinga CLI writes). When Caatinga
  deploys a new instance or upgrades one in place, the running backend picks it up, verifies the instance
  on chain, and switches atomically. No restart, no mixed state.
* Turns `POST /api/v1/operations` into a transaction the safe way: simulate, sign with a key only the worker
  holds, record the transaction hash **before** sending, send once, reconcile by hash. A timeout never
  causes a second transaction.
* Survives its own failures: retries with jitter, a circuit breaker per RPC endpoint, idempotency keys,
  crash recovery from the database, per-account serialisation of sequence numbers.

**Proof, not promises:** [evidence/02-backend-e2e-testnet.md](evidence/02-backend-e2e-testnet.md) — a real run on
testnet: V1 deployed, a deposit through the API, `ctg upgrade` to V2 with the backend running, a second
deposit pinned to V2 at the same contract id, balance `1000000 → 1500000` read back from the chain.

## Architecture in one picture

```
 agent / service ──HTTPS+bearer──▶ api  ──┐                         ┌── worker ──▶ Stellar RPC (testnet)
   (no keys, no fees,                no key │  PostgreSQL            │   holds the ONLY signing key
    no contract ids)                        ├─ operations (queue)    │   executor ×2 · reconciler · watcher
                                            ├─ registry / audit     │
 Caatinga CLI ──writes──▶ caatinga.artifacts.json ──read──▶ worker watcher ──activate──▶ registry (CAS)
                                            └─ api and worker converge on the new revision within ~1 s
```

Details: [docs/architecture.md](docs/architecture.md), [docs/deployment-lifecycle.md](docs/deployment-lifecycle.md),
[docs/security.md](docs/security.md), [docs/api.md](docs/api.md), [docs/testing.md](docs/testing.md).

## Run the tests

Needs Go 1.26 and a PostgreSQL the tests may create throwaway databases on (`CONTRACTOPS_TEST_DATABASE_URL`; tests that need it skip without it).

```bash
set -a; . ./.env.test; set +a          # your own throwaway test server URL; never committed
go vet ./... && go test ./... -race -count=1
```

The real-network test spends testnet funds and is off by default:

```bash
CONTRACTOPS_E2E_TESTNET=1 CONTRACTOPS_E2E_EVIDENCE_DIR=$PWD/evidence go test ./tests/e2e -v -timeout 20m
```

## Run the stack

See [docs/deployment.md](docs/deployment.md): `docker compose up -d --build` after creating the secret files (verified once on 2026-12-06, see [evidence/03](evidence/03-docker-stack.md)).
Environment variables are documented in [.env.example](.env.example). Binaries: `cmd/api`, `cmd/worker`,
`cmd/migrate`, `cmd/token` (creates API tokens; only their SHA-256 is stored).

## Repository map

| Path | What |
| --- | --- |
| `contracts/payment_vault` | the demo contract: V1 and V2 from one crate (`--features v2`) |
| `caatinga.config.ts`, `caatinga.artifacts.json` | Caatinga project and its deployment record |
| `internal/contracts/{artifacts,registry,versions,watcher}` | artifact parsing, atomic registry, version history, validation pipeline |
| `internal/execution/*` | state machine, builder, simulator, signer, submitter, reconciler, executor, intake, recovery |
| `internal/resilience/*` | retry, circuit breaker, idempotency, RPC guard |
| `internal/api`, `cmd/*` | REST API, binaries |
| `internal/storage/postgres`, `migrations` | persistence; SQL triggers back the Go state machine |
| `tests/{integration,e2e,fixtures}` | process-level tests with fake RPC; the testnet run; real Caatinga captures |
| `docs`, `evidence` | design, ADRs, risks, friction log, run evidence |

## Honest limits

* **Testnet only.** The signer key used for the demo is a testnet identity that also lives in the Stellar CLI keystore
  (see the key-separation note in [docs/security.md](docs/security.md)); do not reuse that arrangement for real funds.
* **Writes only.** `POST /operations` invokes state-changing methods. Read-only calls are not exposed through the
  API in v1 (the API process deliberately has no simulator); balances in the evidence were read with the Caatinga CLI.
* **Redis is not used.** Rate limits are per process and in memory; correctness never depended on Redis (ADR 0005).
* **No agent tool layer yet.** `internal/agents` is an empty placeholder: an agent today is any HTTP client of the REST API.
* **Single signing key per worker, file-based.** KMS/HSM is a documented later adapter (ADR 0004).
* Real-network failure injection was not performed; failure behaviour is tested against a fake RPC that can hang,
  drop, reset and answer `TRY_AGAIN_LATER` ([docs/testing.md](docs/testing.md)).
