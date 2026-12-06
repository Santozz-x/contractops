# payment_vault

Soroban contract used by ContractOps to demo an in-place upgrade (V1 -> V2) driven by the
Caatinga CLI. One crate, two WASM artifacts.

| Version | How to build | `version()` |
| --- | --- | --- |
| V1 | default features | `1` |
| V2 | `--features v2` | `2` |

## Design decision: real token custody, optional

`initialize(admin, token?)` takes an optional token (any SEP-41 contract, including a Stellar
asset contract):

* **`token = Some(addr)`**: `deposit` pulls the token from the depositor into the vault,
  `withdraw` pays it back. The internal balance is the depositor's claim on that custody. Tested
  against a real Stellar asset contract (`register_stellar_asset_contract_v2`).
* **`token = None`**: pure internal ledger. No asset moves; balances are bookkeeping only, protected
  by `require_auth` on the depositor. This is a demo mode and must not be described as holding
  funds. Use it when the demo does not want to fund accounts with a token.

Why both: the ledger mode keeps the upgrade demo cheap (no token deploy/mint), while the token
mode shows the contract is a real vault and gives V2's limit and pause something meaningful to
guard. The mode is chosen once at `initialize` and survives the upgrade.

State is updated before the token call (checks-effects-interactions) and a failed token transfer
rolls the whole invocation back (tested: no credit without funds).

## Interface

Shared by V1 and V2 (same names, argument names and types):

| Function | Auth | Notes |
| --- | --- | --- |
| `initialize(admin, token: Option<Address>)` | `admin` | once only (`AlreadyInitialized`) |
| `deposit(account, amount: i128) -> i128` | `account` | returns the new balance |
| `withdraw(account, amount: i128) -> i128` | `account` | debits and pays the same account |
| `get_balance(account) -> i128` | none | 0 for unknown accounts |
| `version() -> u32` | none | 1 or 2 |
| `upgrade(new_wasm_hash: BytesN<32>)` | stored admin | name and argument fixed by the Caatinga CLI |

V2 only:

| Function | Auth | Notes |
| --- | --- | --- |
| `set_max_amount(new_max)` / `get_max_amount()` | admin / none | per-operation cap for deposit and withdraw, must be > 0. Default `DEFAULT_MAX_AMOUNT` = 10_000_000_000_000 when never set (also for instances upgraded from V1) |
| `pause()` / `unpause()` / `is_paused()` | admin / admin / none | paused: deposit and withdraw fail with `ContractPaused`; reads and `upgrade` keep working |
| extra validation | | the vault's own address is rejected as account, admin or token; `upgrade` rejects an all-zero hash |

### Errors (`#[contracterror]`, never renumber, only append)

| Code | Name | V1 | V2 |
| --- | --- | --- | --- |
| 1 | AlreadyInitialized | yes | yes |
| 2 | NotInitialized | yes | yes |
| 3 | InvalidAmount | yes | yes |
| 4 | InsufficientBalance | yes | yes |
| 5 | Overflow | yes | yes |
| 6 | ContractPaused | | yes |
| 7 | AmountExceedsLimit | | yes |
| 8 | AlreadyPaused | | yes |
| 9 | NotPaused | | yes |
| 10 | InvalidAddress | | yes |
| 11 | InvalidWasmHash | | yes |

Failed authorization is not a contract error: the host rejects the call before the contract
returns a code.

### Events

Topic 0 is the event name, topic 1 the principal address; data is a map.
`initialized`, `deposit`, `withdraw`, `upgrade` (V1 and V2); `paused`, `unpaused`, `max_amount`
(V2). `deposit`/`withdraw` data: `amount`, `balance` (after).

## Auth model

The backend signer v1 supports only source-account credentials, so the contract is built so that
**every `require_auth` address can be the transaction source account**:

* Each entrypoint requires exactly one distinct address: `initialize`, `upgrade`, `pause`,
  `unpause`, `set_max_amount` require the admin; `deposit` and `withdraw` require the account.
  There is no flow where two different addresses must sign. Tests
  (`every_call_needs_a_single_signer_*`) assert exactly one authorizing address per call.
* In token mode the token `transfer` made by `deposit` is authorized by that same account
  (sub-invocation of the same auth entry, so a source-account signature covers the whole tree).
  On `withdraw` the vault is the sender, so nothing extra is needed.
* No admin bypass: admin powers exist only behind `admin.require_auth()` against the stored admin.
  The admin cannot move a depositor's balance.
* Operationally: submit `initialize` / `upgrade` / admin calls with the admin account as the
  transaction source, and `deposit` / `withdraw` with the depositor as the source.

### TTL behaviour

An archived instance or balance makes the operation fail, so every entrypoint extends TTL
(threshold 7 days, extend to 30 days, below the network max):

* every call extends the contract instance and its code; state-changing calls also extend the
  touched balance entry; `get_balance` extends the account's balance entry when it exists;
* `get_balance`, `version`, `is_paused` and `get_max_amount` therefore write ledger state. A
  simulation only reports the footprint and does not persist the extension; to actually refresh
  TTL the call has to be submitted as a transaction (costs a fee);
* the contract cannot undo archival that already happened: an archived entry needs a
  `RestoreFootprint` operation first. A call that fails does not persist its extension.

## Storage layout and V1 -> V2 compatibility

`src/store.rs` is the only place that defines V1 keys and both versions import it:

| Key | Storage | Value |
| --- | --- | --- |
| `Admin` | instance | `Address` (presence = initialized) |
| `Token` | instance | `Address` (absent in ledger mode) |
| `Balance(Address)` | persistent | `i128` (absent = 0; removed when it reaches 0) |

V2 adds `Paused` (bool) and `MaxAmount` (i128) under a separate private enum, both with defaults
when absent, so **no migration call is needed after upgrading**. Rules: never rename or remove
a `DataKey` variant (on chain the variant *name* is the key), never change a value type, put new
keys in a new enum.

### How the compatibility is proven (native tests)

A native test cannot hot-swap code. The tests model what the upgrade does on chain, same
contract address and storage with different code:

* The real V1 source is compiled into the V2 test build as `legacy_v1` (test-only, via
  `#[path = "v1.rs"]`). V1 deposits and initializes; V2 code then runs on that same address
  (`env.as_contract`) and reads the balances, pauses with V1's admin, and withdraws real tokens
  from custody that V1 created (ledger and token modes).
* `v1_wire_format_keys_are_read_by_v2` writes the keys by hand in the on-chain shape
  (`Vec[Symbol("Balance"), address]`), independent of the Rust enum, so a renamed variant fails.
* `upgrade_swaps_the_executable_and_keeps_state` runs the real `upgrade` entrypoint with the host
  (uploads a minimal valid WASM, calls `upgrade`, checks the executable changed and storage is
  intact).

What is **not** proven: a real V1 WASM actually upgraded to a real V2 WASM on a network.

## Building each version

`stellar contract build` writes `target/wasm32v1-none/release/payment_vault.wasm` for both
versions, so the second build overwrites the first. Copy the artifact right after each build.
Always pass `--locked` (the committed `Cargo.lock` pins every dependency).

```sh
cd contracts/payment_vault

# V1
stellar contract build --locked
cp target/wasm32v1-none/release/payment_vault.wasm /tmp/payment_vault_v1.wasm

# V2
stellar contract build --locked --features v2
cp target/wasm32v1-none/release/payment_vault.wasm /tmp/payment_vault_v2.wasm
```

Requires the `wasm32v1-none` rust target and the Stellar CLI. Neither was available when this
was written, so **no WASM was built or deployed**.

With Caatinga: keep one contract entry (same name and path, `contracts/payment_vault`) and select
the version with `buildFeatures` in `caatinga.config.ts`: leave it empty for V1, set
`buildFeatures: ["v2"]` before `ctg upgrade`, which rebuilds the same path. The config is owned
elsewhere and is not edited here.

## Tests

```sh
cargo test --locked           # V1: 26 tests
cargo test --locked --features v2   # V2: 41 tests (the 22 shared ones plus V2-only and compat)
cargo clippy --all-targets -- -D warnings
cargo clippy --all-targets --features v2 -- -D warnings
```

`test_snapshots/` is written by the SDK during tests and is git-ignored.
