# Deployment (local stack)

Testnet only. Nothing here uses real funds.

## Layout

| Service | Image target | Holds a key | Notes |
|---|---|---|---|
| postgres | `postgres:16-alpine` | no | source of truth; not published to the host |
| redis | `redis:7-alpine` | no | optional, unused by v1 logic |
| migrate | `migrate` | no | one-shot `migrate up`; api and worker wait for it |
| api | `api` | no | listens on 127.0.0.1:8080 of the host |
| worker | `worker` | yes | reads `caatinga.artifacts.json` read-only and the signer secret file |

Runtime images are distroless/static, run read-only with all capabilities dropped.

## First start

```bash
mkdir -p secrets && chmod 700 secrets
# 1. any strong value (also used in CONTRACTOPS_DATABASE_URL below)
umask 077; head -c 24 /dev/urandom | base64 | tr -d '/+=\n' > secrets/postgres_password
# 2. a TESTNET-only identity's secret seed (never a personal wallet)
stellar keys secret <testnet-identity> > secrets/signer_key
# 3. a client token and its entry
docker build --target token -t contractops-token .
docker run --rm contractops-token --id demo --contract payment_vault --methods deposit,withdraw
#    stdout = the token (shown once); put the stderr JSON entry into secrets/api_clients.json as {"clients":[ ... ]}
```

Create `.env` (git-ignored) with `CONTRACTOPS_DATABASE_URL`, `CONTRACTOPS_UID` and `CONTRACTOPS_GID` (see `.env.example`),
then:

```bash
docker compose up -d --build
curl -s http://127.0.0.1:8080/api/v1/health
```

## Why the UID/GID and the URL in `.env`

Secret files keep the host owner and mode 0600, which the config loader requires, so the containers
run as the host user. Distroless images have no shell, so the database URL cannot be assembled from
the password secret at start-up; it lives in the private `.env`.

## Upgrading a contract with the stack running

Run Caatinga on the host. The worker's watcher sees the changed `caatinga.artifacts.json` (file
notification, with a 2 s poll as a safety net for bind-mounted single files), verifies the new
instance on chain, and activates it. No restart. See `docs/architecture.md` and ADR 0002.
