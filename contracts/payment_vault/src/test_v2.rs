//! V2-only tests, including the V1 -> V2 state-compatibility proof.

extern crate std;

use soroban_sdk::{
    testutils::{Address as _, Events as _, MockAuth, MockAuthInvoke},
    token, Address, BytesN, Env, Event as _, IntoVal, Symbol, Val, Vec,
};

use super::test_common::{minimal_wasm, setup, setup_with_token};
use crate::{
    legacy_v1, Error, MaxAmountChanged, Paused, PaymentVault, PaymentVaultClient, Unpaused,
    DEFAULT_MAX_AMOUNT, VERSION,
};

// ---------------------------------------------------------------- basics

#[test]
fn version_is_two_and_differs_from_v1() {
    let s = setup();
    assert_eq!(s.client.version(), 2);
    assert_eq!(VERSION, 2);
    assert_ne!(VERSION, legacy_v1::VERSION);
}

#[test]
fn error_codes_are_stable_and_superset_of_v1() {
    // Shared codes must keep their V1 numbers: callers match on them across the upgrade.
    assert_eq!(
        Error::AlreadyInitialized as u32,
        legacy_v1::Error::AlreadyInitialized as u32
    );
    assert_eq!(
        Error::NotInitialized as u32,
        legacy_v1::Error::NotInitialized as u32
    );
    assert_eq!(
        Error::InvalidAmount as u32,
        legacy_v1::Error::InvalidAmount as u32
    );
    assert_eq!(
        Error::InsufficientBalance as u32,
        legacy_v1::Error::InsufficientBalance as u32
    );
    assert_eq!(Error::Overflow as u32, legacy_v1::Error::Overflow as u32);
    // New in V2, pinned.
    assert_eq!(Error::ContractPaused as u32, 6);
    assert_eq!(Error::AmountExceedsLimit as u32, 7);
    assert_eq!(Error::AlreadyPaused as u32, 8);
    assert_eq!(Error::NotPaused as u32, 9);
    assert_eq!(Error::InvalidAddress as u32, 10);
    assert_eq!(Error::InvalidWasmHash as u32, 11);
}

#[test]
fn addition_overflow_is_an_error_not_a_wrap() {
    let s = setup();
    let user = Address::generate(&s.env);
    s.client.set_max_amount(&i128::MAX);
    s.client.deposit(&user, &i128::MAX);
    assert_eq!(s.client.try_deposit(&user, &1), Err(Ok(Error::Overflow)));
    assert_eq!(s.client.get_balance(&user), i128::MAX);
}

// ---------------------------------------------------------------- limit

#[test]
fn default_limit_applies_without_configuration() {
    let s = setup();
    let user = Address::generate(&s.env);
    assert_eq!(s.client.get_max_amount(), DEFAULT_MAX_AMOUNT);
    s.client.deposit(&user, &DEFAULT_MAX_AMOUNT);
    assert_eq!(
        s.client.try_deposit(&user, &(DEFAULT_MAX_AMOUNT + 1)),
        Err(Ok(Error::AmountExceedsLimit))
    );
}

#[test]
fn limit_applies_to_each_operation_and_boundary_is_inclusive() {
    let s = setup();
    let user = Address::generate(&s.env);
    s.client.set_max_amount(&1_000);
    assert_eq!(s.client.get_max_amount(), 1_000);

    assert_eq!(s.client.deposit(&user, &1_000), 1_000);
    assert_eq!(
        s.client.try_deposit(&user, &1_001),
        Err(Ok(Error::AmountExceedsLimit))
    );
    // The limit is per operation, not per balance: a second deposit is fine.
    assert_eq!(s.client.deposit(&user, &1_000), 2_000);
    assert_eq!(
        s.client.try_withdraw(&user, &1_001),
        Err(Ok(Error::AmountExceedsLimit))
    );
    assert_eq!(s.client.withdraw(&user, &1_000), 1_000);
    assert_eq!(s.client.get_balance(&user), 1_000);
}

#[test]
fn lowering_the_limit_keeps_existing_balances_withdrawable_in_chunks() {
    let s = setup();
    let user = Address::generate(&s.env);
    s.client.deposit(&user, &900);
    s.client.set_max_amount(&300);
    assert_eq!(
        s.client.try_withdraw(&user, &900),
        Err(Ok(Error::AmountExceedsLimit))
    );
    s.client.withdraw(&user, &300);
    s.client.withdraw(&user, &300);
    s.client.withdraw(&user, &300);
    assert_eq!(s.client.get_balance(&user), 0);
}

#[test]
fn set_max_amount_rejects_non_positive_and_publishes_event() {
    let s = setup();
    assert_eq!(
        s.client.try_set_max_amount(&0),
        Err(Ok(Error::InvalidAmount))
    );
    assert_eq!(
        s.client.try_set_max_amount(&-5),
        Err(Ok(Error::InvalidAmount))
    );
    assert_eq!(s.client.get_max_amount(), DEFAULT_MAX_AMOUNT);

    s.client.set_max_amount(&42);
    assert_eq!(
        s.env.events().all().filter_by_contract(&s.id),
        std::vec![MaxAmountChanged {
            admin: s.admin.clone(),
            old_max: DEFAULT_MAX_AMOUNT,
            new_max: 42
        }
        .to_xdr(&s.env, &s.id)]
    );
}

// ---------------------------------------------------------------- pause

#[test]
fn pause_blocks_deposit_and_withdraw_but_not_reads() {
    let s = setup();
    let user = Address::generate(&s.env);
    s.client.deposit(&user, &100);
    assert!(!s.client.is_paused());

    s.client.pause();
    assert!(s.client.is_paused());
    assert_eq!(
        s.client.try_deposit(&user, &1),
        Err(Ok(Error::ContractPaused))
    );
    assert_eq!(
        s.client.try_withdraw(&user, &1),
        Err(Ok(Error::ContractPaused))
    );
    // Reads still work.
    assert_eq!(s.client.get_balance(&user), 100);
    assert_eq!(s.client.version(), 2);
    assert_eq!(s.client.get_max_amount(), DEFAULT_MAX_AMOUNT);

    s.client.unpause();
    assert!(!s.client.is_paused());
    assert_eq!(s.client.deposit(&user, &1), 101);
    assert_eq!(s.client.withdraw(&user, &101), 0);
}

#[test]
fn pause_and_unpause_are_strict_and_publish_events() {
    let s = setup();
    assert_eq!(s.client.try_unpause(), Err(Ok(Error::NotPaused)));
    s.client.pause();
    assert_eq!(
        s.env.events().all().filter_by_contract(&s.id),
        std::vec![Paused {
            admin: s.admin.clone()
        }
        .to_xdr(&s.env, &s.id)]
    );
    assert_eq!(s.client.try_pause(), Err(Ok(Error::AlreadyPaused)));
    s.client.unpause();
    assert_eq!(
        s.env.events().all().filter_by_contract(&s.id),
        std::vec![Unpaused {
            admin: s.admin.clone()
        }
        .to_xdr(&s.env, &s.id)]
    );
}

#[test]
fn only_admin_can_pause_unpause_and_set_limit() {
    let s = setup();
    let intruder = Address::generate(&s.env);

    // Only the intruder signs each call; the admin's require_auth must fail it.
    macro_rules! as_intruder {
        ($fn_name:expr, $args:expr) => {
            [MockAuth {
                address: &intruder,
                invoke: &MockAuthInvoke {
                    contract: &s.id,
                    fn_name: $fn_name,
                    args: $args,
                    sub_invokes: &[],
                },
            }]
        };
    }

    let no_args: Vec<Val> = ().into_val(&s.env);
    assert!(s
        .client
        .mock_auths(&as_intruder!("pause", no_args.clone()))
        .try_pause()
        .is_err());
    assert!(!s.client.is_paused());

    s.client.pause();
    assert!(s
        .client
        .mock_auths(&as_intruder!("unpause", no_args))
        .try_unpause()
        .is_err());
    assert!(s.client.is_paused());

    let args: Vec<Val> = (5i128,).into_val(&s.env);
    assert!(s
        .client
        .mock_auths(&as_intruder!("set_max_amount", args))
        .try_set_max_amount(&5)
        .is_err());
    assert_eq!(s.client.get_max_amount(), DEFAULT_MAX_AMOUNT);
}

#[test]
fn admin_functions_fail_before_initialize() {
    let env = Env::default();
    env.mock_all_auths();
    let id = env.register(PaymentVault, ());
    let client = PaymentVaultClient::new(&env, &id);
    assert_eq!(client.try_pause(), Err(Ok(Error::NotInitialized)));
    assert_eq!(client.try_unpause(), Err(Ok(Error::NotInitialized)));
    assert_eq!(
        client.try_set_max_amount(&10),
        Err(Ok(Error::NotInitialized))
    );
}

#[test]
fn upgrade_still_works_while_paused() {
    let s = setup();
    s.client.pause();
    let hash = s
        .env
        .deployer()
        .upload_contract_wasm(minimal_wasm().as_slice());
    s.client.upgrade(&hash);
    assert!(s.client.try_version().is_err()); // executable was swapped
}

// ---------------------------------------------------------------- extra validation

#[test]
fn rejects_the_vault_itself_as_account_admin_or_token() {
    let s = setup();
    assert_eq!(
        s.client.try_deposit(&s.id, &10),
        Err(Ok(Error::InvalidAddress))
    );
    assert_eq!(
        s.client.try_withdraw(&s.id, &10),
        Err(Ok(Error::InvalidAddress))
    );

    let env = Env::default();
    env.mock_all_auths();
    let id = env.register(PaymentVault, ());
    let client = PaymentVaultClient::new(&env, &id);
    let admin = Address::generate(&env);
    assert_eq!(
        client.try_initialize(&id, &None),
        Err(Ok(Error::InvalidAddress))
    );
    assert_eq!(
        client.try_initialize(&admin, &Some(id.clone())),
        Err(Ok(Error::InvalidAddress))
    );
    // A rejected initialize must not consume the one-shot.
    client.initialize(&admin, &None);
}

#[test]
fn upgrade_rejects_all_zero_hash() {
    let s = setup();
    let zero = BytesN::from_array(&s.env, &[0u8; 32]);
    assert_eq!(s.client.try_upgrade(&zero), Err(Ok(Error::InvalidWasmHash)));
}

#[test]
fn validation_order_is_paused_then_address_then_amount_then_limit() {
    let s = setup();
    let user = Address::generate(&s.env);
    s.client.pause();
    // Paused wins over every other problem.
    assert_eq!(
        s.client.try_deposit(&user, &-1),
        Err(Ok(Error::ContractPaused))
    );
    s.client.unpause();
    assert_eq!(
        s.client.try_deposit(&s.id, &-1),
        Err(Ok(Error::InvalidAddress))
    );
    assert_eq!(
        s.client.try_deposit(&user, &-1),
        Err(Ok(Error::InvalidAmount))
    );
}

#[test]
fn token_mode_respects_limit_and_pause() {
    let (s, tok, sac) = setup_with_token();
    let user = Address::generate(&s.env);
    sac.mint(&user, &1_000);
    s.client.set_max_amount(&500);
    assert_eq!(
        s.client.try_deposit(&user, &501),
        Err(Ok(Error::AmountExceedsLimit))
    );
    s.client.deposit(&user, &500);
    s.client.pause();
    assert_eq!(
        s.client.try_withdraw(&user, &1),
        Err(Ok(Error::ContractPaused))
    );
    assert_eq!(tok.balance(&s.id), 500);
    s.client.unpause();
    s.client.withdraw(&user, &500);
    assert_eq!(tok.balance(&user), 1_000);
}

// ---------------------------------------------------------------- V1 -> V2 state survival
//
// A native test cannot hot-swap code, so the upgrade is modeled by what it really does on
// chain: the contract instance and its storage stay, and different code runs against them.
// The V1 side is the real V1 source (`legacy_v1`), compiled into the test build only. V2 code
// is then executed inside the same contract address with `as_contract`.

fn v2<R>(env: &Env, id: &Address, f: impl FnOnce() -> R) -> R {
    env.as_contract(id, f)
}

#[test]
fn v1_state_survives_upgrade_to_v2() {
    let env = Env::default();
    env.mock_all_auths();
    let id = env.register(legacy_v1::PaymentVault, ());
    let v1 = legacy_v1::PaymentVaultClient::new(&env, &id);
    let admin = Address::generate(&env);
    let alice = Address::generate(&env);
    let bob = Address::generate(&env);

    v1.initialize(&admin, &None);
    v1.deposit(&alice, &1_500);
    v1.deposit(&bob, &77);
    assert_eq!(v1.version(), 1);

    // --- code swap: from here on the V2 code reads what V1 wrote ---
    assert_eq!(v2(&env, &id, || PaymentVault::version(env.clone())), 2);
    assert_eq!(
        v2(&env, &id, || PaymentVault::get_balance(
            env.clone(),
            alice.clone()
        )),
        1_500
    );
    assert_eq!(
        v2(&env, &id, || PaymentVault::get_balance(
            env.clone(),
            bob.clone()
        )),
        77
    );

    // V2-only state has defaults on a V1-born instance: no migration call needed.
    assert!(!v2(&env, &id, || PaymentVault::is_paused(env.clone())));
    assert_eq!(
        v2(&env, &id, || PaymentVault::get_max_amount(env.clone())),
        DEFAULT_MAX_AMOUNT
    );

    // V1's admin is still the admin; V1 cannot be re-initialized through V2 either.
    assert_eq!(
        v2(&env, &id, || PaymentVault::initialize(
            env.clone(),
            alice.clone(),
            None
        )),
        Err(Error::AlreadyInitialized)
    );
    v2(&env, &id, || PaymentVault::pause(env.clone())).unwrap();
    assert_eq!(
        v2(&env, &id, || PaymentVault::deposit(
            env.clone(),
            alice.clone(),
            1
        )),
        Err(Error::ContractPaused)
    );
    v2(&env, &id, || PaymentVault::unpause(env.clone())).unwrap();

    // Old balances are spendable and new operations accumulate on top of them.
    assert_eq!(
        v2(&env, &id, || PaymentVault::withdraw(
            env.clone(),
            alice.clone(),
            500
        )),
        Ok(1_000)
    );
    assert_eq!(
        v2(&env, &id, || PaymentVault::deposit(
            env.clone(),
            bob.clone(),
            23
        )),
        Ok(100)
    );
    // And the data is still there when V1 code looks at it again (storage is shared both ways).
    assert_eq!(v1.get_balance(&alice), 1_000);
    assert_eq!(v1.get_balance(&bob), 100);
}

#[test]
fn v1_token_mode_state_survives_upgrade_to_v2() {
    let env = Env::default();
    env.mock_all_auths();
    let issuer = Address::generate(&env);
    let sac = env.register_stellar_asset_contract_v2(issuer);
    let tok = token::Client::new(&env, &sac.address());
    let id = env.register(legacy_v1::PaymentVault, ());
    let v1 = legacy_v1::PaymentVaultClient::new(&env, &id);
    let admin = Address::generate(&env);
    let user = Address::generate(&env);
    token::StellarAssetClient::new(&env, &sac.address()).mint(&user, &1_000);

    v1.initialize(&admin, &Some(sac.address()));
    v1.deposit(&user, &600);

    // V2 finds the token V1 configured and pays real tokens out of V1-made custody.
    assert_eq!(
        v2(&env, &id, || PaymentVault::withdraw(
            env.clone(),
            user.clone(),
            600
        )),
        Ok(0)
    );
    assert_eq!(tok.balance(&user), 1_000);
    assert_eq!(tok.balance(&id), 0);
}

#[test]
fn v1_wire_format_keys_are_read_by_v2() {
    // Independent of `store::DataKey`: write the keys by hand in the documented on-chain shape
    // (Vec[Symbol(variant), ...fields]). If anyone renames a variant, this test breaks.
    let env = Env::default();
    env.mock_all_auths();
    let id = env.register(PaymentVault, ());
    let admin = Address::generate(&env);
    let user = Address::generate(&env);

    env.as_contract(&id, || {
        let admin_key: Vec<Val> =
            Vec::from_array(&env, [Symbol::new(&env, "Admin").into_val(&env)]);
        env.storage().instance().set(&admin_key, &admin);
        let bal_key: Vec<Val> = Vec::from_array(
            &env,
            [
                Symbol::new(&env, "Balance").into_val(&env),
                user.clone().into_val(&env),
            ],
        );
        env.storage().persistent().set(&bal_key, &4_242i128);
    });

    assert_eq!(
        v2(&env, &id, || PaymentVault::get_balance(
            env.clone(),
            user.clone()
        )),
        4_242
    );
    // Admin key is understood too: pause succeeds under the hand-written admin.
    v2(&env, &id, || PaymentVault::pause(env.clone())).unwrap();
    assert!(v2(&env, &id, || PaymentVault::is_paused(env.clone())));
}
