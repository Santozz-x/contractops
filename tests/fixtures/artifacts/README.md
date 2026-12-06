# Artifact fixtures

**These fixtures are SPEC-DERIVED.** They were written from the
`caatinga.artifacts.json` schema recorded in `docs/phase0-feasibility.md`
(Caatinga schema version 2, version 1 still readable). **Real Caatinga output
has not been captured yet.** It will be captured once the Caatinga CLI is
installed and a real deploy and upgrade have run; those captures will be added
next to these files (for example under `real/`) and the parser tests will be
extended to cover them. Where a real capture disagrees with a file here, the
real capture wins and the parser and these fixtures are corrected.

Things that are guesses, not facts, until a real capture exists:

- the inner shape of `networks.<net>.dependencyGraph` (the parser carries it
  opaque; the fixtures use `{"payment_vault": []}`);
- which contract fields Caatinga always writes (the parser only requires
  `contractId`, `wasmHash`, `deployedAt`);
- what `deployedAt` holds after an in-place upgrade (the fixtures set it to the
  upgrade time);
- how version 1 differs from version 2 (the fixtures give v1 the same shape
  without `upgradeStrategy`, `history` and `metadata`);
- key order and indentation (the fixtures are alphabetical, 2-space).

## Generation

Every `.json` file here is produced by
`internal/contracts/artifacts/fixtures_test.go`. All contract IDs are real
strkeys encoded by `github.com/stellar/go-stellar-sdk/strkey`; no checksum was
written by hand. `TestFixturesUpToDate` fails if a file differs from the
generator, or if an unknown `.json` file appears. To regenerate:

    go test ./internal/contracts/artifacts -run TestFixturesUpToDate -update-fixtures

The IDs and hashes are deterministic placeholders, not deployed contracts.

## Files

| File | Expected result from `artifacts.Parse` |
| --- | --- |
| `valid-v1.json` | accepted, `Version == 1`, no history |
| `valid-v2-initial.json` | accepted, `upgradeStrategy: in-place`, empty history |
| `valid-v2-inplace-history.json` | accepted; same `contractId`, new `wasmHash`; history entry `upgradeType: in-place` |
| `valid-v2-new-contract-history.json` | accepted; new `contractId`; history entry `upgradeType: new-contract` |
| `valid-v2-unknown-fields.json` | accepted; unknown fields reported in `Snapshot.UnknownFields` |
| `wrong-network.json` | accepted (valid schema) but only has `mainnet`; `Snapshot.Network("testnet")` returns `ErrNetworkNotFound` |
| `invalid-contract-id-format.json` | `ErrInvalidContractID` (a well-formed `G...` account key in `contractId`) |
| `invalid-contract-id-checksum.json` | `ErrContractIDChecksum` (right shape, strkey checksum fails) |
| `invalid-wasm-hash.json` | `ErrInvalidWasmHash` (63 hex characters) |
| `invalid-version-3.json` | `ErrUnsupportedVersion` |
| `invalid-empty-networks.json` | `ErrNoNetworks` |
| `invalid-malformed.json` | `ErrMalformedJSON` |
| `invalid-truncated.json` | `ErrTruncated` (half-written file; retryable) |
| `invalid-duplicate-contract-names.json` | `ErrDuplicateKey` (same contract name twice; `encoding/json` would silently keep the last) |
