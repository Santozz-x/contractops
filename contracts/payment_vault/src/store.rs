//! Storage layout shared by V1 and V2.
//!
//! This module is the single source of truth for the keys V1 writes. V2 imports it unchanged,
//! so state written by V1 stays readable after an in-place upgrade. Rules for any future change:
//!
//! * never rename or remove a variant of [`DataKey`];
//! * never change the value type stored under an existing key;
//! * new keys go in a separate enum (see `ExtKey` in `v2.rs`), never into this one.
//!
//! Soroban encodes a `#[contracttype]` enum key as `Vec[Symbol(variant_name), ...fields]`,
//! so the variant *name* is what matters on-chain, not its position.

use soroban_sdk::{contracttype, Address, Env};

/// Ledger sizes assume ~5 s per ledger.
const DAY_IN_LEDGERS: u32 = 17_280;
/// Extend when the remaining TTL drops below this (7 days).
pub const TTL_THRESHOLD: u32 = 7 * DAY_IN_LEDGERS;
/// Extend to this TTL (30 days). Kept below the network max entry TTL on purpose.
pub const TTL_EXTEND_TO: u32 = 30 * DAY_IN_LEDGERS;

#[contracttype]
#[derive(Clone, Debug, Eq, PartialEq)]
pub enum DataKey {
    /// `Address` — instance storage. Presence of this key means "initialized".
    Admin,
    /// `Address` — instance storage. Absent when the vault runs in ledger-only mode.
    Token,
    /// `i128` — persistent storage, one entry per depositor. Absent means zero.
    Balance(Address),
}

/// Keeps both the contract instance (admin, token, V2 flags) and its code alive.
pub fn extend_instance(env: &Env) {
    env.storage()
        .instance()
        .extend_ttl(TTL_THRESHOLD, TTL_EXTEND_TO);
    env.deployer()
        .extend_ttl(env.current_contract_address(), TTL_THRESHOLD, TTL_EXTEND_TO);
}

pub fn is_initialized(env: &Env) -> bool {
    env.storage().instance().has(&DataKey::Admin)
}

pub fn read_admin(env: &Env) -> Option<Address> {
    env.storage().instance().get(&DataKey::Admin)
}

pub fn write_admin(env: &Env, admin: &Address) {
    env.storage().instance().set(&DataKey::Admin, admin);
}

pub fn read_token(env: &Env) -> Option<Address> {
    env.storage().instance().get(&DataKey::Token)
}

pub fn write_token(env: &Env, token: &Address) {
    env.storage().instance().set(&DataKey::Token, token);
}

pub fn read_balance(env: &Env, account: &Address) -> i128 {
    env.storage()
        .persistent()
        .get(&DataKey::Balance(account.clone()))
        .unwrap_or(0)
}

/// Writes the balance and refreshes its TTL. A zero balance removes the entry (no rent for
/// empty accounts); `read_balance` already treats a missing entry as zero.
pub fn write_balance(env: &Env, account: &Address, balance: i128) {
    let key = DataKey::Balance(account.clone());
    if balance == 0 {
        env.storage().persistent().remove(&key);
    } else {
        env.storage().persistent().set(&key, &balance);
        env.storage()
            .persistent()
            .extend_ttl(&key, TTL_THRESHOLD, TTL_EXTEND_TO);
    }
}

/// Refreshes the TTL of an existing balance entry without changing it. No-op when the account
/// has no entry (extending a missing key would panic).
pub fn extend_balance(env: &Env, account: &Address) {
    let key = DataKey::Balance(account.clone());
    if env.storage().persistent().has(&key) {
        env.storage()
            .persistent()
            .extend_ttl(&key, TTL_THRESHOLD, TTL_EXTEND_TO);
    }
}
