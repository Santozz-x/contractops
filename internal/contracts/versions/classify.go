// Package versions holds the pure rule that decides what kind of change an
// artifact record represents relative to the active deployment.
package versions

import "contractops/internal/contracts/registry"

// Classify compares the active deployment (nil when there is none) with the
// (contractID, wasmHash) pair taken from the artifact. It looks only at those
// two values: the artifact history is advisory and cross-checked by the watcher.
//
//	no active deployment            -> INITIAL
//	different contract id           -> NEW_INSTANCE  (state does not carry over)
//	same id, different wasm hash    -> IN_PLACE      (same instance, new code)
//	same id, same wasm hash         -> no-op
//
// When noop is true the returned kind is the empty string.
func Classify(active *registry.Deployment, contractID, wasmHash string) (kind registry.ChangeKind, noop bool) {
	switch {
	case active == nil:
		return registry.ChangeInitial, false
	case active.ContractID != contractID:
		return registry.ChangeNewInstance, false
	case active.WasmHash != wasmHash:
		return registry.ChangeInPlace, false
	default:
		return "", true
	}
}
