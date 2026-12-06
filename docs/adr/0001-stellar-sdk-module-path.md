# ADR-0001: Use `github.com/stellar/go-stellar-sdk` v0.9.0

Status: Accepted (2026-12-06). Related: R-15, phase0-feasibility.md.

## Context
The original brief names `github.com/stellar/go`. Phase 0 found that module stale (last pseudo-version
Dec 2025) and the maintained SDK published as `github.com/stellar/go-stellar-sdk` (v0.9.0, 2026-11-10).
The v0.9.0 source is in the local module cache and was read for `clients/rpcclient`, `protocols/rpc`,
`protocols/stellarcore`, `txnbuild`, `xdr`, `keypair`, `strkey`, `network` (see interfaces.md section 1).

## Decision
Import only `github.com/stellar/go-stellar-sdk/...`. Pin v0.9.0 in `go.mod`. No import of
`github.com/stellar/go`. SDK types stay inside `internal/execution/*` and the watcher's chain adapter
(architecture.md section 1, rule 3), so a future module change touches a bounded set of files.

## Consequences
- `go.mod` currently has only `module contractops`; the first `go mod tidy` needs network because
  transitive deps (e.g. `jrpc2`, `backoff/v4`) are not in the local cache (X-10).
- The SDK has **no** simulation-assembly helper; we implement it (interfaces.md 1.4) and own its tests.
- v0.9.0 ships newer XDR (AddressV2 credentials, external-ref executables) than older tutorials show;
  code written from memory of older SDKs must be checked against this source.
- Add a CI grep that fails on the string `github.com/stellar/go/`.
