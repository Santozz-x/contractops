//! Events emitted by both versions. Topic names are explicit so the indexer can rely on them.

use soroban_sdk::{contractevent, Address, BytesN};

#[contractevent(topics = ["initialized"])]
pub struct Initialized {
    #[topic]
    pub admin: Address,
    /// `None` when the vault runs in ledger-only mode (omitted from the data map).
    pub token: Option<Address>,
}

#[contractevent(topics = ["deposit"])]
pub struct Deposit {
    #[topic]
    pub account: Address,
    pub amount: i128,
    /// Balance of `account` after the operation.
    pub balance: i128,
}

#[contractevent(topics = ["withdraw"])]
pub struct Withdraw {
    #[topic]
    pub account: Address,
    pub amount: i128,
    /// Balance of `account` after the operation.
    pub balance: i128,
}

#[contractevent(topics = ["upgrade"])]
pub struct Upgrade {
    #[topic]
    pub admin: Address,
    pub new_wasm_hash: BytesN<32>,
}
