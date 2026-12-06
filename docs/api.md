# REST API (v1)

Machine-readable contract: `GET /api/v1/openapi.json` (served by the API, embedded from `internal/api/openapi.json`;
a test fails if a route and the document disagree). Base path `/api/v1`.

## Authentication and limits

* `Authorization: Bearer ctk_...`. Tokens come from `cmd/token`; the clients file stores only SHA-256 of tokens.
  Comparison is constant-time across all clients. Failures are rate-limited per remote IP; successes per client (token bucket).
* Each client has an allow-list `contract -> methods`, deny by default, a logical `key_ref` chosen by the server, and optional `admin`.
* Every response carries `X-Correlation-Id` (a client-supplied value is accepted only if it is short and clean).
* Errors always look like `{"error":{"code","message","correlation_id","details?"}}`; messages never echo arguments or tokens.
* Body limit 64 KiB, strict JSON (unknown fields rejected), `Content-Type: application/json` required on writes.

## Routes

| Method | Path | Notes |
| --- | --- | --- |
| GET | `/health` | public; `degraded` when PostgreSQL does not answer |
| GET | `/openapi.json` | public |
| GET | `/contracts`, `/contracts/{name}` | what this client may call, current deployment, allowed methods |
| GET | `/contracts/{name}/versions` | every deployment: generation, `change` (`INITIAL`, `IN_PLACE`, `NEW_INSTANCE`), `state_continuity` |
| POST | `/operations` | header `Idempotency-Key` (1-128 chars `[A-Za-z0-9._:-]`) required. `202` created, `200` + `Idempotent-Replayed: true` on replay, `422 idempotency_key_reused` for the same key with another body |
| GET | `/operations`, `/operations/{id}`, `/operations/{id}/events` | only the creating client sees an operation (others get `404`) |
| GET | `/transactions/{hash}` | the operation that owns that transaction hash |
| GET | `/system/deployments`, `/system/status` | admin clients only |

## Create an operation

```bash
curl -s -X POST http://127.0.0.1:8080/api/v1/operations \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: demo-deposit-0001' \
  -d '{"contract":"payment_vault","method":"deposit","args":[
        {"type":"address","value":"G...your testnet account..."},
        {"type":"i128","value":"1000000"}]}'
```

The request has **no** field for network, key, account, fee or contract id: the server decides all of them.
Argument types: `void`, `bool`, `u32`, `i32`, `u64`, `i64`, `u128`, `i128`, `symbol`, `string`, `bytes`, `address`, `vec`, `map`
(see `internal/execution/args`). An invalid value (a secret seed pasted by mistake, for example) gets `422 invalid_args` and is never echoed back or logged.

## Operation states

`RECEIVED → VALIDATING → SIMULATING → SIGNING → SUBMITTED → CONFIRMED`, with `FAILED`, `EXPIRED` and
`PENDING_RECONCILIATION` (the send outcome is unknown; the reconciler resolves it by transaction hash, the
transaction is never re-sent as a new one). The operation view includes `pinned` (the deployment it runs against),
`transaction` (hash, sequence, send outcome) and, on failure, a machine `error.code`.
Normative transition table: `docs/interfaces.md` section 9.
