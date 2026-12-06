# ADR-0002: Upgrades are modelled as registry generations; chain is the authority

Status: Accepted (2026-12-06). Related: R-04, R-05, R-09, phase0 "Soroban upgrade semantics".

## Context
Caatinga supports two upgrade paths: `ctg upgrade` (same contract id, new WASM, via the contract's own
admin-gated `upgrade(new_wasm_hash)`) and `ctg deploy --force|--upgrade` (new contract id, empty state).
The artifact file records both in `history[]`, but a file can be stale, half-written, or wrong.

## Decision
1. A logical contract name maps to exactly one ACTIVE `Deployment` per network; every change creates a
   new immutable row (generation+1) and supersedes the old one. History is never rewritten.
2. Classification uses `(contractId, wasmHash)` compared to the active row: same id + new hash =
   IN_PLACE (`StateContinuity=true`); new id = NEW_INSTANCE (`StateContinuity=false`).
   `history[].upgradeType` and `upgradeStrategy` are cross-checks only; a contradiction rejects the change.
3. Activation requires the on-chain executable WASM hash of the instance (`getLedgerEntries` on the
   instance key) to equal the artifact `wasmHash`. Mismatch is `Deferred` for a bounded window, then
   `Rejected`. Never activated on mismatch.
4. `StateContinuity=true` means "same instance", not "state compatible". Storage-layout compatibility is
   verified by contract tests on testnet (R-05), outside the registry.
5. Operations are pinned to a deployment; not-yet-signed ones fail with `REGISTRY_CHANGED` after a swap.
   Already SUBMITTED ones are untouched.
6. `payment_vault` V1 must ship `upgrade(new_wasm_hash: BytesN<32>)` (phase0 finding 3).

## Consequences
- Extra RPC call per activation; accepted.
- Artifact/chain disagreement during the minutes around an upgrade is normal and handled by `Deferred`.
- Archived instances look like absent instances to `getLedgerEntries` (X-07).
