//! V1-only tests.

use soroban_sdk::{testutils::Address as _, Address};

use super::test_common::setup;
use crate::{Error, VERSION};

#[test]
fn version_is_one() {
    let s = setup();
    assert_eq!(s.client.version(), 1);
    assert_eq!(VERSION, 1);
}

#[test]
fn addition_overflow_is_an_error_not_a_wrap() {
    let s = setup();
    let user = Address::generate(&s.env);
    s.client.deposit(&user, &i128::MAX);
    assert_eq!(s.client.try_deposit(&user, &1), Err(Ok(Error::Overflow)));
    assert_eq!(s.client.get_balance(&user), i128::MAX);
}

#[test]
fn error_codes_are_stable() {
    assert_eq!(Error::AlreadyInitialized as u32, 1);
    assert_eq!(Error::NotInitialized as u32, 2);
    assert_eq!(Error::InvalidAmount as u32, 3);
    assert_eq!(Error::InsufficientBalance as u32, 4);
    assert_eq!(Error::Overflow as u32, 5);
}

#[test]
fn v1_has_no_pause_or_limit() {
    // V1 accepts very large amounts: the limit is a V2 feature.
    let s = setup();
    let user = Address::generate(&s.env);
    s.client.deposit(&user, &1_000_000_000_000_000_000);
    assert_eq!(s.client.get_balance(&user), 1_000_000_000_000_000_000);
}
