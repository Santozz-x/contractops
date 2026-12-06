# ADR-0005: Two processes, PostgreSQL truth, in-memory registry view swapped atomically

Status: Accepted (2026-12-06). Related: R-09, R-10.

## Context
We need hot-swap of contract versions without partial states, API/worker isolation (keys), and few moving
parts for a 4-day deadline.

## Decision
- `cmd/api` and `cmd/worker` share packages; only the worker runs executor, reconciler, watcher and holds keys.
- PostgreSQL holds all state; the operations table is the queue (`FOR UPDATE SKIP LOCKED` + lease).
  Redis is optional wake-up/rate-limit only; losing it must not change correctness.
- The registry is an immutable `View` behind `atomic.Pointer`. Writes happen in one PostgreSQL
  transaction guarded by compare-and-swap on `registry_revisions`; the pointer is swapped only after
  COMMIT. Each process runs a `Syncer` that polls the revision (~1 s) so the API converges without Redis.
- The watcher is a singleton via a PostgreSQL advisory lock, validates (parse + on-chain hash) and fails
  closed keeping last-good.

## Consequences
- API view can lag by ~1 s; safety is preserved because execution re-checks the pinned deployment before signing.
- No broker, no leader-election service. Polling cost is one tiny query per second per process.
- Per-contract activation can produce a mix of artifact versions across contracts (architecture.md section 9, Q1).
