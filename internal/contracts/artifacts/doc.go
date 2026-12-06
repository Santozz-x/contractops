// Package artifacts parses and validates caatinga.artifacts.json, the file the
// Caatinga CLI writes after deploys and upgrades, and compares two parsed
// versions of it.
//
// # Source of truth
//
// The schema implemented here is the one recorded in
// docs/phase0-feasibility.md (taken from Caatinga's docs/artifacts-spec.md,
// schema version 2, with version 1 still readable). No real Caatinga output
// has been captured yet; every fixture in tests/fixtures/artifacts is derived
// from that written spec. When real captures exist they must be added to the
// test suite and any disagreement resolved in favour of the real output.
//
// # Policy
//
//   - Versions 1 and 2 are accepted. Anything else is rejected with
//     ErrUnsupportedVersion before any other field is examined. Nothing in
//     the spec says how v1 differs from v2, so both go through the same
//     validation and Snapshot.Version records which one was read.
//   - Structural violations are rejected: invalid JSON, trailing data,
//     duplicate keys, wrong JSON types, missing required fields, malformed
//     strkeys / hashes / timestamps / enums, non-primitive deploy arguments.
//   - Unknown fields are tolerated and reported in Snapshot.UnknownFields.
//     Reason: Caatinga may add optional fields in a minor release, and
//     refusing every such file would take the registry down for no safety
//     gain. Tolerated fields are never interpreted. A bump of "version" is
//     what signals an incompatible change, and that is rejected.
//   - An explicit JSON null on an optional field is treated as absent.
//   - Required: project, version, networks (at least one), per network
//     "contracts", per contract contractId, wasmHash, deployedAt, per history
//     entry contractId and wasmHash. Everything else the spec lists is
//     optional here, because the spec excerpt we have does not say otherwise;
//     being stricter could reject genuine files.
//   - "dependencyGraph" is carried as opaque JSON (object or array); its inner
//     shape is not documented in our sources.
//   - contractId is validated as a real strkey: shape 'C' + 55 characters of
//     A-Z2-7, then the checksum through the maintained
//     github.com/stellar/go-stellar-sdk/strkey package.
//   - wasmHash is exactly 64 lowercase hexadecimal characters.
//
// # Errors
//
// Parse returns *ParseError. Use errors.Is with the Err* sentinels and
// errors.As to read Path. Messages carry field names and fixed text only,
// never values from the file. Dynamic keys (network and contract names) are
// sanitized and length-capped before they are placed in a path. IsRetryable
// tells a watcher that the input looked half-written.
//
// # Change detection
//
// Snapshot.ContentHash (and ContentHash for bytes Parse rejected) is the
// SHA-256 of the exact input bytes. Diff classifies each contract as
// unchanged, wasm-hash-changed (same ID, in-place upgrade), id-changed (new
// instance, empty state), added or removed.
package artifacts
