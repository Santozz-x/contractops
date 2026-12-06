# Demo script (3 minutes)

Goal: show that an agent keeps working through a contract upgrade, and that nothing unsafe happens when things go wrong.
Everything is testnet. The recorded run behind it is [evidence/02](../evidence/02-backend-e2e-testnet.md); the
`tests/e2e` test reproduces it end to end, so a rehearsal is `CONTRACTOPS_E2E_TESTNET=1 go test ./tests/e2e -v`.

Prepare before recording (not part of the 3 minutes): stack up (`docs/deployment.md`), a fresh V1 instance initialised,
one client token with `deposit` allowed, a second terminal on `GET /contracts/payment_vault/versions`, the explorer open on the contract id.

| Time | Say | Show |
| --- | --- | --- |
| 0:00-0:20 | "Agents should not hold keys or guess contract ids. ContractOps sits between them and Soroban." | The picture in the README; `go list -deps ./cmd/api` showing no signing package (the arch test). |
| 0:20-0:50 | "The agent knows a contract by name. It sends an intent, an idempotency key, no key, no fee, no id." | `curl POST /operations` deposit 1000000; the `202`, the operation moving `RECEIVED → … → CONFIRMED`; the transaction on the explorer. |
| 0:50-1:10 | "Same request again: same operation, no second transaction." | Repeat the curl: `200`, `Idempotent-Replayed: true`; same id. |
| 1:10-2:00 | "Now the team upgrades the contract with Caatinga, in place. The backend is not restarted." | Terminal A: `CONTRACTOPS_VAULT_VERSION=v2 ctg upgrade payment_vault …`. Terminal B: `/versions` flips to generation 2 `IN_PLACE`, `state_continuity: true`, same contract id, new WASM hash. |
| 2:00-2:25 | "The next operation is pinned to V2. The balance from V1 is still there." | `POST` deposit 500000; `pinned.wasm_hash` is V2; `ctg read get_balance` → `1500000`. |
| 2:25-2:50 | "And when the network misbehaves?" | Short clip of `go test ./tests/integration -run Ambiguous -v`: the node processed the send but the connection died; one transaction on the node, operation `CONFIRMED` by the reconciler. |
| 2:50-3:00 | "Keys only in the worker, state in PostgreSQL, upgrades followed from Caatinga's own file." | Repository README. |

## Claims to avoid in the video

* Do not say "production-ready" or imply real funds. State testnet.
* Do not say Redis is used, or that an LLM agent layer exists: today an agent is any HTTP client.
* Do not claim failure injection on the real network: it was done on a fake node. Say so if asked.
* The balance read is done with the Caatinga CLI, not through the API (reads are out of v1 scope).

## Fallback if testnet is slow

The run in the evidence file took under a minute end to end. If the network is slow, show `evidence/e2e-testnet-run.json`
and the two transaction hashes on the explorer instead of waiting.
