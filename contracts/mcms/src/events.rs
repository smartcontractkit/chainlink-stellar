use soroban_sdk::{contractevent, Address, Bytes, BytesN, Symbol, Vec};

use crate::types::StellarRootMetadata;

/// Emitted when signer configuration is updated (mirrors Solidity `ConfigSet`).
/// Signer `i` is `signer_addresses[i]` in group `signer_groups[i]`. A list of `Signer`
/// structs would exceed the 16 KiB event limit above 143 signers.
#[contractevent(topics = ["mcms_ConfigSet"])]
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct ConfigSetEvent {
    pub signer_addresses: Vec<BytesN<32>>,
    pub signer_groups: Bytes,
    pub group_quorums: BytesN<32>,
    pub group_parents: BytesN<32>,
    pub config_version: u64,
    pub is_root_cleared: bool,
}

/// Emitted when a new Merkle root is accepted (mirrors Solidity `NewRoot`).
#[contractevent(topics = ["mcms_NewRoot"])]
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct NewRootEvent {
    pub root: BytesN<32>,
    pub valid_until: u32,
    pub metadata: StellarRootMetadata,
}

/// Emitted when a governance op is successfully executed (mirrors Solidity `OpExecuted`).
#[contractevent(topics = ["mcms_OpExecuted"])]
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct OpExecutedEvent {
    pub nonce: u64,
    pub target: Address,
    pub function: Symbol,
    pub args_hash: BytesN<32>,
}
