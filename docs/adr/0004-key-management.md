# ADR-0004: Keys live only in the worker, behind a Signer interface that re-validates

Status: Accepted (2026-12-06). Related: R-14. Caatinga explicitly leaves backend signing out of scope.

## Context
Agents are LLM-driven and must never see, choose, or exfiltrate key material. The brief also requires
keys not to appear in logs, git, or API payloads.

## Decision
1. `signer.Signer` is the only abstraction that touches secrets. It takes the unsigned envelope plus the
   expected hash and returns an `xdr.DecoratedSignature`. Implementation v1: `FileSigner` (secret loaded
   from a path or env var named in config; the config holds the path, never the value).
2. `cmd/api` and `internal/agents|api` must not import the signer; enforced by a `go list -deps` test.
3. Requests contain no key, account, fee or contract id. The signing `KeyRef` is chosen server-side by
   `policies.Policy` from the principal; `KeyRef` is defined in `internal/security`.
4. The signer re-parses the envelope and refuses anything but a single `InvokeContract` host-function
   operation on an allowlisted contract/function, sourced from the key's own account, with source-account
   auth only, fee under a ceiling, bounded time window, matching network passphrase and recomputed hash.
5. Redaction in `internal/security` for logs; a leak-scan test greps outputs for `S[A-Z2-7]{55}` seeds.
6. KMS/HSM/remote signer is a later adapter behind the same interface; not built for the deadline.

## Consequences
- v1 residual risk: worker compromise equals key compromise. Mitigated by testnet-only keys, fee ceiling,
  allowlist, no inbound agent traffic to the worker.
- If a contract needs non-source-account auth entries (X-05), the interface needs an auth-entry signing
  method; not designed yet.
- Local Stellar CLI identities used by Caatinga (`ctg ... --source <alias>`) are a separate secret store
  from the backend key; do not reuse the same key for both.
