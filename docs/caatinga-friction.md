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
