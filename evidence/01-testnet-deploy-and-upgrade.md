# Evidence 01 — payment_vault deploy and in-place upgrade on testnet

Date: 2026-12-06. Network: Stellar testnet (`Test SDF Network ; September 2015`).
Tooling: Caatinga CLI 3.14.1, Stellar CLI 30.0.1, soroban-sdk 30.0.0. No secrets in this file.

## Accounts (testnet only, keys stay in the git-ignored `.stellar/` keystore)

| Alias | Public key | Role |
| --- | --- | --- |
| cops-admin | GDSP2OSU7X2RTGHC3SVAD7YMDUPUMLPA5BL5NMOADC3KR4Q3N5MGKXRX | deployer and contract admin |
| cops-service | GBYAORSPDFAYBJC4HIQOUAUF34JPCEEWCG7TO4EFYJTQYUVSPJTO67QI | depositor (will be the backend signer) |

## WASM builds (reproducible: `ctg build` and `stellar contract build` give identical hashes)

| Version | SHA-256 |
| --- | --- |
| V1 | 3299ff3f16f43873313e8ba7daa0423817b2d66f046a22ae68eebfffba8c3469 |
| V2 (`--features v2`) | 07b53bef0b81aabb9eb6adf186acc069851825798ac54252f1346c35313c54d7 |

## Run A — first instance

1. `ctg deploy` V1 -> contract `CDVUVR3DTJ4YRAS6ZJV372B323OPJFNHQWE6N362TPQZSXCZRLMMRBYF`; `version()` = 1.
2. `initialize` succeeded; a second `initialize` was rejected on-chain (`Error(Contract, #1)`).
3. `ctg upgrade` to V2: same contract ID, WASM hash changed to V2 (artifact `history` records the V1 hash, `upgradeType: in-place`).
   The balance was 0 in this run (a deposit failed on a CLI argument issue, see friction F-05),
   so this run does **not** prove state preservation.

## Run B — state preservation (the proof)

1. `ctg deploy --force --upgrade` V1 -> new instance `CC76B5FM3HLFV7OSTK6EDJ5U4X54T3WLPGNB4GHTVFQBGJPESS4X7T4O`
   (artifact history entry for the old instance, `upgradeType: new-contract`).
2. `initialize`; `deposit` 1000000 as `cops-service`; `get_balance` = "1000000"; `version()` = 1.
3. `ctg upgrade` to V2 (in-place). Afterwards: `get_balance` = "1000000" (**state preserved**), `version()` = 2,
   contract ID unchanged, `wasmHash` in the artifact = V2 hash.

## Captured artifacts

Real `caatinga.artifacts.json` captures from these runs are in `tests/fixtures/artifacts/real/`
(`01`, `02`, `04`) and parse cleanly with zero unknown fields (`TestRealCaptures`).
A clean capture of Run A's in-place upgrade (`03`) was deleted by mistake while organizing files and was
not reconstructed; its history entry is preserved inside capture `04`.

## Not yet captured

Transaction hashes were not printed by the Caatinga CLI output used here. The backend's own operations
will record them; hashes for these CLI-driven steps can be recovered from the contract's ledger history.
