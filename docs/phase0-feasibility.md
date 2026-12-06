# Phase 0 — Technical Feasibility Report

Date: 2026-12-06. Every item below was verified against a live source on this date;
anything unverified is listed under "Open questions".

## Environment (this machine)

| Tool | Status |
| --- | --- |
| Go | 1.26.10 (SDK requires >= 1.25) — OK |
| Rust / Cargo | 1.100.1 — OK, but only target `x86_64-unknown-linux-gnu` installed |
| `wasm32v1-none` target | **Not installed** (available via rustup) — needed by Caatinga/Stellar CLI builds |
| Node / npm | 24.23.0 / 11.21.3 (Caatinga needs >= 22) — OK |
| Docker / Compose | 29.9.3 / 5.7.1, daemon active — OK |
| Stellar CLI | **Not installed** (latest release: 30.0.1, prebuilt linux x86_64 tarball exists) |
| Caatinga CLI | **Not installed** (`@caatinga/cli` 3.14.1 on npm; bins `ctg` and `caatinga`) |
| psql / redis-server | Not installed — use containers from `docker-compose.yml` |
| Free RAM | ~3.6 GiB available of 14 GiB — keep builds at `-j 4` or lower |

Unrelated container `astreus-audit-db` (postgres:18-alpine) is running. It belongs to
another project and is not touched by this one; it publishes no host port.

## Stellar testnet

- Soroban RPC `https://soroban-testnet.stellar.org`: `getHealth` = healthy, protocol 30,
  RPC version 30.0.1, retention window 120960 ledgers.
- Horizon testnet reachable (core 30.0.0).
- Friendbot answers (HTTP 400 on bare `GET /`, expected without `?addr=`; not yet used).

## Go SDK

- The module named in the master prompt's ecosystem, `github.com/stellar/go`, is **stale**
  (last pseudo-version Dec 2025). The maintained module is
  **`github.com/stellar/go-stellar-sdk` v0.9.0** (2026-11-10). Decision: use it.
- Verified present in v0.9.0: `clients/rpcclient` (`SimulateTransaction`,
  `SendTransaction`, `GetTransaction`, `PollTransaction`, `GetLedgerEntries`, `GetEvents`,
  `GetHealth`, `GetLatestLedger`, `GetFeeStats`, `LoadAccount`), `txnbuild`
  (`InvokeHostFunction` in `invoke_host_function.go`), `keypair`, `xdr`, `strkey`.

## Caatinga (read from official docs + package, not from memory)

- `@caatinga/cli` 3.14.1, MIT, repo `Dione-b/caatinga`, docs at caatinga.xyz.
  It shells out to Stellar CLI; it does **not** sign in the backend.
- Requires Stellar CLI >= 23.0.0 (last tested 28.0.0; newer = non-fatal advisory),
  Rust >= 1.91.1 with `wasm32v1-none`, Node >= 22, a local Stellar CLI identity alias.
- `caatinga.artifacts.json` real schema (docs/artifacts-spec.md upstream), schema version 2:
  `project`, `version`, `networks.<net>.{dependencyGraph, contracts.<name>}`, each contract with
  `contractId` (56-char strkey), `wasmHash` (64 hex), `deployedAt`, `sourcePath`, `wasmPath`,
  `dependencies`, `resolvedDeployArgs`, optional `upgradeStrategy` (`in-place`|`redeploy`),
  `history[]` (`contractId`, `wasmHash`, `deployedAt`, `supersededAt`, `reason`, `upgradeType`),
  `metadata`. v1 files are still readable; versions > 2 must be rejected by our parser too.
- `ctg upgrade <contract> --source <alias>` = build + `stellar contract upload` +
  `stellar contract invoke … upgrade --new_wasm_hash <hash>` on the **artifact's current
  contractId**; artifact keeps the ID and appends the old hash to `history` with
  `upgradeType: "in-place"`. The method name `upgrade` and arg name `new_wasm_hash` are fixed.
- `ctg deploy --force|--upgrade` creates a **new instance** (new contractId); old one goes to
  `history` with `upgradeType: "new-contract"`.
- Caatinga explicitly leaves backend signing and KMS out of scope — key handling is ours.

## Soroban upgrade semantics (consequences for the design)

- In-place upgrade requires the contract itself to expose an admin-gated entrypoint that calls
  `env.deployer().update_current_contract_wasm(hash)`. **`payment_vault` V1 must ship
  `upgrade(new_wasm_hash: BytesN<32>)` from day one**, or the V1→V2 in-place demo is impossible.
- Contract storage is keyed by contract instance and survives a WASM swap; whether V2 reads V1
  data correctly depends on identical storage key layout. This is verified by test, not assumed.
- New-instance redeploy gives a new address and **empty state** — the backend must treat it as a
  different deployment, not as an upgrade.

## Findings that change or constrain the master prompt

1. SDK module path is `go-stellar-sdk`, not `stellar/go` (above).
2. Stellar CLI latest (30.0.1) is newer than Caatinga's last-tested (28.0.0). Expected to work
   with an advisory; risk R-02 tracks it, mitigation is pinning 28.x if parsing breaks.
3. V1 contract must include `upgrade(...)`, which the prompt's V1 method list omits.
4. Watcher must not trust the artifact file alone: it should confirm on-chain that the instance's
   executable WASM hash equals the artifact's `wasmHash` before activating a version.

## Open questions (must be answered empirically, not assumed)

- Does Caatinga write `caatinga.artifacts.json` atomically (rename) or in place? Determines how
  the watcher handles half-written files. Watcher validates before accepting regardless.
- Does `ctg deploy` pass constructor args for `initialize`, or must `initialize` be invoked
  separately via `ctg invoke`?
- Exact output of `ctg upgrade` on Stellar CLI 30.x (parser compatibility).
- Stellar RPC `simulateTransaction` / `sendTransaction` error shapes for expired/duplicate txs
  (needed for the reconciler).

## Blockers needing the owner's decision

Both are local-environment changes, so they wait for explicit authorization (rule 12/13):

1. `rustup target add wasm32v1-none` (user-level, modifies `~/.rustup`).
2. Stellar CLI binary. Proposed: download the official release tarball into project-local
   `tools/bin/` (git-ignored), no global install. Caatinga CLI via project-local `npm install`
   (also no global install).

Work that does not depend on these continues in parallel.
