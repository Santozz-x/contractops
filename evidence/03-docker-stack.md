# Evidence 03 — the compose stack, built and run

Date: 2026-12-06 (18:35 -03). Host: Docker 29.9.3, Compose 5.7.1. Testnet only.

1. `docker compose build`: images `contractops-api`, `contractops-worker`, `contractops-migrate` built from the multi-stage Dockerfile.
2. `docker compose up -d`: postgres and redis healthy, `migrate` applied `0001` and exited 0, api `healthy`, worker running.
3. Worker log: signer account logged (public), singleton watcher lock acquired, registry activated `payment_vault` generation 1 from the mounted `caatinga.artifacts.json`
   (instance `CBD2WDPGXV6IIE5Q3YAJTMPDCZHUUSO7QAAIGD3IXMFN3CFZ2OBIYPBS`, V2 WASM, verified on chain before activation).
4. `GET /api/v1/health` → `ok`, registry revision 1. `GET /contracts/payment_vault` with the demo token → active deployment, allowed methods `deposit, withdraw`.
5. `POST /operations` deposit 250000 (key `docker-stack-0001`) → `202`; `RECEIVED → SUBMITTED → CONFIRMED`; tx
   `7ac84cfdefcf439bb49d13a0d902ae0c8d48a5e4eae6a82dae06188a96e9789b`, `SUCCESS` at ledger 6113867 (checked with `getTransaction` outside the stack).
   Repeating the request: `200` with `Idempotent-Replayed: true`.
6. Balance read with the Caatinga CLI: `1750000` (= 1500000 from the e2e run + 250000): state is continuous with the previous run.
7. Container logs contain none of: the signer seed, the database password, the API token.
8. API container: `user 1000:1000`, read-only root filesystem, `cap_drop ALL`.

Not done: image vulnerability scan; base images are not pinned by digest; no restart/crash test of the containers.
