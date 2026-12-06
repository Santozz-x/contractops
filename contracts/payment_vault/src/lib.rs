//! ContractOps `payment_vault`.
//!
//! One crate, two WASM artifacts:
//!
//! * default features -> V1 (`version()` == 1)
//! * `--features v2` -> V2 (`version()` == 2)
//!
//! Both expose the same contract name `PaymentVault`, so the Caatinga contract name and path
//! stay the same across `ctg upgrade`. See README.md for exact build commands.
#![no_std]

mod events;
mod store;

#[cfg(not(feature = "v2"))]
mod v1;
#[cfg(not(feature = "v2"))]
pub use v1::*;

#[cfg(feature = "v2")]
mod v2;
#[cfg(feature = "v2")]
pub use v2::*;

/// Real V1 source compiled next to V2 for tests only, to build V1-written state and run V2 code
/// over it. Never part of a WASM build.
#[cfg(all(test, feature = "v2"))]
#[path = "v1.rs"]
mod legacy_v1;

#[cfg(test)]
mod test_common;
#[cfg(all(test, not(feature = "v2")))]
mod test_v1;
#[cfg(all(test, feature = "v2"))]
mod test_v2;
