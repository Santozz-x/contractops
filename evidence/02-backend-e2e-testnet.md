# Evidence 02 — backend end-to-end on testnet, with an in-place upgrade underneath it

Date: 2026-12-06. Network: Stellar testnet. Test: `tests/e2e/testnet_test.go`
(`CONTRACTOPS_E2E_TESTNET=1 go test ./tests/e2e -v`). Raw capture: `evidence/e2e-testnet-run.json`.
No secrets in this file or in the capture (the test scans both processes' logs for the seed, the database URL and the API token).

## What the test does

1. `ctg build` (V1) and `ctg deploy --force --upgrade` a **fresh** `payment_vault`; `ctg invoke initialize`.
   The test asserts the deployed WASM hash is the known V1 build.
2. Starts the real `cmd/api` and `cmd/worker` binaries against the public testnet RPC and a real PostgreSQL.
3. `POST /api/v1/operations` `deposit(cops-service, 1000000)` -> worker simulates, signs, sends, reconciles -> `CONFIRMED`.
4. Reads the balance back with the Caatinga CLI (independent of the backend): `1000000`.
5. `ctg upgrade` to V2 **while both processes keep running**. The watcher verifies the instance on chain and activates the new deployment.
6. `POST` `deposit(cops-service, 500000)` -> `CONFIRMED`, pinned to the V2 WASM at the **same contract id**.
7. Balance read back: `1500000` (state survived the upgrade); `version()` = 2.
8. SIGTERM both processes: exit code 0.

## Results (run of 2026-12-06, 18:25-18:27 -03)

| Item | Value |
| --- | --- |
| Contract id (unchanged across the upgrade) | `CBD2WDPGXV6IIE5Q3YAJTMPDCZHUUSO7QAAIGD3IXMFN3CFZ2OBIYPBS` |
| V1 WASM hash | `3299ff3f16f43873313e8ba7daa0423817b2d66f046a22ae68eebfffba8c3469` |
| V2 WASM hash | `07b53bef0b81aabb9eb6adf186acc069851825798ac54252f1346c35313c54d7` |
| Operation 1 (V1) | `04df32da-5cf8-42cd-9d1e-1d274cf338c6`, tx `d24735d16e73ae7e3019e7e85bad9454423220cda634ab59183de6d2188737ae` |
| Operation 2 (V2) | `7c650694-876f-4639-ae8e-be0121fb4224`, tx `ac6e92802022e53181ccd005bae3d45c27b0feb13504901ed4a6b8b1b1603212` |
| Both transactions on chain | `SUCCESS`, ledgers 6113749 and 6113753 (checked afterwards with `getTransaction`, outside the test) |
| Balance after op 1 / op 2 | `1000000` / `1500000` |
| Registry | generation 1 `INITIAL` -> generation 2 `IN_PLACE`, `state_continuity: true` |
| Worker process | same PID before and after the swap (no restart) |

Operation event trail (both operations): `CREATED, CLAIMED, VALIDATED, ASSEMBLED, SIGNED, ON_CHAIN_SUCCESS`.

## Things this run taught us (also in `docs/caatinga-friction.md`)

* `ctg deploy` ships whatever WASM is on disk. After a V2 build, a plain `deploy` publishes **V2** while the config says V1.
  The first attempt of this test did exactly that (instance `CDRLPRE65TEV…`, V2 code, initialised and left unused on testnet).
  The test now builds V1 first and asserts the hash.
* Recent Stellar CLI versions ignore `./.stellar`; the test presents the git-ignored keystore through `XDG_CONFIG_HOME`
  without touching the user's global configuration.
* `ctg read` prints a banner containing version numbers, so a substring check of `version()` passes for the wrong reason;
  the test compares the last printed value exactly.

## Not covered by this run

* Failure injection on the real network (done against the fake RPC in `tests/integration` and the unit suites).
* The V2-only functions (`pause`, `set_max_amount`) are not exposed through the API allow-list used here.
