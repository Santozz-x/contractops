# Caatinga Friction Log

Only problems actually observed while using Caatinga 3.14.1 for this project are listed.
Entries are appended as they happen. Date format: YYYY-MM-DD.

## F-01 — Caatinga's tested toolchain is older than the toolchain the contract SDK now requires (2026-12-06)

- **Context:** Installing `@caatinga/cli@3.14.1` project-local and Stellar CLI 30.0.1 (latest release).
  The contract uses `soroban-sdk` 30.0.0 (latest on crates.io).
- **Steps to reproduce:** Put `stellar` 30.0.1 on `PATH`, run `ctg doctor --network testnet` in `tools/caatinga`.
- **Expected:** A current Stellar CLI is supported without warnings.
- **Observed:** `STELLAR_CLI_UNTESTED_VERSION` (30.0.1 vs last-tested 28.0.0) and
  `STELLAR_SDK_UNTESTED_VERSION` (`@stellar/stellar-sdk` 17.5.0 vs 16.0.1). Meanwhile a plain
  `cargo build --target wasm32v1-none` of a `soroban-sdk` 30 crate fails and demands
  `stellar contract build` with Stellar CLI >= 30.0.0, so staying on the Caatinga-tested 28.x is
  not an option for a current SDK.
- **Impact:** Warnings only so far; deploy/upgrade behaviour on 30.x is not yet verified (see risk R-02).
- **Resolution/limitation:** Proceeding on 30.0.1; any actual breakage will be added below.

## F-02 — `npm audit` reports 2 high-severity advisories through `@caatinga/cli` (2026-12-06)

- **Context:** `npm install --save-exact @caatinga/cli@3.14.1`, then `npm audit --omit=dev`.
- **Observed:** 2 high severity findings; the chain is `@caatinga/cli` -> vulnerable `tar`.
- **Impact:** Dev-time tool only; not shipped in the backend. Not fixed with `audit fix --force`.
- **Resolution/limitation:** CLI kept project-local under `tools/caatinga`, never installed in the runtime image.

## F-03 — `ctg deploy` requires a pre-existing `caatinga.artifacts.json` (2026-12-06)

- **Context:** Adding Caatinga to an existing repo (config written by hand, no `ctg init`).
- **Steps:** `ctg deploy payment_vault --network testnet --source <alias>` with no artifacts file.
- **Expected:** Deploy creates the file (the README says deploy "writes the contract ID to `caatinga.artifacts.json`").
- **Observed:** `CAATINGA_ARTIFACT_NOT_FOUND`; hint says to run `ctg init` or create the file first.
- **Impact:** One extra step for projects not scaffolded by `ctg init`; the required initial shape is not documented where the error points.
- **Resolution:** Wrote the same empty skeleton `ctg init --minimal` generates (`version: 2`, empty `contracts` and `dependencyGraph` objects under `networks.testnet`).

## F-04 — `ctg invoke`/`ctg read` extra arguments need a `--` separator (2026-12-06)

- **Observed:** `ctg invoke payment_vault.initialize --admin cops-admin ...` fails with `error: unknown option '--admin'`. `... -- --admin cops-admin` works.
- **Expected:** The docs say extra args are "forwarded to the Stellar implicit contract CLI" without mentioning `--`.
- **Resolution:** Always use `--`.

## F-05 — Numeric argument values are treated as identity aliases (2026-12-06)

- **Observed:** `-- --account cops-service --amount 1000000` fails with `CAATINGA_ADDRESS_ALIAS_UNRESOLVED` for `amount` ("looks like a CLI identity alias").
- **Impact:** A failed `invoke` inside a shell pipeline is easy to miss; one test run here continued past it (our own pipeline masked the exit code, not a Caatinga bug).
- **Resolution:** `--no-resolve-aliases` on calls that take numeric arguments.

## F-06 — `deployedAt` is overwritten by an in-place upgrade (2026-12-06)

- **Observed:** After `ctg upgrade`, the contract's `deployedAt` equals the upgrade time; the original deployment time survives only in `history[].deployedAt`.
- **Impact:** Consumers cannot read the instance's creation time from the top-level entry. Our Registry takes it from history when needed.

## F-07 — `buildFeatures` format is documented inconsistently (2026-12-06)

- **Observed:** `docs/config.md` describes `buildFeatures` as "Cargo features"; another upstream doc shows raw arguments (`['--no-default-features', '--features', 'testnet']`).
- **Verified here:** `buildFeatures: ["--features", "v2"]` works and produces the V2 WASM (hash `07b53bef…`). The bare form `["v2"]` was not tested.

## F-08 — `ctg doctor` reports "Project dependencies not installed" for a contract-only repo (2026-12-06)

- **Context:** Caatinga installed project-local under `tools/caatinga`, repo root has no `package.json`.
- **Observed:** Doctor status "blocked" for that item, but `build`, `deploy`, `upgrade`, `invoke` and `read` all worked.
- **Impact:** Misleading "blocked" status for non-Node repos.

## F-09 — `history[]` can describe states a consumer never observed (2026-12-06)

- **Observed:** In real capture 02 (redeploy), `history` lists the old instance twice: `(CDVUVR…, V1, in-place)` and `(CDVUVR…, V2, new-contract)`. The consumer last saw `(CDVUVR…, V1)`; the V2 state in between was never written to a file it read (capture 03 was lost).
- **Impact:** A consumer that compares only the exact previous state with the entry's `upgradeType` rejects a legitimate redeploy. The first version of our history cross-check did exactly that and failed the replay of the real captures.
- **Resolution:** The watcher compares the **latest** history entry for the instance (ordered by `supersededAt`), not the entry for the exact observed state, and treats history as advisory (on-chain contract id and wasm hash decide). Covered by `TestHistoryWithUnobservedIntermediateStatesIsAccepted` and `TestReplayRealCapturesAgainstPostgres`.
- **Meaning of `upgradeType`:** it describes how the recorded state **ended**: `in-place` = the instance was upgraded, `new-contract` = the instance was abandoned for a new one.

## F-09 — `ctg deploy` publishes the WASM already on disk, not the configured version (2026-12-06)

- **Context:** Switching between the V1 and V2 builds of one crate with `CONTRACTOPS_VAULT_VERSION`.
- **Observed:** After a V2 build, `ctg deploy payment_vault --force --upgrade` (config selecting V1) deployed the V2 WASM (hash `07b53bef…`). `deploy` does not rebuild; `upgrade` does (unless `--no-build`).
- **Impact:** A "fresh V1" instance silently ran V2 code. We found it only because the test compared the artifact's WASM hash with the known V1 hash.
- **Resolution:** Run `ctg build` with the intended version first, and assert the hash. Consider `ctg deploy` building by default or warning when the on-disk WASM does not match the configured features.

## F-10 — Stellar CLI 30 ignores the project-local `.stellar` directory (2026-12-06)

- **Observed:** `A local config was found at ".stellar" but is no longer read`; `ctg deploy` then fails with `invalid signing key or identity name` for identities stored there.
- **Resolution:** Point `XDG_CONFIG_HOME` at a directory whose `stellar` entry is a symlink to the project's `.stellar` (no change to the user's global config), or `stellar config migrate`.
