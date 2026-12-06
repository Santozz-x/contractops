# ADR-0003: Idempotency in two layers; tx hash persisted before send; no blind resubmission

Status: Accepted, with open points X-01 and X-02 awaiting owner confirmation. Related: R-07, R-08.

## Context
`sendTransaction` can time out after the network accepted the transaction. Building a second
transaction then risks executing the same business operation twice. The SDK's `PollTransaction`
aborts on the first transport error and returns a zero value on timeout, so it cannot decide this.

## Decision
Layer 1, request idempotency (API/agent): PostgreSQL `UNIQUE (principal, idempotency_key)`; the stored
fingerprint (SHA-256 of canonical request) turns key reuse with a different body into a conflict.
Redis is not used for this.

Layer 2, transaction safety (worker):
- The transaction hash is a function of the unsigned content, so it is known before signing finishes.
  `tx_hash`, signed envelope, sequence and time/ledger bounds are committed with the transition
  SIGNING -> SUBMITTED, **before** `sendTransaction`. The columns are write-once.
- Every tx has finite time bounds (`txnbuild.NewTimebounds` with an injected clock), so uncertainty ends.
- Timeout/transport error/crash after the commit -> PENDING_RECONCILIATION. The reconciler calls
  `getTransaction(hash)`. It resolves to CONFIRMED, FAILED, or EXPIRED (NOT_FOUND + bounds passed +
  retention window covers submission).
- A new transaction for the same operation exists only after proof the previous is dead
  (definitive `tx_bad_seq` rejection, bounded attempts) or EXPIRED, and EXPIRED leaves the operation
  terminal: a retry is a new operation chosen by the caller.
- One in-flight tx per source account (`account_leases`, kept through PENDING_RECONCILIATION).

## Consequences
- A crash between commit and send delays resolution up to the tx time bound and holds the account lease (X-01).
- Re-sending the identical stored envelope after `TRY_AGAIN_LATER` is allowed but is the one place
  where the wording "never resubmit" is relaxed (X-02); removable without redesign.
- Throughput per signing account is serial. Acceptable for the hackathon; scale-out = more accounts.
