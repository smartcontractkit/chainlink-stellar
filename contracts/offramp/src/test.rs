#![cfg(test)]

extern crate alloc;

use alloc::vec::Vec as HostVec;
use ccvs_committee_verifier::{
    types::{DynamicConfig, SignatureQuorumConfig},
    CommitteeVerifierContract, CommitteeVerifierContractClient, DEFAULT_VERIFIER_VERSION_TAG,
};
use ccvs_versioned_verifier_resolver::{
    InboundImplementationUpdate, VersionedVerifierResolverContract,
    VersionedVerifierResolverContractClient,
};
use common_helpers::{
    curse_checkable::CurseCheckable,
    finality_codec::{WAIT_FOR_FINALITY_FLAG, WAIT_FOR_SAFE_FLAG},
};
use common_interfaces::ccip_receiver::CcvsAndFinalityConfig;
use k256::ecdsa::{signature::hazmat::PrehashSigner, SigningKey};
use sha3::{Digest, Keccak256};

use common_error::CCIPError;
use common_interfaces::token_pool::{
    MessageDirection, PoolRequiredCCVs, ReleaseOrMintIn, ReleaseOrMintOut,
};
use common_message::{
    AnyToStellarMessage, CcipMessageV1, CcipTokenTransferV1, MessageIdCompute, ToBytes,
    MESSAGE_V1_VERSION,
};
use common_pool::{calculate_local_amount, encode_local_decimals, parse_remote_decimals};
use rmn_proxy::{RmnProxyContract, RmnProxyContractClient};
use rmn_remote::{RmnRemoteContract, RmnRemoteContractClient};
use soroban_sdk::{
    contract, contractimpl, symbol_short, testutils::Address as _, testutils::Events as _, vec,
    xdr::ToXdr, Address, Bytes, BytesN, Env, IntoVal, InvokeError, Map, String, Symbol, TryFromVal,
    TryIntoVal, Val, Vec,
};

use crate::types::{DataKey, MessageExecutionState, SourceChainConfigArgs, StaticConfig};
use crate::{OffRampContract, OffRampContractClient};

fn setup_env() -> (Env, Address, OffRampContractClient<'static>) {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let static_config = default_static_config(&env);
    let contract_id = env.register(OffRampContract, (&owner, &static_config));
    let client = OffRampContractClient::new(&env, &contract_id);
    (env, owner, client)
}

fn default_static_config(env: &Env) -> StaticConfig {
    StaticConfig {
        chain_selector: 1234,
        rmn_proxy: Address::generate(env),
        token_admin_registry: Address::generate(env),
    }
}

#[test]
fn test_constructor_sets_owner_and_static_config() {
    let env = Env::default();
    env.mock_all_auths();
    let owner = Address::generate(&env);
    let static_config = default_static_config(&env);
    let contract_id = env.register(OffRampContract, (&owner, &static_config));
    let client = OffRampContractClient::new(&env, &contract_id);

    env.as_contract(&contract_id, || {
        assert_eq!(
            <OffRampContract as common_authorization::Ownable>::owner(&env),
            Some(owner.clone())
        );
    });
    let stored = client.get_static_config();
    assert_eq!(stored.chain_selector, static_config.chain_selector);
    assert_eq!(stored.rmn_proxy, static_config.rmn_proxy);
    assert_eq!(
        stored.token_admin_registry,
        static_config.token_admin_registry
    );
}

#[test]
#[should_panic(expected = "Error(Contract, #52)")]
fn test_constructor_rejects_zero_chain_selector() {
    let env = Env::default();
    let owner = Address::generate(&env);
    let mut static_config = default_static_config(&env);
    static_config.chain_selector = 0;
    env.register(OffRampContract, (&owner, &static_config));
}

#[test]
fn test_initialize_is_not_exported() {
    let (env, owner, client) = setup_env();
    let args = soroban_sdk::vec![
        &env,
        owner.to_val(),
        default_static_config(&env).into_val(&env),
    ];
    let res = env.try_invoke_contract::<(), soroban_sdk::Error>(
        &client.address,
        &Symbol::new(&env, "initialize"),
        args.clone(),
    );
    let missing = env.try_invoke_contract::<(), soroban_sdk::Error>(
        &client.address,
        &Symbol::new(&env, "no_such_function"),
        args,
    );
    assert_eq!(res, missing, "initialize must fail as a missing function");
}

#[test]
fn test_curse_checkable_init_rejects_reinit() {
    // Re-pointing the RMN proxy after construction must fail even for direct/internal
    // trait calls, or an always-uncursed RMN could disable every curse check.
    let (env, owner, client) = setup_env();

    let attacker_rmn = Address::generate(&env);
    env.as_contract(&client.address, || {
        let r = <OffRampContract as CurseCheckable>::init(&env, &attacker_rmn);
        assert_eq!(r.unwrap_err(), CCIPError::AlreadyInitialized);
    });
}

#[test]
fn test_pending_ownership_and_cancel_via_trait() {
    let (env, owner, client) = setup_env();

    let new_owner = Address::generate(&env);
    client.transfer_ownership(&new_owner);

    env.as_contract(&client.address, || {
        assert_eq!(
            <OffRampContract as common_authorization::Ownable>::get_pending_owner(&env),
            Some(new_owner.clone())
        );
        assert_eq!(
            <OffRampContract as common_authorization::Ownable>::owner(&env),
            Some(owner.clone())
        );

        <OffRampContract as common_authorization::Ownable>::cancel_ownership_transfer(&env)
            .unwrap();

        assert_eq!(
            <OffRampContract as common_authorization::Ownable>::get_pending_owner(&env),
            None
        );
        assert_eq!(
            <OffRampContract as common_authorization::Ownable>::owner(&env),
            Some(owner.clone())
        );
    });
}

#[test]
fn test_get_execution_state_untouched() {
    let (env, owner, client) = setup_env();

    let message_id = BytesN::from_array(&env, &[0u8; 32]);
    let state = client.get_execution_state(&message_id);
    assert_eq!(state, MessageExecutionState::Untouched);
}

#[test]
#[should_panic(expected = "Error(Contract, #106)")]
fn test_extend_execution_state_ttl_requires_storage_entry() {
    let (env, owner, client) = setup_env();

    let message_id = BytesN::from_array(&env, &[9u8; 32]);
    let _ = client.extend_execution_state_ttl(&message_id);
}

#[test]
fn test_extend_execution_state_ttl_ok() {
    let env = Env::default();
    env.mock_all_auths();
    let owner = Address::generate(&env);
    let static_config = default_static_config(&env);
    let contract_id = env.register(OffRampContract, (&owner, &static_config));
    let client = OffRampContractClient::new(&env, &contract_id);

    let message_id = BytesN::from_array(&env, &[7u8; 32]);
    let state_key = DataKey::ExecState(message_id.clone());

    env.as_contract(&contract_id, || {
        env.storage()
            .persistent()
            .set(&state_key, &MessageExecutionState::Failure);
        env.storage()
            .persistent()
            .extend_ttl(&state_key, 518_400, 3_110_400);
    });

    client.extend_execution_state_ttl(&message_id);
}

#[test]
fn test_apply_source_chain_config() {
    let (env, owner, client) = setup_env();

    let router = Address::generate(&env);
    let default_ccv = Address::generate(&env);
    let onramp_bytes = Bytes::from_array(&env, &[1u8; 32]);

    let mut on_ramps = Vec::new(&env);
    on_ramps.push_back(onramp_bytes);

    let mut default_ccvs = Vec::new(&env);
    default_ccvs.push_back(default_ccv);

    let args = SourceChainConfigArgs {
        source_chain_selector: 5678,
        router: router.clone(),
        is_enabled: true,
        on_ramps,
        default_ccvs,
        lane_mandated_ccvs: Vec::new(&env),
    };

    let mut updates = Vec::new(&env);
    updates.push_back(args);

    client.apply_source_chain_cfg_updates(&updates);

    let config = client.get_source_chain_config(&5678);
    assert_eq!(config.is_enabled, true);
    assert_eq!(config.router, router);
}

// REQ (Claim 3): setting a source chain's `default_ccvs` /
// `lane_mandated_ccvs` (i.e. which CCVs a destination accepts from that source)
// is owner-gated at `apply_source_chain_cfg_updates` (lib.rs:328). A non-owner
// must be rejected. Args are empty so the only gate exercised is the auth check.
#[test]
fn test_apply_source_chain_cfg_updates_is_owner_only() {
    let (env, owner, client) = setup_env();
    // Turn off mock_all_auths so the owner's require_auth() is not satisfied.
    env.mock_auths(&[]);
    let r = client.try_apply_source_chain_cfg_updates(&Vec::new(&env));
    assert!(
        r.is_err(),
        "non-owner must be rejected from setting default/lane-mandated CCVs for a source chain"
    );
}

#[test]
fn test_get_all_source_chain_configs() {
    let (env, owner, client) = setup_env();

    let onramp_bytes = Bytes::from_array(&env, &[1u8; 32]);

    let mut on_ramps = Vec::new(&env);
    on_ramps.push_back(onramp_bytes.clone());

    let mut default_ccvs = Vec::new(&env);
    default_ccvs.push_back(Address::generate(&env));

    let args1 = SourceChainConfigArgs {
        source_chain_selector: 100,
        router: Address::generate(&env),
        is_enabled: true,
        on_ramps: on_ramps.clone(),
        default_ccvs: default_ccvs.clone(),
        lane_mandated_ccvs: Vec::new(&env),
    };

    let args2 = SourceChainConfigArgs {
        source_chain_selector: 200,
        router: Address::generate(&env),
        is_enabled: false,
        on_ramps,
        default_ccvs,
        lane_mandated_ccvs: Vec::new(&env),
    };

    let mut updates = Vec::new(&env);
    updates.push_back(args1);
    updates.push_back(args2);

    client.apply_source_chain_cfg_updates(&updates);

    let (selectors, configs) = client.get_all_source_chain_configs();
    assert_eq!(selectors.len(), 2);
    assert_eq!(configs.len(), 2);
}

#[test]
#[should_panic(expected = "Error(Contract, #101)")]
fn test_source_chain_config_zero_selector_fails() {
    let (env, owner, client) = setup_env();

    let args = SourceChainConfigArgs {
        source_chain_selector: 0,
        router: Address::generate(&env),
        is_enabled: true,
        on_ramps: Vec::new(&env),
        default_ccvs: Vec::new(&env),
        lane_mandated_ccvs: Vec::new(&env),
    };

    let mut updates = Vec::new(&env);
    updates.push_back(args);
    client.apply_source_chain_cfg_updates(&updates);
}

#[test]
#[should_panic(expected = "Error(Contract, #808)")] // ZeroAddressNotAllowed
fn test_source_chain_config_empty_onramp_entry_fails() {
    // INV-LCFG-11: an empty OnRamp allowlist entry must be rejected at config
    // time (EVM `OffRamp.applySourceChainConfigUpdates` — `onRamp.length == 0`
    // reverts `ZeroAddressNotAllowed`).
    let (env, owner, client) = setup_env();

    let mut on_ramps = Vec::new(&env);
    on_ramps.push_back(Bytes::new(&env));
    let args = SourceChainConfigArgs {
        source_chain_selector: 123,
        router: Address::generate(&env),
        is_enabled: true,
        on_ramps,
        default_ccvs: vec![&env, Address::generate(&env)],
        lane_mandated_ccvs: Vec::new(&env),
    };

    let mut updates = Vec::new(&env);
    updates.push_back(args);
    client.apply_source_chain_cfg_updates(&updates);
}

#[test]
#[should_panic(expected = "Error(Contract, #808)")] // ZeroAddressNotAllowed
fn test_source_chain_config_zero_onramp_entry_fails() {
    // INV-LCFG-11: the zero-address encoding (all-zero bytes) must be rejected
    // at config time (EVM — `onRampHash == EMPTY_ENCODED_ADDRESS_HASH` reverts
    // `ZeroAddressNotAllowed`).
    let (env, owner, client) = setup_env();

    let mut on_ramps = Vec::new(&env);
    on_ramps.push_back(Bytes::from_array(&env, &[0u8; 32]));
    let args = SourceChainConfigArgs {
        source_chain_selector: 123,
        router: Address::generate(&env),
        is_enabled: true,
        on_ramps,
        default_ccvs: vec![&env, Address::generate(&env)],
        lane_mandated_ccvs: Vec::new(&env),
    };

    let mut updates = Vec::new(&env);
    updates.push_back(args);
    client.apply_source_chain_cfg_updates(&updates);
}

// ============================================================
// execute() — validation paths
// ============================================================

const EXEC_TEST_SRC_CHAIN: u64 = 5678;
const EXEC_TEST_DEST_CHAIN: u64 = 1234;

/// OffRamp `execute` calls `require_not_cursed`, which invokes the configured RMN proxy. Random
/// addresses in `default_static_config` are not valid proxy contracts — deploy Remote + Proxy like production.
fn setup_initialized_offramp_for_execute() -> (Env, OffRampContractClient<'static>) {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);

    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );

    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));

    let static_config = StaticConfig {
        chain_selector: EXEC_TEST_DEST_CHAIN,
        rmn_proxy: rmn_proxy_id,
        token_admin_registry: Address::generate(&env),
    };

    let contract_id = env.register(OffRampContract, (&owner, &static_config));
    let client = OffRampContractClient::new(&env, &contract_id);

    (env, client)
}

/// Wire-format destination-address bytes (Option B): the ASCII strkey string
/// of a contract address (`C…`).
fn offramp_address_field_from_contract(env: &Env, contract: &Address) -> Bytes {
    let xdr = contract.to_xdr(env);
    let start = xdr.len() - 32;
    let mut hash = [0u8; 32];
    for i in 0..32u32 {
        hash[i as usize] = xdr.get(start + i).unwrap();
    }
    let sk = stellar_strkey::Contract(hash);
    Bytes::from_slice(env, sk.to_string().as_bytes())
}

/// Wire-format destination-address bytes (Option B): the ASCII strkey string
/// of an account address (`G…`).
fn account_receiver_field(env: &Env, pubkey: [u8; 32]) -> Bytes {
    let sk = stellar_strkey::ed25519::PublicKey(pubkey);
    Bytes::from_slice(env, sk.to_string().as_bytes())
}

/// Wire-format bytes of a `C…` strkey for a contract id with no ledger entry:
/// a valid encoding of an undeployed contract.
fn undeployed_contract_field(env: &Env, hash: [u8; 32]) -> Bytes {
    let sk = stellar_strkey::Contract(hash);
    Bytes::from_slice(env, sk.to_string().as_bytes())
}

/// Register a Stellar Asset Contract whose admin is the mock pool, returning the token
/// address plus its 32-byte wire-format `dest_token_address`. The pool mints the released
/// amount to the receiver in `release_or_mint`, which the offramp's post-release
/// balance-delta check (NONEVM-6645) requires — a fake token address would trap the check.
fn setup_dest_token(env: &Env, pool: &Address) -> (Address, Bytes) {
    let token = env
        .register_stellar_asset_contract_v2(pool.clone())
        .address();
    let wire = offramp_address_field_from_contract(env, &token);
    (token, wire)
}

fn sample_onramp_bytes(env: &Env) -> Bytes {
    Bytes::from_array(env, &[1u8; 32])
}

fn apply_source_lane(
    env: &Env,
    client: &OffRampContractClient,
    router: Address,
    default_ccv: Address,
    onramp: Bytes,
    enabled: bool,
) {
    let mut on_ramps = Vec::new(env);
    on_ramps.push_back(onramp);

    let mut default_ccvs = Vec::new(env);
    default_ccvs.push_back(default_ccv);

    let args = SourceChainConfigArgs {
        source_chain_selector: EXEC_TEST_SRC_CHAIN,
        router,
        is_enabled: enabled,
        on_ramps,
        default_ccvs,
        lane_mandated_ccvs: Vec::new(env),
    };

    let mut updates = Vec::new(env);
    updates.push_back(args);
    client.apply_source_chain_cfg_updates(&updates);
}

fn valid_execute_message(env: &Env, offramp_contract: &Address, onramp: Bytes) -> CcipMessageV1 {
    CcipMessageV1 {
        source_chain_selector: EXEC_TEST_SRC_CHAIN,
        dest_chain_selector: EXEC_TEST_DEST_CHAIN,
        sequence_number: 1,
        execution_gas_limit: 0,
        ccip_receive_gas_limit: 0,
        finality: 0,
        ccv_and_executor_hash: BytesN::from_array(env, &[0u8; 32]),
        onramp_address: onramp,
        offramp_address: offramp_address_field_from_contract(env, offramp_contract),
        sender: Bytes::from_array(env, &[2u8; 20]),
        receiver: Bytes::from_array(env, &[0u8; 32]),
        dest_blob: Bytes::new(env),
        token_transfer: Bytes::new(env),
        data: Bytes::new(env),
    }
}

#[test]
#[should_panic(expected = "Error(Contract, #100)")]
fn test_execute_source_chain_not_enabled() {
    let (env, client) = setup_initialized_offramp_for_execute();

    let router = Address::generate(&env);
    let default_ccv = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(&env, &client, router, default_ccv, onramp.clone(), false);

    let msg = valid_execute_message(&env, &client.address, onramp);
    let encoded = msg.to_bytes(&env).unwrap();
    assert_eq!(encoded.get(0).unwrap(), MESSAGE_V1_VERSION);

    let ccvs = Vec::new(&env);
    let verifier_results = Vec::new(&env);
    client.execute(&encoded, &ccvs, &verifier_results, &0u32);
}

#[test]
#[should_panic(expected = "Error(Contract, #100)")]
fn test_execute_source_chain_not_configured() {
    let (env, client) = setup_initialized_offramp_for_execute();

    let onramp = sample_onramp_bytes(&env);
    let msg = valid_execute_message(&env, &client.address, onramp);
    let encoded = msg.to_bytes(&env).unwrap();

    let ccvs = Vec::new(&env);
    let verifier_results = Vec::new(&env);
    client.execute(&encoded, &ccvs, &verifier_results, &0u32);
}

#[test]
#[should_panic(expected = "Error(Contract, #102)")]
fn test_execute_invalid_onramp() {
    let (env, client) = setup_initialized_offramp_for_execute();

    let router = Address::generate(&env);
    let default_ccv = Address::generate(&env);
    let allowed_onramp = sample_onramp_bytes(&env);
    apply_source_lane(&env, &client, router, default_ccv, allowed_onramp, true);

    let bad_onramp = Bytes::from_array(&env, &[99u8; 32]);
    let msg = valid_execute_message(&env, &client.address, bad_onramp);
    let encoded = msg.to_bytes(&env).unwrap();

    let ccvs = Vec::new(&env);
    let verifier_results = Vec::new(&env);
    client.execute(&encoded, &ccvs, &verifier_results, &0u32);
}

#[test]
#[should_panic(expected = "Error(Contract, #103)")]
fn test_execute_invalid_offramp_address() {
    let (env, client) = setup_initialized_offramp_for_execute();

    let router = Address::generate(&env);
    let default_ccv = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(&env, &client, router, default_ccv, onramp.clone(), true);

    let mut msg = valid_execute_message(&env, &client.address, onramp);
    msg.offramp_address = Bytes::from_array(&env, &[0xEEu8; 32]);
    let encoded = msg.to_bytes(&env).unwrap();

    let ccvs = Vec::new(&env);
    let verifier_results = Vec::new(&env);
    client.execute(&encoded, &ccvs, &verifier_results, &0u32);
}

#[test]
#[should_panic(expected = "Error(Contract, #104)")]
fn test_execute_invalid_message_destination() {
    let (env, client) = setup_initialized_offramp_for_execute();

    let router = Address::generate(&env);
    let default_ccv = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(&env, &client, router, default_ccv, onramp.clone(), true);

    let mut msg = valid_execute_message(&env, &client.address, onramp);
    msg.dest_chain_selector = 999_999;
    let encoded = msg.to_bytes(&env).unwrap();

    let ccvs = Vec::new(&env);
    let verifier_results = Vec::new(&env);
    client.execute(&encoded, &ccvs, &verifier_results, &0u32);
}

#[test]
#[should_panic(expected = "Error(Contract, #107)")]
fn test_execute_ccv_length_mismatch() {
    let (env, client) = setup_initialized_offramp_for_execute();

    let router = Address::generate(&env);
    let default_ccv = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(&env, &client, router, default_ccv, onramp.clone(), true);

    let msg = valid_execute_message(&env, &client.address, onramp);
    let encoded = msg.to_bytes(&env).unwrap();

    let mut ccvs = Vec::new(&env);
    ccvs.push_back(Address::generate(&env));
    let verifier_results = Vec::new(&env);
    client.execute(&encoded, &ccvs, &verifier_results, &0u32);
}

#[test]
#[should_panic(expected = "Error(Contract, #107)")]
fn test_execute_ccv_too_large() {
    let (env, client) = setup_initialized_offramp_for_execute();

    let router = Address::generate(&env);
    let default_ccv = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(&env, &client, router, default_ccv, onramp.clone(), true);

    let msg = valid_execute_message(&env, &client.address, onramp);
    let encoded = msg.to_bytes(&env).unwrap();

    let mut ccvs = Vec::new(&env);
    // create too many CCVs (more than `MAX_CCV_COUNT`)
    for _ in 0..129 {
        ccvs.push_back(Address::generate(&env));
    }
    let verifier_results = Vec::new(&env);
    client.execute(&encoded, &ccvs, &verifier_results, &0u32);
}

#[test]
#[should_panic(expected = "Error(Contract, #110)")]
fn test_execute_gas_limit_override_too_low() {
    let (env, client) = setup_initialized_offramp_for_execute();

    let router = Address::generate(&env);
    let default_ccv = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(&env, &client, router, default_ccv, onramp.clone(), true);

    let mut msg = valid_execute_message(&env, &client.address, onramp);
    msg.ccip_receive_gas_limit = 10_000;
    let encoded = msg.to_bytes(&env).unwrap();

    let ccvs = Vec::new(&env);
    let verifier_results = Vec::new(&env);
    client.execute(&encoded, &ccvs, &verifier_results, &100u32);
}

#[test]
#[should_panic(expected = "Error(Contract, #105)")]
fn test_execute_message_already_success() {
    let (env, client) = setup_initialized_offramp_for_execute();

    let router = Address::generate(&env);
    let default_ccv = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(&env, &client, router, default_ccv, onramp.clone(), true);

    let msg = valid_execute_message(&env, &client.address, onramp);
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);
    let state_key = DataKey::ExecState(message_id);

    env.as_contract(&client.address, || {
        env.storage()
            .persistent()
            .set(&state_key, &MessageExecutionState::Success);
        env.storage()
            .persistent()
            .extend_ttl(&state_key, 518_400, 3_110_400);
    });

    let ccvs = Vec::new(&env);
    let verifier_results = Vec::new(&env);
    client.execute(&encoded, &ccvs, &verifier_results, &0u32);
}

#[test]
#[should_panic(expected = "Error(Contract, #105)")]
fn test_execute_message_already_in_progress() {
    let (env, client) = setup_initialized_offramp_for_execute();

    let router = Address::generate(&env);
    let default_ccv = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(&env, &client, router, default_ccv, onramp.clone(), true);

    let msg = valid_execute_message(&env, &client.address, onramp);
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);
    let state_key = DataKey::ExecState(message_id);

    env.as_contract(&client.address, || {
        env.storage()
            .persistent()
            .set(&state_key, &MessageExecutionState::InProgress);
        env.storage()
            .persistent()
            .extend_ttl(&state_key, 518_400, 3_110_400);
    });

    let ccvs = Vec::new(&env);
    let verifier_results = Vec::new(&env);
    client.execute(&encoded, &ccvs, &verifier_results, &0u32);
}

#[test]
fn test_execute_extends_instance_ttl_but_not_code() {
    use soroban_sdk::testutils::Deployer as _;

    let (env, client) = setup_initialized_offramp_for_execute();
    let router = Address::generate(&env);
    let default_ccv = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(&env, &client, router, default_ccv, onramp.clone(), true);
    let encoded = valid_execute_message(&env, &client.address, onramp)
        .to_bytes(&env)
        .unwrap();
    let code_ttl_before = env.deployer().get_contract_code_ttl(&client.address);
    assert!(code_ttl_before < 518_400);

    client.execute(&encoded, &Vec::new(&env), &Vec::new(&env), &0u32);

    assert_eq!(
        env.deployer().get_contract_instance_ttl(&client.address),
        3_110_400
    );
    assert_eq!(
        env.deployer().get_contract_code_ttl(&client.address),
        code_ttl_before
    );
}

#[test]
fn test_execute_reexecute_after_failure_succeeds() {
    let (env, client) = setup_initialized_offramp_for_execute();

    let router = Address::generate(&env);
    let default_ccv = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(&env, &client, router, default_ccv, onramp.clone(), true);

    let msg = valid_execute_message(&env, &client.address, onramp);
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = Vec::new(&env);
    let verifier_results = Vec::new(&env);

    // First attempt fails ⇒ recorded as `Failure` (with the state event).
    assert!(client
        .try_execute(&encoded, &ccvs, &verifier_results, &0u32)
        .is_ok());
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Failure
    );

    // Retry fails again ⇒ EVM `NoStateProgressMade` parity (`OffRamp.sol:249-253`,
    // INV-EXEC-7): the retry reverts instead of rewriting Failure→InProgress→Failure
    // and re-emitting `ExecutionStateChangedEvent`. The revert rolls back the retry's
    // own writes, so the state stays `Failure` — still retryable.
    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_err(),
        "a failed retry of an already-FAILED message must revert: {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Failure
    );
}

// ============================================================
// M-3: uint256 → i128 narrowing (INV-ENC-10/12)
// ============================================================

#[test]
fn test_bytes32_to_i128_zero_ok() {
    let env = Env::default();
    let bytes = BytesN::from_array(&env, &[0u8; 32]);
    assert_eq!(OffRampContract::bytes32_to_i128(&env, &bytes), Ok(0));
}

#[test]
fn test_bytes32_to_i128_small_ok() {
    let env = Env::default();
    let mut arr = [0u8; 32];
    arr[31] = 42;
    let bytes = BytesN::from_array(&env, &arr);
    assert_eq!(OffRampContract::bytes32_to_i128(&env, &bytes), Ok(42));
}

#[test]
fn test_bytes32_to_i128_max_i128_ok() {
    // 2^127 - 1 = i128::MAX: high bit of byte 16 is clear ⇒ accepted.
    let env = Env::default();
    let mut arr = [0u8; 32];
    arr[16] = 0x7f;
    for b in &mut arr[17..32] {
        *b = 0xff;
    }
    let bytes = BytesN::from_array(&env, &arr);
    assert_eq!(
        OffRampContract::bytes32_to_i128(&env, &bytes),
        Ok(i128::MAX)
    );
}

#[test]
fn test_bytes32_to_i128_upper_bytes_nonzero_rejected() {
    // Value ≥ 2^128 (upper 16 bytes non-zero) ⇒ TokenHandlingError.
    let env = Env::default();
    let mut arr = [0u8; 32];
    arr[0] = 0x01;
    let bytes = BytesN::from_array(&env, &arr);
    assert_eq!(
        OffRampContract::bytes32_to_i128(&env, &bytes),
        Err(CCIPError::TokenHandlingError)
    );
}

#[test]
fn test_bytes32_to_i128_sign_bit_rejected() {
    // INV-ENC-10/12: value ∈ [2^127, 2^128) — bit 127 set, upper 16 bytes zero.
    // Pre-fix this decoded to i128::MIN (-2^127); it must now be cleanly rejected.
    let env = Env::default();
    let mut arr = [0u8; 32];
    arr[16] = 0x80;
    let bytes = BytesN::from_array(&env, &arr);
    assert_eq!(
        OffRampContract::bytes32_to_i128(&env, &bytes),
        Err(CCIPError::TokenHandlingError)
    );
}

// ============================================================
// H-2 / INV-TR-3 inbound fixtures — mock registry, pool, VVR, verifier
// ============================================================

/// Mock TokenAdminRegistry: returns a configured pool for any token.
#[contract]
pub struct MockTokenAdminRegistry;

#[contractimpl]
impl MockTokenAdminRegistry {
    pub fn set_pool(env: Env, _token: Address, pool: Address) {
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "pool"), &pool);
    }
    pub fn get_pool(env: Env, _token: Address) -> Result<Option<Address>, CCIPError> {
        Ok(env.storage().instance().get(&Symbol::new(&env, "pool")))
    }
}

/// Mock TokenPool: records the receiver passed to `release_or_mint` so the test can assert
/// the H-2 fallback resolved an empty `token_receiver` to `message.receiver`. It also MINTS
/// the released amount to the receiver (the pool is the SAC admin via `setup_dest_token`),
/// so the offramp's post-release balance-delta check (NONEVM-6645) observes the delivery.
#[contract]
pub struct MockTokenPool;

#[contractimpl]
impl MockTokenPool {
    /// Override the pool's required-CCV response (H-10: a pool that mandates its own CCVs and
    /// does NOT fold lane defaults). When unset, the pool reports no own CCVs and
    /// `include_defaults = true` (the pre-V2 fallback used by the H-2 test).
    pub fn set_required_ccvs(env: Env, ccvs: Vec<Address>, include_defaults: bool) {
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "reqccvs"), &ccvs);
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "incldef"), &include_defaults);
    }

    /// Make `get_required_ccvs` return a typed `Err(InvalidTokenAmount)` — the
    /// try_* conversion regression lever: the offramp must catch it per-message
    /// (`Failure` + event) instead of host-aborting the whole execute tx.
    pub fn set_fail_required_ccvs(env: Env, fail: bool) {
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "failccv"), &fail);
    }

    pub fn get_required_ccvs(
        env: Env,
        _local_token: Address,
        _remote_chain_selector: u64,
        _amount: i128,
        _requested_finality: u32,
        _extra_data: Bytes,
        _direction: MessageDirection,
    ) -> Result<PoolRequiredCCVs, CCIPError> {
        let fail: bool = env
            .storage()
            .instance()
            .get(&Symbol::new(&env, "failccv"))
            .unwrap_or(false);
        if fail {
            return Err(CCIPError::InvalidTokenAmount);
        }
        let ccvs: Vec<Address> = env
            .storage()
            .instance()
            .get(&Symbol::new(&env, "reqccvs"))
            .unwrap_or_else(|| Vec::new(&env));
        let include_defaults: bool = env
            .storage()
            .instance()
            .get(&Symbol::new(&env, "incldef"))
            .unwrap_or(true);
        Ok(PoolRequiredCCVs {
            ccvs,
            include_defaults,
        })
    }

    /// Make `release_or_mint` TRAP (L-10 pool path: the offramp calls the pool without a
    /// try-catch — a deliberate, documented divergence from EVM's `TokenHandlingError`
    /// FAILURE recording — so a trapping pool reverts the whole execute tx). Cleared for
    /// the retry leg of the pool-trap regression test.
    pub fn set_trap_release(env: Env, trap: bool) {
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "traprel"), &trap);
    }

    /// Deliver `amount - skim` tokens while REPORTING the full `amount` — the lever for the
    /// pool-delivery-verification regression test (NONEVM-6645): a malicious/faulty pool
    /// claiming success without actually delivering must trap the whole execute tx.
    pub fn set_skim_release(env: Env, skim: i128) {
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "skimrel"), &skim);
    }

    pub fn set_report_delivered(env: Env, report_delivered: bool) {
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "repdel"), &report_delivered);
    }

    pub fn set_self_receiver_noop(env: Env, self_receiver_noop: bool) {
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "selfrecv"), &self_receiver_noop);
    }

    pub fn release_or_mint(
        env: Env,
        _caller: Address,
        input: ReleaseOrMintIn,
        _requested_finality: u32,
    ) -> Result<ReleaseOrMintOut, CCIPError> {
        let trap: bool = env
            .storage()
            .instance()
            .get(&Symbol::new(&env, "traprel"))
            .unwrap_or(false);
        if trap {
            env.panic_with_error(CCIPError::TokenHandlingError);
        }
        // Actually deliver the tokens (mint/burn-pool semantics: the mock pool is the
        // SAC admin in these tests) so the offramp's post-release balance-delta check
        // (NONEVM-6645) observes the delivery. A nonzero `skimrel` under-delivers while
        // still reporting the full amount — the check must trap on the mismatch.
        let skim: i128 = env
            .storage()
            .instance()
            .get(&Symbol::new(&env, "skimrel"))
            .unwrap_or(0);
        let report_delivered: bool = env
            .storage()
            .instance()
            .get(&Symbol::new(&env, "repdel"))
            .unwrap_or(false);
        let self_receiver_noop: bool = env
            .storage()
            .instance()
            .get(&Symbol::new(&env, "selfrecv"))
            .unwrap_or(false);
        let local_decimals = soroban_sdk::token::Client::new(&env, &input.local_token).decimals();
        let remote_decimals = parse_remote_decimals(&input.source_pool_data, local_decimals)?;
        let local_amount = calculate_local_amount(input.amount, remote_decimals, local_decimals)?;
        let deliver = local_amount - skim;
        let self_transfer = self_receiver_noop && input.receiver == env.current_contract_address();
        if deliver > 0 && !self_transfer {
            soroban_sdk::token::StellarAssetClient::new(&env, &input.local_token)
                .mint(&input.receiver, &deliver);
        }
        // Count invocations so the L-10 regression tests can assert exactly one
        // COMMITTED release across a failure+retry cycle (a release inside a tx that
        // traps is rolled back together with the rest of that tx's writes).
        let count: u32 = env
            .storage()
            .instance()
            .get(&Symbol::new(&env, "relcnt"))
            .unwrap_or(0);
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "relcnt"), &(count + 1));
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "lastrecv"), &input.receiver);
        Ok(ReleaseOrMintOut {
            destination_amount: if report_delivered {
                deliver
            } else {
                local_amount
            },
        })
    }

    pub fn release_count(env: Env) -> u32 {
        env.storage()
            .instance()
            .get(&Symbol::new(&env, "relcnt"))
            .unwrap_or(0)
    }

    pub fn last_receiver(env: Env) -> Address {
        env.storage()
            .instance()
            .get(&Symbol::new(&env, "lastrecv"))
            .expect("release_or_mint was not called")
    }
}

/// Mock VersionedVerifierResolver: returns a configured verifier for any result.
#[contract]
pub struct MockVvr;

#[contractimpl]
impl MockVvr {
    pub fn set_verifier(env: Env, verifier: Address) {
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "verifier"), &verifier);
    }
    /// Make `get_inbound_implementation` return a typed
    /// `Err(InboundImplementationNotFound)` — the try_* conversion regression
    /// lever: the offramp must record a per-message `Failure` instead of
    /// host-aborting the whole execute tx.
    pub fn set_fail_inbound(env: Env, fail: bool) {
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "failin"), &fail);
    }

    pub fn get_inbound_implementation(
        env: Env,
        _verifier_results: Bytes,
    ) -> Result<Address, CCIPError> {
        let fail: bool = env
            .storage()
            .instance()
            .get(&Symbol::new(&env, "failin"))
            .unwrap_or(false);
        if fail {
            return Err(CCIPError::InboundImplementationNotFound);
        }
        Ok(env
            .storage()
            .instance()
            .get(&Symbol::new(&env, "verifier"))
            .expect("verifier not set"))
    }
}

/// Mock committee verifier: `verify_message` always succeeds.
#[contract]
pub struct MockVerifier;

#[contractimpl]
impl MockVerifier {
    pub fn verify_message(
        _env: Env,
        _source_chain_selector: u64,
        _message_hash: BytesN<32>,
        _result: Bytes,
    ) -> Result<(), CCIPError> {
        Ok(())
    }
}

/// Mock committee verifier whose `verify_message` ALWAYS fails (`Err(InvalidConfig)`).
/// Used by the M-12 / INV-DST-20 regression test to prove that an extra CCV supplied by
/// the executor but NOT in the required/counted-optional set is never forwarded to a
/// verifier: if it were, this verifier's `Err` would propagate through `verify_ccvs_at`
/// and the message would record `Failure`, not `Success`. A trap/panic variant would
/// surface as a host `InvokeError` instead; the typed `Err` keeps the discriminator
/// deterministic and non-trapping.
#[contract]
pub struct RevertingVerifier;

#[contractimpl]
impl RevertingVerifier {
    pub fn verify_message(
        _env: Env,
        _source_chain_selector: u64,
        _message_hash: BytesN<32>,
        _result: Bytes,
    ) -> Result<(), CCIPError> {
        Err(CCIPError::InvalidConfig)
    }
}

/// H-2 / INV-TR-3: an inbound token transfer with an empty `token_receiver` must release
/// tokens to `message.receiver` instead of reverting with `InvalidReceiverLength`. EVM
/// guarantees this outbound (`OnRamp.sol:311`); the OffRamp defends inbound for sources that
/// don't default. On a Stellar destination `message.receiver` is the 32-byte contract id hash,
/// the exact format `address_from_token_bytes` resolves, so the fallback yields the same
/// `Address` as `ccip_receiver_contract_address`.
#[test]
fn test_execute_empty_token_receiver_falls_back_to_message_receiver() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);

    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );

    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));

    // Mock registry → mock pool.
    let registry_id = env.register(MockTokenAdminRegistry, ());
    let registry_client = MockTokenAdminRegistryClient::new(&env, &registry_id);
    let pool_id = env.register(MockTokenPool, ());
    let pool_client = MockTokenPoolClient::new(&env, &pool_id);
    registry_client.set_pool(&Address::generate(&env), &pool_id);

    // Mock VVR → mock verifier so `verify_ccv_quorum` passes.
    let verifier_id = env.register(MockVerifier, ());
    let vvr_id = env.register(MockVvr, ());
    let vvr_client = MockVvrClient::new(&env, &vvr_id);
    vvr_client.set_verifier(&verifier_id);

    let static_config = StaticConfig {
        chain_selector: EXEC_TEST_DEST_CHAIN,
        rmn_proxy: rmn_proxy_id,
        token_admin_registry: registry_id,
    };

    let contract_id = env.register(OffRampContract, (&owner, &static_config));
    let client = OffRampContractClient::new(&env, &contract_id);

    // Source lane: the default CCV is the mock VVR (resolves to the always-Ok verifier).
    let router = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(&env, &client, router, vvr_id.clone(), onramp.clone(), true);

    // A throwaway contract whose 32-byte hash is `message.receiver`; the fallback must
    // resolve the empty `token_receiver` to this address.
    let receiver_contract = env.register(MockVerifier, ());
    let receiver_field = offramp_address_field_from_contract(&env, &receiver_contract);

    // Real SAC token administered by the mock pool, so the offramp's post-release
    // balance-delta check observes the pool's mint to the receiver (NONEVM-6645).
    let dest_token_wire = setup_dest_token(&env, &pool_id).1;

    // Token transfer with an EMPTY `token_receiver` (the H-2 condition).
    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: dest_token_wire,
        token_receiver: Bytes::new(&env),
        extra_data: Bytes::new(&env),
    };

    // Token-only message (no data, no ccipReceive gas) so receiver routing is skipped.
    let msg = CcipMessageV1 {
        source_chain_selector: EXEC_TEST_SRC_CHAIN,
        dest_chain_selector: EXEC_TEST_DEST_CHAIN,
        sequence_number: 1,
        execution_gas_limit: 0,
        ccip_receive_gas_limit: 0,
        finality: 0,
        ccv_and_executor_hash: BytesN::from_array(&env, &[0u8; 32]),
        onramp_address: onramp,
        offramp_address: offramp_address_field_from_contract(&env, &contract_id),
        sender: Bytes::from_array(&env, &[2u8; 20]),
        receiver: receiver_field,
        dest_blob: Bytes::new(&env),
        token_transfer: token_transfer.to_bytes(&env).unwrap(),
        data: Bytes::new(&env),
    };
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(res.is_ok(), "execute must not trap: {:?}", res.err());
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success,
        "token-only message with empty token_receiver must succeed"
    );

    // The pool received `message.receiver` via the fallback, not an InvalidReceiverLength error.
    assert_eq!(
        pool_client.last_receiver(),
        receiver_contract,
        "empty token_receiver must fall back to message.receiver"
    );
}

#[test]
fn test_execute_token_only_account_message_receiver_skips_receiver_call() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);

    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );

    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));

    // Mock registry -> mock pool.
    let registry_id = env.register(MockTokenAdminRegistry, ());
    let registry_client = MockTokenAdminRegistryClient::new(&env, &registry_id);
    let pool_id = env.register(MockTokenPool, ());
    let pool_client = MockTokenPoolClient::new(&env, &pool_id);
    registry_client.set_pool(&Address::generate(&env), &pool_id);

    // Mock VVR -> mock verifier so `verify_ccv_quorum` passes.
    let verifier_id = env.register(MockVerifier, ());
    let vvr_id = env.register(MockVvr, ());
    let vvr_client = MockVvrClient::new(&env, &vvr_id);
    vvr_client.set_verifier(&verifier_id);

    let static_config = StaticConfig {
        chain_selector: EXEC_TEST_DEST_CHAIN,
        rmn_proxy: rmn_proxy_id,
        token_admin_registry: registry_id,
    };

    let contract_id = env.register(OffRampContract, (&owner, &static_config));
    let client = OffRampContractClient::new(&env, &contract_id);

    let router = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(&env, &client, router, vvr_id.clone(), onramp.clone(), true);

    // Real SAC token administered by the mock pool (NONEVM-6645 delivery check).
    let dest_token_wire = setup_dest_token(&env, &pool_id).1;

    // Token-only transfer to a separate token receiver (a throwaway
    // contract); the MESSAGE receiver is an account (G... strkey) - accounts
    // have no code, so nothing is routed to them.
    let token_receiver_contract = env.register(MockVerifier, ());
    let token_receiver = offramp_address_field_from_contract(&env, &token_receiver_contract);
    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let message_for = |seq: u64, gas: u32, receiver: &Bytes| CcipMessageV1 {
        source_chain_selector: EXEC_TEST_SRC_CHAIN,
        dest_chain_selector: EXEC_TEST_DEST_CHAIN,
        sequence_number: seq,
        execution_gas_limit: 0,
        ccip_receive_gas_limit: gas,
        finality: 0,
        ccv_and_executor_hash: BytesN::from_array(&env, &[0u8; 32]),
        onramp_address: onramp.clone(),
        offramp_address: offramp_address_field_from_contract(&env, &contract_id),
        sender: Bytes::from_array(&env, &[2u8; 20]),
        receiver: receiver.clone(),
        dest_blob: Bytes::new(&env),
        token_transfer: CcipTokenTransferV1 {
            version: MESSAGE_V1_VERSION,
            amount: BytesN::from_array(&env, &amount_bytes),
            source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
            source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
            dest_token_address: dest_token_wire.clone(),
            token_receiver: token_receiver.clone(),
            extra_data: Bytes::new(&env),
        }
        .to_bytes(&env)
        .unwrap(),
        data: Bytes::new(&env),
    };

    let mut key = [0x71u8; 32];
    key[31] = 9;
    let (_, account_field) = setup_account_receiver(&env, key);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    // Token-only to an account receiver (no data, no receive gas): Success,
    // tokens to the separate token receiver, no receiver call (EVM
    // `_isTokenOnlyTransfer` EOA parity - accounts have no code).
    let msg = message_for(1, 0, &account_field);
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(res.is_ok(), "execute must not trap: {:?}", res.err());
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success,
        "token-only delivery to an account message receiver must succeed"
    );

    // The pool released to the separate token receiver, not the account.
    assert_eq!(
        pool_client.last_receiver(),
        token_receiver_contract,
        "the pool must release to the separate token receiver"
    );

    // EVM parity (`OffRamp.sol:425-426`): receive gas (or data) on an account
    // receiver is still token-only — the payload is dropped, the tokens
    // delivered to the separate token receiver.
    let msg = message_for(2, 200_000, &account_field);
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(res.is_ok(), "execute must not trap: {:?}", res.err());
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success,
        "a payload-bearing message to an account receiver must deliver token-only"
    );
    assert_eq!(
        pool_client.release_count(),
        2,
        "the second message must deliver its tokens to the separate token receiver"
    );
}

#[test]
fn test_execute_token_only_with_gas_to_non_wasm_receivers_delivers_tokens() {
    let (env, client, _receiver_client, pool_client, vvr_id, token_receiver_contract) =
        setup_l10_lane();
    let (sac_address, dest_token_wire) = setup_dest_token(&env, &pool_client.address);
    let token_receiver = offramp_address_field_from_contract(&env, &token_receiver_contract);
    let token_transfer = bnm_token_transfer_field(&env, &dest_token_wire, &token_receiver);
    let receivers = vec![
        &env,
        undeployed_contract_field(&env, [0xB4u8; 32]),
        offramp_address_field_from_contract(&env, &sac_address),
    ];
    let ccvs = vec![&env, vvr_id];
    let verifier_results = vec![&env, Bytes::new(&env)];

    for (i, receiver) in receivers.iter().enumerate() {
        let mut msg = l10_message(
            &env,
            &client.address,
            &token_receiver_contract,
            token_transfer.clone(),
            Bytes::new(&env),
        );
        msg.receiver = receiver.clone();
        msg.sequence_number = i as u64 + 1;
        msg.ccip_receive_gas_limit = 200_000;
        let encoded = msg.to_bytes(&env).unwrap();
        let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

        let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
        assert!(res.is_ok(), "execute must not trap: {:?}", res.err());
        assert_eq!(
            client.get_execution_state(&message_id),
            MessageExecutionState::Success,
            "a gas-limit token transfer to a non-Wasm receiver must deliver token-only"
        );
        assert_eq!(pool_client.release_count(), i as u32 + 1);

        let (required, optional, threshold) = client.get_ccvs_for_message(&encoded);
        assert_eq!(required, ccvs);
        assert_eq!(optional.len(), 0);
        assert_eq!(threshold, 0);
    }

    assert_eq!(pool_client.last_receiver(), token_receiver_contract);
}

#[test]
fn test_execute_wasm_config_abort_records_failure_before_tokens() {
    let (env, client, receiver_client, pool_client, vvr_id, receiver_contract) = setup_l10_lane();
    let (_, token_wire) = setup_dest_bnm_token(&env, &pool_client.address);
    let token_receiver = offramp_address_field_from_contract(&env, &receiver_contract);
    let token_transfer = bnm_token_transfer_field(&env, &token_wire, &token_receiver);

    // A V1-only receiver and a V2 receiver whose config traps both surface as `Abort`.
    // Neither may be downgraded to token-only, which would skip its delivery/security policy.
    let v1_receiver = env.register(TestV1Receiver, ());
    receiver_client.set_config_trap(&true);
    let receivers = vec![
        &env,
        offramp_address_field_from_contract(&env, &v1_receiver),
        offramp_address_field_from_contract(&env, &receiver_contract),
    ];
    let ccvs = vec![&env, vvr_id];
    let verifier_results = vec![&env, Bytes::new(&env)];

    for (i, receiver) in receivers.iter().enumerate() {
        let mut msg = l10_message(
            &env,
            &client.address,
            &receiver_contract,
            token_transfer.clone(),
            Bytes::new(&env),
        );
        msg.receiver = receiver.clone();
        msg.sequence_number = i as u64 + 1;
        msg.ccip_receive_gas_limit = 200_000;
        let encoded = msg.to_bytes(&env).unwrap();
        let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

        let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
        assert!(res.is_ok(), "execute must not trap: {:?}", res.err());
        assert_eq!(
            client.get_execution_state(&message_id),
            MessageExecutionState::Failure
        );
        match client.try_get_ccvs_for_message(&encoded) {
            Err(Ok(e)) => assert_eq!(e, CCIPError::ReceiverError),
            other => panic!("the view must reject the config abort, got {:?}", other),
        }
    }

    assert_eq!(pool_client.release_count(), 0);
    assert_eq!(receiver_client.receive_count(), 0);
}

#[test]
fn test_execute_typed_receiver_config_error_records_failure() {
    let (env, client, receiver_client, pool_client, vvr_id, receiver_contract) = setup_l10_lane();
    receiver_client.set_config_error(&true);

    let (_, token_wire) = setup_dest_bnm_token(&env, &pool_client.address);
    let token_receiver_contract = env.register(MockVerifier, ());
    let token_receiver = offramp_address_field_from_contract(&env, &token_receiver_contract);

    let mut msg = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        bnm_token_transfer_field(&env, &token_wire, &token_receiver),
        Bytes::new(&env),
    );
    msg.ccip_receive_gas_limit = 200_000;
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(res.is_ok(), "execute must not trap: {:?}", res.err());
    let code = last_execution_error_code(&env, &client.address);
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Failure,
        "a typed receiver rejection must fail the message, not deliver token-only"
    );
    assert_eq!(
        code,
        CCIPError::InvalidConfig as u32,
        "the receiver's typed error must surface"
    );
    assert_eq!(
        pool_client.release_count(),
        0,
        "no tokens may move on a receiver rejection"
    );

    match client.try_get_ccvs_for_message(&encoded) {
        Err(Ok(e)) => assert_eq!(e, CCIPError::InvalidConfig),
        other => panic!(
            "the view must fail with the receiver's error, got {:?}",
            other
        ),
    }
}

/// Option B: a payload-carrying message to an undeployed `C…` receiver records a
/// retryable `Failure` BEFORE token movement (deploy-later flows still deliver on
/// re-execution). The payload was paid for, so it is never silently dropped, and
/// tokens are never minted before routing is known deliverable.
#[test]
fn test_execute_payload_to_undeployed_contract_receiver_fails_before_tokens() {
    let (env, client, _receiver_client, pool_client, vvr_id, _receiver_contract) = setup_l10_lane();

    // A `C…` strkey whose contract id has no ledger entry: valid encoding, no code.
    let phantom_receiver = undeployed_contract_field(&env, [0xABu8; 32]);
    let token_receiver_contract = env.register(MockVerifier, ());
    let (_dest_token, dest_token_wire) = setup_dest_token(&env, &pool_client.address);

    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: dest_token_wire,
        token_receiver: offramp_address_field_from_contract(&env, &token_receiver_contract),
        extra_data: Bytes::new(&env),
    };

    let msg = CcipMessageV1 {
        source_chain_selector: EXEC_TEST_SRC_CHAIN,
        dest_chain_selector: EXEC_TEST_DEST_CHAIN,
        sequence_number: 1,
        execution_gas_limit: 0,
        ccip_receive_gas_limit: 0,
        finality: 0,
        ccv_and_executor_hash: BytesN::from_array(&env, &[0u8; 32]),
        onramp_address: sample_onramp_bytes(&env),
        offramp_address: offramp_address_field_from_contract(&env, &client.address),
        sender: Bytes::from_array(&env, &[2u8; 20]),
        receiver: phantom_receiver,
        dest_blob: Bytes::new(&env),
        token_transfer: token_transfer.to_bytes(&env).unwrap(),
        data: Bytes::from_array(&env, b"payload"),
    };
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    // The view agrees with on-chain classification: this message is NOT
    // token-only, and the undeployed receiver fails the consult gate
    // (`ReceiverDoesNotExist`) — the DON sees the same failure `execute` records.
    match client.try_get_ccvs_for_message(&encoded) {
        Err(Ok(e)) => assert_eq!(e, CCIPError::ReceiverDoesNotExist),
        other => panic!(
            "the view must fail on the undeployed receiver, got {:?}",
            other
        ),
    }

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(res.is_ok(), "execute must not trap: {:?}", res.err());
    // Read the event before any other client call: `env.events()` only holds the
    // most recent top-level invocation.
    let code = last_execution_error_code(&env, &client.address);
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Failure,
        "a payload to an undeployed contract must fail retryably, not deliver token-only"
    );
    assert_eq!(code, CCIPError::ReceiverDoesNotExist as u32);
    assert_eq!(
        pool_client.release_count(),
        0,
        "no tokens may move before the receiver gate passes"
    );
}

/// The token receiver check still rejects the empty-`token_receiver` fallback when the
/// message receiver has no code: classification must not mint to an unusable address.
#[test]
fn test_execute_payload_to_non_wasm_receiver_empty_token_receiver_records_failure() {
    let (env, client, _receiver_client, pool_client, vvr_id, _receiver_contract) = setup_l10_lane();

    let phantom_receiver = undeployed_contract_field(&env, [0xABu8; 32]);

    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: undeployed_contract_field(&env, [0xBBu8; 32]),
        token_receiver: Bytes::new(&env),
        extra_data: Bytes::new(&env),
    };

    let msg = CcipMessageV1 {
        source_chain_selector: EXEC_TEST_SRC_CHAIN,
        dest_chain_selector: EXEC_TEST_DEST_CHAIN,
        sequence_number: 1,
        execution_gas_limit: 0,
        ccip_receive_gas_limit: 0,
        finality: 0,
        ccv_and_executor_hash: BytesN::from_array(&env, &[0u8; 32]),
        onramp_address: sample_onramp_bytes(&env),
        offramp_address: offramp_address_field_from_contract(&env, &client.address),
        sender: Bytes::from_array(&env, &[2u8; 20]),
        receiver: phantom_receiver,
        dest_blob: Bytes::new(&env),
        token_transfer: token_transfer.to_bytes(&env).unwrap(),
        data: Bytes::from_array(&env, b"payload"),
    };
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "execute must record a Failure, not trap: {:?}",
        res.err()
    );
    // Read the event before any other client call: `env.events()` only holds the
    // most recent top-level invocation.
    let code = last_execution_error_code(&env, &client.address);
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Failure
    );
    assert_eq!(code, CCIPError::ReceiverDoesNotExist as u32);
    assert_eq!(
        pool_client.release_count(),
        0,
        "nothing may be minted to a token receiver that cannot control it"
    );
}

/// A token receiver with no deployed contract can never authorize a transfer,
/// so tokens minted to it are stuck. Reject it before the pool call.
#[test]
fn test_execute_token_receiver_without_deployed_contract_records_failure() {
    let (env, client, _receiver_client, pool_client, vvr_id, receiver_contract) = setup_l10_lane();

    // A 32-byte token receiver with no ledger entry: decodes to a contract
    // address that has no code.
    let phantom_receiver = undeployed_contract_field(&env, [0xABu8; 32]);
    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: undeployed_contract_field(&env, [0xBBu8; 32]),
        token_receiver: phantom_receiver,
        extra_data: Bytes::new(&env),
    };

    // Token-only (no data, no receive gas): routing is skipped, so only the
    // release path decides this message's outcome.
    let msg = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        token_transfer.to_bytes(&env).unwrap(),
        Bytes::new(&env),
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "a typed pre-release error must be caught per-message: {:?}",
        res
    );
    let code = last_execution_error_code(&env, &client.address);
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Failure,
        "a receiver with no deployed code must record a retryable Failure"
    );
    assert_eq!(code, CCIPError::ReceiverDoesNotExist as u32);
    assert_eq!(
        pool_client.release_count(),
        0,
        "no tokens may move to a receiver that cannot authorize them"
    );
    assert!(
        pool_client.try_last_receiver().is_err(),
        "the pool must never be called for an undeployed token receiver"
    );
}

// ============================================================
// Account (EOA-parity) receivers: receiver resolution by ledger existence
// ============================================================

/// Create an on-ledger Stellar account for `pubkey` (host testutils write a
/// funded ACCOUNT entry directly to storage) and return its `Address` plus the
/// account's `G…` strkey string as wire-format receiver bytes.
fn setup_account_receiver(env: &Env, pubkey: [u8; 32]) -> (Address, Bytes) {
    use alloc::rc::Rc;
    use soroban_sdk::xdr::{
        AccountEntry, AccountEntryExt, AccountId, LedgerEntry, LedgerEntryData, LedgerEntryExt,
        LedgerKey, LedgerKeyAccount, PublicKey, SequenceNumber, Thresholds, Uint256,
    };
    use stellar_strkey::ed25519::PublicKey as StrkeyEd25519;

    let account_id = AccountId(PublicKey::PublicKeyTypeEd25519(Uint256(pubkey)));
    env.host()
        .add_ledger_entry(
            &Rc::new(LedgerKey::Account(LedgerKeyAccount {
                account_id: account_id.clone(),
            })),
            &Rc::new(LedgerEntry {
                last_modified_ledger_seq: 0,
                data: LedgerEntryData::Account(AccountEntry {
                    account_id,
                    balance: 10_000_000_000,
                    seq_num: SequenceNumber(0),
                    num_sub_entries: 0,
                    inflation_dest: None,
                    flags: 0,
                    home_domain: Default::default(),
                    thresholds: Thresholds([1u8, 0, 0, 0]),
                    signers: Default::default(),
                    ext: AccountEntryExt::V0,
                }),
                ext: LedgerEntryExt::V0,
            }),
            None,
        )
        .unwrap();

    let sk = StrkeyEd25519(pubkey);
    (
        Address::from_str(env, sk.to_string().as_str()),
        account_receiver_field(env, pubkey),
    )
}

/// Option B (`docs/token-receiver-encoding-options.md`): receiver typing comes
/// from the strkey version byte inside the signed message, never from ledger
/// existence. `C…` ⇒ contract, `G…` ⇒ account, other strkey kinds rejected,
/// malformed encodings (CRC/length/charset) rejected — all before quorum,
/// token movement, or routing.
#[test]
fn test_receiver_from_strkey_bytes_contract_account_and_rejects() {
    use crate::ResolvedReceiver;

    let env = Env::default();
    env.mock_all_auths();

    // `C…` resolves as a contract — deployed or not; existence is not consulted
    // for typing (the wasm gate for delivery is separate, in
    // `release_or_mint_single_token`).
    let contract = env.register(MockVerifier, ());
    let contract_field = offramp_address_field_from_contract(&env, &contract);
    match crate::OffRampContract::receiver_from_strkey_bytes(&env, &contract_field).unwrap() {
        ResolvedReceiver::Contract(resolved) => assert_eq!(resolved, contract),
        other => panic!(
            "expected a contract receiver, got {:?}",
            matches!(other, ResolvedReceiver::Account(_))
        ),
    }

    // `G…` resolves as an account — funded or not (SEP-41 balances are
    // keyholder-controlled even before the account exists).
    let mut key = [0x42u8; 32];
    key[31] = 1;
    let (account, account_field) = setup_account_receiver(&env, key);
    match crate::OffRampContract::receiver_from_strkey_bytes(&env, &account_field).unwrap() {
        ResolvedReceiver::Account(resolved) => assert_eq!(resolved, account),
        other => panic!(
            "expected an account receiver, got {:?}",
            matches!(other, ResolvedReceiver::Contract(_))
        ),
    }

    // Griefing regression: a keyless account funded at the same 32 bytes as an
    // intended-but-undeployed contract CANNOT steal the classification — the
    // `C…` strkey still types the receiver as a contract. Under the removed
    // existence-based classifier this delivered to the keyless account as
    // `Success` (permanent loss).
    let xdr = contract.clone().to_xdr(&env);
    let mut hash = [0u8; 32];
    for i in 0..32u32 {
        hash[i as usize] = xdr.get(xdr.len() - 32 + i).unwrap();
    }
    let (_griefed_account, _grief_field) = setup_account_receiver(&env, hash);
    match crate::OffRampContract::receiver_from_strkey_bytes(&env, &contract_field).unwrap() {
        ResolvedReceiver::Contract(resolved) => assert_eq!(resolved, contract),
        other => panic!(
            "strkey typing must ignore a funded account at the same bytes, got {:?}",
            matches!(other, ResolvedReceiver::Account(_))
        ),
    }

    // Other strkey kinds (muxed account `M…`) are not CCIP receivers.
    let muxed = "MA7QYNF7SOWQ3GLR2BGMZEHXAVIRZA4KVWLTJJFC7MGXUA74P7UJUAAAAAAAAAAAACJUQ";
    let rejected = Bytes::from_slice(&env, muxed.as_bytes());
    assert!(matches!(
        crate::OffRampContract::receiver_from_strkey_bytes(&env, &rejected),
        Err(CCIPError::UnsupportedReceiverStrkey)
    ));

    // Malformed encodings: empty, legacy raw-32, and a corrupted CRC.
    let bad: Vec<Bytes> = vec![
        &env,
        Bytes::new(&env),
        Bytes::from_array(&env, &[0xABu8; 32]),
        {
            // Valid `C…` strkey with the final checksum character flipped.
            let mut s = contract_field.clone();
            let last = s.get(s.len() - 1).unwrap();
            let flipped = if last == b'A' { b'B' } else { b'A' };
            s.set(s.len() - 1, flipped);
            s
        },
    ];
    for bytes in bad.iter() {
        assert!(
            matches!(
                crate::OffRampContract::receiver_from_strkey_bytes(&env, &bytes.clone()),
                Err(CCIPError::InvalidReceiverAddress)
            ),
            "malformed receiver bytes must be rejected: {:?}",
            bytes
        );
    }
}

#[test]
// The token-only exception needs a decodable 32-byte receiver, so a malformed
// zero receiver carrying data or receive gas fails decoding (InvalidReceiverLength,
// EVM InvalidEVMAddress parity) and records a retryable Failure.
fn test_execute_data_message_with_malformed_zero_receiver_is_rejected() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);

    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );

    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));

    let registry_id = env.register(MockTokenAdminRegistry, ());
    let registry_client = MockTokenAdminRegistryClient::new(&env, &registry_id);
    let pool_id = env.register(MockTokenPool, ());
    registry_client.set_pool(&Address::generate(&env), &pool_id);

    let verifier_id = env.register(MockVerifier, ());
    let vvr_id = env.register(MockVvr, ());
    let vvr_client = MockVvrClient::new(&env, &vvr_id);
    vvr_client.set_verifier(&verifier_id);

    let static_config = StaticConfig {
        chain_selector: EXEC_TEST_DEST_CHAIN,
        rmn_proxy: rmn_proxy_id,
        token_admin_registry: registry_id,
    };

    let contract_id = env.register(OffRampContract, (&owner, &static_config));
    let client = OffRampContractClient::new(&env, &contract_id);

    let router = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(&env, &client, router, vvr_id.clone(), onramp.clone(), true);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let data_message = |env: &Env, receiver: Bytes, seq: u64| CcipMessageV1 {
        source_chain_selector: EXEC_TEST_SRC_CHAIN,
        dest_chain_selector: EXEC_TEST_DEST_CHAIN,
        sequence_number: seq,
        execution_gas_limit: 0,
        ccip_receive_gas_limit: 200_000,
        finality: 0,
        ccv_and_executor_hash: BytesN::from_array(env, &[0u8; 32]),
        onramp_address: onramp.clone(),
        offramp_address: offramp_address_field_from_contract(env, &contract_id),
        sender: Bytes::from_array(env, &[2u8; 20]),
        receiver,
        dest_blob: Bytes::new(env),
        token_transfer: Bytes::new(env),
        data: Bytes::from_array(env, b"payload"),
    };

    // Empty, short, legacy raw-32, and all-zero receivers must NOT get the
    // token-only exception: none is a valid strkey, decoding fails
    // (`InvalidReceiverAddress`), and the message records a retryable Failure
    // instead of a silent token-only Success. Option B has no zero-receiver
    // convention — senders must supply a real `C…`/`G…` address.
    let malformed: Vec<Bytes> = vec![
        &env,
        Bytes::new(&env),
        Bytes::from_array(&env, &[0u8; 16]),
        Bytes::from_array(&env, &[0u8; 32]),
    ];
    for (i, receiver) in malformed.iter().enumerate() {
        let msg = data_message(&env, receiver.clone(), i as u64 + 1);
        let encoded = msg.to_bytes(&env).unwrap();
        let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

        let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
        assert!(
            res.is_ok(),
            "execute must record a Failure, not trap, for a malformed receiver: {:?}",
            res.err()
        );
        assert_eq!(
            client.get_execution_state(&message_id),
            MessageExecutionState::Failure,
            "an empty, short, raw-32, or all-zero receiver carrying data must be rejected, not delivered token-only"
        );
    }

    // EVM parity (`OffRamp.sol:425-426`): a payload to a valid `G…` account
    // receiver is token-only — the data is dropped and the message succeeds;
    // with no token transfer, nothing is delivered.
    let mut key = [0x99u8; 32];
    key[31] = 7;
    let (_, account_field) = setup_account_receiver(&env, key);
    let msg = data_message(&env, account_field, 100);
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(res.is_ok(), "execute must not trap: {:?}", res.err());
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success,
        "a payload to a G… account must succeed token-only, dropping the data"
    );
}

// ============================================================
// Account token receivers: wallet delivery (EVM EOA parity)
// ============================================================

/// Register a custom SEP-41 BnM token whose admin (primary minter) is the
/// mock pool, returning its address and wire strkey. Storage-keyed balances:
/// account holders need no trustline or ledger entry, unlike the SAC fixture.
fn setup_dest_bnm_token(env: &Env, pool: &Address) -> (Address, Bytes) {
    let token = env.register(
        bnm_token::BnmTokenContract,
        (
            pool.clone(),
            String::from_str(env, "Mock BnM"),
            String::from_str(env, "MBNM"),
            7u32,
        ),
    );
    let wire = offramp_address_field_from_contract(env, &token);
    (token, wire)
}

/// The `Address` an account-receiver wire field decodes to.
fn account_address_from_pubkey(env: &Env, pubkey: [u8; 32]) -> Address {
    let sk = stellar_strkey::ed25519::PublicKey(pubkey);
    Address::from_str(env, sk.to_string().as_str())
}

/// A 100-unit token transfer onto the given dest token / token receiver.
fn bnm_token_transfer_field(env: &Env, dest_token_wire: &Bytes, token_receiver: &Bytes) -> Bytes {
    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(env, &amount_bytes),
        source_pool_address: Bytes::from_array(env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(env, &[0x22u8; 20]),
        dest_token_address: dest_token_wire.clone(),
        token_receiver: token_receiver.clone(),
        extra_data: Bytes::new(env),
    }
    .to_bytes(env)
    .unwrap()
}

/// Token-only delivery to a FUNDED account token receiver: the wallet gets
/// the tokens, no receiver call, `Success`.
#[test]
fn test_execute_delivers_tokens_to_funded_account_token_receiver() {
    let (env, client, receiver_client, pool_client, vvr_id, receiver_contract) = setup_l10_lane();
    let (token, token_wire) = setup_dest_bnm_token(&env, &pool_client.address);

    let mut key = [0x5Au8; 32];
    key[31] = 0x11;
    let (account, account_field) = setup_account_receiver(&env, key);

    let msg = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        bnm_token_transfer_field(&env, &token_wire, &account_field),
        Bytes::new(&env),
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(res.is_ok(), "execute must not trap: {:?}", res.err());
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success,
        "token-only delivery to a funded account wallet must succeed"
    );
    assert_eq!(
        pool_client.last_receiver(),
        account,
        "the wallet must receive"
    );
    assert_eq!(
        soroban_sdk::token::Client::new(&env, &token).balance(&account),
        100,
        "the mint must be observable in the wallet's balance"
    );
    assert_eq!(
        receiver_client.receive_count(),
        0,
        "token-only: no receiver call"
    );
}

/// Token-only delivery to an account with NO ledger entry: still `Success` —
/// account token receivers carry no existence check. SEP-41 balances live in
/// the token contract keyed by `Address`; the wallet recovers them by
/// creating the account later. (Contract receivers differ: undeployed `C…`
/// fails retryably with `ReceiverDoesNotExist`.)
#[test]
fn test_execute_delivers_tokens_to_unfunded_account_token_receiver() {
    let (env, client, _receiver_client, pool_client, vvr_id, receiver_contract) = setup_l10_lane();
    let (token, token_wire) = setup_dest_bnm_token(&env, &pool_client.address);

    // No setup_account_receiver: the pubkey has no ACCOUNT ledger entry.
    let mut key = [0x5Bu8; 32];
    key[31] = 0x22;
    let account_field = account_receiver_field(&env, key);
    let account = account_address_from_pubkey(&env, key);

    let msg = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        bnm_token_transfer_field(&env, &token_wire, &account_field),
        Bytes::new(&env),
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(res.is_ok(), "execute must not trap: {:?}", res.err());
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success,
        "an unfunded wallet must still receive — no existence check on account receivers"
    );
    assert_eq!(pool_client.last_receiver(), account);
    assert_eq!(
        soroban_sdk::token::Client::new(&env, &token).balance(&account),
        100
    );
}

/// Data + tokens with split destinations: the payload routes to the `C…`
/// contract receiver while the tokens go to the `G…` wallet token receiver —
/// two independent destinations in one message.
#[test]
fn test_execute_data_to_contract_and_tokens_to_account() {
    let (env, client, receiver_client, pool_client, vvr_id, receiver_contract) = setup_l10_lane();
    let (token, token_wire) = setup_dest_bnm_token(&env, &pool_client.address);

    let mut key = [0x5Cu8; 32];
    key[31] = 0x33;
    let account_field = account_receiver_field(&env, key);
    let account = account_address_from_pubkey(&env, key);

    let msg = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        bnm_token_transfer_field(&env, &token_wire, &account_field),
        Bytes::from_array(&env, b"split send"),
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(res.is_ok(), "execute must not trap: {:?}", res.err());
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success,
        "data→contract + tokens→wallet must both deliver"
    );
    // Tokens went to the wallet, not the contract receiver.
    assert_eq!(pool_client.last_receiver(), account);
    assert_eq!(
        soroban_sdk::token::Client::new(&env, &token).balance(&account),
        100
    );
    // The payload was routed to the contract receiver.
    assert_eq!(
        receiver_client.receive_count(),
        1,
        "the contract receiver must be called"
    );
    assert_eq!(receiver_client.last_received_message_id(), message_id);
}

// ============================================================
// L-10: post-release failures must trap — no double release on retry
// ============================================================

/// Fixture for the L-10 regression tests: an initialized OffRamp with a mock
/// registry→pool lane, a mock VVR→always-Ok verifier as the lane default CCV, the minimal
/// TestRouter wired as the lane router, and a configurable TestReceiver as the message
/// receiver (V2 receiver surface + settable `ccip_receive` failure + delivery counter).
fn setup_l10_lane() -> (
    Env,
    OffRampContractClient<'static>,
    TestReceiverClient<'static>,
    MockTokenPoolClient<'static>,
    Address,
    Address,
) {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);

    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );

    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));

    // Mock registry → mock pool (counting + trappable `release_or_mint`).
    let registry_id = env.register(MockTokenAdminRegistry, ());
    let registry_client = MockTokenAdminRegistryClient::new(&env, &registry_id);
    let pool_id = env.register(MockTokenPool, ());
    let pool_client = MockTokenPoolClient::new(&env, &pool_id);
    registry_client.set_pool(&Address::generate(&env), &pool_id);

    // Mock VVR → always-Ok verifier so `verify_ccv_quorum` passes on the lane default.
    let verifier_id = env.register(MockVerifier, ());
    let vvr_id = env.register(MockVvr, ());
    MockVvrClient::new(&env, &vvr_id).set_verifier(&verifier_id);

    let static_config = StaticConfig {
        chain_selector: EXEC_TEST_DEST_CHAIN,
        rmn_proxy: rmn_proxy_id,
        token_admin_registry: registry_id,
    };

    let contract_id = env.register(OffRampContract, (&owner, &static_config));
    let client = OffRampContractClient::new(&env, &contract_id);

    // The lane router is the minimal TestRouter (real `route_message` forwarding shape),
    // so a receiver `ccip_receive` failure surfaces exactly as it does in production.
    let router_id = env.register(TestRouter, ());
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(&env, &client, router_id, vvr_id.clone(), onramp, true);

    let receiver_contract = env.register(TestReceiver, ());
    let receiver_client = TestReceiverClient::new(&env, &receiver_contract);

    (
        env,
        client,
        receiver_client,
        pool_client,
        vvr_id,
        receiver_contract,
    )
}

/// Build an L-10 message: routing runs (non-empty `data`), `token_transfer` and `data`
/// contents chosen by the caller, empty `token_receiver` (fallback to `message.receiver`).
fn l10_message(
    env: &Env,
    offramp_contract: &Address,
    receiver_contract: &Address,
    token_transfer: Bytes,
    data: Bytes,
) -> CcipMessageV1 {
    CcipMessageV1 {
        source_chain_selector: EXEC_TEST_SRC_CHAIN,
        dest_chain_selector: EXEC_TEST_DEST_CHAIN,
        sequence_number: 1,
        execution_gas_limit: 0,
        ccip_receive_gas_limit: 0,
        finality: 0,
        ccv_and_executor_hash: BytesN::from_array(env, &[0u8; 32]),
        onramp_address: sample_onramp_bytes(env),
        offramp_address: offramp_address_field_from_contract(env, offramp_contract),
        sender: Bytes::from_array(env, &[2u8; 20]),
        receiver: offramp_address_field_from_contract(env, receiver_contract),
        dest_blob: Bytes::new(env),
        token_transfer,
        data,
    }
}

/// L-10 (EVM parity, `OffRamp.sol:401-402` — "If CCIP receiver execution is not
/// successful, revert the call including token transfers"): a token-carrying message whose
/// receiver fails AFTER a successful `release_or_mint` must TRAP (full-tx rollback), not
/// record a retryable `Failure`. Soroban `Err` returns do not roll back writes, so the
/// pre-fix behavior — return the receiver error and record `Failure` with the mint already
/// committed — let a re-execution (allowed from `Failure`) run `release_or_mint` a second
/// time: double token delivery. Trapping rolls the release back with the tx; the message
/// stays `Untouched`, and retrying after the receiver is fixed delivers exactly once.
#[test]
fn test_execute_token_message_receiver_failure_traps_and_rolls_back_release() {
    let (env, client, receiver_client, pool_client, vvr_id, receiver_contract) = setup_l10_lane();

    // The receiver rejects `ccip_receive` on the first attempt. The flag is set in its own
    // committed tx, so it survives the whole-tx rollback of the trapping execute below.
    receiver_client.set_should_fail(&true);

    // Real SAC token administered by the mock pool (NONEVM-6645 delivery check).
    let dest_token_wire = setup_dest_token(&env, &pool_client.address).1;

    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: dest_token_wire,
        token_receiver: Bytes::new(&env), // empty ⇒ fallback to message.receiver
        extra_data: Bytes::new(&env),
    };

    // Token + data: routing runs after the release, so the receiver failure is post-release.
    let msg = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        token_transfer.to_bytes(&env).unwrap(),
        Bytes::from_array(&env, b"payload"),
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    // First attempt: the receiver fails after the pool already released ⇒ the whole tx
    // must revert instead of committing the release plus a retryable Failure.
    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_err(),
        "post-release receiver failure must trap (L-10 / OffRamp.sol:401-402): {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Untouched,
        "the trap must roll back the execution-state write too — no retryable Failure with committed tokens"
    );
    assert!(
        pool_client.try_last_receiver().is_err(),
        "the release/mint must roll back with the trapping tx"
    );
    assert_eq!(
        pool_client.release_count(),
        0,
        "no release may survive the trapping tx"
    );
    assert_eq!(receiver_client.receive_count(), 0);

    // Fix the receiver (separate committed tx) and retry: exactly one release, once delivered.
    receiver_client.set_should_fail(&false);
    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "retry after the receiver is fixed must succeed: {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success
    );
    assert_eq!(pool_client.last_receiver(), receiver_contract);
    assert_eq!(
        pool_client.release_count(),
        1,
        "exactly one committed release across the failure+retry cycle — no double release"
    );
    assert_eq!(
        receiver_client.receive_count(),
        1,
        "exactly one committed delivery"
    );
}

/// L-10 counterpart: a data-only receiver failure has no tokens to roll back, so it must
/// still record a retryable `Failure` — EVM parity, where the sub-call revert undoes
/// nothing and only the outer frame's FAILURE write survives. A later retry (re-execution
/// from `Failure` is allowed) delivers exactly once.
#[test]
fn test_execute_data_only_receiver_failure_records_retryable_failure() {
    let (env, client, receiver_client, _pool_client, vvr_id, receiver_contract) = setup_l10_lane();

    receiver_client.set_should_fail(&true);

    // Data-only: no token transfer, non-empty data so routing runs.
    let msg = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        Bytes::new(&env),
        Bytes::from_array(&env, b"payload"),
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    // First attempt: records Failure — must NOT trap (nothing was released to roll back).
    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "data-only receiver failure must record a retryable Failure, not trap: {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Failure
    );
    assert_eq!(receiver_client.receive_count(), 0);

    // Retry after the receiver is fixed: Failure → Success, delivered exactly once.
    receiver_client.set_should_fail(&false);
    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "retry from Failure after the receiver is fixed must succeed: {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success
    );
    assert_eq!(receiver_client.receive_count(), 1);
}

/// The OffRamp has no reentrancy guard of its own: the Soroban host rejects any call into a
/// contract already on the call stack. A receiver that calls back into `execute` therefore
/// fails its own delivery. The nested message is a different, otherwise executable message, so
/// replay protection cannot be what stops it; executing it directly afterwards proves that.
#[test]
fn test_execute_reentrant_receiver_is_rejected_by_host() {
    let (env, client, receiver_client, _pool_client, vvr_id, receiver_contract) = setup_l10_lane();
    let ccvs = vec![&env, vvr_id];
    let verifier_results = vec![&env, Bytes::new(&env)];
    let payload = Bytes::from_array(&env, b"payload");

    let mut nested = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        Bytes::new(&env),
        payload.clone(),
    );
    nested.sequence_number = 2;
    let nested_encoded = nested.to_bytes(&env).unwrap();
    let nested_id = CcipMessageV1::compute_message_id_from_bytes(&env, &nested_encoded);

    let reentrant_receiver = env.register(
        ReentrantReceiver,
        (&client.address, &nested_encoded, &ccvs, &verifier_results),
    );
    let outer = l10_message(
        &env,
        &client.address,
        &reentrant_receiver,
        Bytes::new(&env),
        payload,
    );
    let outer_encoded = outer.to_bytes(&env).unwrap();
    let outer_id = CcipMessageV1::compute_message_id_from_bytes(&env, &outer_encoded);

    client.execute(&outer_encoded, &ccvs, &verifier_results, &0u32);
    assert_eq!(
        last_execution_error_code(&env, &client.address),
        CCIPError::ReceiverError as u32
    );
    assert_eq!(
        client.get_execution_state(&outer_id),
        MessageExecutionState::Failure
    );
    assert_eq!(
        client.get_execution_state(&nested_id),
        MessageExecutionState::Untouched
    );
    assert_eq!(receiver_client.receive_count(), 0);

    // Control: the same nested message succeeds when it is not a re-entrant call.
    client.execute(&nested_encoded, &ccvs, &verifier_results, &0u32);
    assert_eq!(
        client.get_execution_state(&nested_id),
        MessageExecutionState::Success
    );
    assert_eq!(receiver_client.receive_count(), 1);
}

/// L-10 pool path (user-confirmed deliberate divergence): the offramp calls
/// `release_or_mint` WITHOUT a try-catch, so a trapping pool reverts the whole execute tx
/// (message stays `Untouched`, retryable by resubmission). EVM instead records a FAILURE
/// with `TokenHandlingError` (`OffRamp.sol:820-835`) — an observability-only divergence;
/// retryability is equivalent. Clearing the trap and resubmitting delivers exactly once.
#[test]
fn test_execute_pool_release_trap_reverts_whole_tx() {
    let (env, client, receiver_client, pool_client, vvr_id, receiver_contract) = setup_l10_lane();

    pool_client.set_trap_release(&true);

    // Real SAC token administered by the mock pool (NONEVM-6645 delivery check).
    let dest_token_wire = setup_dest_token(&env, &pool_client.address).1;

    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: dest_token_wire,
        token_receiver: Bytes::new(&env), // empty ⇒ fallback to message.receiver
        extra_data: Bytes::new(&env),
    };

    let msg = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        token_transfer.to_bytes(&env).unwrap(),
        Bytes::from_array(&env, b"payload"),
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    // The pool traps mid-release ⇒ the whole tx reverts; nothing is committed.
    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_err(),
        "a trapping pool must revert the whole execute tx (retryable by resubmission): {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Untouched
    );
    assert!(pool_client.try_last_receiver().is_err());
    assert_eq!(pool_client.release_count(), 0);
    assert_eq!(receiver_client.receive_count(), 0);

    // Clear the trap (separate committed tx) and resubmit: exactly once.
    pool_client.set_trap_release(&false);
    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "resubmission after the pool trap clears must succeed: {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success
    );
    assert_eq!(pool_client.release_count(), 1);
    assert_eq!(receiver_client.receive_count(), 1);
}

/// NONEVM-6645 / pool-delivery verification: a pool that reports full delivery but
/// actually moves FEWER tokens must NOT finalize `Success` — the offramp snapshots the
/// receiver's balance around `release_or_mint` and traps on mismatch, reverting the whole
/// execute tx (message stays `Untouched`, retriable). Resubmitting after the pool is
/// fixed delivers exactly once.
#[test]
fn test_execute_pool_underdelivery_traps_and_is_retriable() {
    let (env, client, receiver_client, pool_client, vvr_id, receiver_contract) = setup_l10_lane();

    // The pool claims the full amount but mints 1 unit short.
    pool_client.set_skim_release(&1);

    let (dest_token, dest_token_wire) = setup_dest_token(&env, &pool_client.address);

    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: dest_token_wire,
        token_receiver: Bytes::new(&env), // empty ⇒ fallback to message.receiver
        extra_data: Bytes::new(&env),
    };

    let msg = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        token_transfer.to_bytes(&env).unwrap(),
        Bytes::from_array(&env, b"payload"),
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    // Delivered (99) != reported (100) ⇒ the whole tx traps; nothing commits.
    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_err(),
        "a pool that under-delivers must trap the whole execute tx (no false Success): {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Untouched,
        "no Success without actual token delivery"
    );
    assert_eq!(pool_client.release_count(), 0);
    assert_eq!(receiver_client.receive_count(), 0);

    // Fix the pool (separate committed tx) and resubmit: full delivery, exactly once.
    pool_client.set_skim_release(&0);
    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "resubmission after the pool is fixed must succeed: {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success
    );
    assert_eq!(pool_client.release_count(), 1);
    assert_eq!(receiver_client.receive_count(), 1);
    assert_eq!(
        soroban_sdk::token::Client::new(&env, &dest_token).balance(&receiver_contract),
        100,
        "the receiver's balance delta equals the reported destination amount"
    );
}

#[test]
fn test_execute_pool_zero_delivery_zero_report_traps() {
    let (env, client, receiver_client, pool_client, vvr_id, receiver_contract) = setup_l10_lane();

    pool_client.set_skim_release(&100);
    pool_client.set_report_delivered(&true);

    let (dest_token, dest_token_wire) = setup_dest_token(&env, &pool_client.address);

    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: dest_token_wire,
        token_receiver: Bytes::new(&env), // empty ⇒ fallback to message.receiver
        extra_data: Bytes::new(&env),
    };

    let msg = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        token_transfer.to_bytes(&env).unwrap(),
        Bytes::from_array(&env, b"payload"),
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_err(),
        "a pool that delivers and reports 0 must trap the whole execute tx: {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Untouched,
        "no Success without actual token delivery"
    );
    assert_eq!(pool_client.release_count(), 0);
    assert_eq!(receiver_client.receive_count(), 0);
    assert_eq!(
        soroban_sdk::token::Client::new(&env, &dest_token).balance(&receiver_contract),
        0,
        "nothing was delivered"
    );

    pool_client.set_skim_release(&0);
    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "resubmission after the pool is fixed must succeed: {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success
    );
    assert_eq!(pool_client.release_count(), 1);
    assert_eq!(receiver_client.receive_count(), 1);
    assert_eq!(
        soroban_sdk::token::Client::new(&env, &dest_token).balance(&receiver_contract),
        100
    );
}

#[test]
fn test_execute_pool_as_own_token_receiver_checks_signed_amount() {
    let (env, client, receiver_client, pool_client, vvr_id, receiver_contract) = setup_l10_lane();

    pool_client.set_self_receiver_noop(&true);
    pool_client.set_skim_release(&100);
    pool_client.set_report_delivered(&true);

    let (dest_token, dest_token_wire) = setup_dest_token(&env, &pool_client.address);
    let pool_field = offramp_address_field_from_contract(&env, &pool_client.address);

    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: dest_token_wire,
        token_receiver: pool_field,
        extra_data: Bytes::new(&env),
    };

    let msg = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        token_transfer.to_bytes(&env).unwrap(),
        Bytes::from_array(&env, b"payload"),
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_err(),
        "a pool receiver's report must match the signed message amount: {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Untouched
    );
    assert_eq!(pool_client.release_count(), 0);
    assert_eq!(receiver_client.receive_count(), 0);
    assert_eq!(
        soroban_sdk::token::Client::new(&env, &dest_token).balance(&pool_client.address),
        0
    );

    pool_client.set_skim_release(&0);
    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "a matching report must allow the zero-delta self-transfer: {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success
    );
    assert_eq!(pool_client.release_count(), 1);
    assert_eq!(receiver_client.receive_count(), 1);
    assert_eq!(
        soroban_sdk::token::Client::new(&env, &dest_token).balance(&pool_client.address),
        0,
        "the self-transfer moved nothing"
    );
    assert_eq!(
        soroban_sdk::token::Client::new(&env, &dest_token).balance(&receiver_contract),
        0,
        "the message receiver holds no tokens: the pool was the token receiver"
    );
}

#[test]
fn test_execute_token_transfer_remote_decimals_conversion_passes() {
    let (env, client, receiver_client, pool_client, vvr_id, receiver_contract) = setup_l10_lane();

    let (dest_token, dest_token_wire) = setup_dest_token(&env, &pool_client.address);

    let mut amount_bytes = [0u8; 32];
    amount_bytes[16..32].copy_from_slice(&1_000_000_000_000_000_000u128.to_be_bytes());
    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: dest_token_wire,
        token_receiver: Bytes::new(&env), // empty ⇒ fallback to message.receiver
        extra_data: encode_local_decimals(&env, 18u32).unwrap(),
    };

    let msg = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        token_transfer.to_bytes(&env).unwrap(),
        Bytes::new(&env),
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "a correct release across a decimals change must not trap: {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success
    );
    assert_eq!(pool_client.release_count(), 1);
    assert_eq!(
        receiver_client.receive_count(),
        0,
        "token-only message skips routing"
    );
    assert_eq!(
        soroban_sdk::token::Client::new(&env, &dest_token).balance(&receiver_contract),
        10_000_000,
        "the delivered amount is the wire amount converted to local decimals"
    );
}

fn assert_decimal_conversion_traps_and_stays_untouched(amount_bytes: [u8; 32], extra_data: &[u8]) {
    let (env, client, receiver_client, pool_client, vvr_id, receiver_contract) = setup_l10_lane();

    let (dest_token, dest_token_wire) = setup_dest_token(&env, &pool_client.address);

    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: dest_token_wire,
        token_receiver: Bytes::new(&env), // empty ⇒ fallback to message.receiver
        extra_data: Bytes::from_slice(&env, extra_data),
    };

    let msg = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        token_transfer.to_bytes(&env).unwrap(),
        Bytes::from_array(&env, b"payload"),
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_err(),
        "decimal conversion failure must trap the whole execute tx: {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Untouched,
        "a decimal conversion failure must not record Failure"
    );
    assert_eq!(pool_client.release_count(), 0);
    assert_eq!(receiver_client.receive_count(), 0);
    assert_eq!(
        soroban_sdk::token::Client::new(&env, &dest_token).balance(&receiver_contract),
        0
    );
}

#[test]
fn test_execute_bad_remote_decimals_traps_and_stays_untouched() {
    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    assert_decimal_conversion_traps_and_stays_untouched(amount_bytes, &[0u8; 31]);
}

#[test]
fn test_execute_decimal_amount_overflow_traps_and_stays_untouched() {
    let mut amount_bytes = [0u8; 32];
    amount_bytes[16..32].copy_from_slice(&i128::MAX.to_be_bytes());
    assert_decimal_conversion_traps_and_stays_untouched(amount_bytes, &[0u8; 32]);
}

// ============================================================
// try_* conversion: typed callee errors record per-message Failure
// (EVM `OffRamp.execute`'s `_callWithGasBuffer` catch-all parity)
// ============================================================

/// A pool whose `get_required_ccvs` returns a typed `Err` must be caught at the
/// per-message boundary: the execute tx SUCCEEDS, the message records `Failure`
/// with the typed code in the event's `return_data`, and nothing is released.
/// Pre-conversion the non-try call host-aborted the whole tx — no `Failure`
/// record, and every other message in the report aborted with it.
#[test]
fn test_execute_pool_required_ccvs_typed_error_records_failure() {
    let (env, client, receiver_client, pool_client, vvr_id, receiver_contract) = setup_l10_lane();

    pool_client.set_fail_required_ccvs(&true);

    // Real SAC token administered by the mock pool (NONEVM-6645 delivery check).
    let dest_token_wire = setup_dest_token(&env, &pool_client.address).1;

    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: dest_token_wire,
        token_receiver: Bytes::new(&env), // empty ⇒ fallback to message.receiver
        extra_data: Bytes::new(&env),
    };

    let msg = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        token_transfer.to_bytes(&env).unwrap(),
        Bytes::from_array(&env, b"payload"),
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    // The view surfaces the typed error instead of host-panicking (EVM's view
    // reverting with the reason).
    assert!(matches!(
        client.try_get_ccvs_for_message(&encoded),
        Err(Ok(CCIPError::InvalidTokenAmount))
    ));

    // Typed pool error during execute ⇒ tx succeeds, message records `Failure`
    // with the typed code, zero releases/receives. The event must be read
    // BEFORE any further client call: `env.events()` reflects only the most
    // recent top-level invocation.
    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "a typed pool error must be caught per-message: {:?}",
        res
    );
    let code = last_execution_error_code(&env, &client.address);
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Failure
    );
    assert_eq!(code, CCIPError::InvalidTokenAmount as u32);
    assert_eq!(pool_client.release_count(), 0);
    assert_eq!(receiver_client.receive_count(), 0);

    // A failing retry of the already-Failed message makes no progress ⇒ revert
    // (EVM `NoStateProgressMade`); the rollback keeps the state at `Failure`.
    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        matches!(res, Err(Ok(CCIPError::NoStateProgressMade))),
        "a failed retry of an already-FAILED message must revert NoStateProgressMade: {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Failure
    );

    // Clear the failure (separate committed tx) and resubmit: exactly once.
    pool_client.set_fail_required_ccvs(&false);
    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "resubmission after the pool error clears must succeed: {:?}",
        res
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success
    );
    assert_eq!(pool_client.release_count(), 1);
    assert_eq!(receiver_client.receive_count(), 1);
}

#[test]
fn test_execute_receiver_config_error_recorded_before_pool_error() {
    let (env, client, receiver_client, pool_client, vvr_id, receiver_contract) = setup_l10_lane();

    pool_client.set_fail_required_ccvs(&true);
    receiver_client.set_config_error(&true);

    let dest_token_wire = setup_dest_token(&env, &pool_client.address).1;

    let msg = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        bnm_token_transfer_field(&env, &dest_token_wire, &Bytes::new(&env)),
        Bytes::from_array(&env, b"payload"),
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "the receiver error must be caught per-message: {:?}",
        res
    );
    let code = last_execution_error_code(&env, &client.address);
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Failure
    );
    assert_eq!(code, CCIPError::InvalidConfig as u32);
    assert_eq!(pool_client.release_count(), 0);
    assert_eq!(receiver_client.receive_count(), 0);
}

/// A resolver whose `get_inbound_implementation` returns a typed `Err` must
/// likewise record `Failure` with the resolver's code (not abort the tx).
#[test]
fn test_execute_resolver_typed_error_records_failure() {
    let (env, client, receiver_client, pool_client, vvr_id, receiver_contract) = setup_l10_lane();

    MockVvrClient::new(&env, &vvr_id).set_fail_inbound(&true);

    // Real SAC token administered by the mock pool (NONEVM-6645 delivery check).
    let dest_token_wire = setup_dest_token(&env, &pool_client.address).1;

    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: dest_token_wire,
        token_receiver: Bytes::new(&env),
        extra_data: Bytes::new(&env),
    };

    let msg = l10_message(
        &env,
        &client.address,
        &receiver_contract,
        token_transfer.to_bytes(&env).unwrap(),
        Bytes::from_array(&env, b"payload"),
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let ccvs = vec![&env, vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "a typed resolver error must be caught per-message: {:?}",
        res
    );
    let code = last_execution_error_code(&env, &client.address);
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Failure
    );
    assert_eq!(code, CCIPError::InboundImplementationNotFound as u32);
    assert_eq!(pool_client.release_count(), 0);
    assert_eq!(receiver_client.receive_count(), 0);
}

// ============================================================
// H-10 / INV-TO-4: token-only destination skips the default-CCV floor
// ============================================================

/// A token-only transfer (no data, no ccipReceive gas, tokens present) to a pool that mandates
/// its OWN CCVs — distinct from the lane defaults — and does NOT fold defaults, must succeed when
/// exactly the pool's CCVs attest. The previous "≥1 default verifies when no lane-mandated CCVs
/// exist" floor rejected this (CCVQuorumNotMet) even though EVM `_getCCVsForMessage`'s token-only
/// arm accepts it: required = pool-required + lane-mandated only, no default floor.
#[test]
fn test_execute_token_only_skips_default_ccv_floor() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);

    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );

    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));

    let registry_id = env.register(MockTokenAdminRegistry, ());
    let registry_client = MockTokenAdminRegistryClient::new(&env, &registry_id);
    let pool_id = env.register(MockTokenPool, ());
    let pool_client = MockTokenPoolClient::new(&env, &pool_id);
    registry_client.set_pool(&Address::generate(&env), &pool_id);

    // Two independent VVR→verifier chains: the lane default, and the pool's own mandated CCV.
    let default_verifier_id = env.register(MockVerifier, ());
    let default_vvr_id = env.register(MockVvr, ());
    MockVvrClient::new(&env, &default_vvr_id).set_verifier(&default_verifier_id);

    let pool_verifier_id = env.register(MockVerifier, ());
    let pool_vvr_id = env.register(MockVvr, ());
    MockVvrClient::new(&env, &pool_vvr_id).set_verifier(&pool_verifier_id);

    // The pool mandates its own CCV and does NOT fold lane defaults.
    pool_client.set_required_ccvs(&vec![&env, pool_vvr_id.clone()], &false);

    // Real SAC token administered by the mock pool (NONEVM-6645 delivery check).
    let dest_token_wire = setup_dest_token(&env, &pool_id).1;

    let static_config = StaticConfig {
        chain_selector: EXEC_TEST_DEST_CHAIN,
        rmn_proxy: rmn_proxy_id,
        token_admin_registry: registry_id,
    };

    let contract_id = env.register(OffRampContract, (&owner, &static_config));
    let client = OffRampContractClient::new(&env, &contract_id);

    // Lane carries a default CCV (the lane default) and NO lane-mandated CCVs. The H-10 bug
    // is that this default was force-required for token-only transfers regardless of the pool.
    let router = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(
        &env,
        &client,
        router,
        default_vvr_id.clone(),
        onramp.clone(),
        true,
    );

    let receiver_contract = env.register(MockVerifier, ());
    let receiver_field = offramp_address_field_from_contract(&env, &receiver_contract);

    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: dest_token_wire,
        token_receiver: receiver_field.clone(),
        extra_data: Bytes::new(&env),
    };

    // Token-only message (no data, no ccipReceive gas).
    let msg = CcipMessageV1 {
        source_chain_selector: EXEC_TEST_SRC_CHAIN,
        dest_chain_selector: EXEC_TEST_DEST_CHAIN,
        sequence_number: 1,
        execution_gas_limit: 0,
        ccip_receive_gas_limit: 0,
        finality: 0,
        ccv_and_executor_hash: BytesN::from_array(&env, &[0u8; 32]),
        onramp_address: onramp,
        offramp_address: offramp_address_field_from_contract(&env, &contract_id),
        sender: Bytes::from_array(&env, &[2u8; 20]),
        receiver: receiver_field,
        dest_blob: Bytes::new(&env),
        token_transfer: token_transfer.to_bytes(&env).unwrap(),
        data: Bytes::new(&env),
    };
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    // The DON supplies ONLY the pool's mandated CCV — NOT the lane default. Before H-10 this
    // failed with CCVQuorumNotMet (mandated_count==0 && default_verified==0); now it succeeds.
    let ccvs = vec![&env, pool_vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "token-only to a pool-mandated CCV must not trap: {:?}",
        res.err()
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success,
        "token-only transfer with only the pool's own CCV must succeed (H-10: no default floor)"
    );
}

/// H-10 negative case: the pool's mandated CCV must still be supplied. Omitting it fails with
/// `RequiredCCVMissing` (the floor is gone, but the required-set model still enforces pool CCVs).
#[test]
fn test_execute_token_only_still_requires_pool_ccvs() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);

    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );

    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));

    let registry_id = env.register(MockTokenAdminRegistry, ());
    let registry_client = MockTokenAdminRegistryClient::new(&env, &registry_id);
    let pool_id = env.register(MockTokenPool, ());
    let pool_client = MockTokenPoolClient::new(&env, &pool_id);
    registry_client.set_pool(&Address::generate(&env), &pool_id);

    let default_verifier_id = env.register(MockVerifier, ());
    let default_vvr_id = env.register(MockVvr, ());
    MockVvrClient::new(&env, &default_vvr_id).set_verifier(&default_verifier_id);

    let pool_verifier_id = env.register(MockVerifier, ());
    let pool_vvr_id = env.register(MockVvr, ());
    MockVvrClient::new(&env, &pool_vvr_id).set_verifier(&pool_verifier_id);

    pool_client.set_required_ccvs(&vec![&env, pool_vvr_id.clone()], &false);

    // Real SAC token administered by the mock pool (NONEVM-6645 delivery check).
    let dest_token_wire = setup_dest_token(&env, &pool_id).1;

    let static_config = StaticConfig {
        chain_selector: EXEC_TEST_DEST_CHAIN,
        rmn_proxy: rmn_proxy_id,
        token_admin_registry: registry_id,
    };

    let contract_id = env.register(OffRampContract, (&owner, &static_config));
    let client = OffRampContractClient::new(&env, &contract_id);

    let router = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(
        &env,
        &client,
        router,
        default_vvr_id.clone(),
        onramp.clone(),
        true,
    );

    let receiver_contract = env.register(MockVerifier, ());
    let receiver_field = offramp_address_field_from_contract(&env, &receiver_contract);

    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: dest_token_wire,
        token_receiver: receiver_field.clone(),
        extra_data: Bytes::new(&env),
    };

    let msg = CcipMessageV1 {
        source_chain_selector: EXEC_TEST_SRC_CHAIN,
        dest_chain_selector: EXEC_TEST_DEST_CHAIN,
        sequence_number: 1,
        execution_gas_limit: 0,
        ccip_receive_gas_limit: 0,
        finality: 0,
        ccv_and_executor_hash: BytesN::from_array(&env, &[0u8; 32]),
        onramp_address: onramp,
        offramp_address: offramp_address_field_from_contract(&env, &contract_id),
        sender: Bytes::from_array(&env, &[2u8; 20]),
        receiver: receiver_field,
        dest_blob: Bytes::new(&env),
        token_transfer: token_transfer.to_bytes(&env).unwrap(),
        data: Bytes::new(&env),
    };
    let encoded = msg.to_bytes(&env).unwrap();

    // Supply the lane DEFAULT instead of the pool's mandated CCV. The default is not in the
    // required set (pool said include_defaults=false), so this must be recorded as `Failure`
    // — with `RequiredCCVMissing` (#116), NOT the old default-floor `CCVQuorumNotMet` (#108).
    // `execute` catches per-message contract errors and records `Failure` (returns Ok), so we
    // assert on the execution state rather than a trap.
    let ccvs = vec![&env, default_vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "execute must not trap on a quorum failure: {:?}",
        res.err()
    );
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Failure,
        "token-only transfer must fail when the pool's mandated CCV is missing (RequiredCCVMissing)"
    );
}

#[test]
fn test_get_ccvs_for_message_token_only_dedups_pool_ccvs() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);

    let registry_id = env.register(MockTokenAdminRegistry, ());
    let pool_id = env.register(MockTokenPool, ());
    MockTokenAdminRegistryClient::new(&env, &registry_id)
        .set_pool(&Address::generate(&env), &pool_id);

    let pool_vvr_id = env.register(MockVvr, ());
    MockTokenPoolClient::new(&env, &pool_id).set_required_ccvs(
        &vec![&env, pool_vvr_id.clone(), pool_vvr_id.clone()],
        &false,
    );

    let dest_token_wire = setup_dest_token(&env, &pool_id).1;

    let static_config = StaticConfig {
        chain_selector: EXEC_TEST_DEST_CHAIN,
        rmn_proxy: Address::generate(&env),
        token_admin_registry: registry_id,
    };
    let contract_id = env.register(OffRampContract, (&owner, &static_config));
    let client = OffRampContractClient::new(&env, &contract_id);

    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(
        &env,
        &client,
        Address::generate(&env),
        env.register(MockVvr, ()),
        onramp.clone(),
        true,
    );

    let receiver_field = account_receiver_field(&env, [0x44u8; 32]);
    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let msg = CcipMessageV1 {
        source_chain_selector: EXEC_TEST_SRC_CHAIN,
        dest_chain_selector: EXEC_TEST_DEST_CHAIN,
        sequence_number: 1,
        execution_gas_limit: 0,
        ccip_receive_gas_limit: 0,
        finality: 0,
        ccv_and_executor_hash: BytesN::from_array(&env, &[0u8; 32]),
        onramp_address: onramp,
        offramp_address: offramp_address_field_from_contract(&env, &contract_id),
        sender: Bytes::from_array(&env, &[2u8; 20]),
        receiver: receiver_field.clone(),
        dest_blob: Bytes::new(&env),
        token_transfer: CcipTokenTransferV1 {
            version: MESSAGE_V1_VERSION,
            amount: BytesN::from_array(&env, &amount_bytes),
            source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
            source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
            dest_token_address: dest_token_wire,
            token_receiver: receiver_field,
            extra_data: Bytes::new(&env),
        }
        .to_bytes(&env)
        .unwrap(),
        data: Bytes::new(&env),
    };

    let (required, optional, threshold) = client.get_ccvs_for_message(&msg.to_bytes(&env).unwrap());
    assert_eq!(required, vec![&env, pool_vvr_id]);
    assert_eq!(optional.len(), 0);
    assert_eq!(threshold, 0);
}

/// M-13 / INV-DST-9: a token-only inbound message whose pool returns an EMPTY required
/// CCV list with `include_defaults = false` must NOT be executed with zero verification.
/// EVM `OffRamp._getCCVsForMessage` treats an empty pool-returned list as "use lane
/// defaults"; the Stellar flattener must do the same, so the lane `default_ccvs` become
/// the required verify set. Two assertions close the bypass hole:
///  1. Supplying the lane default CCV SUCCEEDS (the default was upgraded into the
///     required set by the empty-pool⇒defaults short-circuit).
///  2. Supplying NO CCVs FAILS with `RequiredCCVMissing` — the OLD (pre-M-13) code would
///     have bypassed verification entirely and executed the message with zero checks.
#[test]
fn test_execute_token_only_empty_pool_falls_back_to_defaults() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);

    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );

    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));

    let registry_id = env.register(MockTokenAdminRegistry, ());
    let registry_client = MockTokenAdminRegistryClient::new(&env, &registry_id);
    let pool_id = env.register(MockTokenPool, ());
    let pool_client = MockTokenPoolClient::new(&env, &pool_id);
    registry_client.set_pool(&Address::generate(&env), &pool_id);

    let default_verifier_id = env.register(MockVerifier, ());
    let default_vvr_id = env.register(MockVvr, ());
    MockVvrClient::new(&env, &default_vvr_id).set_verifier(&default_verifier_id);

    // Pool returns NO required CCVs and does NOT fold in lane defaults. Before M-13 this
    // yielded an empty `flattened` set; the empty-pool⇒defaults upgrade must turn this
    // into the lane defaults instead.
    pool_client.set_required_ccvs(&Vec::new(&env), &false);

    // Real SAC token administered by the mock pool (NONEVM-6645 delivery check).
    let dest_token_wire = setup_dest_token(&env, &pool_id).1;

    let static_config = StaticConfig {
        chain_selector: EXEC_TEST_DEST_CHAIN,
        rmn_proxy: rmn_proxy_id,
        token_admin_registry: registry_id,
    };

    let contract_id = env.register(OffRampContract, (&owner, &static_config));
    let client = OffRampContractClient::new(&env, &contract_id);

    let router = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(
        &env,
        &client,
        router,
        default_vvr_id.clone(),
        onramp.clone(),
        true,
    );

    let receiver_contract = env.register(MockVerifier, ());
    let receiver_field = offramp_address_field_from_contract(&env, &receiver_contract);

    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: dest_token_wire,
        token_receiver: receiver_field.clone(),
        extra_data: Bytes::new(&env),
    };

    let msg = CcipMessageV1 {
        source_chain_selector: EXEC_TEST_SRC_CHAIN,
        dest_chain_selector: EXEC_TEST_DEST_CHAIN,
        sequence_number: 1,
        execution_gas_limit: 0,
        ccip_receive_gas_limit: 0,
        finality: 0,
        ccv_and_executor_hash: BytesN::from_array(&env, &[0u8; 32]),
        onramp_address: onramp,
        offramp_address: offramp_address_field_from_contract(&env, &contract_id),
        sender: Bytes::from_array(&env, &[2u8; 20]),
        receiver: receiver_field,
        dest_blob: Bytes::new(&env),
        token_transfer: token_transfer.to_bytes(&env).unwrap(),
        data: Bytes::new(&env),
    };
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    // (1) Supplying the lane default SUCCEEDS — the empty pool list was upgraded to defaults.
    let ccvs = vec![&env, default_vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env)];
    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "execute must not trap when the upgraded default CCV is supplied: {:?}",
        res.err()
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success,
        "token-only transfer with an empty pool list must succeed by verifying the lane \
         defaults (M-13: empty-pool⇒defaults), not bypass verification"
    );

    // (2) A second, identical message supplying NO CCVs must FAIL — the defaults are now
    // REQUIRED, so omitting them is `RequiredCCVMissing`. Pre-M-13 this would have executed
    // with zero verifier checks (the INV-DST-9 bypass). Bump the sequence so it is a fresh
    // execution-state entry.
    let mut msg2 = msg.clone();
    msg2.sequence_number = 2;
    let encoded2 = msg2.to_bytes(&env).unwrap();
    let message_id2 = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded2);

    let empty_ccvs: Vec<Address> = Vec::new(&env);
    let empty_results: Vec<Bytes> = Vec::new(&env);
    let res2 = client.try_execute(&encoded2, &empty_ccvs, &empty_results, &0u32);
    assert!(
        res2.is_ok(),
        "execute must not trap on a quorum failure: {:?}",
        res2.err()
    );
    assert_eq!(
        client.get_execution_state(&message_id2),
        MessageExecutionState::Failure,
        "token-only transfer with an empty pool list and NO supplied CCVs must FAIL \
         (RequiredCCVMissing) — the lane defaults are required, closing the INV-DST-9 \
         verification-bypass hole"
    );
}

// ============================================================
// M-12 / INV-DST-20: extra executor-supplied CCVs are dropped, not verified
// ============================================================

/// M-12 / INV-DST-20 (pure helper): `build_verify_indices` must queue ONLY the required
/// CCVs plus the first `optional_threshold` present optionals — mirroring EVM
/// `_ensureCCVQuorumIsReached`'s `ccvsToQuery`/`dataIndexes` (OffRamp.sol:624-683). Any
/// other supplied CCV (an extra, or an optional beyond the threshold) is dropped and never
/// verified, so a reverting/slow extra cannot grief delivery. This exercises the helper
/// directly (no contract setup / live verifier) and pins both dropped branches:
///   - the extra `X` (index 3, not required/optional) is excluded;
///   - the over-threshold optional `O2` (index 2) is excluded once the threshold (1) is met
///     by `O1` (the `optional_present >= optional_threshold` break at lib.rs:883).
#[test]
fn test_build_verify_indices_drops_extra_and_over_threshold_optional() {
    let env = Env::default();

    let required = vec![
        &env,
        Address::generate(&env), // R  → index 0
    ];
    let optional = vec![
        &env,
        Address::generate(&env), // O1 → index 1
        Address::generate(&env), // O2 → index 2 (over threshold, must be dropped)
    ];
    // ccvs ordering: [R, O1, O2, X] — X is an extra (index 3) not in required/optional.
    let ccvs = vec![
        &env,
        required.get(0).unwrap().clone(),
        optional.get(0).unwrap().clone(),
        optional.get(1).unwrap().clone(),
        Address::generate(&env), // X → index 3 (extra, must be dropped)
    ];

    let indices = OffRampContract::build_verify_indices(&env, &required, &optional, 1, &ccvs)
        .expect("quorum is present (R + at least 1 optional)");

    // Only R (0) and the first present optional O1 (1) are queued; O2 (2) and X (3) are
    // dropped — a reverting verifier at either of those indices would never be queried.
    assert_eq!(
        indices,
        vec![&env, 0u32, 1u32],
        "extras and over-threshold optionals must be dropped from the verify set"
    );
}

/// M-12 / INV-DST-20 (end-to-end, token-only): an extra CCV supplied by the executor that
/// is NOT in the required set must be ignored, so a REVERTING extra cannot block delivery.
/// The pool mandates exactly one CCV (`pool_vvr`); the DON supplies `ccvs = [pool_vvr,
/// extra_vvr]` where `extra_vvr` resolves to `RevertingVerifier` (always `Err`). Pre-M-12
/// the verify loop iterated the whole `ccvs` list and would query `extra_vvr` ⇒ `Err`
/// propagated ⇒ `Failure`. Post-M-12 `build_verify_indices` queues only `pool_vvr`, so the
/// reverting extra is never queried and the message SUCCEEDS.
#[test]
fn test_execute_drops_reverting_extra_ccv() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);

    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );

    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));

    let registry_id = env.register(MockTokenAdminRegistry, ());
    let registry_client = MockTokenAdminRegistryClient::new(&env, &registry_id);
    let pool_id = env.register(MockTokenPool, ());
    let pool_client = MockTokenPoolClient::new(&env, &pool_id);
    registry_client.set_pool(&Address::generate(&env), &pool_id);

    // Pool-mandated CCV → a verifier that succeeds.
    let pool_verifier_id = env.register(MockVerifier, ());
    let pool_vvr_id = env.register(MockVvr, ());
    MockVvrClient::new(&env, &pool_vvr_id).set_verifier(&pool_verifier_id);

    // EXTRA CCV → a verifier that always fails. If M-12 ever regresses and this is
    // queried, the message records `Failure` instead of `Success`.
    let extra_verifier_id = env.register(RevertingVerifier, ());
    let extra_vvr_id = env.register(MockVvr, ());
    MockVvrClient::new(&env, &extra_vvr_id).set_verifier(&extra_verifier_id);

    // The pool mandates its own CCV and does NOT fold in lane defaults.
    pool_client.set_required_ccvs(&vec![&env, pool_vvr_id.clone()], &false);

    // Real SAC token administered by the mock pool (NONEVM-6645 delivery check).
    let dest_token_wire = setup_dest_token(&env, &pool_id).1;

    let static_config = StaticConfig {
        chain_selector: EXEC_TEST_DEST_CHAIN,
        rmn_proxy: rmn_proxy_id,
        token_admin_registry: registry_id,
    };

    let contract_id = env.register(OffRampContract, (&owner, &static_config));
    let client = OffRampContractClient::new(&env, &contract_id);

    // Lane carries a distinct default CCV (unused here — the pool mandates its own and
    // does not fold defaults), so the merged required set is exactly [pool_vvr].
    let default_verifier_id = env.register(MockVerifier, ());
    let default_vvr_id = env.register(MockVvr, ());
    MockVvrClient::new(&env, &default_vvr_id).set_verifier(&default_verifier_id);

    let router = Address::generate(&env);
    let onramp = sample_onramp_bytes(&env);
    apply_source_lane(
        &env,
        &client,
        router,
        default_vvr_id.clone(),
        onramp.clone(),
        true,
    );

    let receiver_contract = env.register(MockVerifier, ());
    let receiver_field = offramp_address_field_from_contract(&env, &receiver_contract);

    let mut amount_bytes = [0u8; 32];
    amount_bytes[31] = 100;
    let token_transfer = CcipTokenTransferV1 {
        version: MESSAGE_V1_VERSION,
        amount: BytesN::from_array(&env, &amount_bytes),
        source_pool_address: Bytes::from_array(&env, &[0x11u8; 20]),
        source_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
        dest_token_address: dest_token_wire,
        token_receiver: receiver_field.clone(),
        extra_data: Bytes::new(&env),
    };

    // Token-only message (no data, no ccipReceive gas).
    let msg = CcipMessageV1 {
        source_chain_selector: EXEC_TEST_SRC_CHAIN,
        dest_chain_selector: EXEC_TEST_DEST_CHAIN,
        sequence_number: 1,
        execution_gas_limit: 0,
        ccip_receive_gas_limit: 0,
        finality: 0,
        ccv_and_executor_hash: BytesN::from_array(&env, &[0u8; 32]),
        onramp_address: onramp,
        offramp_address: offramp_address_field_from_contract(&env, &contract_id),
        sender: Bytes::from_array(&env, &[2u8; 20]),
        receiver: receiver_field,
        dest_blob: Bytes::new(&env),
        token_transfer: token_transfer.to_bytes(&env).unwrap(),
        data: Bytes::new(&env),
    };
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    // The DON supplies the required pool CCV FIRST, then a reverting EXTRA. The extra is
    // not in the required set, so M-12 drops it — the reverting verifier is never queried.
    let ccvs = vec![&env, pool_vvr_id.clone(), extra_vvr_id.clone()];
    let verifier_results = vec![&env, Bytes::new(&env), Bytes::new(&env)];

    let res = client.try_execute(&encoded, &ccvs, &verifier_results, &0u32);
    assert!(
        res.is_ok(),
        "execute must not trap when an extra (non-required) CCV is supplied: {:?}",
        res.err()
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success,
        "a reverting extra CCV must be dropped (M-12): delivery succeeds because the \
         extra verifier is never queried"
    );
}

// ============================================================
// M-2: destination-address decode validation (Option B strkey decoding)
// ============================================================

#[test]
fn test_contract_address_from_strkey_bytes_valid_contract_ok() {
    // A valid `C…` strkey resolves cleanly to a contract `Address`.
    let env = Env::default();
    let contract = env.register(MockVerifier, ());
    let field = offramp_address_field_from_contract(&env, &contract);
    assert_eq!(
        OffRampContract::contract_address_from_strkey_bytes(&env, &field).unwrap(),
        contract
    );
}

#[test]
fn test_contract_address_from_strkey_bytes_account_rejected() {
    // A `G…` account strkey where a contract is required (routing receiver,
    // `dest_token_address`) fails with `ReceiverIsAccount` — accounts cannot
    // implement `ccip_receive` or a token.
    let env = Env::default();
    let mut key = [0x11u8; 32];
    key[31] = 3;
    let field = account_receiver_field(&env, key);
    let err = OffRampContract::contract_address_from_strkey_bytes(&env, &field);
    assert!(
        matches!(err, Err(CCIPError::ReceiverIsAccount)),
        "G… where a contract is required must be rejected, got {:?}",
        err
    );
}

#[test]
fn test_contract_address_from_strkey_bytes_legacy_raw_32_rejected() {
    // Legacy raw 32-byte receivers (pre-Option B encoding) are not valid: the
    // strkey decode fails with `InvalidReceiverAddress` instead of guessing a
    // type — there is no legacy traffic to preserve.
    let env = Env::default();
    let bytes = Bytes::from_array(&env, &[0xABu8; 32]);
    let err = OffRampContract::contract_address_from_strkey_bytes(&env, &bytes);
    assert!(
        matches!(err, Err(CCIPError::InvalidReceiverAddress)),
        "raw 32 bytes must be rejected, got {:?}",
        err
    );
}

// ============================================================
// H-11 / INV-CFG-5 + INV-CFG-7: config-time CCV set validation
// ============================================================
//
// `SourceChainConfigArgs::validate` must (a) mandate a non-empty `default_ccvs`
// (INV-CFG-5 — the OffRamp's lane fallback verification set; lane-mandated alone
// does not satisfy), and (b) reject duplicates within either CCV list and a CCV
// present in both (INV-CFG-7). Within-list duplicates surface as
// `DuplicateCCVNotAllowed` (#320); empty defaults and cross-list overlap surface
// as `InvalidSourceChainConfig` (#101). A valid unique configuration applies
// cleanly.

/// Build a structurally-valid `SourceChainConfigArgs` with a single default CCV and
/// one on-ramp, used as the base for the H-11 negative overrides.
fn valid_source_chain_args(env: &Env, selector: u64) -> SourceChainConfigArgs {
    let mut on_ramps = Vec::new(env);
    on_ramps.push_back(Bytes::from_array(env, &[1u8; 32]));

    let mut default_ccvs = Vec::new(env);
    default_ccvs.push_back(Address::generate(env));

    SourceChainConfigArgs {
        source_chain_selector: selector,
        router: Address::generate(env),
        is_enabled: true,
        on_ramps,
        default_ccvs,
        lane_mandated_ccvs: Vec::new(env),
    }
}

/// Two identical CCVs in `default_ccvs` are rejected with `DuplicateCCVNotAllowed`
/// (#320) at config-apply time.
#[test]
#[should_panic(expected = "Error(Contract, #320)")] // DuplicateCCVNotAllowed
fn test_source_chain_config_rejects_duplicate_default_ccvs() {
    let (env, owner, client) = setup_env();

    let dup = Address::generate(&env);
    let mut args = valid_source_chain_args(&env, 5678);
    args.default_ccvs = vec![&env, dup.clone(), dup.clone()];

    let mut updates = Vec::new(&env);
    updates.push_back(args);
    client.apply_source_chain_cfg_updates(&updates);
}

/// Two identical CCVs in `lane_mandated_ccvs` are rejected with
/// `DuplicateCCVNotAllowed` (#320) at config-apply time.
#[test]
#[should_panic(expected = "Error(Contract, #320)")] // DuplicateCCVNotAllowed
fn test_source_chain_config_rejects_duplicate_mandated_ccvs() {
    let (env, owner, client) = setup_env();

    let dup = Address::generate(&env);
    let mut args = valid_source_chain_args(&env, 5678);
    args.lane_mandated_ccvs = vec![&env, dup.clone(), dup.clone()];

    let mut updates = Vec::new(&env);
    updates.push_back(args);
    client.apply_source_chain_cfg_updates(&updates);
}

/// A CCV present in BOTH `default_ccvs` and `lane_mandated_ccvs` is rejected with
/// `InvalidSourceChainConfig` (#101) — a CCV must not be double-classified.
#[test]
#[should_panic(expected = "Error(Contract, #101)")] // InvalidSourceChainConfig - cross-list overlap
fn test_source_chain_config_rejects_cross_list_ccv_overlap() {
    let (env, owner, client) = setup_env();

    let shared = Address::generate(&env);
    let mut args = valid_source_chain_args(&env, 5678);
    args.default_ccvs = vec![&env, shared.clone()];
    args.lane_mandated_ccvs = vec![&env, shared];

    let mut updates = Vec::new(&env);
    updates.push_back(args);
    client.apply_source_chain_cfg_updates(&updates);
}

/// INV-CFG-5 discriminator: empty `default_ccvs` is rejected with
/// `InvalidSourceChainConfig` (#101) even when `lane_mandated_ccvs` is non-empty —
/// the OffRamp always requires a default verification set.
#[test]
#[should_panic(expected = "Error(Contract, #101)")] // InvalidSourceChainConfig - empty defaults (INV-CFG-5)
fn test_source_chain_config_rejects_empty_defaults_with_mandated() {
    let (env, owner, client) = setup_env();

    let mut args = valid_source_chain_args(&env, 5678);
    args.default_ccvs = Vec::new(&env);
    args.lane_mandated_ccvs = vec![&env, Address::generate(&env)];

    let mut updates = Vec::new(&env);
    updates.push_back(args);
    client.apply_source_chain_cfg_updates(&updates);
}

/// A CCV set with non-empty, distinct `default_ccvs` and `lane_mandated_ccvs` applies
/// cleanly (positive control for the H-11 validation path).
#[test]
fn test_source_chain_config_accepts_unique_ccv_set() {
    let (env, owner, client) = setup_env();

    let mut args = valid_source_chain_args(&env, 5678);
    args.default_ccvs = vec![&env, Address::generate(&env), Address::generate(&env)];
    args.lane_mandated_ccvs = vec![&env, Address::generate(&env)];

    let mut updates = Vec::new(&env);
    updates.push_back(args.clone());
    client.apply_source_chain_cfg_updates(&updates);

    let config = client.get_source_chain_config(&5678);
    assert_eq!(config.default_ccvs, args.default_ccvs);
    assert_eq!(config.lane_mandated_ccvs, args.lane_mandated_ccvs);
}

// ============================================================
// Real-CCV OffRamp↔CommitteeVerifier integration tests
//
// Closes the SHARED ROOT GAP of claims 4/5/6 in docs/claims-verification.md:
// the only tests that wire a REAL CommitteeVerifier (live ecrecover quorum) behind a
// REAL OffRamp.execute, signing the attestation over a real `CcipMessageV1`-
// `compute_message_id` and reaching it through the real execute → verify_ccv_quorum →
// VersionedVerifierResolver → verify_message path. Offramp tests otherwise use
// blob-agnostic MockVerifier/RevertingVerifier; committee-verifier crypto is otherwise
// exercised only in isolation over an arbitrary BytesN<32> hash.
// ============================================================

// ---- host-side signing helpers (mirror of committee-verifier/src/test.rs:20-114) ----
// Copied verbatim so the offramp crate can drive a real CommitteeVerifier without a shared
// dev-helper crate. Phase B will centralize the keccak256(version_tag‖messageID) signed-
// payload / version-tag invariant behind a shared trait + helper.

fn make_signing_key(seed: u8) -> SigningKey {
    let mut bytes = [0u8; 32];
    bytes[0] = seed;
    SigningKey::from_slice(&bytes).expect("valid secp256k1 secret key")
}

/// Left-zero-padded 32-byte Ethereum address derived from a secp256k1 signing key.
fn eth_address_padded(sk: &SigningKey) -> [u8; 32] {
    let vk = sk.verifying_key();
    let uncompressed = vk.to_encoded_point(false);
    let hash = Keccak256::digest(&uncompressed.as_bytes()[1..]);
    let mut padded = [0u8; 32];
    padded[12..].copy_from_slice(&hash[12..]);
    padded
}

/// Deterministic secp256k1 keys from seeds, sorted by Ethereum address (ascending) — the
/// wire order `verify_message` requires (OutOfOrderSignatures otherwise).
fn sorted_signers_from_seeds(seeds: &[u8]) -> HostVec<(SigningKey, [u8; 32])> {
    let mut v: HostVec<(SigningKey, [u8; 32])> = seeds
        .iter()
        .copied()
        .map(|s| {
            let sk = make_signing_key(s);
            let addr = eth_address_padded(&sk);
            (sk, addr)
        })
        .collect();
    v.sort_by(|a, b| a.1.cmp(&b.1));
    v
}

fn signers_to_soroban_vec(env: &Env, pairs: &HostVec<(SigningKey, [u8; 32])>) -> Vec<BytesN<32>> {
    let mut out = Vec::new(env);
    for (_, addr) in pairs {
        out.push_back(BytesN::from_array(env, addr));
    }
    out
}

/// `keccak256(version_tag ‖ message_hash)` — must match CommitteeVerifier::verify_message.
fn keccak_signed_hash_with_tag(env: &Env, tag: &[u8; 4], message_hash: &BytesN<32>) -> BytesN<32> {
    let mut signed_payload = Bytes::new(env);
    signed_payload.append(&Bytes::from_array(env, tag));
    signed_payload.append(&Bytes::from_array(env, &message_hash.to_array()));
    env.crypto().keccak256(&signed_payload).into()
}

/// Blob layout consumed by CommitteeVerifier::verify_message:
/// `version_tag(4) ‖ u16_len(2, big-endian) ‖ sig_payload(len)`, where sig_payload is the
/// concatenation of EIP-2098 compact signatures in ascending-signer wire order.
fn build_verifier_results_with_tag(env: &Env, tag: &[u8; 4], sig_payload: &[u8]) -> Bytes {
    let len = sig_payload.len();
    assert!(len <= u16::MAX as usize);
    let b0 = ((len >> 8) & 0xff) as u8;
    let b1 = (len & 0xff) as u8;
    let mut raw: HostVec<u8> = HostVec::with_capacity(6 + len);
    raw.extend_from_slice(tag);
    raw.push(b0);
    raw.push(b1);
    raw.extend_from_slice(sig_payload);
    Bytes::from_slice(env, &raw)
}

/// EIP-2098 compact ECDSA signature (64 bytes): r(32) ‖ yParityAndS(32), recovery id in
/// bit 255 of S — matches `decode_compact_sig` (common/signature quorum.rs:17-22).
fn sign_compact(sk: &SigningKey, prehash: &[u8; 32]) -> [u8; 64] {
    let (sig, recid) = sk.sign_prehash(prehash).expect("signing must succeed");
    let sig_bytes = sig.to_bytes();
    let mut compact = [0u8; 64];
    compact[..32].copy_from_slice(&sig_bytes[..32]); // r
    compact[32..].copy_from_slice(&sig_bytes[32..]); // s
    compact[32] |= (recid.to_byte() & 1) << 7; // recovery id → bit 255 of S
    compact
}

/// Concatenate compact signatures for the given (wire-ordered) signers over `signed_hash`.
fn signature_payload_valid(
    pairs_in_wire_order: &[(SigningKey, [u8; 32])],
    signed_hash: &[u8; 32],
) -> HostVec<u8> {
    let mut out = HostVec::with_capacity(pairs_in_wire_order.len() * 64);
    for (sk, _addr) in pairs_in_wire_order {
        let compact = sign_compact(sk, signed_hash);
        out.extend_from_slice(&compact);
    }
    out
}

/// Minimal test Router: forwards a verified message to `receiver.ccip_receive(message)`,
/// mirroring the real Router's single-arg forwarding (router/src/lib.rs:256-263) without its
/// RMN-curse / offramp-registration machinery — the router is not the seam under test here.
#[contract]
pub struct TestRouter;

#[contractimpl]
impl TestRouter {
    pub fn route_message(
        env: Env,
        _offramp: Address,
        _source_chain_selector: u64,
        receiver: Address,
        message: AnyToStellarMessage,
    ) -> Result<(), CCIPError> {
        let mut recv_args = Vec::new(&env);
        recv_args.push_back(message.into_val(&env));
        match env.try_invoke_contract::<Result<(), CCIPError>, InvokeError>(
            &receiver,
            &Symbol::new(&env, "ccip_receive"),
            recv_args,
        ) {
            Ok(Ok(Ok(()))) => Ok(()),
            Ok(Ok(Err(e))) => Err(e),
            Ok(Err(_)) => Err(CCIPError::ReceiverError),
            Err(_) => Err(CCIPError::ReceiverError),
        }
    }
}

/// Receiver with the V1 delivery method but without the V2 configuration method.
#[contract]
pub struct TestV1Receiver;

#[contractimpl]
impl TestV1Receiver {
    pub fn ccip_receive(_env: Env, _message: AnyToStellarMessage) -> Result<(), CCIPError> {
        Ok(())
    }
}

/// Receiver whose `ccip_receive` calls back into `OffRamp::execute` with a preset message.
#[contract]
pub struct ReentrantReceiver;

#[contractimpl]
impl ReentrantReceiver {
    pub fn __constructor(
        env: Env,
        offramp: Address,
        encoded_message: Bytes,
        ccvs: Vec<Address>,
        verifier_results: Vec<Bytes>,
    ) {
        env.storage().instance().set(
            &symbol_short!("nested"),
            &(offramp, encoded_message, ccvs, verifier_results),
        );
    }

    pub fn ccip_receive(env: Env, _message: AnyToStellarMessage) -> Result<(), CCIPError> {
        let (offramp, encoded_message, ccvs, verifier_results): (
            Address,
            Bytes,
            Vec<Address>,
            Vec<Bytes>,
        ) = env
            .storage()
            .instance()
            .get(&symbol_short!("nested"))
            .unwrap();
        OffRampContractClient::new(&env, &offramp).execute(
            &encoded_message,
            &ccvs,
            &verifier_results,
            &0u32,
        );
        Ok(())
    }
}

/// Configurable test receiver implementing the V2 CCIP receiver surface by symbol —
/// `get_ccvs_and_finality_config` (offramp consult, lib.rs:701-704) and `ccip_receive`
/// (delivery via the router, lib.rs:1059-1068). A settable allowed-finality policy and
/// required-CCV set drive the on-chain finality gate (H-7) and the real-verifier dispatch;
/// `ccip_receive` records the delivered `message_id` so tests assert end-to-end delivery
/// (proving CCVs attest to the whole message via messageID, not a Burn event — claim 6).
#[contract]
pub struct TestReceiver;

#[contractimpl]
impl TestReceiver {
    pub fn set_allowed_finality(env: Env, allowed_finality_config: u32) {
        env.storage().instance().set(
            &Symbol::new(&env, "allowed_finality"),
            &allowed_finality_config,
        );
    }

    pub fn set_required_ccvs(env: Env, required_ccvs: Vec<Address>) {
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "required_ccvs"), &required_ccvs);
    }

    /// Toggle `ccip_receive` failure for the L-10 regression tests. The flag is set from
    /// OUTSIDE the execute tx (its own committed tx), so it survives the whole-tx rollback
    /// of a trapping execute attempt — a receiver-side flip would roll back with the trap.
    pub fn set_should_fail(env: Env, should_fail: bool) {
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "shouldfail"), &should_fail);
    }

    pub fn set_config_error(env: Env, fail: bool) {
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "cfgerr"), &fail);
    }

    pub fn set_config_trap(env: Env, trap: bool) {
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "cfgtrap"), &trap);
    }

    pub fn get_ccvs_and_finality_config(
        env: Env,
        _source_chain_selector: u64,
        _sender: Bytes,
    ) -> Result<CcvsAndFinalityConfig, CCIPError> {
        let config_trap: bool = env
            .storage()
            .instance()
            .get(&Symbol::new(&env, "cfgtrap"))
            .unwrap_or(false);
        if config_trap {
            panic!("receiver config trap");
        }
        let config_error: bool = env
            .storage()
            .instance()
            .get(&Symbol::new(&env, "cfgerr"))
            .unwrap_or(false);
        if config_error {
            return Err(CCIPError::InvalidConfig);
        }
        let allowed_finality_config: u32 = env
            .storage()
            .instance()
            .get(&Symbol::new(&env, "allowed_finality"))
            .unwrap_or(WAIT_FOR_FINALITY_FLAG);
        let required_ccvs: Vec<Address> = env
            .storage()
            .instance()
            .get(&Symbol::new(&env, "required_ccvs"))
            .unwrap_or_else(|| Vec::new(&env));
        Ok(CcvsAndFinalityConfig {
            allowed_finality_config,
            optional_ccvs: Vec::new(&env),
            optional_threshold: 0,
            required_ccvs,
        })
    }

    pub fn ccip_receive(env: Env, message: AnyToStellarMessage) -> Result<(), CCIPError> {
        let should_fail: bool = env
            .storage()
            .instance()
            .get(&Symbol::new(&env, "shouldfail"))
            .unwrap_or(false);
        if should_fail {
            // Typed error, matching how the real Router surfaces a receiver's rejected
            // `ccip_receive` (it catches the `Err` and returns `ReceiverError`).
            return Err(CCIPError::ReceiverError);
        }
        let count: u32 = env
            .storage()
            .instance()
            .get(&Symbol::new(&env, "rcvcnt"))
            .unwrap_or(0);
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "rcvcnt"), &(count + 1));
        env.storage()
            .instance()
            .set(&Symbol::new(&env, "last_msg_id"), &message.message_id);
        Ok(())
    }

    /// Number of COMMITTED successful deliveries (writes inside a trapping tx roll back).
    pub fn receive_count(env: Env) -> u32 {
        env.storage()
            .instance()
            .get(&Symbol::new(&env, "rcvcnt"))
            .unwrap_or(0)
    }

    pub fn last_received_message_id(env: Env) -> BytesN<32> {
        env.storage()
            .instance()
            .get(&Symbol::new(&env, "last_msg_id"))
            .expect("no message delivered")
    }
}

/// Wire a REAL CommitteeVerifier behind a REAL VersionedVerifierResolver behind a REAL
/// OffRamp, plus a minimal TestRouter + configurable TestReceiver. 3 signers, threshold 2,
/// configured for `EXEC_TEST_SRC_CHAIN` under the default 2.0 version tag.
///
/// Returns everything an integration test needs to build a signed `verifier_results` blob
/// and call `execute`. The receiver is configured with `allowed_finality` and required-CCV
/// = [vvr_id] (so the real VVR is in the required verify set).
#[allow(clippy::type_complexity)]
fn setup_real_verifier_execute_harness(
    allowed_finality: u32,
) -> (
    Env,
    OffRampContractClient<'static>,
    Address, // vvr_id
    Address, // committee_verifier_id
    TestReceiverClient<'static>,
    HostVec<(SigningKey, [u8; 32])>, // sorted signer pairs
) {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);

    // RMN stack (required by the CommitteeVerifier constructor / require_not_cursed).
    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );
    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));

    // REAL CommitteeVerifier: init with the default 2.0 tag, then configure a 3-signer /
    // threshold-2 quorum for the test source chain.
    let committee_verifier_id = env.register(
        CommitteeVerifierContract,
        (
            &owner,
            &DynamicConfig {
                fee_aggregator: Some(Address::generate(&env)),
                allowlist_admin: None,
            },
            &Vec::<Bytes>::new(&env), // storage_locations
            &rmn_proxy_id,
            &BytesN::from_array(&env, &DEFAULT_VERIFIER_VERSION_TAG),
        ),
    );
    let cv_client = CommitteeVerifierContractClient::new(&env, &committee_verifier_id);
    let pairs = sorted_signers_from_seeds(&[3, 7, 11]);
    let cfg = SignatureQuorumConfig {
        source_chain_selector: EXEC_TEST_SRC_CHAIN,
        threshold: 2,
        signers: signers_to_soroban_vec(&env, &pairs),
    };
    cv_client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);

    // REAL VVR: map the version tag → CommitteeVerifier so OffRamp's verify_ccvs_at
    // dispatches to the real ecrecover quorum.
    let vvr_id = env.register(
        VersionedVerifierResolverContract,
        (&owner, &Address::generate(&env)),
    );
    let vvr_client = VersionedVerifierResolverContractClient::new(&env, &vvr_id);
    vvr_client.apply_inbound_impl_updates(&vec![
        &env,
        InboundImplementationUpdate {
            version: BytesN::from_array(&env, &DEFAULT_VERIFIER_VERSION_TAG),
            verifier: Some(committee_verifier_id.clone()),
        },
    ]);

    // TestRouter + configurable TestReceiver.
    let router_id = env.register(TestRouter, ());
    let receiver_id = env.register(TestReceiver, ());
    let receiver_client = TestReceiverClient::new(&env, &receiver_id);
    receiver_client.set_required_ccvs(&vec![&env, vvr_id.clone()]);
    receiver_client.set_allowed_finality(&allowed_finality);

    // REAL OffRamp; source lane's default CCV = the real VVR, router = the test router.
    let offramp_id = env.register(
        OffRampContract,
        (
            &owner,
            &StaticConfig {
                chain_selector: EXEC_TEST_DEST_CHAIN,
                rmn_proxy: rmn_proxy_id,
                token_admin_registry: Address::generate(&env),
            },
        ),
    );
    let client = OffRampContractClient::new(&env, &offramp_id);
    apply_source_lane(
        &env,
        &client,
        router_id,
        vvr_id.clone(),
        sample_onramp_bytes(&env),
        true,
    );

    (
        env,
        client,
        vvr_id,
        committee_verifier_id,
        receiver_client,
        pairs,
    )
}

/// A data-only inbound message (no token transfer) with `ccip_receive_gas_limit > 0` and
/// non-empty `data` ⇒ non-token-only ⇒ receiver consult (C-1) + finality gate (H-7) +
/// routing to `receiver.ccip_receive` all run. `finality` is caller-controlled.
fn data_message(
    env: &Env,
    offramp_contract: &Address,
    onramp: Bytes,
    receiver_contract: &Address,
    finality: u32,
) -> CcipMessageV1 {
    CcipMessageV1 {
        source_chain_selector: EXEC_TEST_SRC_CHAIN,
        dest_chain_selector: EXEC_TEST_DEST_CHAIN,
        sequence_number: 1,
        execution_gas_limit: 0,
        ccip_receive_gas_limit: 100_000,
        finality,
        ccv_and_executor_hash: BytesN::from_array(env, &[0u8; 32]),
        onramp_address: onramp,
        offramp_address: offramp_address_field_from_contract(env, offramp_contract),
        sender: Bytes::from_array(env, &[2u8; 20]),
        receiver: offramp_address_field_from_contract(env, receiver_contract),
        dest_blob: Bytes::new(env),
        token_transfer: Bytes::new(env),
        data: Bytes::from_array(env, &[0xde, 0xad, 0xbe, 0xef]),
    }
}

/// Build a valid `verifier_results` blob: `threshold` (2) compact signatures over
/// `keccak256(version_tag ‖ message_id)`, in ascending-signer wire order.
fn signed_verifier_results(
    env: &Env,
    pairs: &HostVec<(SigningKey, [u8; 32])>,
    message_id: &BytesN<32>,
) -> Bytes {
    let signed_hash = keccak_signed_hash_with_tag(env, &DEFAULT_VERIFIER_VERSION_TAG, message_id);
    let signed_bytes: [u8; 32] = signed_hash.to_array();
    let wire_subset = [pairs[0].clone(), pairs[1].clone()]; // 2 sigs == threshold
    let sig_payload = signature_payload_valid(&wire_subset, &signed_bytes);
    build_verifier_results_with_tag(env, &DEFAULT_VERIFIER_VERSION_TAG, &sig_payload)
}

/// Claims 4/6 POSITIVE: a REAL CommitteeVerifier ecrecover quorum verifies an attestation
/// signed over a real `compute_message_id`, reached end-to-end through
/// OffRamp.execute → verify_ccv_quorum → VVR → verify_message, and the verified message is
/// delivered to the receiver (`ccip_receive` records the exact on-wire messageID — proving
/// CCVs attest to the whole message via messageID, not a Burn event). Closes the shared
/// root gap of claims 4/5/6.
#[test]
fn test_real_verifier_e2e_execute_delivers_to_receiver() {
    let (env, client, vvr_id, _cv_id, receiver_client, pairs) =
        setup_real_verifier_execute_harness(WAIT_FOR_SAFE_FLAG);

    let onramp = sample_onramp_bytes(&env);
    let receiver_contract = receiver_client.address.clone();
    let msg = data_message(
        &env,
        &client.address,
        onramp,
        &receiver_contract,
        WAIT_FOR_SAFE_FLAG,
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let verifier_results = signed_verifier_results(&env, &pairs, &message_id);
    let ccvs = vec![&env, vvr_id.clone()];

    let res = client.try_execute(&encoded, &ccvs, &vec![&env, verifier_results], &0u32);
    assert!(
        res.is_ok(),
        "execute must not trap on a real-CCV-verified message: {:?}",
        res.err()
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Success,
        "real-CCV-verified data message must execute successfully"
    );
    assert_eq!(
        receiver_client.last_received_message_id(),
        message_id,
        "ccip_receive must be reached with the exact on-wire messageID"
    );
}

/// Claim 2 gap-1 (Rust, previously directive-blocked Go-e2e-only): the receiver-consulted
/// allowed-finality policy is enforced on-chain. The receiver admits only WAIT_FOR_FINALITY
/// (0); the message requests WAIT_FOR_SAFE ⇒ `ensure_requested_finality_allowed` rejects
/// with #315 (InvalidRequestedFinality) inside verify_ccv_quorum, BEFORE routing. `execute`
/// catches the per-message error and records `Failure` (returns Ok, no trap) — the
/// established offramp pattern (cf. M-12 test). The receiver is never reached.
#[test]
fn test_real_verifier_receiver_finality_gate_rejects_disallowed_finality() {
    let (env, client, vvr_id, _cv_id, receiver_client, pairs) =
        setup_real_verifier_execute_harness(WAIT_FOR_FINALITY_FLAG); // receiver admits only final

    let onramp = sample_onramp_bytes(&env);
    let receiver_contract = receiver_client.address.clone();
    // Message requests WAIT_FOR_SAFE, which the receiver's WAIT_FOR_FINALITY policy disallows.
    let msg = data_message(
        &env,
        &client.address,
        onramp,
        &receiver_contract,
        WAIT_FOR_SAFE_FLAG,
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    let verifier_results = signed_verifier_results(&env, &pairs, &message_id);
    let ccvs = vec![&env, vvr_id.clone()];

    let res = client.try_execute(&encoded, &ccvs, &vec![&env, verifier_results], &0u32);
    assert!(
        res.is_ok(),
        "execute must not trap on a finality-gate failure: {:?}",
        res.err()
    );
    assert_eq!(
        client.get_execution_state(&message_id),
        MessageExecutionState::Failure,
        "disallowed requested finality (#315) must record Failure, not deliver"
    );
    assert!(
        receiver_client.try_last_received_message_id().is_err(),
        "receiver must NOT be reached when the finality gate rejects"
    );
}

/// Claims 4/6 NEGATIVE: a tampered attestation (one signature byte flipped) must NOT pass
/// the real CommitteeVerifier ecrecover quorum — the recovered signer falls outside the
/// configured set ⇒ quorum not met ⇒ execute records Failure and the receiver is never
/// reached. Proves the REAL verifier (not a blob-agnostic mock) is on the execute path and
/// that it binds the attestation to the real messageID.
#[test]
fn test_real_verifier_tampered_signature_is_rejected() {
    let (env, client, vvr_id, _cv_id, receiver_client, pairs) =
        setup_real_verifier_execute_harness(WAIT_FOR_SAFE_FLAG);

    let onramp = sample_onramp_bytes(&env);
    let receiver_contract = receiver_client.address.clone();
    let msg = data_message(
        &env,
        &client.address,
        onramp,
        &receiver_contract,
        WAIT_FOR_SAFE_FLAG,
    );
    let encoded = msg.to_bytes(&env).unwrap();
    let message_id = CcipMessageV1::compute_message_id_from_bytes(&env, &encoded);

    // Sign over a DIFFERENT hash than the real messageID the OffRamp will pass to
    // verify_message. The signatures stay cryptographically valid (ecrecover yields a real,
    // wrong pubkey) so the verifier returns a typed quorum-not-met Err — caught by execute
    // as `Failure` — rather than trapping on a malformed signature. The recovered signers
    // fall outside the configured set ⇒ quorum not met ⇒ no delivery.
    let mut tampered_id = message_id.to_array();
    tampered_id[0] ^= 0x01;
    let tampered_hash = BytesN::from_array(&env, &tampered_id);
    let signed_hash =
        keccak_signed_hash_with_tag(&env, &DEFAULT_VERIFIER_VERSION_TAG, &tampered_hash);
    let signed_bytes: [u8; 32] = signed_hash.to_array();
    let wire_subset = [pairs[0].clone(), pairs[1].clone()];
    let sig_payload: HostVec<u8> = signature_payload_valid(&wire_subset, &signed_bytes);
    let verifier_results =
        build_verifier_results_with_tag(&env, &DEFAULT_VERIFIER_VERSION_TAG, &sig_payload);

    let ccvs = vec![&env, vvr_id.clone()];

    let res = client.try_execute(&encoded, &ccvs, &vec![&env, verifier_results], &0u32);
    let state = client.get_execution_state(&message_id);
    // The attestation is signed over the wrong hash, so the recovered signers fall outside
    // the configured set ⇒ the message must NOT be successfully executed and the receiver
    // must NOT be reached. The real CommitteeVerifier traps via `secp256k1_recover`
    // [common/signature scheme.rs:62] on the non-matching signature. `verify_ccvs_at` now
    // dispatches through `CrossChainVerifierClient::try_verify_message` (EVM
    // `executeSingleMessage` try/catch parity), so that trap is caught and `execute` records
    // a retryable `Failure` (state == Failure) rather than reverting the whole tx. (Earlier,
    // when `verify_ccvs_at` used `env.invoke_contract`, the trap propagated and left state
    // `Untouched`; we assert the outcome — not Success, receiver unreached — which holds under
    // either surfacing, so the test stays robust to further dispatch changes.)
    assert_ne!(
        state,
        MessageExecutionState::Success,
        "tampered attestation must not execute successfully (state={:?}, res={:?})",
        state,
        res,
    );
    assert!(
        receiver_client.try_last_received_message_id().is_err(),
        "receiver must NOT be reached when the attestation fails verification (state={:?})",
        state,
    );
}

// ============================================================
// Upgradeability (shared `common_authorization::Upgradeable` trait)
// ============================================================

// Real, committed Wasm fixture (checked into data-feeds-common) that exposes a
// `peek() -> u32` reader. OffRamp has no `peek`, so a successful `peek` call at
// the OffRamp address after `upgrade` proves the executable was swapped in
// place. Reused instead of adding a new fixture crate (no `stellar` CLI here).
const UPGRADE_TARGET_WASM: &[u8] =
    include_bytes!("../../data-feeds/data-feeds-common/test_fixtures/upgrade_target.wasm");

/// Decode the `return_data` field of the last `ExecutionStateChanged` event from
/// `contract` as the recorded error code (4-byte big-endian u32). Only call in
/// `Failure` cases — the success path publishes empty `return_data`.
fn last_execution_error_code(env: &Env, contract: &Address) -> u32 {
    let evs = env.events().all().filter_by_contract(contract);
    for e in evs.events().iter().rev() {
        let soroban_sdk::xdr::ContractEventBody::V0(ref v0) = e.body;
        let val: Val = v0
            .data
            .clone()
            .try_into_val(env)
            .expect("event data ScVal to Val");
        let Ok(map) = Map::<Symbol, Val>::try_from_val(env, &val) else {
            continue;
        };
        let Some(dval) = map.get(Symbol::new(env, "return_data")) else {
            continue;
        };
        if let Ok(data) = Bytes::try_from_val(env, &dval) {
            assert_eq!(
                data.len(),
                4,
                "failure return_data is the 4-byte error code"
            );
            let mut b = [0u8; 4];
            for i in 0..4 {
                b[i as usize] = data.get(i).unwrap();
            }
            return u32::from_be_bytes(b);
        }
    }
    panic!("expected ExecutionStateChanged event with return_data from contract");
}

/// Decode the `new_wasm_hash` field from the last `Upgraded` event emitted by
/// `contract`. `#[contractevent]` serializes the struct as a `Map<Symbol, Val>`
/// keyed by field name.
fn upgraded_event_hash(env: &Env, contract: &Address) -> BytesN<32> {
    let evs = env.events().all().filter_by_contract(contract);
    for e in evs.events().iter().rev() {
        let soroban_sdk::xdr::ContractEventBody::V0(ref v0) = e.body;
        let val: Val = v0
            .data
            .clone()
            .try_into_val(env)
            .expect("event data ScVal to Val");
        let Ok(map) = Map::<Symbol, Val>::try_from_val(env, &val) else {
            continue;
        };
        let Some(hval) = map.get(Symbol::new(env, "new_wasm_hash")) else {
            continue;
        };
        if let Ok(hash) = BytesN::<32>::try_from_val(env, &hval) {
            return hash;
        }
    }
    panic!("expected Upgraded event with new_wasm_hash from contract");
}

#[test]
fn test_upgrade_by_owner_swaps_executable_and_emits_event() {
    let (env, owner, client) = setup_env();

    // `mock_all_auths` (set in `setup_env`) authorizes the owner, so
    // `require_owner` -> `owner.require_auth()` passes.
    let hash = env.deployer().upload_contract_wasm(UPGRADE_TARGET_WASM);
    client.upgrade(&hash);

    // The `Upgraded` event was published carrying the new Wasm hash.
    assert_eq!(upgraded_event_hash(&env, &client.address), hash);

    // OffRamp has no `peek`; the fixture does. A successful `peek` at the
    // OffRamp address proves the executable was swapped in place (same address,
    // new code). Instance storage is preserved by `update_current_contract_wasm`
    // (host-level guarantee), and OffRamp never wrote the fixture's "slot" key,
    // so peek reads back 0.
    let peeked: u32 = env.invoke_contract(
        &client.address,
        &symbol_short!("peek"),
        Vec::<Val>::new(&env),
    );
    assert_eq!(
        peeked, 0,
        "fixture peek must run at the offramp address after upgrade"
    );
}

#[test]
#[should_panic(expected = "Error(Auth, InvalidAction)")]
fn test_upgrade_by_non_owner_rejected() {
    let env = Env::default();
    // No `mock_all_auths`: nobody is authorized, so `require_owner` ->
    // `owner.require_auth()` fails. The constructor needs no auth, so the
    // contract is set up with the owner stored.
    let owner = Address::generate(&env);
    let contract_id = env.register(OffRampContract, (&owner, &default_static_config(&env)));
    let client = OffRampContractClient::new(&env, &contract_id);

    let hash = env.deployer().upload_contract_wasm(UPGRADE_TARGET_WASM);
    // Caller is not the owner and the owner does not authorize -> reject.
    // `require_owner` fails at `owner.require_auth()` before the executable is
    // touched, so the hash need not correspond to a real upgrade target here.
    client.upgrade(&hash);
}
