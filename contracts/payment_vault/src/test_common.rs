//! Tests that must pass for BOTH V1 and V2: this is the shared external interface contract.
//! Version-specific behavior lives in `test_v1.rs` and `test_v2.rs`.

extern crate std;

use soroban_sdk::{
    symbol_short,
    testutils::{
        storage::{Instance as _, Persistent as _},
        Address as _, AuthorizedFunction, AuthorizedInvocation, Events as _, Ledger as _, MockAuth,
        MockAuthInvoke,
    },
    token, Address, BytesN, Env, Event as _, IntoVal, Val, Vec,
};

use crate::{events, Error, PaymentVault, PaymentVaultClient};

pub struct Setup<'a> {
    pub env: Env,
    pub id: Address,
    pub client: PaymentVaultClient<'a>,
    pub admin: Address,
}

/// Registers the vault under test and initializes it in ledger-only mode.
pub fn setup<'a>() -> Setup<'a> {
    let env = Env::default();
    env.mock_all_auths();
    let id = env.register(PaymentVault, ());
    let client = PaymentVaultClient::new(&env, &id);
    let admin = Address::generate(&env);
    client.initialize(&admin, &None);
    Setup {
        env,
        id,
        client,
        admin,
    }
}

/// Registers a Stellar asset contract and a vault configured to custody it.
pub fn setup_with_token<'a>() -> (Setup<'a>, token::Client<'a>, token::StellarAssetClient<'a>) {
    let env = Env::default();
    env.mock_all_auths();
    let issuer = Address::generate(&env);
    let sac = env.register_stellar_asset_contract_v2(issuer);
    let id = env.register(PaymentVault, ());
    let client = PaymentVaultClient::new(&env, &id);
    let admin = Address::generate(&env);
    client.initialize(&admin, &Some(sac.address()));
    let tok = token::Client::new(&env, &sac.address());
    let sac_admin = token::StellarAssetClient::new(&env, &sac.address());
    (
        Setup {
            env,
            id,
            client,
            admin,
        },
        tok,
        sac_admin,
    )
}

/// Smallest module the host accepts as a contract: only the env-meta custom section.
/// Used to prove the real upgrade path swaps the executable.
pub fn minimal_wasm() -> std::vec::Vec<u8> {
    let mut w = std::vec![0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00];
    let name = b"contractenvmetav0";
    // ScEnvMetaEntry::InterfaceVersion { protocol: 30, pre_release: 0 } in XDR.
    let payload: [u8; 12] = [0, 0, 0, 0, 0, 0, 0, 30, 0, 0, 0, 0];
    let size = 1 + name.len() + payload.len();
    w.push(0x00);
    w.push(size as u8);
    w.push(name.len() as u8);
    w.extend_from_slice(name);
    w.extend_from_slice(&payload);
    w
}

#[test]
fn initialize_only_once() {
    let s = setup();
    let other = Address::generate(&s.env);
    assert_eq!(
        s.client.try_initialize(&other, &None),
        Err(Ok(Error::AlreadyInitialized))
    );
}

#[test]
fn initialize_requires_admin_authorization() {
    // No mock_all_auths: the admin never signed, so nobody can install it as admin.
    let env = Env::default();
    let id = env.register(PaymentVault, ());
    let client = PaymentVaultClient::new(&env, &id);
    let admin = Address::generate(&env);
    assert!(client.try_initialize(&admin, &None).is_err());
}

#[test]
fn initialize_publishes_event() {
    let env = Env::default();
    env.mock_all_auths();
    let id = env.register(PaymentVault, ());
    let client = PaymentVaultClient::new(&env, &id);
    let admin = Address::generate(&env);
    client.initialize(&admin, &None);
    assert_eq!(
        env.events().all().filter_by_contract(&id),
        std::vec![events::Initialized { admin, token: None }.to_xdr(&env, &id)]
    );
}

#[test]
fn operations_fail_before_initialize() {
    let env = Env::default();
    env.mock_all_auths();
    let id = env.register(PaymentVault, ());
    let client = PaymentVaultClient::new(&env, &id);
    let user = Address::generate(&env);
    assert_eq!(
        client.try_deposit(&user, &10),
        Err(Ok(Error::NotInitialized))
    );
    assert_eq!(
        client.try_withdraw(&user, &10),
        Err(Ok(Error::NotInitialized))
    );
    let hash = BytesN::from_array(&env, &[7u8; 32]);
    assert_eq!(client.try_upgrade(&hash), Err(Ok(Error::NotInitialized)));
    assert_eq!(client.get_balance(&user), 0);
}

#[test]
fn deposit_and_withdraw_ledger_mode() {
    let s = setup();
    let user = Address::generate(&s.env);
    assert_eq!(s.client.get_balance(&user), 0);
    assert_eq!(s.client.deposit(&user, &1_000), 1_000);
    assert_eq!(s.client.deposit(&user, &500), 1_500);
    assert_eq!(s.client.get_balance(&user), 1_500);
    assert_eq!(s.client.withdraw(&user, &400), 1_100);
    assert_eq!(s.client.get_balance(&user), 1_100);
    assert_eq!(s.client.withdraw(&user, &1_100), 0);
    assert_eq!(s.client.get_balance(&user), 0);
}

#[test]
fn balances_are_isolated_per_account() {
    let s = setup();
    let a = Address::generate(&s.env);
    let b = Address::generate(&s.env);
    s.client.deposit(&a, &100);
    s.client.deposit(&b, &7);
    assert_eq!(s.client.get_balance(&a), 100);
    assert_eq!(s.client.get_balance(&b), 7);
    assert_eq!(
        s.client.try_withdraw(&b, &8),
        Err(Ok(Error::InsufficientBalance))
    );
    assert_eq!(s.client.get_balance(&a), 100);
}

#[test]
fn rejects_non_positive_amounts() {
    let s = setup();
    let user = Address::generate(&s.env);
    for bad in [0i128, -1, i128::MIN] {
        assert_eq!(
            s.client.try_deposit(&user, &bad),
            Err(Ok(Error::InvalidAmount))
        );
        assert_eq!(
            s.client.try_withdraw(&user, &bad),
            Err(Ok(Error::InvalidAmount))
        );
    }
    assert_eq!(s.client.get_balance(&user), 0);
}

#[test]
fn withdraw_more_than_balance_fails() {
    let s = setup();
    let user = Address::generate(&s.env);
    assert_eq!(
        s.client.try_withdraw(&user, &1),
        Err(Ok(Error::InsufficientBalance))
    );
    s.client.deposit(&user, &10);
    assert_eq!(
        s.client.try_withdraw(&user, &11),
        Err(Ok(Error::InsufficientBalance))
    );
    assert_eq!(s.client.get_balance(&user), 10);
}

#[test]
fn deposit_records_depositor_authorization() {
    let s = setup();
    let user = Address::generate(&s.env);
    s.client.deposit(&user, &25);
    let args: Vec<Val> = (&user, 25i128).into_val(&s.env);
    assert_eq!(
        s.env.auths(),
        std::vec![(
            user.clone(),
            AuthorizedInvocation {
                function: AuthorizedFunction::Contract((
                    s.id.clone(),
                    symbol_short!("deposit"),
                    args
                )),
                sub_invocations: std::vec![],
            }
        )]
    );
}

#[test]
fn nobody_else_can_move_a_balance() {
    let s = setup();
    let victim = Address::generate(&s.env);
    let attacker = Address::generate(&s.env);
    s.client.deposit(&victim, &100);

    // The attacker signs, but the call names the victim's account: require_auth(victim) fails.
    let args: Vec<Val> = (&victim, 100i128).into_val(&s.env);
    let res = s
        .client
        .mock_auths(&[MockAuth {
            address: &attacker,
            invoke: &MockAuthInvoke {
                contract: &s.id,
                fn_name: "withdraw",
                args,
                sub_invokes: &[],
            },
        }])
        .try_withdraw(&victim, &100);
    assert!(res.is_err());
    assert_eq!(s.client.get_balance(&victim), 100);
}

#[test]
fn deposit_without_any_auth_fails() {
    let env = Env::default();
    env.mock_all_auths();
    let id = env.register(PaymentVault, ());
    let client = PaymentVaultClient::new(&env, &id);
    let admin = Address::generate(&env);
    client.initialize(&admin, &None);

    // A fresh Env copy of the same state without mocks cannot be built, so use an empty mock
    // list: it replaces mock_all_auths for this single call.
    let user = Address::generate(&env);
    let res = client.mock_auths(&[]).try_deposit(&user, &10);
    assert!(res.is_err());
    assert_eq!(client.get_balance(&user), 0);
}

#[test]
fn deposit_and_withdraw_publish_events() {
    let s = setup();
    let user = Address::generate(&s.env);
    s.client.deposit(&user, &300);
    assert_eq!(
        s.env.events().all().filter_by_contract(&s.id),
        std::vec![events::Deposit {
            account: user.clone(),
            amount: 300,
            balance: 300
        }
        .to_xdr(&s.env, &s.id)]
    );
    s.client.withdraw(&user, &100);
    assert_eq!(
        s.env.events().all().filter_by_contract(&s.id),
        std::vec![events::Withdraw {
            account: user,
            amount: 100,
            balance: 200
        }
        .to_xdr(&s.env, &s.id)]
    );
}

#[test]
fn token_mode_moves_real_tokens() {
    let (s, tok, sac) = setup_with_token();
    let user = Address::generate(&s.env);
    sac.mint(&user, &1_000);

    assert_eq!(s.client.deposit(&user, &600), 600);
    assert_eq!(tok.balance(&user), 400);
    assert_eq!(tok.balance(&s.id), 600);
    assert_eq!(s.client.get_balance(&user), 600);

    assert_eq!(s.client.withdraw(&user, &250), 350);
    assert_eq!(tok.balance(&user), 650);
    assert_eq!(tok.balance(&s.id), 350);
    assert_eq!(s.client.get_balance(&user), 350);
}

#[test]
fn token_mode_deposit_without_funds_leaves_no_credit() {
    let (s, tok, _sac) = setup_with_token();
    let user = Address::generate(&s.env);
    // The user holds no tokens: the transfer panics and the whole call rolls back.
    assert!(s.client.try_deposit(&user, &10).is_err());
    assert_eq!(s.client.get_balance(&user), 0);
    assert_eq!(tok.balance(&s.id), 0);
}

#[test]
fn token_mode_cannot_withdraw_what_was_not_deposited() {
    let (s, tok, sac) = setup_with_token();
    let rich = Address::generate(&s.env);
    let thief = Address::generate(&s.env);
    sac.mint(&rich, &1_000);
    s.client.deposit(&rich, &1_000);
    assert_eq!(
        s.client.try_withdraw(&thief, &1),
        Err(Ok(Error::InsufficientBalance))
    );
    assert_eq!(tok.balance(&s.id), 1_000);
}

#[test]
fn upgrade_is_admin_only() {
    let s = setup();
    let intruder = Address::generate(&s.env);
    // A hash that really exists on the ledger, so a rejection can only come from auth.
    let hash = s
        .env
        .deployer()
        .upload_contract_wasm(minimal_wasm().as_slice());
    let args: Vec<Val> = (&hash,).into_val(&s.env);
    // Only the intruder signs: the admin's require_auth must fail the call.
    let res = s
        .client
        .mock_auths(&[MockAuth {
            address: &intruder,
            invoke: &MockAuthInvoke {
                contract: &s.id,
                fn_name: "upgrade",
                args,
                sub_invokes: &[],
            },
        }])
        .try_upgrade(&hash);
    assert!(res.is_err());
    // The executable was not swapped.
    assert!(s.client.try_version().is_ok());
}

#[test]
fn upgrade_swaps_the_executable_and_keeps_state() {
    let s = setup();
    let user = Address::generate(&s.env);
    s.client.deposit(&user, &123);
    let hash = s
        .env
        .deployer()
        .upload_contract_wasm(minimal_wasm().as_slice());
    s.client.upgrade(&hash);

    // The admin, and only the admin, authorized exactly this call.
    let auths = s.env.auths();
    assert_eq!(auths.len(), 1);
    assert_eq!(auths[0].0, s.admin);

    // The upgrade event is published by the old code before the swap takes effect.
    assert_eq!(
        s.env.events().all().filter_by_contract(&s.id),
        std::vec![events::Upgrade {
            admin: s.admin.clone(),
            new_wasm_hash: hash
        }
        .to_xdr(&s.env, &s.id)]
    );
    // The executable is now the empty module: the vault entrypoints no longer exist.
    assert!(s.client.try_version().is_err());
    assert!(s.client.try_get_balance(&user).is_err());
    // Storage is untouched by the swap.
    s.env.as_contract(&s.id, || {
        assert_eq!(crate::store::read_balance(&s.env, &user), 123);
        assert_eq!(crate::store::read_admin(&s.env), Some(s.admin.clone()));
    });
}

// ---------------------------------------------------------------- auth model / TTL

/// Every address that must authorize a call has to be able to be the transaction source
/// account, so each call may require exactly ONE distinct address, sub-invocations included.
fn assert_single_signer(env: &Env, expected: &Address) {
    let auths = env.auths();
    assert_eq!(auths.len(), 1, "exactly one authorizing address per call");
    assert_eq!(&auths[0].0, expected);
}

#[test]
fn every_call_needs_a_single_signer_ledger_mode() {
    let s = setup();
    let user = Address::generate(&s.env);
    s.client.deposit(&user, &10);
    assert_single_signer(&s.env, &user);
    s.client.withdraw(&user, &5);
    assert_single_signer(&s.env, &user);
    let hash = s
        .env
        .deployer()
        .upload_contract_wasm(minimal_wasm().as_slice());
    s.client.upgrade(&hash);
    assert_single_signer(&s.env, &s.admin);
}

#[test]
fn every_call_needs_a_single_signer_token_mode() {
    let (s, _tok, sac) = setup_with_token();
    let user = Address::generate(&s.env);
    sac.mint(&user, &100);
    // The token transfer inside deposit is authorized by the same address (sub-invocation of
    // the same auth entry), so a source-account signature covers the whole call tree.
    s.client.deposit(&user, &60);
    assert_single_signer(&s.env, &user);
    assert_eq!(s.env.auths()[0].1.sub_invocations.len(), 1);
    // On withdraw the vault itself is the token sender: no extra signer needed.
    s.client.withdraw(&user, &60);
    assert_single_signer(&s.env, &user);
}

#[test]
fn initialize_needs_only_the_admin_signature() {
    let env = Env::default();
    env.mock_all_auths();
    let id = env.register(PaymentVault, ());
    let client = PaymentVaultClient::new(&env, &id);
    let admin = Address::generate(&env);
    let token = Address::generate(&env);
    client.initialize(&admin, &Some(token));
    assert_single_signer(&env, &admin);
}

fn ttl_of_balance(s: &Setup, user: &Address) -> u32 {
    s.env.as_contract(&s.id, || {
        s.env
            .storage()
            .persistent()
            .get_ttl(&crate::store::DataKey::Balance(user.clone()))
    })
}

fn ttl_of_instance(s: &Setup) -> u32 {
    s.env
        .as_contract(&s.id, || s.env.storage().instance().get_ttl())
}

fn age_ledgers(s: &Setup, days: u32) {
    s.env
        .ledger()
        .with_mut(|l| l.sequence_number += days * 17_280);
}

#[test]
fn state_changing_calls_extend_ttl() {
    let s = setup();
    let user = Address::generate(&s.env);
    s.client.deposit(&user, &100);
    let fresh = ttl_of_balance(&s, &user);
    assert_eq!(fresh, crate::store::TTL_EXTEND_TO);

    age_ledgers(&s, 25); // remaining TTL falls under the 7-day threshold
    assert!(ttl_of_balance(&s, &user) < crate::store::TTL_THRESHOLD);
    assert!(ttl_of_instance(&s) < crate::store::TTL_THRESHOLD);
    s.client.withdraw(&user, &10);
    assert_eq!(ttl_of_balance(&s, &user), crate::store::TTL_EXTEND_TO);
    assert_eq!(ttl_of_instance(&s), crate::store::TTL_EXTEND_TO);
}

#[test]
fn read_calls_also_extend_ttl() {
    let s = setup();
    let user = Address::generate(&s.env);
    s.client.deposit(&user, &100);
    age_ledgers(&s, 25);
    assert!(ttl_of_balance(&s, &user) < crate::store::TTL_THRESHOLD);

    assert_eq!(s.client.get_balance(&user), 100);
    assert_eq!(ttl_of_balance(&s, &user), crate::store::TTL_EXTEND_TO);
    assert_eq!(ttl_of_instance(&s), crate::store::TTL_EXTEND_TO);

    age_ledgers(&s, 25);
    s.client.version();
    assert_eq!(ttl_of_instance(&s), crate::store::TTL_EXTEND_TO);

    // Reading an account without an entry must not panic (nothing to extend).
    let nobody = Address::generate(&s.env);
    assert_eq!(s.client.get_balance(&nobody), 0);
}
