# Deployment lifecycle: how the backend follows Caatinga

The backend never takes a contract id from configuration or from the request. It reads the deployment record
Caatinga writes (`caatinga.artifacts.json`), checks it against the chain, and serves what survives that check.

## The two kinds of change

| | In-place upgrade (`ctg upgrade`) | New instance (`ctg deploy --force --upgrade`) |
| --- | --- | --- |
| Contract id | unchanged | **new** |
| WASM hash | changes | changes |
| State | kept (the evidence run: `1000000` before, `1500000` after a second deposit) | empty: a different contract |
| Registry `change` | `IN_PLACE`, `state_continuity: true` | `NEW_INSTANCE`, `state_continuity: false` |
| Operator signal | none needed | `/versions` and the audit trail say state does not carry over |

`state_continuity: true` only says "same instance". Whether V2 can read V1's storage is proven by the contract's
tests and by the testnet run, not by the registry (risk R-05, closed).

## What happens when the file changes

1. The worker's watcher (one per cluster, held by a PostgreSQL advisory lock) notices the change (file events plus a
   poll as a safety net), waits for the file to settle (debounce), and parses it strictly. An unknown schema version, a
   malformed contract id, a bad WASM hash or a wrong network is **rejected and logged**; the last good deployment keeps serving.
2. For each contract that changed, it asks the RPC for the instance ledger entry and compares the on-chain WASM hash
   with the artifact. A mismatch is first **deferred** for a window (the file may simply be ahead of the chain), then rejected once, with the last good deployment still serving. A missing instance, a non-WASM instance and a chain outage are handled the same fail-closed way.
3. The new deployment is written in **one PostgreSQL transaction**: insert the row, supersede the old active row, bump
   `registry_revisions`, append the audit event. The write is guarded by compare-and-swap on the revision, so two writers cannot interleave.
4. Each process (api and worker) polls the revision about once a second and swaps an immutable in-memory `View` through an
   atomic pointer. A reader sees the old view or the new one, never a mixture.

## What an operation sees

* The API accepts an operation by logical contract name only. When the worker validates it (`VALIDATING -> SIMULATING`) it
  resolves that name to the deployment active at that moment and **pins** it (deployment id, contract id, WASM hash, source account).
  An operation accepted just before a swap but not yet validated therefore runs against the new deployment.
* Before signing, the worker re-checks that the pinned deployment is still the active one. If the registry moved in
  between, the operation fails with `REGISTRY_CHANGED` **before anything is signed or sent**; the client creates a new one.
* Once a transaction is committed for sending, the operation stays pinned to what it was built against, and is reconciled by
  its hash even if the registry has moved on.
* Operations validated after the swap use the new deployment. Earlier operations keep their pin forever (history is not rewritten).

## Runbook for the demo

```bash
ctg build payment_vault                                   # V1 (CONTRACTOPS_VAULT_VERSION unset)
ctg deploy payment_vault -n testnet -s <admin-alias> --force --upgrade
ctg invoke payment_vault.initialize -n testnet -s <admin-alias> -- --admin <admin-alias>
# ... use the API ...
CONTRACTOPS_VAULT_VERSION=v2 ctg upgrade payment_vault -n testnet -s <admin-alias>   # backend keeps running
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:8080/api/v1/contracts/payment_vault/versions
```

Pitfall found in the real run (friction F-09): `ctg deploy` ships the WASM already on disk. Always `ctg build` the version you mean first.
