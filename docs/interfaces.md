# Interface Contracts

Status: DRAFT v1, 2026-12-06. Owner: architecture. Other agents code against this file.
Everything in Go blocks is a **sketch**: names and semantics are binding, exact field lists may grow
(never shrink) when the implementing agent finds a real need; record the change here.

Conventions that apply to every interface below:

- First parameter is `ctx context.Context`. No interface method blocks without honouring `ctx`.
- Time comes from an injected `clock.Clock` (`Now() time.Time`), never `time.Now()` directly
  (note: `txnbuild.NewTimeout` calls `time.Now()` internally, so the builder must use
  `txnbuild.NewTimebounds(min, max)` with a clock-derived value instead).
- Errors are classified, not stringly typed: each package exports sentinel errors and the
  resilience classifier (section 6) maps them to `Retryable | Permanent | Ambiguous`.
- Secrets never appear in any struct that is logged or persisted. Key material exists only inside
  `execution/signer` implementations.
- Package paths follow the existing skeleton under `internal/`. One directory is **new** and needs
  to be created by whoever implements section 9: `internal/execution/operation` (pure state
  machine, no I/O).

---

## 1. Verified Stellar Go SDK surface

Module: `github.com/stellar/go-stellar-sdk` v0.9.0 (module cache:
`/home/kazemiya/go/pkg/mod/github.com/stellar/go-stellar-sdk@v0.9.0`). Every symbol below was read in
that source on 2026-12-06. `protocol` = import alias for `github.com/stellar/go-stellar-sdk/protocols/rpc`
(the package is declared `package protocol`; `clients/rpcclient/main.go` imports it with that alias).

### 1.1 RPC client (`clients/rpcclient`)

| Need | Symbol (file) |
| --- | --- |
| Construct | `rpcclient.NewClient(url string, httpClient *http.Client) *Client` (main.go). With `nil` it uses `http.DefaultClient`, which has **no timeout** — always pass our own `*http.Client{Timeout: ...}` |
| Simulate | `(*Client).SimulateTransaction(ctx, protocol.SimulateTransactionRequest) (protocol.SimulateTransactionResponse, error)` |
| Send | `(*Client).SendTransaction(ctx, protocol.SendTransactionRequest) (protocol.SendTransactionResponse, error)` |
| Get one tx | `(*Client).GetTransaction(ctx, protocol.GetTransactionRequest) (protocol.GetTransactionResponse, error)` |
| Poll | `(*Client).PollTransaction(ctx, txHash string)` and `PollTransactionWithOptions(ctx, txHash, rpcclient.PollTransactionOptions)`; options built with `rpcclient.NewPollTransactionOptions().WithInitialInterval(d).WithMaxInterval(d)` (defaults 500 ms / 3.5 s) |
| Ledger entries | `(*Client).GetLedgerEntries(ctx, protocol.GetLedgerEntriesRequest) (protocol.GetLedgerEntriesResponse, error)` |
| Account sequence | `(*Client).LoadAccount(ctx, address string) (txnbuild.Account, error)` (reads the account ledger entry; returns `*txnbuild.SimpleAccount`) |
| Chain info | `GetHealth`, `GetLatestLedger`, `GetNetwork`, `GetFeeStats`, `GetVersionInfo`, `GetTransactions`, `GetEvents` |
| Lifecycle | `(*Client).Close() error`, `(*Client).URL() string` |

Request/response types (`protocols/rpc`):

- `protocol.SimulateTransactionRequest{Transaction string; ResourceConfig *ResourceConfig; AuthMode string; Format string \`xdrFormat\`; UseUpgradedAuth bool}`.
  `Transaction` is a base64 `TransactionEnvelope`. `ResourceConfig{InstructionLeeway uint64}`.
  Auth mode constants: `protocol.AuthModeEnforce`, `AuthModeRecord`, `AuthModeRecordAllowNonroot`.
  `UseUpgradedAuth` is marked **Deprecated/transitional** in the source (see risk X-05).
- `protocol.SimulateTransactionResponse{Error string; TransactionDataXDR string; EventsXDR []string; MinResourceFee int64; Results []SimulateHostFunctionResult; RestorePreamble *RestorePreamble; StateChanges []LedgerEntryChange; LatestLedger uint32}`.
  `SimulateHostFunctionResult{AuthXDR *[]string; ReturnValueXDR *string; ...}`.
  `RestorePreamble{TransactionDataXDR string; MinResourceFee int64}`.
  `Error != ""` means simulation failed (the other fields are not usable).
- `protocol.SendTransactionResponse{Status string; Hash string; ErrorResultXDR string; DiagnosticEventsXDR []string; LatestLedger uint32; LatestLedgerCloseTime int64}`.
  The status string values are **not** constants in `protocols/rpc`; they are in
  `github.com/stellar/go-stellar-sdk/protocols/stellarcore` (`package stellarcore`):
  `stellarcore.TXStatusPending` ("PENDING"), `TXStatusDuplicate` ("DUPLICATE"),
  `TXStatusTryAgainLater` ("TRY_AGAIN_LATER"), `TXStatusError` ("ERROR").
- `protocol.GetTransactionResponse{LatestLedger uint32; LatestLedgerCloseTime int64; OldestLedger uint32; OldestLedgerCloseTime int64; TransactionDetails (embedded); LedgerCloseTime int64}`
  with embedded `TransactionDetails{Status string; TransactionHash string; EnvelopeXDR, ResultXDR, ResultMetaXDR string; DiagnosticEventsXDR []string; Ledger uint32; FeeBump bool; ...}`.
  Status constants: `protocol.TransactionStatusSuccess`, `TransactionStatusFailed`, `TransactionStatusNotFound`.
- `protocol.GetLedgerEntriesRequest{Keys []string; Format string}` (keys are base64 `LedgerKey`);
  `protocol.GetLedgerEntriesResponse{Entries []LedgerEntryResult; LatestLedger uint32}`;
  `LedgerEntryResult{KeyXDR string; DataXDR string; LastModifiedLedger uint32 \`lastModifiedLedgerSeq\`; LiveUntilLedgerSeq *uint32; ...}`.
  **`DataXDR` decodes into `xdr.LedgerEntryData`, not `xdr.LedgerEntry`** (this is exactly what
  `LoadAccount` does: `var entry xdr.LedgerEntryData; xdr.SafeUnmarshalBase64(resp.Entries[0].DataXDR, &entry)`).

Behaviour of `PollTransaction*` (read in main.go):

- Loops `GetTransaction` with exponential backoff until `Status` is `SUCCESS` or `FAILED`.
  `NOT_FOUND` is treated as "keep polling".
- Returns **no error** for a `FAILED` transaction; the caller must inspect `.Status`.
- Ends only via `ctx` cancel/timeout (`MaxElapsedTime = 0`); on that path it returns a **zero
  response and an error**. So a timeout carries no information about the tx: this is exactly the
  "ambiguous" case and must go to `PENDING_RECONCILIATION`, never to a resend.
- A transport error from `GetTransaction` is `backoff.Permanent`: polling aborts on the first
  transport error. Our reconciler therefore must own its loop, not rely on `PollTransaction`.

### 1.2 Transaction building (`txnbuild`)

| Need | Symbol (file) |
| --- | --- |
| Contract-call op | `txnbuild.InvokeHostFunction{HostFunction xdr.HostFunction; Auth []xdr.SorobanAuthorizationEntry; SourceAccount string; Ext xdr.TransactionExt}` (invoke_host_function.go). Implements `txnbuild.Operation` and `txnbuild.SorobanOperation` (`BuildTransactionExt()` returns `Ext` unchanged) |
| Tx params | `txnbuild.TransactionParams{SourceAccount Account; IncrementSequenceNum bool; Operations []Operation; BaseFee int64; Memo Memo; Preconditions Preconditions}` |
| Build | `txnbuild.NewTransaction(params) (*Transaction, error)` |
| Account | `txnbuild.Account` interface (`GetAccountID`, `IncrementSequenceNumber`, `GetSequenceNumber`); `txnbuild.SimpleAccount{AccountID string; Sequence int64}`; `txnbuild.NewSimpleAccount(id, seq)` |
| Time bounds | `txnbuild.NewTimebounds(min, max int64)`, `NewTimeout(secs)` (uses wall clock), `NewInfiniteTimeout()`; a zero-value `TimeBounds` is **invalid** (`Validate` rejects values not built by a factory) |
| Ledger bounds | `txnbuild.Preconditions.LedgerBounds *txnbuild.LedgerBounds{MinLedger, MaxLedger uint32}` |
| Hash | `(*Transaction).Hash(network string) ([32]byte, error)`, `(*Transaction).HashHex(network string) (string, error)` — computed over the unsigned content, signatures do not change it |
| Sign (in-process) | `(*Transaction).Sign(network string, kps ...*keypair.Full) (*Transaction, error)` (hashes with `network.HashTransactionInEnvelope`, then `kp.SignDecorated(hash[:])`) |
| Sign (external) | `(*Transaction).AddSignatureDecorated(sigs ...xdr.DecoratedSignature)`, `AddSignatureBase64(network, publicKey, signature string)` |
| Serialize | `(*Transaction).Base64() (string, error)`, `ToXDR() xdr.TransactionEnvelope`, `txnbuild.TransactionFromXDR(b64 string) (*GenericTransaction, error)` |
| Fee bump | `txnbuild.NewFeeBumpTransaction(txnbuild.FeeBumpTransactionParams{Inner: ...})` (exists; not used in v1) |
| Restore | `txnbuild.RestoreFootprint{SourceAccount string; Ext xdr.TransactionExt}` |

Fee arithmetic inside `NewTransaction` (read in transaction.go): `Fee = BaseFee * len(Operations) + SorobanData.ResourceFee`
where `SorobanData` comes from the Soroban operation's `Ext`. `BaseFee` is the *inclusion* fee per op.
`MinBaseFee = 100`.

Network passphrases: `network.TestNetworkPassphrase` = `"Test SDF Network ; September 2015"`,
`network.PublicNetworkPassphrase` (package `github.com/stellar/go-stellar-sdk/network`).

Keys: `keypair.Full` methods `Address()`, `Hint() [4]byte`, `Sign([]byte)`, `SignDecorated([]byte) (xdr.DecoratedSignature, error)`,
`Seed()`; constructors `keypair.ParseFull(seed)`, `keypair.Random()`, `keypair.Parse`, `ParseAddress`.
`xdr.NewDecoratedSignature(sig []byte, hint [4]byte) xdr.DecoratedSignature`.

### 1.3 XDR helpers (`xdr`)

- `xdr.InvokeContractArgs{ContractAddress xdr.ScAddress; FunctionName xdr.ScSymbol; Args []xdr.ScVal}`.
- `xdr.HostFunction{Type: xdr.HostFunctionTypeHostFunctionTypeInvokeContract; InvokeContract: &args}`.
- `xdr.ScVal{Type xdr.ScValType; ...}` with pointer payloads, e.g. `Type: xdr.ScValTypeScvAddress, Address: &xdr.ScAddress{...}`;
  `Type: xdr.ScValTypeScvI128, I128: &xdr.Int128Parts{Hi, Lo}` (the SDK's own `NewPaymentToContract` builds these literals).
  Type constants confirmed: `ScValTypeScvBool, Void, Error, U32, I32, U64, I64, Timepoint, Duration, U128, I128, U256, I256, Bytes, String, Symbol, Vec, Map, Address, ContractInstance, LedgerKeyContractInstance, LedgerKeyNonce, ExecutableTag` (all prefixed `xdr.ScValTypeScv`).
  `xdr.NewScVal(aType, value)` also exists.
- Addresses: `xdr.ScAddress{Type; AccountId *AccountId; ContractId *ContractId; ...}` with
  `ScAddressTypeScAddressTypeAccount` / `...Contract`; account: `xdr.AddressToAccountId(g string)`;
  contract: `strkey.Decode(strkey.VersionByteContract, c)` then `copy(contractID[:], decoded)` into `xdr.ContractId` (a `[32]byte`-based `Hash`).
  `(xdr.ScAddress).String() (string, error)` renders back.
- Soroban data: `xdr.SorobanTransactionData{Ext SorobanTransactionDataExt; Resources SorobanResources; ResourceFee Int64}`,
  `xdr.SorobanResources{Footprint LedgerFootprint; Instructions, DiskReadBytes, WriteBytes Uint32}`,
  `xdr.TransactionExt{V int32; SorobanData *SorobanTransactionData}`, `xdr.SorobanAuthorizationEntry`.
- Decode/encode: `xdr.SafeUnmarshalBase64(data string, dest interface{}) error`, `xdr.MarshalBase64(v interface{}) (string, error)`.
- Credentials types present in v0.9.0: `SorobanCredentialsTypeSorobanCredentialsSourceAccount`, `...Address`,
  `...AddressV2`, `...AddressWithDelegates` (see X-05).
- Ledger key for a contract instance: `xdr.LedgerKey` via `(*LedgerKey).SetContractData(contract ScAddress, keyVal ScVal, keyDurability ContractDataDurability) error`
  with `keyVal = xdr.ScVal{Type: xdr.ScValTypeScvLedgerKeyContractInstance}` and
  `xdr.ContractDataDurabilityPersistent`. (`NewPaymentToContract` builds the same key as a literal.)
- Executable WASM hash: decoded `xdr.LedgerEntryData` has `Type xdr.LedgerEntryType` (`xdr.LedgerEntryTypeContractData`) and
  `ContractData *xdr.ContractDataEntry{Contract, Key, Durability, Val xdr.ScVal}`;
  `Val.Type == xdr.ScValTypeScvContractInstance` → `Val.Instance *xdr.ScContractInstance{Executable xdr.ContractExecutable; Storage *ScMap}`;
  `Executable.Type == xdr.ContractExecutableTypeContractExecutableWasm` → `Executable.WasmHash *xdr.Hash`.
  Other executable types exist (`...StellarAsset`, `...ExternalRef`) and must be rejected for a WASM-based registry entry.

### 1.4 What the SDK does NOT provide (verified by search)

`grep` for `MinResourceFee`, `Assemble`, `ApplySimulation` across the whole module finds **no helper**
that turns a `SimulateTransactionResponse` into a final transaction. (The public RPC docs also leave
the arithmetic unspecified, 2026-12-06.) The builder/simulator must do this by hand:

1. Build tx #1 with `InvokeHostFunction{HostFunction, SourceAccount}` and an **empty** `Auth`, `Ext` zero,
   `BaseFee = txnbuild.MinBaseFee` (or configured), time bounds from the injected clock. Serialize with `Base64()`.
2. `SimulateTransaction`. Fail on `resp.Error != ""`. If `resp.RestorePreamble != nil`: see X-06.
3. Decode `resp.TransactionDataXDR` with `xdr.SafeUnmarshalBase64` into `xdr.SorobanTransactionData`.
4. Decode every string in `*resp.Results[0].AuthXDR` into `xdr.SorobanAuthorizationEntry`. v1 requires
   **source-account credentials only** (`SorobanCredentialsTypeSorobanCredentialsSourceAccount`); any
   `Address*` credential means an extra signer is required, which v1 refuses (X-05).
5. Set resource fee: `data.ResourceFee` must cover `resp.MinResourceFee`. Rule adopted: set
   `data.ResourceFee = max(data.ResourceFee, resp.MinResourceFee) + margin` (margin configurable; default proposal 15%).
   **Unverified:** whether the RPC already fills `transactionData.resourceFee`. The rule is safe either way; confirm on testnet (X-04).
6. Build tx #2 with the same params plus `Auth`, and `Ext: xdr.TransactionExt{V: 1, SorobanData: &data}`.
   `NewTransaction` then computes `Fee = BaseFee + data.ResourceFee`.
   **The sequence number must be identical in tx #1 and tx #2.** Rule: pass `IncrementSequenceNum: false`
   and a fresh `&txnbuild.SimpleAccount{AccountID: src, Sequence: nextSeq}` where `nextSeq = chainSeq + 1`
   (`NewTransaction` then uses `GetSequenceNumber()` as-is; `SimpleAccount.IncrementSequenceNumber`
   mutates the struct, which is why a shared instance must not be reused across builds). Verified in
   `simple_account.go` and `NewTransaction`.
7. Hash it: `HashHex(passphrase)`. This is the hash that is persisted before submit.

---

## 2. Artifacts (`internal/contracts/artifacts`)

Another agent is writing this package right now. What exists at the time of writing:
`types.go` (`Snapshot`, `Network`, `Contract`, `HistoryEntry`, `UpgradeStrategy`, `HistoryUpgradeType`,
`HistoryReason`, limits `MaxSize`, `MaxDepth`, versions 1..2) and `errors.go` (sentinels + `IsRetryable`).
`Snapshot` is documented as "only ever produced by Parse". **`Parse`'s exact signature did not exist yet;
this file assumes the shape below** (flagged as D-01). Consumers depend only on these two interfaces so a
different concrete signature costs one adapter.

```go
package artifacts

// Reader returns the raw bytes of the artifact file. It does no parsing.
// Implementations: file reader (dev/demo), and later possibly an HTTP/git reader.
type Reader interface {
    // Read returns the current file content and a cheap change token
    // (mtime+size, or ETag) so the watcher can skip unchanged files.
    Read(ctx context.Context) (data []byte, token string, err error)
}

// Parser validates and decodes. It is pure: no I/O, no clock, no network.
// It enforces schema version <= MaxSupportedVersion, strict structure, size/depth limits,
// contract-id strkey checksum, 64-hex wasm hash. It returns *ParseError wrapping a sentinel.
type Parser interface {
    Parse(data []byte) (*Snapshot, error) // Snapshot.ContentHash = sha256 hex of data
}
```

Rules:
- Parse failure is **never** fatal to the process and never changes the active registry
  (`ErrTruncated`, `ErrEmptyInput` are the half-written-file signature: retry after debounce).
- `Snapshot.Contract(network, name)` and `.Network(name)` already return `ErrContractNotFound` /
  `ErrNetworkNotFound`; the "wrong network" check lives there.
- `artifacts.Snapshot` is the *file* view. It is not the registry's view (section 3). The two
  packages must not share a type named `Snapshot` in signatures without the package qualifier.

---

## 3. Registry (`internal/contracts/registry`)

Maps a **logical contract name** (e.g. `payment_vault`) on a **network** to the single **active
deployment**. Reads are lock-free against an immutable in-memory view; writes go through PostgreSQL
first (architecture.md, section 4).

```go
package registry

type DeploymentStatus string
const (
    StatusActive     DeploymentStatus = "ACTIVE"
    StatusSuperseded DeploymentStatus = "SUPERSEDED"
)

type ChangeKind string
const (
    ChangeInitial     ChangeKind = "INITIAL"      // first time this (network,name) is seen
    ChangeInPlace     ChangeKind = "IN_PLACE"     // same contract id, new wasm hash
    ChangeNewInstance ChangeKind = "NEW_INSTANCE" // different contract id
)

// Deployment is one immutable fact: "contract id X ran wasm hash H as logical name N on network K".
type Deployment struct {
    ID            string // uuid, stable
    Network       string
    Name          string // logical name
    ContractID    string // C... strkey
    WasmHash      string // 64 hex, verified on-chain at activation time
    Generation    int64  // monotonic per (Network, Name), starts at 1
    Change        ChangeKind
    StateContinuity bool // false for INITIAL/NEW_INSTANCE: previous state does not carry over
    Status        DeploymentStatus
    ArtifactHash  string // artifacts.Snapshot.ContentHash that produced it
    VerifiedLedger uint32 // ledger at which the on-chain wasm hash was checked
    ActivatedAt   time.Time
    SupersededAt  *time.Time
}

// View is an immutable, internally consistent picture of all active deployments.
// A View is never mutated after construction; replacing it is a pointer swap.
type View struct {
    Revision    int64 // monotonic, equals registry_revisions.revision in PostgreSQL
    Deployments map[Key]Deployment // active only
}
type Key struct{ Network, Name string }

type Registry interface {
    // Resolve is the only call execution/agents use to turn a name into a target.
    // It never touches the network or the database. ErrNotRegistered if absent.
    Resolve(ctx context.Context, network, name string) (Deployment, error)
    // Current returns the immutable view; callers that need several lookups to be mutually
    // consistent (e.g. an operation touching two contracts) take one View and use it throughout.
    Current() *View
    // History returns every deployment of (network, name), newest first. Reads PostgreSQL.
    History(ctx context.Context, network, name string) ([]Deployment, error)
}

// Activator is implemented by the registry and used only by the watcher (single writer).
type Activator interface {
    // Activate persists the candidate and swaps the View atomically. It re-checks that the
    // candidate was built against the current Revision (compare-and-swap) and fails with
    // ErrStaleCandidate otherwise. On any error the previous View stays active.
    Activate(ctx context.Context, c Candidate) (Activation, error)
}

type Candidate struct {
    Network, Name string
    ContractID, WasmHash string
    ArtifactHash string
    Change ChangeKind
    VerifiedLedger uint32
    BaseRevision int64 // Revision of the View this candidate was computed against
}
type Activation struct{ Deployment Deployment; NewRevision int64; Superseded *Deployment }

// Syncer keeps a process's in-memory View equal to PostgreSQL. API and worker both run one;
// only the worker runs the watcher. Redis, if present, only shortens the polling delay.
type Syncer interface {
    Run(ctx context.Context) error // polls registry_revisions; loads+swaps on change
}

var (
    ErrNotRegistered  = errors.New("registry: contract not registered")
    ErrStaleCandidate = errors.New("registry: candidate built against an outdated revision")
)
```

`internal/contracts/versions` holds the pure classification function used by the watcher:

```go
package versions

// Classify compares the active deployment (may be nil) with the artifact contract record.
// It looks only at (ContractID, WasmHash); History is advisory and cross-checked, see watcher.
func Classify(active *registry.Deployment, contractID, wasmHash string) (registry.ChangeKind, bool /*noop*/)
```

---

## 4. Watcher (`internal/contracts/watcher`)

Turns file changes into validated registry activations. One logical instance cluster-wide
(PostgreSQL advisory lock `registry_watcher`, held for the lifetime of the worker's watcher loop).

```go
package watcher

// ChainReader is the minimal on-chain surface the watcher needs. Production impl wraps
// rpcclient.Client (section 1.3); tests use a fake.
type ChainReader interface {
    // ExecutableWasmHash returns the hex wasm hash of the contract instance, the ledger it was read at,
    // and the instance entry's liveUntilLedgerSeq. Returns ErrInstanceNotFound if the ledger
    // entry is absent (never deployed OR archived: the two are indistinguishable here, see X-07)
    // and ErrNotWasmExecutable for StellarAsset / ExternalRef executables.
    ExecutableWasmHash(ctx context.Context, contractID string) (ExecutableInfo, error)
    Network(ctx context.Context) (passphrase string, err error) // protocol.GetNetworkResponse
}
type ExecutableInfo struct {
    WasmHash string
    Ledger   uint32
    LiveUntilLedger *uint32
}

type Watcher interface {
    // Run blocks until ctx is done. Detects changes (fsnotify + periodic poll as safety net),
    // debounces, then runs the pipeline in section "Validation pipeline" of architecture.md.
    Run(ctx context.Context) error
    // Reload forces one pipeline pass now (used by tests and an admin endpoint).
    Reload(ctx context.Context) (Report, error)
}

// Report is also persisted (audit) for every pass that finds a change.
type Report struct {
    ArtifactHash string
    Results []ContractResult
}
type ContractResult struct {
    Network, Name string
    Outcome   Outcome // Activated | NoChange | Rejected | Deferred
    Reason    string  // machine code, e.g. "ONCHAIN_HASH_MISMATCH", "HISTORY_CONTRADICTS_CHAIN"
    Change    registry.ChangeKind
}
```

`Deferred` = "artifact and chain disagree but the disagreement may be a race" (artifact written
before/after the upgrade tx lands): keep last-good, retry with backoff up to a bounded window, then
turn it into `Rejected` and raise an alert. Never activate on a mismatch.

---

## 5. Execution (`internal/execution/...`)

Pipeline per operation, all inside the **worker**:

```
Validate (policy+registry) -> Build -> Simulate -> Assemble -> Sign -> [persist tx hash] -> Submit -> Reconcile
```

Shared value types (`internal/execution` root, no I/O):

```go
type Call struct {                 // validated, resolved request
    Network    string
    Deployment registry.Deployment // pinned at validation time
    Method     string
    Args       []xdr.ScVal
    SourceKey  security.KeyRef     // logical key name; never key material
}
// package security (internal/security), so agents/policies can name a key without importing execution:
type KeyRef string

type PreparedTx struct {           // final, unsigned
    EnvelopeXDR  string            // base64, no signatures
    TxHash       string            // hex, over network passphrase
    SourceAccount string
    Sequence     int64
    MaxTime      int64             // unix seconds, from TimeBounds
    MaxLedger    uint32            // 0 if unused
    ResourceFee  int64
}
type SignedTx struct{ PreparedTx; SignedEnvelopeXDR string }
```

### 5.1 Builder / Simulator

```go
package builder
type Builder interface {
    // Build returns the *simulation input* (tx #1 of section 1.4). It must not hit the network
    // except through the injected SequenceSource.
    Build(ctx context.Context, c execution.Call, seq int64) (Unsigned, error)
}
type Unsigned struct{ EnvelopeXDR string; SourceAccount string; Sequence int64; MaxTime int64 }

// SequenceSource returns the *next usable* sequence number (chain value + 1).
// Implementation: rpcclient.LoadAccount(...).GetSequenceNumber() + 1, taken while the per-account
// in-flight lease is held (section 7, AccountLeaseRepo). Never cache it across leases.
type SequenceSource interface {
    NextSequence(ctx context.Context, account string) (int64, error)
}

package simulator
type Simulator interface {
    // Simulate runs SimulateTransaction and the manual assembly of section 1.4 (steps 2-7).
    // Pure function of (Unsigned, RPC response, config): deterministic for a given response.
    Simulate(ctx context.Context, u builder.Unsigned) (Result, error)
}
type Result struct {
    Prepared   execution.PreparedTx
    ReturnXDR  string   // base64 ScVal, may be empty
    MinResourceFee int64
    LatestLedger uint32
    Events     []string // diagnostic events, base64
}
var (
    ErrSimulationFailed = errors.New("simulator: simulation reported an error") // carries resp.Error text; Permanent
    ErrRestoreRequired  = errors.New("simulator: archived entries need RestoreFootprint") // Permanent in v1 (X-06)
    ErrExtraSignerNeeded = errors.New("simulator: non-source-account auth required")      // Permanent in v1 (X-05)
)
```

### 5.2 Signer (the only holder of key material)

```go
package signer
// Signer signs a transaction hash for a logical key. Implementations: FileSigner (dev/testnet,
// loads a secret from a mounted file or env at start), later KMS/HSM adapters.
type Signer interface {
    // PublicKey returns the G... address for the key ref. Used to set the tx source account.
    PublicKey(ctx context.Context, ref security.KeyRef) (string, error)
    // Sign independently re-validates req (section "Signer isolation" in architecture.md),
    // recomputes the hash from req.EnvelopeXDR and refuses if it differs from req.TxHash.
    Sign(ctx context.Context, req Request) (xdr.DecoratedSignature, error)
}
type Request struct {
    Key               security.KeyRef
    NetworkPassphrase string
    EnvelopeXDR       string // unsigned envelope, base64
    TxHash            string // expected hash, hex
    OperationID       string // for audit only
}
var ErrPolicyRefused = errors.New("signer: request refused by signing policy") // Permanent
```

Final signed envelope is assembled outside the signer with `(*txnbuild.Transaction).AddSignatureDecorated`
(`txnbuild.TransactionFromXDR` → `GenericTransaction.Transaction()`), so the signer never needs to
return, or even see, a mutable SDK transaction.

### 5.3 Submitter

```go
package submitter
type Outcome string
const (
    OutcomeAccepted       Outcome = "ACCEPTED"        // RPC status PENDING
    OutcomeDuplicate      Outcome = "DUPLICATE"       // RPC status DUPLICATE: already known; treat as accepted
    OutcomeTryAgainLater  Outcome = "TRY_AGAIN_LATER" // definitive "not queued"; same envelope may be re-sent
    OutcomeRejected       Outcome = "REJECTED"        // RPC status ERROR: definitive, tx not queued
    OutcomeAmbiguous      Outcome = "AMBIGUOUS"       // transport error / timeout / 5xx: may or may not have been queued
)
type Result struct {
    Outcome        Outcome
    TxHash         string // from RPC; MUST equal SignedTx.TxHash, otherwise treat as a bug and fail loudly
    ErrorResultXDR string // when Rejected; decode TransactionResult.Result.Code
    LatestLedger   uint32
    LatestLedgerCloseTime int64
}
type Submitter interface {
    // Submit performs exactly one sendTransaction call. It never loops and never retries by itself:
    // retry policy is decided by the caller from Outcome. A transport-level error is returned as
    // Result{Outcome: OutcomeAmbiguous} with a nil error; only programmer errors return error.
    Submit(ctx context.Context, tx execution.SignedTx) (Result, error)
}
```

### 5.4 Reconciler

```go
package reconciler
type Verdict string
const (
    VerdictConfirmed Verdict = "CONFIRMED" // getTransaction SUCCESS
    VerdictFailed    Verdict = "FAILED"    // getTransaction FAILED (included, failed on-chain; fee was charged)
    VerdictExpired   Verdict = "EXPIRED"   // NOT_FOUND AND provably can no longer be included (rule below)
    VerdictPending   Verdict = "PENDING"   // cannot decide yet; try again later
)
type Reconciler interface {
    // Check looks the hash up once. Pure read; no state change, no resend.
    Check(ctx context.Context, rec Record) (Verdict, Detail, error)
    // Run is the worker loop: claims operations in SUBMITTED-stale and PENDING_RECONCILIATION,
    // calls Check, and applies the resulting transition through storage.OperationRepo.Transition.
    Run(ctx context.Context) error
}
type Record struct {
    OperationID, TxHash string
    MaxTime   int64
    MaxLedger uint32
    SubmittedAfterLedger uint32 // latest ledger known at send time (retention-window check)
}
```

EXPIRED rule (all must hold, otherwise `VerdictPending`):
1. `GetTransaction` returned `NOT_FOUND`.
2. The tx can no longer be valid: `resp.LatestLedgerCloseTime > MaxTime + guard` (guard default 2 ledgers' worth, 10 s) **or** (`MaxLedger != 0` and `resp.LatestLedger > MaxLedger + 1`). The bounds used are the ones **persisted** with the tx, not recomputed.
3. The RPC retention window still covers the submission: `resp.OldestLedger <= SubmittedAfterLedger`. If the window already rolled past it, "NOT_FOUND" proves nothing: stay `PENDING` and alert (manual resolution via Horizon/archive is out of scope for v1, X-08).

### 5.5 Executor (orchestrates 5.1-5.4)

```go
package execution
type Executor interface {
    // RunOnce claims one runnable operation (FOR UPDATE SKIP LOCKED + claim lease) and drives it until
    // it must wait, is handed to the reconciler, or is terminal. Reports whether something was claimed.
    RunOnce(ctx context.Context) (bool, error)
    Run(ctx context.Context) error // loops RunOnce until ctx is done
}
```

**Deviation from the first draft (`Step(ctx, operationID)`)**, implemented in `internal/execution/executor`:

1. The unit of work is a *claimed* operation, not an id. Recovery depends on knowing who owns the claim:
   a worker that finds `SIGNING`, or `SUBMITTED` with no recorded send outcome, can only be looking at the
   leftovers of a dead worker (live ones hold the claim), and a bare `Step(id)` could not tell the two apart.
2. One call may perform several transitions. `SIMULATING -> SIGNING -> SUBMITTED` happens in a single call because
   the assembled transaction exists only in memory until the `SUBMITTED` commit (the schema's CHECK forbids a
   `tx_hash` in any state before `SUBMITTED`; persisting an unsent hash earlier would break rule 9.2.1).
   Each transition is still its own CAS with its own `operation_events` row.
3. Waiting is a claim lease, not a timer: after a transient error or `TRY_AGAIN_LATER` the executor extends
   its own claim by the back-off, so `ClaimNext` skips the row until then and a restart loses nothing.
4. The executor claims operations whose current attempt has send outcome `""`, `TRY_AGAIN_LATER`, `REJECTED`
   or `AMBIGUOUS`. `ACCEPTED` and `DUPLICATE` belong to the reconciler, as does `PENDING_RECONCILIATION`.

Recovery table (what a new owner does with what it finds):

| Found | Action | Why |
| --- | --- | --- |
| RECEIVED / VALIDATING / SIMULATING | redo the step | nothing left the system; the account lease is re-acquired by the same holder |
| SIGNING | `FAILED(SIGNING_INTERRUPTED)` | nothing was sent; the signed bytes were never persisted |
| SUBMITTED, outcome `""`, not committed by this call | `PENDING_RECONCILIATION(SEND_STATE_UNKNOWN)` | may or may not have reached the node; never send blind |
| SUBMITTED, outcome `AMBIGUOUS` | `PENDING_RECONCILIATION` | rule 9.2.2 |
| SUBMITTED, outcome `TRY_AGAIN_LATER` | re-send the stored envelope (budget `MaxResend`, before `max_time`) | rule 9.2.3 |
| SUBMITTED, outcome `REJECTED` | bad sequence and `attempt < MaxAttempts`: `SIMULATING`; else `FAILED(SEND_REJECTED)` | rule 9.2.4 |

The reconciler does not renew the account lease: a lease whose holder is `SUBMITTED` or `PENDING_RECONCILIATION`
is never taken over, whatever its expiry, so renewal would change nothing. Terminal transitions release it.

---

## 6. Resilience (`internal/resilience/...`)

```go
package retry
type Class int
const (
    Permanent Class = iota // do not retry
    Retryable              // safe to repeat the *same* idempotent step
    Ambiguous              // outcome unknown: caller must reconcile, never repeat a side-effecting step
)
type Classifier func(error) Class

type Policy struct {
    MaxAttempts int           // total tries, >= 1
    Initial     time.Duration
    Max         time.Duration
    Multiplier  float64       // e.g. 2.0
    Jitter      float64       // 0..1, "full jitter" fraction
    Overall     time.Duration // hard cap incl. waits; 0 = rely on ctx
}
// Do runs fn until success, Permanent, Ambiguous, attempts exhausted or ctx done.
// Ambiguous is returned immediately wrapped in *AmbiguousError so callers can errors.As it.
// Sleep uses the injected clock so tests do not wait.
func Do(ctx context.Context, clk clock.Clock, p Policy, classify Classifier, fn func(context.Context) error) error
```

Where each `Class` is used:
- Read-only RPC calls (`GetLedgerEntries`, `GetTransaction`, `SimulateTransaction`, `LoadAccount`): transport errors/5xx/429 = `Retryable`.
- `SendTransaction`: a transport error/timeout is **`Ambiguous`**, full stop. `TRY_AGAIN_LATER` is not an error, it is `OutcomeTryAgainLater`.
- Signing, DB CAS conflicts: DB serialization failure = `Retryable`, signer policy refusal = `Permanent`.

```go
package circuitbreaker
type State int // Closed, Open, HalfOpen
type Breaker interface {
    // Do runs fn if the breaker admits it; returns ErrOpen without calling fn when open.
    Do(ctx context.Context, fn func(context.Context) error) error
    State() State
}
var ErrOpen = errors.New("circuitbreaker: open")
```
One breaker per RPC endpoint, counting only `Retryable`-class infrastructure failures (not
simulation errors, not `Rejected`). `ErrOpen` is `Retryable` for *pre-submit* steps and is
**never** a reason to move a SUBMITTED / PENDING_RECONCILIATION operation to FAILED: the reconciler
just waits.

```go
package idempotency
// Store guards the *request-level* idempotency (API/agent side). Tx-level safety is the
// persisted tx hash + per-account lease, not this store.
type Store interface {
    // Begin atomically creates the record or returns the existing one. Backed by a UNIQUE
    // (principal, key) constraint in PostgreSQL; never by Redis.
    Begin(ctx context.Context, principal, key, fingerprint string) (Record, bool /*created*/, error)
    // Attach links the record to the operation created for it (same DB transaction as the operation insert).
    Attach(ctx context.Context, principal, key, operationID string) error
    Get(ctx context.Context, principal, key string) (Record, error)
}
type Record struct {
    Principal, Key, Fingerprint string
    OperationID string // empty until Attach
    CreatedAt   time.Time
}
var ErrFingerprintMismatch = errors.New("idempotency: key reused with a different request") // HTTP 409/422
```
`fingerprint` = hex SHA-256 over canonical JSON of (network, contract name, method, args, key ref).

**As built (T-003)** - where the final code differs from the sketch above:

- `retry.Retrier{Policy, Classify, Clock, Rand}.Do` is the primary form; `retry.Do` is a wrapper with the default random source.
  `Jitter` is the randomised *fraction* of each wait: the wait is uniform in `[d*(1-Jitter), d]`, so `1` is full jitter.
  Exhaustion returns `*retry.ExhaustedError{Attempts, Err}` (Unwrap gives the last error).
- `rpcguard` (`internal/resilience/rpcguard`) applies the policies at the ports: `Sequence`, `Simulator` and `Lookup`
  (getTransaction) retry through the breaker; `Submitter` has a breaker and **no retry**. Only transport-level failures
  count against the breaker (`CountsAsEndpointFailure`); simulation errors, hash mismatches, cancellations and
  definitive send answers do not.
- An open breaker is `Permanent` *inside* a retry loop (no sleeping for a breaker that stays open for tens of seconds); the caller
  waits on its own schedule. In the executor that is the claim-lease wait, so a pre-send operation just stays where it is.
  Before a send, an open breaker yields `OutcomeTryAgainLater` with no node call: literally "not sent", so re-sending the stored
  envelope later is allowed (rule 9.2.3). A `SUBMITTED`/`PENDING_RECONCILIATION` operation is never failed because of a breaker.
- Idempotency: `idempotency.Store` is exposed as `storage.Repos.Idempotency()` so `Begin`, `operations.Create` and `Attach` run in one
  database transaction (`intake.Service.Submit`). It adds `Complete` (immutable response snapshot), `Purge` and
  `ErrAlreadyAttached`. Expired records are replaced on `Begin`. The fingerprint also canonicalises the JSON of `args`.
- `recovery.Inspect` reports in-flight work at start-up; recovery itself is the claim protocol (section 5.5).

---

## 7. Storage repositories (`internal/storage`)

Interfaces live in `internal/storage` (consumer-friendly), implementations in `internal/storage/postgres`.
All methods take `ctx`; multi-step writes use `UnitOfWork`.

```go
package storage
type UnitOfWork interface {
    // WithTx runs fn in one PostgreSQL transaction (isolation READ COMMITTED + explicit CAS/row locks;
    // SERIALIZABLE is not required by any flow below). Rolls back on error or panic.
    WithTx(ctx context.Context, fn func(ctx context.Context, r Repos) error) error
    Repos() Repos // non-transactional handle
}
type Repos interface {
    Operations() OperationRepo
    Deployments() DeploymentRepo
    Idempotency() idempotency.Store
    Leases() AccountLeaseRepo
    Audit() AuditRepo
}

type OperationRepo interface {
    Create(ctx context.Context, op NewOperation) (Operation, error) // state RECEIVED
    Get(ctx context.Context, id string) (Operation, error)
    // Transition is compare-and-swap: UPDATE ... WHERE id=$1 AND state=$from. Returns ErrStateConflict
    // when the row is not in `from`. Appends an operation_events row in the same statement/tx.
    // It rejects (ErrIllegalTransition) any pair not in the table of section 9, in Go AND by CHECK/trigger.
    Transition(ctx context.Context, id string, from, to operation.State, d operation.Data) error
    // ClaimNext leases work with FOR UPDATE SKIP LOCKED; lease expiry makes crashed workers' work reclaimable.
    ClaimNext(ctx context.Context, states []operation.State, worker string, lease time.Duration) (*Operation, error)
    ListStale(ctx context.Context, state operation.State, olderThan time.Time, limit int) ([]Operation, error)
    List(ctx context.Context, f ListFilter) ([]Operation, error)
}

type DeploymentRepo interface {
    // Activate inserts the new row, supersedes the old active row and bumps registry_revisions,
    // all in the caller's transaction. Fails with ErrStaleRevision if BaseRevision != current.
    Activate(ctx context.Context, c registry.Candidate, now time.Time) (registry.Activation, error)
    LoadActive(ctx context.Context) (registry.View, error)
    CurrentRevision(ctx context.Context) (int64, error)
    History(ctx context.Context, network, name string) ([]registry.Deployment, error)
}

// AccountLeaseRepo serialises transactions per source account (sequence numbers).
type AccountLeaseRepo interface {
    // Acquire succeeds iff no live lease exists for the account. The holder is an operation id.
    Acquire(ctx context.Context, account, operationID string, ttl time.Duration) error
    // Release is called when the operation reaches a terminal state, or when it is proven that no
    // transaction with the leased sequence can still apply (EXPIRED / definitive rejection).
    Release(ctx context.Context, account, operationID string) error
    Renew(ctx context.Context, account, operationID string, ttl time.Duration) error
}

type AuditRepo interface {
    Append(ctx context.Context, e AuditEvent) error // append-only; no update/delete methods exist
}
```

`Operation` carries at least: `ID, State, Principal, IdempotencyKey, Network, DeploymentID, ContractID,
WasmHash (pinned), Method, ArgsJSON, KeyRef, Attempt int, TxHash, SignedEnvelopeXDR, SourceAccount,
Sequence, MaxTime, MaxLedger, ResultXDR, ErrorCode, ErrorDetail, CreatedAt, UpdatedAt, LeasedBy, LeaseUntil`.
Columns `tx_hash`, `signed_envelope_xdr`, `sequence`, `max_time`, `max_ledger` are **written exactly once**
(enforced by the SIGNING→SUBMITTED transition and a DB trigger rejecting later changes), see section 9.
The migrations agent owns the DDL; this list is the requirement.

---

## 8. Agent tool interface (`internal/agents/tools`, `internal/agents/policies`)

Agents (LLM-driven) never import `execution/*`. They get an `OperationGateway`, which can only
**create** and **read** operations and **read** the registry. Execution happens later, in the worker.

```go
package tools
type Risk int // RiskRead, RiskWrite (creates an on-chain operation)

type Tool interface {
    Name() string
    Description() string
    InputSchema() json.RawMessage // JSON Schema; validated before Execute
    Risk() Risk
    // Execute must be safe to call twice with the same Call.IdempotencyKey.
    Execute(ctx context.Context, call Call) (Result, error)
}
type Call struct {
    Principal      string // authenticated agent identity, set by the API layer, not by the model
    IdempotencyKey string // required for RiskWrite tools
    Input          json.RawMessage
}
type Result struct {
    Output json.RawMessage
    OperationID string // set when a write tool created an operation
}

// What a tool is allowed to touch.
type OperationGateway interface {
    Submit(ctx context.Context, principal, idemKey string, req OperationRequest) (OperationView, error)
    Get(ctx context.Context, principal, id string) (OperationView, error)
}
type RegistryReader interface { // subset of registry.Registry
    Resolve(ctx context.Context, network, name string) (registry.Deployment, error)
    History(ctx context.Context, network, name string) ([]registry.Deployment, error)
}
type OperationRequest struct {
    Network, ContractName, Method string
    Args json.RawMessage // typed JSON, converted to ScVal by execution/builder, not by the tool
}
```
`OperationRequest` has **no** key, account, fee, or contract-id field. The signing identity is chosen
server-side by `policies.Policy`:

```go
package policies
type Policy interface {
    // Evaluate decides whether principal may call method on contract name, and which KeyRef signs.
    // Deny by default; allowlist of (contract name, method) per principal; per-principal limits.
    Evaluate(ctx context.Context, principal string, req tools.OperationRequest) (Decision, error)
}
type Decision struct{ Allow bool; Key security.KeyRef; Reason string; Limits Limits }
```

Planned tool set (v1): `list_contracts` (R), `get_contract_history` (R), `get_operation` (R),
`invoke_contract` (W). Reads and the single write path all go through the same gateway.

---

## 9. Operation state machine (`internal/execution/operation`, new package)

States: `RECEIVED, VALIDATING, SIMULATING, SIGNING, SUBMITTED, PENDING_RECONCILIATION, CONFIRMED, FAILED, EXPIRED`.
Terminal: `CONFIRMED, FAILED, EXPIRED`.

Semantics:

| State | Meaning |
| --- | --- |
| RECEIVED | Row exists (created by API/agent gateway). Nothing validated. No tx exists. |
| VALIDATING | Worker owns it; checking policy, registry resolution, args. Pins `deployment_id/contract_id/wasm_hash`. |
| SIMULATING | Account lease held; tx built, simulating/assembling. Still no signature. |
| SIGNING | Signer is being asked. Still nothing has left the system. |
| SUBMITTED | **Committed in PostgreSQL BEFORE the `sendTransaction` call.** The final `tx_hash`, signed envelope, sequence and bounds are in the same commit. Means "may have been sent". |
| PENDING_RECONCILIATION | The send outcome is unknown or unconfirmed past a deadline. The reconciler owns it. |
| CONFIRMED | On-chain `SUCCESS`. |
| FAILED | Definitive failure: pre-send rejection, simulation error, policy/signer refusal, `getTransaction FAILED`, or `sendTransaction ERROR` that is not retryable. |
| EXPIRED | `NOT_FOUND` and proven unable to be included (reconciler rule 5.4). The operation is dead; nothing was applied. |

### 9.1 Valid transitions (everything else is illegal, enforced in Go and in the database)

| From | To | Guard / who |
| --- | --- | --- |
| RECEIVED | VALIDATING | worker claims |
| RECEIVED | FAILED | cancelled / rejected by policy before work |
| VALIDATING | SIMULATING | policy allow, deployment resolved and pinned, lease acquired |
| VALIDATING | FAILED | policy deny, unknown contract/method, bad args |
| SIMULATING | SIGNING | assembled `PreparedTx` with hash computed |
| SIMULATING | FAILED | `ErrSimulationFailed`, `ErrRestoreRequired`, `ErrExtraSignerNeeded`, pinned deployment no longer ACTIVE, retries exhausted |
| SIGNING | SUBMITTED | **requires** non-empty `tx_hash`, `signed_envelope_xdr`, `sequence`, `max_time`; persisted in the same commit |
| SIGNING | FAILED | `signer.ErrPolicyRefused`, signer unavailable after retries (nothing was ever sent) |
| SUBMITTED | CONFIRMED | `getTransaction` SUCCESS |
| SUBMITTED | FAILED | `getTransaction` FAILED; or `sendTransaction` returned `ERROR` that is not a bad-sequence retry |
| SUBMITTED | PENDING_RECONCILIATION | send outcome `AMBIGUOUS`, or send accepted but not resolved within `confirm_deadline`, or crash recovery found it stale |
| SUBMITTED | EXPIRED | `NOT_FOUND` + rule 5.4 satisfied |
| SUBMITTED | SIMULATING | **only** after a *definitive* `sendTransaction ERROR` with `tx_bad_seq` (response was received, tx was not queued) and `attempt < max_attempts`; `attempt` is incremented, old tx hash is kept in `operation_attempts`, a **new** sequence/hash is built |
| PENDING_RECONCILIATION | CONFIRMED / FAILED / EXPIRED | reconciler verdicts of 5.4 |

No transition leaves CONFIRMED, FAILED or EXPIRED. Staying in the same state (poll count, lease
renewal, `TRY_AGAIN_LATER` back-off) is a column update, not a transition, and is not an event.

### 9.2 Hard rules (tests must assert each one)

1. **Hash before send.** The call order is: build → simulate → assemble → compute hash → sign →
   `COMMIT(state=SUBMITTED, tx_hash, signed_envelope_xdr, sequence, bounds)` → `Submit`. `Submit` must be
   unreachable unless that commit succeeded. After the commit the five columns are immutable.
2. **A timeout (or any ambiguous outcome) after Submit never triggers resubmission.** Result:
   `SUBMITTED → PENDING_RECONCILIATION`. No code path may build, sign, or send anything for that
   operation while it is in PENDING_RECONCILIATION, except the verdict-driven transitions above.
3. **Resending is limited to the exact stored envelope, and only after a definitive "not queued"
   answer** (`TRY_AGAIN_LATER`), with back-off, before `max_time`. It is the same hash, so the network
   can apply it at most once. A timeout is not such an answer. This rule is *stricter than necessary*
   by design; see X-02 for the contradiction with the unqualified wording "never resubmit".
4. **A new transaction (new hash) for the same operation requires proof the previous one is dead**:
   a definitive `ERROR/tx_bad_seq` (SUBMITTED→SIMULATING) or `EXPIRED`. After `EXPIRED` the
   operation itself stays terminal; a new attempt is a *new operation* created by the caller
   with a new idempotency key (the agent/user decides), never an automatic one.
5. **Per-account lease.** One in-flight transaction per source account. Lease acquired entering
   SIMULATING, released on CONFIRMED / FAILED / EXPIRED (and on the bad-seq retry path before re-acquire).
   It is **kept** during PENDING_RECONCILIATION: another tx from that account would race the unresolved sequence.
6. **Pinned deployment.** The operation records `deployment_id/contract_id/wasm_hash` at VALIDATING.
   Entering SIGNING re-checks the deployment is still ACTIVE in the current registry View; if not →
   FAILED(`REGISTRY_CHANGED`). Once SUBMITTED the registry is never consulted again.
7. **Idempotent entry.** Same `(principal, idempotency_key)` + same fingerprint returns the existing
   operation; different fingerprint is `ErrFingerprintMismatch`.
8. Every transition writes an `operation_events` row (from, to, reason code, actor, time) in the same
   PostgreSQL transaction as the state change.

```go
package operation
type State string
const (
    Received State = "RECEIVED"; Validating State = "VALIDATING"; Simulating State = "SIMULATING"
    Signing State = "SIGNING"; Submitted State = "SUBMITTED"; PendingReconciliation State = "PENDING_RECONCILIATION"
    Confirmed State = "CONFIRMED"; Failed State = "FAILED"; Expired State = "EXPIRED"
)
func (s State) Terminal() bool
// CanTransition is the single source of truth for the table in 9.1; the SQL CHECK/trigger is generated
// from or tested against it.
func CanTransition(from, to State) bool
type Data struct { // what a transition may write; the repo rejects fields illegal for the target state
    ReasonCode string; Detail string
    TxHash, SignedEnvelopeXDR string; Sequence int64; MaxTime int64; MaxLedger uint32
    ResultXDR string
}
var (ErrIllegalTransition = errors.New("operation: illegal transition"); ErrStateConflict = errors.New("operation: state changed concurrently"))
```

---

## 9A. HTTP API and processes — as built (T-004)

Source of truth for the routes is `internal/api/openapi.json`, served at `GET /api/v1/openapi.json`;
`TestOpenAPIMatchesRoutes` fails when a route and the document disagree.

**Processes.**

| Binary | Holds a key | Does | Env it requires |
|---|---|---|---|
| `cmd/api` | no (its dependency graph has no signer, builder, simulator, submitter, executor, reconciler, `keypair` or `txnbuild`: `internal/api/arch_test.go`) | HTTP, intake, reads | database, `CONTRACTOPS_API_CLIENTS_FILE` |
| `cmd/worker` | yes, loaded once from a file or a named variable and registered under `CONTRACTOPS_SIGNER_KEY_REF` | registry watcher (cluster singleton by advisory lock), 2 executor loops, 1 reconciler loop, hourly idempotency purge | database, signer source |
| `cmd/migrate` | no | schema | database |
| `cmd/token` | no | creates a token (stdout, once) and its clients-file entry (stderr; SHA-256 only) | none |

`api healthcheck` probes the local `/api/v1/health` (distroless images have no curl).

**Clients file** (`CONTRACTOPS_API_CLIENTS_FILE`, mode 0600 or stricter, strict decoding, raw token fields rejected):
`{"clients":[{"id","token_sha256","key_ref","allow":[{"contract","methods":[...]}],"rate_per_minute","burst","admin"}]}`.
The caller never chooses `key_ref` or the network: both come from this file and the server config.
Allow is deny-by-default and is checked against the logical contract name, not a contract ID.

**Decision Q-02 (no answer from the user yet; recommendation applied).** `POST /operations` accepts
state-changing invocations only. Read-only calls (for example a balance) are not offered through the
API in v1, because the API process has no simulator by design. The evidence reads in the e2e are done
by a test helper that simulates directly. Revisit if the user wants reads.

**Rate limiting** is per process and in memory (courtesy only: the worker never trusts it for safety).
Redis is not used by v1.

**Error envelope.** Every non-2xx body is `{"error":{"code","message","correlation_id","details?"}}`.
Messages never echo arguments, tokens or SQL text.

## 10. Contradictions and risks raised by this design (not silently resolved)

IDs `X-nn` are architecture findings; `D-nn` are cross-agent dependencies. Also listed in the report.

- **X-01 State list has no "signed and persisted, not yet sent" state.** The required list
  (RECEIVED…EXPIRED) cannot express it. Resolved here by committing SUBMITTED *before* the RPC call
  and defining SUBMITTED as "may have been sent". Consequence: a crash between commit and send leaves
  a SUBMITTED row for a tx that was never sent; it resolves through PENDING_RECONCILIATION → EXPIRED
  (up to `TimeBounds` seconds of delay and a held account lease). Alternative (add an `ABOUT_TO_SUBMIT`
  state) was rejected to keep the required state list; the owner should confirm.
- **X-02 "Never resubmit" vs. re-sending the identical envelope.** Rule 3 permits re-sending the stored
  envelope after `TRY_AGAIN_LATER`. Is that "resubmission"? It cannot double-apply (same hash and sequence), but it
  contradicts a literal reading of the rule in `risks.md` R-07. If the owner wants the literal rule,
  delete rule 3; `TRY_AGAIN_LATER` then becomes FAILED-after-expiry.
- **X-03 `PollTransaction` is not usable as the reconciler** (aborts on first transport error; returns zero value on timeout). Own loop required (section 1.1).
- **X-04 Resource-fee arithmetic unverified.** SDK has no helper, docs don't specify. Rule 1.4(5) is conservative; needs a testnet test.
- **X-05 Auth credentials.** v1 handles only source-account credentials. v0.9.0 already contains
  `AddressV2` / `AddressWithDelegates` credential types and a deprecated `UseUpgradedAuth` request flag, so
  the simulation auth format may change under us. If `payment_vault` functions call `require_auth()` on an address
  other than the tx source, v1 cannot sign them. The V1 contract must be written so the admin/depositor
  is the tx source, or we need an auth-entry signing path (new `Signer` method).
- **X-06 `RestorePreamble` / archived entries.** v1 fails with `ErrRestoreRequired`. A testnet contract
  idle long enough can have its instance archived. A restore operation type is needed for resilience; unplanned.
- **X-07 Archived vs. absent instance.** `GetLedgerEntries` returns no entry in both cases; the
  watcher cannot tell "wrong contract id" from "archived instance".
- **X-08 RPC retention window (120960 ledgers ≈ 7 days on testnet, per phase0 report).** Outside it,
  `NOT_FOUND` proves nothing; operations stuck in PENDING_RECONCILIATION past it need manual resolution.
- **X-09 ABI is not in the artifact.** `caatinga.artifacts.json` carries no method list / arg types.
  Method and arg validation before simulation therefore needs another source (contract spec embedded in
  the WASM custom section, or a hand-written manifest per logical contract). Until decided, only
  simulation is authoritative. Needs a decision.
- **X-10 Dependency download.** `go.mod` of this repo is just `module contractops`. The SDK is in the
  module cache, but its transitive requirements (e.g. `github.com/creachadair/jrpc2`, `github.com/cenkalti/backoff/v4`)
  are **not** in `/home/kazemiya/go/pkg/mod`. The first `go mod tidy`/build needs network access.
- **X-11 `rpcclient` error types unverified.** `jrpc2` is not on disk, so which error value distinguishes
  a JSON-RPC server error from a transport failure was not read. The submitter's classification of
  `Ambiguous` must therefore default to **Ambiguous for any error that is not a clearly decoded RPC response**.
- **D-01 `artifacts.Parse` signature** assumed (section 2). Owner: artifacts agent.
- **D-02 New directory** `internal/execution/operation` (section 9).
- **D-03 Migrations agent** must implement the requirements in section 7 (unique `(principal, key)`, CAS-friendly
  `state`, write-once tx columns, `operation_events`, `operation_attempts`, `deployments`, `registry_revisions`, `account_leases`, append-only `audit_events`).
- **D-04 Config agent** must expose: RPC URL + `http.Client` timeout, network passphrase, fee margin, tx timeout seconds,
  `confirm_deadline`, retry policies, breaker thresholds, signer secret **file path** (never value), artifact path, debounce.
