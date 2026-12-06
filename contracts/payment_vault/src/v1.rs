//! payment_vault V1.
//!
//! Optional token custody: when `initialize` receives a token address, deposits and withdrawals
//! move that token between the depositor and the vault. When it receives `None`, the vault is a
//! pure internal ledger (no asset moves) and is meant for demos only. See README.md.

use soroban_sdk::{
    contract, contracterror, contractimpl, token, Address, BytesN, ContractExecutable, Env,
};

use crate::{events, store};

pub const VERSION: u32 = 1;

/// Stable error codes. Never renumber; only append. V2 keeps 1..=5 and adds more.
#[contracterror]
#[derive(Copy, Clone, Debug, Eq, PartialEq, PartialOrd, Ord)]
#[repr(u32)]
pub enum Error {
    AlreadyInitialized = 1,
    NotInitialized = 2,
    InvalidAmount = 3,
    InsufficientBalance = 4,
    Overflow = 5,
}

#[contract]
pub struct PaymentVault;

#[contractimpl]
impl PaymentVault {
    /// One-shot setup. Requires the admin's own authorization, so nobody can install an admin
    /// that did not sign. A second call fails with `AlreadyInitialized`.
    pub fn initialize(env: Env, admin: Address, token: Option<Address>) -> Result<(), Error> {
        if store::is_initialized(&env) {
            return Err(Error::AlreadyInitialized);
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

    /// Credits `amount` to `account`. The account must authorize. With a token configured, the
    /// token is pulled from the account into the vault.
    pub fn deposit(env: Env, account: Address, amount: i128) -> Result<i128, Error> {
        require_initialized(&env)?;
        account.require_auth();
        if amount <= 0 {
            return Err(Error::InvalidAmount);
        }
        let balance = store::read_balance(&env, &account)
            .checked_add(amount)
            .ok_or(Error::Overflow)?;
        // Effects before interactions: write state, then call the token.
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

    /// Debits `amount` from `account` (which must authorize) and, with a token configured, pays
    /// the token back to the same account.
    pub fn withdraw(env: Env, account: Address, amount: i128) -> Result<i128, Error> {
        require_initialized(&env)?;
        account.require_auth();
        if amount <= 0 {
            return Err(Error::InvalidAmount);
        }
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

    /// Current balance of `account` (zero when it never deposited). Read-only.
    pub fn get_balance(env: Env, account: Address) -> i128 {
        store::extend_instance(&env);
        store::extend_balance(&env, &account);
        store::read_balance(&env, &account)
    }

    /// Contract version, a plain integer so the backend can compare it.
    pub fn version(env: Env) -> u32 {
        store::extend_instance(&env);
        VERSION
    }

    /// Admin-only in-place upgrade. The method and argument names are fixed: the Caatinga CLI
    /// calls `upgrade --new_wasm_hash <hash>`. The WASM must already be uploaded to the network.
    pub fn upgrade(env: Env, new_wasm_hash: BytesN<32>) -> Result<(), Error> {
        let admin = store::read_admin(&env).ok_or(Error::NotInitialized)?;
        admin.require_auth();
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
}

fn require_initialized(env: &Env) -> Result<(), Error> {
    if store::is_initialized(env) {
        Ok(())
    } else {
        Err(Error::NotInitialized)
    }
}
