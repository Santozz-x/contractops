# Security

Scope: testnet only. This document says what is enforced (and by which test), and what is not.

## Assets and who can touch them

| Asset | Where it lives | Who can read it |
| --- | --- | --- |
| Signing key (seed) | a 0600 file (or a named env var) read **once** by the worker at start-up; `AddKey` wipes the secret buffer after registering it | the worker process only |
| API tokens | shown once by `cmd/token`; only SHA-256 is stored in the clients file | the client |
| Database URL, RPC URL (may carry an API key) | environment / secret file | api and worker; types print `[redacted]` |
| Operations, events, audit | PostgreSQL | api (read), worker (read/write) |

## Controls and their tests

| Control | Enforced by | Test |
| --- | --- | --- |
| The API binary contains no signing code (no signer, builder, simulator, submitter, executor, reconciler, `keypair`, `txnbuild`, RPC client) | `go list -deps` over `cmd/api` | `internal/api/arch_test.go` |
| Callers cannot choose key, account, fee, network or contract id | request schema is strict; the key reference comes from the clients file | `TestACallerCannotChooseTheSigningKey` |
| The signer re-parses what it is asked to sign: single `InvokeContract` on an allow-listed contract, source-account auth only, fee under a ceiling, bounded time window, right network, recomputed hash | `internal/execution/signer` policy | `TestRefusals`, `TestExtraSignerAuthAndFeeBumpAreRefused`, `TestNoAuditNoSignature`, `TestAddKeyRejectsBadSeedsAndWipesTheSecret` |
| Allow-list per client, deny by default (contract name to methods) | `internal/api/clients.go` | api tests |
| Principal isolation: another client's operation is `404` | handlers | `TestOperationsAreVisibleOnlyToTheirOwner` |
| Tokens compared in constant time; failed-auth rate limit per IP; per-client token bucket | `api` middleware | `TestAuthentication`, rate-limit tests |
| No secret in logs, errors, events, audit | logger redacts by key name and by value shape (seeds, `ctk_` tokens, `Bearer`, DB/Redis URLs); error messages never echo arguments | `observability` tests, `TestTokensNeverAppearInLogsOrResponses`, `TestNoSecretsInOperationsEventsOrAudit`, and a leak scan in the cmd, integration and e2e tests |
| Config refuses secrets as plain variables (`CONTRACTOPS_SIGNER_SECRET` and similar) and mainnet | `internal/config` | config tests |
| Docker: distroless, non-root, read-only filesystem, no capabilities, no new privileges; Postgres/Redis not published | `Dockerfile`, `docker-compose.yml` | images built and the stack run on 2026-12-06 (`evidence/03-docker-stack.md`): api runs as uid 1000, read-only root, `cap_drop ALL`, no secret in container logs |
| Audit trail append-only | SQL triggers (CO004) | storage tests |
| Idempotency and transaction safety (no duplicate on-chain effect) | state machine, SQL triggers, write-once columns | executor, reconciler, integration tests |

## Known weaknesses (deliberate or not yet fixed)

1. **Key separation.** ADR 0004 says not to reuse the backend key and the Stellar CLI identity. For the demo and the
   e2e run, the backend signs with the `cops-service` testnet identity, which also exists in the CLI keystore, and its
   seed was written to the git-ignored `secrets/signer_key`. This is acceptable on testnet and must be undone before any real use.
2. **Worker compromise equals key compromise.** The signer's policy limits what a stolen worker can sign, not that it can sign.
   KMS/HSM behind the same interface is the intended next step.
3. **Rate limits are in memory and per process.** Several API replicas multiply the allowance. Redis-backed limiting was not built.
4. **TLS is not terminated by the API.** The compose file binds the API to loopback; put a TLS reverse proxy in front for anything else.
   `SetTrustedProxies(nil)`: the API trusts no forwarded-for header, so behind a proxy the per-IP failed-auth limit sees the proxy's address.
5. **Clients file is read at start-up.** Revoking a token means editing the file and restarting the API.
6. **Dependencies.** Caatinga CLI 3.14.1 pulls a `tar` version with two high npm advisories (R-16); it is a dev-time tool and is not in any image.
   `govulncheck` was not run in this environment.
7. **Docker images were built and run but not vulnerability-scanned** (no scanner was run). Base images are `golang:1.26`, `distroless/static-debian12:nonroot`, `postgres:16-alpine`, `redis:7-alpine`, all unpinned by digest.

## Reporting

This is a hackathon prototype. There is no production security process.
