// Caatinga project config for ContractOps.
//
// The payment_vault contract exists in two versions built from the same crate:
//   - V1 (default): no cargo features
//   - V2: cargo feature "v2"
// Select the version to build/upgrade with CONTRACTOPS_VAULT_VERSION=v2.
// See contracts/payment_vault/README.md.

const vaultVersion = process.env.CONTRACTOPS_VAULT_VERSION ?? "v1";
if (vaultVersion !== "v1" && vaultVersion !== "v2") {
  throw new Error(`CONTRACTOPS_VAULT_VERSION must be "v1" or "v2", got "${vaultVersion}"`);
}

export default {
  project: "contractops",
  defaultNetwork: "testnet",
  contracts: {
    payment_vault: {
      path: "./contracts/payment_vault",
      wasm: "./contracts/payment_vault/target/wasm32v1-none/release/payment_vault.wasm",
      ...(vaultVersion === "v2" ? { buildFeatures: ["--features", "v2"] } : {}),
    },
  },
  networks: {
    testnet: {
      rpcUrl: "https://soroban-testnet.stellar.org",
      networkPassphrase: "Test SDF Network ; September 2015",
    },
  },
};
