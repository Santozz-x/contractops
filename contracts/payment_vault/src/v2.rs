//! payment_vault V2.
//!
//! Same external interface as V1 for initialize/deposit/withdraw/get_balance/version/upgrade,
//! plus a per-operation limit, pause/unpause and stricter input validation. The storage keys of
//! V1 (`store::DataKey`) are reused untouched; V2-only state lives under `ExtKey`, and every
//! V2-only key has a default so an instance upgraded from V1 works with no migration call.

use soroban_sdk::{
    contract, contracterror, contractevent, contractimpl, contracttype, token, Address, BytesN,
    ContractExecutable, Env,
};

use crate::{events, store};

pub const VERSION: u32 = 2;

/// Limit applied when the admin never called `set_max_amount` (including instances upgraded
/// from V1): 1,000,000 whole units of a 7-decimal asset, in base units.
pub const DEFAULT_MAX_AMOUNT: i128 = 10_000_000_000_000;

/// Stable error codes. 1..=5 are identical to V1; 6.. are new in V2. Never renumber.
#[contracterror]
#[derive(Copy, Clone, Debug, Eq, PartialEq, PartialOrd, Ord)]
#[repr(u32)]
pub enum Error {
    AlreadyInitialized = 1,
    NotInitialized = 2,
    InvalidAmount = 3,
    InsufficientBalance = 4,
    Overflow = 5,
    ContractPaused = 6,
    AmountExceedsLimit = 7,
    AlreadyPaused = 8,
    NotPaused = 9,
    InvalidAddress = 10,
    InvalidWasmHash = 11,
}

/// V2-only keys, kept apart from `store::DataKey` so V1's layout is never touched.
#[contracttype]
#[derive(Clone, Debug, Eq, PartialEq)]
enum ExtKey {
    /// `bool`, instance storage. Absent means not paused.
    Paused,
    /// `i128`, instance storage. Absent means `DEFAULT_MAX_AMOUNT`.
    MaxAmount,
}

#[contractevent(topics = ["paused"])]
pub struct Paused {
    #[topic]
    pub admin: Address,
}

#[contractevent(topics = ["unpaused"])]
pub struct Unpaused {
    #[topic]
    pub admin: Address,
}

#[contractevent(topics = ["max_amount"])]
pub struct MaxAmountChanged {
    #[topic]
    pub admin: Address,
    pub old_max: i128,
    pub new_max: i128,
}

#[contract]
pub struct PaymentVault;

#[contractimpl]
impl PaymentVault {
    /// One-shot setup. Requires the admin's own authorization. A second call fails with
    /// `AlreadyInitialized`. The vault's own address is rejected as admin or token.
    pub fn initialize(env: Env, admin: Address, token: Option<Address>) -> Result<(), Error> {
        if store::is_initialized(&env) {
            return Err(Error::AlreadyInitialized);
        }
        let this = env.current_contract_address();
        if admin == this || token.as_ref() == Some(&this) {
            return Err(Error::InvalidAddress);
        }
        admin.require_auth();
        store::write_admin(&env, &admin);
        if let Some(token) = &token {
            store::write_token(&env, token);
        }
        store::extend_instance(&env);
        events::Initialized { admin, token }.publish(&env);
        Ok(())
    }

    /// Credits `amount` to `account`. Rejected while paused, for non-positive amounts, for
    /// amounts above the configured limit and when `account` is the vault itself.
    pub fn deposit(env: Env, account: Address, amount: i128) -> Result<i128, Error> {
        validate_operation(&env, &account, amount)?;
        account.require_auth();
        let balance = store::read_balance(&env, &account)
            .checked_add(amount)
            .ok_or(Error::Overflow)?;
        store::write_balance(&env, &account, balance);
        if let Some(token) = store::read_token(&env) {
            token::Client::new(&env, &token).transfer(
                &account,
                env.current_contract_address(),
                &amount,
            );
        }
        store::extend_instance(&env);
        events::Deposit {
            account,
            amount,
            balance,
        }
        .publish(&env);
        Ok(balance)
    }

    /// Debits `amount` from `account`. Same validation as `deposit`, plus a balance check.
    pub fn withdraw(env: Env, account: Address, amount: i128) -> Result<i128, Error> {
        validate_operation(&env, &account, amount)?;
        account.require_auth();
        let balance = store::read_balance(&env, &account)
            .checked_sub(amount)
            .filter(|b| *b >= 0)
            .ok_or(Error::InsufficientBalance)?;
        store::write_balance(&env, &account, balance);
        if let Some(token) = store::read_token(&env) {
            token::Client::new(&env, &token).transfer(
                &env.current_contract_address(),
                &account,
                &amount,
            );
        }
        store::extend_instance(&env);
        events::Withdraw {
            account,
            amount,
            balance,
        }
        .publish(&env);
        Ok(balance)
    }

    /// Current balance of `account`. Works while paused.
    pub fn get_balance(env: Env, account: Address) -> i128 {
        store::extend_instance(&env);
        store::extend_balance(&env, &account);
        store::read_balance(&env, &account)
    }

    /// Contract version; V1 returns 1, V2 returns 2.
    pub fn version(env: Env) -> u32 {
        store::extend_instance(&env);
        VERSION
    }

    /// Admin-only in-place upgrade (name and argument fixed by the Caatinga CLI). Deliberately
    /// NOT blocked by pause: the admin must be able to ship a fix while the vault is paused.
    /// An all-zero hash is rejected before touching the deployer.
    pub fn upgrade(env: Env, new_wasm_hash: BytesN<32>) -> Result<(), Error> {
        let admin = store::read_admin(&env).ok_or(Error::NotInitialized)?;
        admin.require_auth();
        if new_wasm_hash == BytesN::from_array(&env, &[0u8; 32]) {
            return Err(Error::InvalidWasmHash);
        }
        env.deployer()
            .update_current_contract(ContractExecutable::Wasm(new_wasm_hash.clone()));
        store::extend_instance(&env);
        events::Upgrade {
            admin,
            new_wasm_hash,
        }
        .publish(&env);
        Ok(())
    }

    /// Admin-only. Sets the per-operation limit applied to deposit and withdraw. Must be > 0.
    pub fn set_max_amount(env: Env, new_max: i128) -> Result<(), Error> {
        let admin = require_admin(&env)?;
        if new_max <= 0 {
            return Err(Error::InvalidAmount);
        }
        let old_max = max_amount(&env);
        env.storage().instance().set(&ExtKey::MaxAmount, &new_max);
        store::extend_instance(&env);
        MaxAmountChanged {
            admin,
            old_max,
            new_max,
        }
        .publish(&env);
        Ok(())
    }

    /// Per-operation limit currently in force.
    pub fn get_max_amount(env: Env) -> i128 {
        store::extend_instance(&env);
        max_amount(&env)
    }

    /// Admin-only. Blocks deposit and withdraw until `unpause`. Reads and `upgrade` keep working.
    pub fn pause(env: Env) -> Result<(), Error> {
        let admin = require_admin(&env)?;
        if is_paused(&env) {
            return Err(Error::AlreadyPaused);
        }
        env.storage().instance().set(&ExtKey::Paused, &true);
        store::extend_instance(&env);
        Paused { admin }.publish(&env);
        Ok(())
    }

    /// Admin-only. Re-enables deposit and withdraw.
    pub fn unpause(env: Env) -> Result<(), Error> {
        let admin = require_admin(&env)?;
        if !is_paused(&env) {
            return Err(Error::NotPaused);
        }
        env.storage().instance().set(&ExtKey::Paused, &false);
        store::extend_instance(&env);
        Unpaused { admin }.publish(&env);
        Ok(())
    }

    /// Whether deposit/withdraw are currently blocked.
    pub fn is_paused(env: Env) -> bool {
        store::extend_instance(&env);
        is_paused(&env)
    }
}

/// Loads the admin and demands its authorization. There is no other path to admin powers.
fn require_admin(env: &Env) -> Result<Address, Error> {
    let admin = store::read_admin(env).ok_or(Error::NotInitialized)?;
    admin.require_auth();
    Ok(admin)
}

fn is_paused(env: &Env) -> bool {
    env.storage()
        .instance()
        .get(&ExtKey::Paused)
        .unwrap_or(false)
}

fn max_amount(env: &Env) -> i128 {
    env.storage()
        .instance()
        .get(&ExtKey::MaxAmount)
        .unwrap_or(DEFAULT_MAX_AMOUNT)
}

/// Checks shared by deposit and withdraw. Order matters for the error callers see:
/// initialized, not paused, sane address, positive amount, within limit.
fn validate_operation(env: &Env, account: &Address, amount: i128) -> Result<(), Error> {
    if !store::is_initialized(env) {
        return Err(Error::NotInitialized);
    }
    if is_paused(env) {
        return Err(Error::ContractPaused);
    }
    if *account == env.current_contract_address() {
        return Err(Error::InvalidAddress);
    }
    if amount <= 0 {
        return Err(Error::InvalidAmount);
    }
    if amount > max_amount(env) {
        return Err(Error::AmountExceedsLimit);
    }
    Ok(())
}
