#![cfg(test)]

use super::*;
use soroban_sdk::{
    contract, contractimpl, symbol_short,
    testutils::Address as _,
    testutils::{Address as _, Events as _, Ledger},
    token, vec, Address, Bytes, BytesN, Env, Map, Symbol, TryFromVal, TryIntoVal, Val, Vec,
};

use crate::types::Receipt;
use crate::{OnRampContract, OnRampContractClient};
use ccip_ramp_registry::{OnRampUpdate, RampRegistryContract, RampRegistryContractClient};
use ccvs_versioned_verifier_resolver::{
    OutboundImplementationUpdate, VersionedVerifierResolverContract,
    VersionedVerifierResolverContractClient,
};
use common_error::CCIPError;
use common_helpers::fee_math;
use common_interfaces::committee_verifier::FeeResponse;
use common_message::{
    CcipMessageV1, CcipTokenTransferV1, FromBytes, GenericExtraArgsV3, MessageIdCompute,
    StellarToAnyMessage, TokenAmount, MESSAGE_V1_STELLAR_SOURCE_BASE_SIZE,
    TOKEN_TRANSFER_V1_STELLAR_SOURCE_BASE_SIZE,
};

/// `address_bytes_length` used by every EVM-dest lane in this suite (all
/// `DestChainConfig` fixtures set 20).
const EVM_DEST_ADDRESS_BYTES: u32 = 20;
use common_pool::{ChainUpdate, RateLimitConfig};
use executor::{
    types::{
        DynamicConfig as ExecDynamicConfig, RemoteChainConfig as ExecRemoteChainConfig,
        RemoteChainConfigArgs as ExecRemoteChainConfigArgs,
    },
    ExecutorContract, ExecutorContractClient,
};
use fee_quoter::{
    types::{
        DestChainConfig, DestChainConfigArgs as FqDestChainConfigArgs, GasPriceUpdate,
        PriceUpdates, StaticConfig as FqStaticConfig, TokenFeeConfigArgs, TokenPriceUpdate,
        TokenTransferFeeConfig,
    },
    FeeQuoterContract, FeeQuoterContractClient,
};
use pools_advanced_pool_hooks::{
    AdvancedPoolHooksContract, AdvancedPoolHooksContractClient, CCVConfigArg,
};
use pools_lock_release_pool::{LockReleaseTokenPoolContract, LockReleaseTokenPoolContractClient};
use pools_token_lock_box::{TokenLockBox, TokenLockBoxClient};
use rmn_proxy::{RmnProxyContract, RmnProxyContractClient};
use rmn_remote::{RmnRemoteContract, RmnRemoteContractClient};
use router::{RouterContract, RouterContractClient};
use token_admin_registry::{TokenAdminRegistryContract, TokenAdminRegistryContractClient};

use crate::types::{DestChainConfigArgs as OnrampDestChainConfigArgs, DynamicConfig, StaticConfig};

fn create_test_static_config(env: &Env) -> StaticConfig {
    StaticConfig {
        chain_selector: 12345,
        token_admin_registry: Address::generate(env),
        rmn_proxy: Address::generate(env),
        max_usd_cents_per_message: 100_000, // $1000 max
    }
}

fn create_test_dynamic_config(env: &Env) -> DynamicConfig {
    DynamicConfig {
        fee_quoter: Address::generate(env),
        fee_aggregator: Address::generate(env),
    }
}

fn create_test_dest_chain_config_args(env: &Env, dest_selector: u64) -> DestChainConfigArgs {
    DestChainConfigArgs {
        dest_chain_selector: dest_selector,
        router: Address::generate(env),
        address_bytes_length: 20, // EVM-style address
        token_receiver_allowed: true,
        message_network_fee_usd_cents: 50, // $0.50
        token_network_fee_usd_cents: 100,  // $1.00
        base_execution_gas_cost: 200_000,
        execution_fee_usd_cents: 25, // $0.25
        default_executor: Address::generate(env),
        lane_mandated_ccvs: Vec::new(env),
        default_ccvs: vec![env, Address::generate(env)],
        off_ramp: Bytes::from_array(env, &[0u8; 20]),
    }
}

#[test]
fn test_constructor_sets_owner_and_configs() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let static_config = create_test_static_config(&env);
    let dynamic_config = create_test_dynamic_config(&env);

    let contract_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let client = OnRampContractClient::new(&env, &contract_id);

    assert_eq!(client.owner(), Some(owner));

    let stored_static = client.get_static_config();
    assert_eq!(stored_static.chain_selector, static_config.chain_selector);
    assert_eq!(
        stored_static.token_admin_registry,
        static_config.token_admin_registry
    );
    assert_eq!(stored_static.rmn_proxy, static_config.rmn_proxy);
    assert_eq!(
        stored_static.max_usd_cents_per_message,
        static_config.max_usd_cents_per_message
    );

    let stored_dynamic = client.get_dynamic_config();
    assert_eq!(stored_dynamic.fee_quoter, dynamic_config.fee_quoter);
    assert_eq!(stored_dynamic.fee_aggregator, dynamic_config.fee_aggregator);
}

#[test]
fn test_initialize_is_not_exported() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let static_config = create_test_static_config(&env);
    let dynamic_config = create_test_dynamic_config(&env);
    let contract_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));

    let args = soroban_sdk::vec![
        &env,
        owner.to_val(),
        static_config.into_val(&env),
        dynamic_config.into_val(&env),
    ];
    let res = env.try_invoke_contract::<(), soroban_sdk::Error>(
        &contract_id,
        &Symbol::new(&env, "initialize"),
        args.clone(),
    );
    let missing = env.try_invoke_contract::<(), soroban_sdk::Error>(
        &contract_id,
        &Symbol::new(&env, "no_such_function"),
        args,
    );
    assert_eq!(res, missing, "initialize must fail as a missing function");
}

#[test]
fn test_curse_checkable_init_rejects_reinit() {
    // Re-pointing the RMN proxy after construction must fail even for direct/internal
    // trait calls, or an always-uncursed RMN could disable every curse check.
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let static_config = create_test_static_config(&env);
    let dynamic_config = create_test_dynamic_config(&env);
    let contract_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let client = OnRampContractClient::new(&env, &contract_id);

    let attacker_rmn = Address::generate(&env);
    env.as_contract(&contract_id, || {
        let r = <OnRampContract as CurseCheckable>::init(&env, &attacker_rmn);
        assert_eq!(r.unwrap_err(), CCIPError::AlreadyInitialized);
    });
}

#[test]
fn test_apply_dest_chain_config() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let static_config = create_test_static_config(&env);
    let dynamic_config = create_test_dynamic_config(&env);

    let contract_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let client = OnRampContractClient::new(&env, &contract_id);

    // Add a destination chain config
    let dest_selector: u64 = 67890;
    let dest_config = create_test_dest_chain_config_args(&env, dest_selector);

    client.apply_dest_chain_config_updates(&vec![&env, dest_config.clone()]);

    // Verify config is stored
    let stored_config = client.get_dest_chain_config(&dest_selector);
    assert_eq!(stored_config.router, dest_config.router);
    assert_eq!(
        stored_config.address_bytes_length,
        dest_config.address_bytes_length
    );
    assert_eq!(
        stored_config.base_execution_gas_cost,
        dest_config.base_execution_gas_cost
    );
}

#[test]
fn test_get_expected_next_message_number() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let static_config = create_test_static_config(&env);
    let dynamic_config = create_test_dynamic_config(&env);

    let contract_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let client = OnRampContractClient::new(&env, &contract_id);

    let dest_selector: u64 = 67890;
    let dest_config = create_test_dest_chain_config_args(&env, dest_selector);
    client.apply_dest_chain_config_updates(&vec![&env, dest_config]);

    // Initial message number should be 1 (0 + 1)
    let next_msg_num = client.get_expected_next_message_number(&dest_selector);
    assert_eq!(next_msg_num, 1);
}

#[test]
fn test_set_dynamic_config() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let static_config = create_test_static_config(&env);
    let dynamic_config = create_test_dynamic_config(&env);

    let contract_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let client = OnRampContractClient::new(&env, &contract_id);

    // Update dynamic config
    let new_fee_quoter = Address::generate(&env);
    let new_dynamic_config = DynamicConfig {
        fee_quoter: new_fee_quoter.clone(),
        fee_aggregator: dynamic_config.fee_aggregator.clone(),
    };

    client.set_dynamic_config(&new_dynamic_config);

    // Verify update
    let stored_config = client.get_dynamic_config();
    assert_eq!(stored_config.fee_quoter, new_fee_quoter);
}

#[test]
fn test_transfer_ownership() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let static_config = create_test_static_config(&env);
    let dynamic_config = create_test_dynamic_config(&env);

    let contract_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let client = OnRampContractClient::new(&env, &contract_id);

    // Transfer ownership
    let new_owner = Address::generate(&env);
    client.transfer_ownership(&new_owner);
    env.as_contract(&contract_id, || {
        assert_eq!(
            <OnRampContract as common_authorization::Ownable>::get_pending_owner(&env),
            Some(new_owner.clone())
        );
    });

    // Accept ownership (this mocks authorization from the new owner)
    client.accept_ownership();

    // Verify new owner
    let stored_owner = client.owner();
    assert_eq!(stored_owner, Some(new_owner.clone()));
    env.as_contract(&contract_id, || {
        assert_eq!(
            <OnRampContract as common_authorization::Ownable>::get_pending_owner(&env),
            None
        );
    });
}

// Real, committed Wasm fixture (built once, checked into data-feeds-common) that
// exposes a `peek() -> u32` reader. OnRamp has no `peek`, so a successful `peek`
// call at the OnRamp address after `upgrade` proves the executable was swapped
// in place. We cannot rebuild a fixture here (no `stellar` CLI in this env), so
// we reuse this one instead of adding a new fixture crate.
const UPGRADE_TARGET_WASM: &[u8] =
    include_bytes!("../../data-feeds/data-feeds-common/test_fixtures/upgrade_target.wasm");

/// Decode the `new_wasm_hash` field from the last `Upgraded` event emitted by
/// `onramp`. Mirrors the `*_from_last_onramp_event` helpers above: `#[contractevent]`
/// serializes the struct as a `Map<Symbol, Val>` keyed by field name.
fn upgraded_event_hash(env: &Env, onramp: &Address) -> BytesN<32> {
    let evs = env.events().all().filter_by_contract(onramp);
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
    panic!("expected Upgraded event with new_wasm_hash from onramp");
}

#[test]
fn test_upgrade_by_owner_swaps_executable_and_emits_event() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let contract_id = env.register(
        OnRampContract,
        (
            &owner,
            &create_test_static_config(&env),
            &create_test_dynamic_config(&env),
        ),
    );
    let client = OnRampContractClient::new(&env, &contract_id);

    // Upload the fixture Wasm and upgrade OnRamp to it. `mock_all_auths`
    // authorizes the owner, so `require_owner` -> `owner.require_auth()` passes.
    let hash = env.deployer().upload_contract_wasm(UPGRADE_TARGET_WASM);
    client.upgrade(&hash);

    // The Upgraded event was published carrying the new Wasm hash.
    assert_eq!(upgraded_event_hash(&env, &contract_id), hash);

    // OnRamp has no `peek`; the fixture does. A successful `peek` at the OnRamp
    // address proves the executable was swapped in place (same address, new code).
    // Instance storage is preserved by `update_current_contract_wasm` (host-level
    // guarantee, covered by the data-feeds Upgradeable tests), and OnRamp never
    // wrote the fixture's "slot" key, so peek reads back 0.
    let peeked: u32 =
        env.invoke_contract(&contract_id, &symbol_short!("peek"), Vec::<Val>::new(&env));
    assert_eq!(
        peeked, 0,
        "fixture peek must run at the onramp address after upgrade"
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
    let contract_id = env.register(
        OnRampContract,
        (
            &owner,
            &create_test_static_config(&env),
            &create_test_dynamic_config(&env),
        ),
    );
    let client = OnRampContractClient::new(&env, &contract_id);

    let hash = env.deployer().upload_contract_wasm(UPGRADE_TARGET_WASM);
    // Caller is not the owner and the owner does not authorize -> reject.
    // `require_owner` fails at `owner.require_auth()` before the executable is
    // touched, so the hash need not correspond to a real upgrade target here.
    client.upgrade(&hash);
}

#[test]
fn test_get_all_dest_chain_configs() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let static_config = create_test_static_config(&env);
    let dynamic_config = create_test_dynamic_config(&env);

    let contract_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let client = OnRampContractClient::new(&env, &contract_id);

    // Add multiple destination chain configs
    let dest1 = create_test_dest_chain_config_args(&env, 100);
    let dest2 = create_test_dest_chain_config_args(&env, 200);

    client.apply_dest_chain_config_updates(&vec![&env, dest1.clone(), dest2.clone()]);

    // Get all configs
    let (selectors, _configs) = client.get_all_dest_chain_configs();
    assert_eq!(selectors.len(), 2);
}

#[test]
#[should_panic(expected = "Error(Contract, #52)")] // InvalidConfig - invalid chain selector
fn test_invalid_dest_chain_config_zero_selector() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let static_config = create_test_static_config(&env);
    let dynamic_config = create_test_dynamic_config(&env);

    let contract_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let client = OnRampContractClient::new(&env, &contract_id);

    // Try to add config with zero selector
    let mut dest_config = create_test_dest_chain_config_args(&env, 0);
    dest_config.dest_chain_selector = 0;

    client.apply_dest_chain_config_updates(&vec![&env, dest_config]);
}

#[test]
#[should_panic(expected = "Error(Contract, #52)")] // InvalidConfig - same as local chain
fn test_invalid_dest_chain_config_same_as_local() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let static_config = create_test_static_config(&env);
    let dynamic_config = create_test_dynamic_config(&env);

    let contract_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let client = OnRampContractClient::new(&env, &contract_id);

    // Try to add config with same selector as local chain
    let dest_config = create_test_dest_chain_config_args(&env, static_config.chain_selector);

    client.apply_dest_chain_config_updates(&vec![&env, dest_config]);
}

// ============================================================
// Helper for fully-initialized OnRamp with a dest chain
// ============================================================

fn init_onramp_with_dest(
    env: &Env,
) -> (
    OnRampContractClient<'_>,
    u64,
    DestChainConfigArgs,
    StaticConfig,
) {
    env.mock_all_auths();

    let owner = Address::generate(env);
    let static_config = create_test_static_config(env);
    let dynamic_config = create_test_dynamic_config(env);

    let contract_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let client = OnRampContractClient::new(env, &contract_id);

    let dest_selector: u64 = 67890;
    let dest_config = create_test_dest_chain_config_args(env, dest_selector);
    client.apply_dest_chain_config_updates(&vec![env, dest_config.clone()]);

    (client, dest_selector, dest_config, static_config)
}

// ============================================================
// Test cases for forward_from_router validation & config
// ============================================================

#[test]
#[should_panic(expected = "Error(Contract, #37)")] // DestinationChainNotSupported
fn test_dest_chain_not_configured_fails() {
    let env = Env::default();
    let (client, _, _, _) = init_onramp_with_dest(&env);

    // Calling get_dest_chain_config for an unconfigured chain should fail
    let unconfigured_selector: u64 = 999999;
    client.get_dest_chain_config(&unconfigured_selector);
}

#[test]
fn test_multiple_dest_chain_configs() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let static_config = create_test_static_config(&env);
    let dynamic_config = create_test_dynamic_config(&env);
    let contract_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let client = OnRampContractClient::new(&env, &contract_id);

    let dest1 = create_test_dest_chain_config_args(&env, 100);
    let dest2 = create_test_dest_chain_config_args(&env, 200);
    let dest3 = create_test_dest_chain_config_args(&env, 300);

    client.apply_dest_chain_config_updates(&vec![
        &env,
        dest1.clone(),
        dest2.clone(),
        dest3.clone(),
    ]);

    let (selectors, configs) = client.get_all_dest_chain_configs();
    assert_eq!(selectors.len(), 3);
    assert_eq!(configs.len(), 3);

    // Verify each chain starts at message_number 0 (next = 1)
    assert_eq!(client.get_expected_next_message_number(&100), 1);
    assert_eq!(client.get_expected_next_message_number(&200), 1);
    assert_eq!(client.get_expected_next_message_number(&300), 1);
}

#[test]
fn test_update_dest_chain_config() {
    let env = Env::default();
    let (client, dest_selector, _, _) = init_onramp_with_dest(&env);

    // Update the config with new values (off_ramp length must match address_bytes_length)
    let mut updated = create_test_dest_chain_config_args(&env, dest_selector);
    updated.base_execution_gas_cost = 500_000;

    client.apply_dest_chain_config_updates(&vec![&env, updated.clone()]);

    let stored = client.get_dest_chain_config(&dest_selector);
    assert_eq!(stored.base_execution_gas_cost, 500_000);
}

#[test]
fn test_dest_chain_config_stores_execution_fee() {
    let env = Env::default();
    let (client, dest_selector, dest_config, _) = init_onramp_with_dest(&env);

    let stored = client.get_dest_chain_config(&dest_selector);
    assert_eq!(
        stored.execution_fee_usd_cents,
        dest_config.execution_fee_usd_cents
    );
    assert_eq!(stored.execution_fee_usd_cents, 25);
}

#[test]
fn test_dest_chain_config_stores_network_fees() {
    let env = Env::default();
    let (client, dest_selector, dest_config, _) = init_onramp_with_dest(&env);

    let stored = client.get_dest_chain_config(&dest_selector);
    assert_eq!(
        stored.message_network_fee_usd_cents,
        dest_config.message_network_fee_usd_cents
    );
    assert_eq!(
        stored.token_network_fee_usd_cents,
        dest_config.token_network_fee_usd_cents
    );
    assert_eq!(stored.message_network_fee_usd_cents, 50);
    assert_eq!(stored.token_network_fee_usd_cents, 100);
}

#[test]
fn test_dynamic_config_update() {
    let env = Env::default();
    let (client, _, _, _) = init_onramp_with_dest(&env);

    let new_fee_quoter = Address::generate(&env);
    let new_fee_aggregator = Address::generate(&env);
    let new_config = DynamicConfig {
        fee_quoter: new_fee_quoter.clone(),
        fee_aggregator: new_fee_aggregator.clone(),
    };

    client.set_dynamic_config(&new_config);

    let stored = client.get_dynamic_config();
    assert_eq!(stored.fee_quoter, new_fee_quoter);
    assert_eq!(stored.fee_aggregator, new_fee_aggregator);
}

#[test]
fn test_validate_message_too_many_tokens() {
    let env = Env::default();
    let ta1 = common_message::TokenAmount {
        token: Address::generate(&env),
        amount: 10,
    };
    let ta2 = common_message::TokenAmount {
        token: Address::generate(&env),
        amount: 20,
    };

    let msg = common_message::StellarToAnyMessage {
        receiver: Bytes::from_array(&env, &[0u8; 20]),
        data: Bytes::new(&env),
        token_amounts: vec![&env, ta1, ta2],
        fee_token: Address::generate(&env),
        extra_args: Bytes::new(&env),
    };

    assert_eq!(
        msg.validate(),
        Err(common_error::CCIPError::CanOnlySendOneTokenPerMessage)
    );
}

// ============================================================
// CCV Merge Logic Tests
// ============================================================

#[test]
fn test_merge_ccv_lists_user_only() {
    let env = Env::default();
    let a = Address::generate(&env);
    let b = Address::generate(&env);

    let user = vec![&env, a.clone(), b.clone()];
    let user_args = vec![&env, Bytes::new(&env), Bytes::new(&env)];
    let lane = Vec::new(&env);
    let defaults = vec![&env, Address::generate(&env)];

    let (merged, args) =
        OnRampContract::merge_ccv_lists_with_ccv_args(&env, &user, &user_args, &lane, &defaults)
            .unwrap();
    assert_eq!(merged.len(), 2);
    assert_eq!(args.len(), 2);
    assert_eq!(merged.get(0), Some(a));
    assert_eq!(merged.get(1), Some(b));
}

#[test]
fn test_merge_ccv_lists_falls_back_to_defaults() {
    let env = Env::default();
    let default_ccv = Address::generate(&env);

    let user: Vec<Address> = Vec::new(&env);
    let user_args: Vec<Bytes> = Vec::new(&env);
    let lane: Vec<Address> = Vec::new(&env);
    let defaults = vec![&env, default_ccv.clone()];

    let (merged, args) =
        OnRampContract::merge_ccv_lists_with_ccv_args(&env, &user, &user_args, &lane, &defaults)
            .unwrap();
    assert_eq!(merged.len(), 1);
    assert_eq!(args.len(), 1);
    assert_eq!(merged.get(0), Some(default_ccv));
}

#[test]
fn test_merge_ccv_lists_lane_mandated_appended() {
    let env = Env::default();
    let user_ccv = Address::generate(&env);
    let lane_ccv = Address::generate(&env);

    let user = vec![&env, user_ccv.clone()];
    let user_args = vec![&env, Bytes::new(&env)];
    let lane = vec![&env, lane_ccv.clone()];
    let defaults = vec![&env, Address::generate(&env)];

    let (merged, args) =
        OnRampContract::merge_ccv_lists_with_ccv_args(&env, &user, &user_args, &lane, &defaults)
            .unwrap();
    assert_eq!(merged.len(), 2);
    assert_eq!(args.len(), 2);
    assert_eq!(merged.get(0), Some(user_ccv));
    assert_eq!(merged.get(1), Some(lane_ccv));
}

#[test]
fn test_merge_ccv_lists_deduplication() {
    let env = Env::default();
    let shared = Address::generate(&env);

    let user = vec![&env, shared.clone()];
    let user_args = vec![&env, Bytes::new(&env)];
    let lane = vec![&env, shared.clone()];
    let defaults = vec![&env, Address::generate(&env)];

    let (merged, args) =
        OnRampContract::merge_ccv_lists_with_ccv_args(&env, &user, &user_args, &lane, &defaults)
            .unwrap();
    assert_eq!(merged.len(), 1);
    assert_eq!(args.len(), 1);
    assert_eq!(merged.get(0), Some(shared));
}

#[test]
fn test_merge_ccv_lists_empty_user_seeds_defaults_with_mandated() {
    // EVM `_resolveUserOrDefaultCCVs` (OnRamp.sol:802-810): empty user list ⇒ lane
    // defaults, mandated merged on top (OnRamp.sol:272). Regression: mandated
    // non-empty must NOT suppress defaults — the destination offramp requires
    // them for receivers without a CCV policy (`RequiredCCVMissing` otherwise).
    let env = Env::default();
    let default_ccv = Address::generate(&env);
    let lane_ccv = Address::generate(&env);

    let user: Vec<Address> = Vec::new(&env);
    let user_args: Vec<Bytes> = Vec::new(&env);
    let lane = vec![&env, lane_ccv.clone()];
    let defaults = vec![&env, default_ccv.clone()];

    let (merged, args) =
        OnRampContract::merge_ccv_lists_with_ccv_args(&env, &user, &user_args, &lane, &defaults)
            .unwrap();
    assert_eq!(merged.len(), 2);
    assert_eq!(args.len(), 2);
    assert_eq!(merged.get(0), Some(default_ccv));
    assert_eq!(merged.get(1), Some(lane_ccv));
}

#[test]
fn test_merge_ccv_lists_empty_user_dedups_mandated_against_defaults() {
    // A mandated CCV that is also a lane default appears once (EVM
    // `_mergeCCVLists` dedups mandated against the user-or-default list).
    let env = Env::default();
    let shared = Address::generate(&env);

    let user: Vec<Address> = Vec::new(&env);
    let user_args: Vec<Bytes> = Vec::new(&env);
    let lane = vec![&env, shared.clone()];
    let defaults = vec![&env, shared.clone()];

    let (merged, args) =
        OnRampContract::merge_ccv_lists_with_ccv_args(&env, &user, &user_args, &lane, &defaults)
            .unwrap();
    assert_eq!(merged.len(), 1);
    assert_eq!(args.len(), 1);
    assert_eq!(merged.get(0), Some(shared));
}

#[test]
fn test_merge_ccv_lists_rejects_duplicate_user_ccvs() {
    // M-16 / INV-SRC-1/17: user-supplied CCVs (from ExtraArgsV3) must not contain
    // duplicates, mirroring EVM `CCVConfigValidation._assertNoDuplicates(userCCVs)`
    // (OnRamp.sol:812). A duplicate would emit duplicate fee receipts and produce a
    // `ccv_and_executor_hash` that won't match offchain expectations. Lane-mandated and
    // pool-required CCVs are deduped against the running list inside the merge; only the
    // user list (cloned verbatim) needs this explicit rejection.
    let env = Env::default();
    let dup = Address::generate(&env);

    let user = vec![&env, dup.clone(), dup.clone()];
    let user_args = vec![&env, Bytes::new(&env), Bytes::new(&env)];
    let lane: Vec<Address> = Vec::new(&env);
    let defaults = vec![&env, Address::generate(&env)];

    let err =
        OnRampContract::merge_ccv_lists_with_ccv_args(&env, &user, &user_args, &lane, &defaults)
            .unwrap_err();
    assert_eq!(err, CCIPError::DuplicateCCVNotAllowed);
}

// ============================================================
// Withdraw Fee Tokens Tests
// ============================================================

#[test]
fn test_withdraw_fee_tokens_transfers_balance() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let fee_aggregator = Address::generate(&env);
    let static_config = create_test_static_config(&env);
    let dynamic_config = DynamicConfig {
        fee_quoter: Address::generate(&env),
        fee_aggregator: fee_aggregator.clone(),
    };

    let contract_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let client = OnRampContractClient::new(&env, &contract_id);

    let token_admin = Address::generate(&env);
    let token_contract = env.register_stellar_asset_contract_v2(token_admin.clone());
    let token_address = token_contract.address();
    let sac_client = token::StellarAssetClient::new(&env, &token_address);
    let token_client = token::Client::new(&env, &token_address);

    sac_client.mint(&contract_id, &1000);
    assert_eq!(token_client.balance(&contract_id), 1000);

    client.withdraw_fee_tokens(&vec![&env, token_address.clone()]);

    assert_eq!(token_client.balance(&contract_id), 0);
    assert_eq!(token_client.balance(&fee_aggregator), 1000);
}

#[test]
fn test_withdraw_fee_tokens_skips_zero_balance() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let fee_aggregator = Address::generate(&env);
    let static_config = create_test_static_config(&env);
    let dynamic_config = DynamicConfig {
        fee_quoter: Address::generate(&env),
        fee_aggregator: fee_aggregator.clone(),
    };

    let contract_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let client = OnRampContractClient::new(&env, &contract_id);

    let token_admin = Address::generate(&env);
    let token_contract = env.register_stellar_asset_contract_v2(token_admin.clone());
    let token_address = token_contract.address();
    let token_client = token::Client::new(&env, &token_address);

    // No balance minted -- should not panic
    client.withdraw_fee_tokens(&vec![&env, token_address.clone()]);

    assert_eq!(token_client.balance(&contract_id), 0);
    assert_eq!(token_client.balance(&fee_aggregator), 0);
}

#[test]
fn test_withdraw_fee_tokens_multiple_tokens() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let fee_aggregator = Address::generate(&env);
    let static_config = create_test_static_config(&env);
    let dynamic_config = DynamicConfig {
        fee_quoter: Address::generate(&env),
        fee_aggregator: fee_aggregator.clone(),
    };

    let contract_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let client = OnRampContractClient::new(&env, &contract_id);

    let admin1 = Address::generate(&env);
    let tc1 = env.register_stellar_asset_contract_v2(admin1);
    let addr1 = tc1.address();
    let sac1 = token::StellarAssetClient::new(&env, &addr1);
    let tok1 = token::Client::new(&env, &addr1);
    sac1.mint(&contract_id, &500);

    let admin2 = Address::generate(&env);
    let tc2 = env.register_stellar_asset_contract_v2(admin2);
    let addr2 = tc2.address();
    let sac2 = token::StellarAssetClient::new(&env, &addr2);
    let tok2 = token::Client::new(&env, &addr2);
    sac2.mint(&contract_id, &300);

    client.withdraw_fee_tokens(&vec![&env, addr1.clone(), addr2.clone()]);

    assert_eq!(tok1.balance(&contract_id), 0);
    assert_eq!(tok1.balance(&fee_aggregator), 500);
    assert_eq!(tok2.balance(&contract_id), 0);
    assert_eq!(tok2.balance(&fee_aggregator), 300);
}

///! Router → OnRamp outbound flow with a lock-release token pool, asserting CCIPMessageSent
///! receipt ordering: `[CCV…, TokenPool, Executor, NetworkFee]` (EVM / chainlink-ccv parity).

#[contract]
pub struct MockOutboundCcvVerifier;

#[contractimpl]
impl MockOutboundCcvVerifier {
    pub fn get_fee(
        _env: Env,
        _dest_chain_selector: u64,
        _message: Bytes,
        _extra_args: Bytes,
        _block_confirmations: u32,
        _fee_token: Address,
    ) -> Result<FeeResponse, CCIPError> {
        Ok(FeeResponse {
            dest_bytes_overhead: 0,
            dest_gas_limit: 0,
            fee: 0,
        })
    }

    pub fn forward_to_verifier(
        env: Env,
        _dest_chain_selector: u64,
        _sender: Address,
        _message_id: BytesN<32>,
        _fee_token: Address,
        _fee_token_amount: i128,
        _verifier_args: Bytes,
    ) -> Result<Bytes, CCIPError> {
        Ok(Bytes::new(&env))
    }
}

fn deploy_default_ccv_resolver(env: &Env, owner: &Address, dest_chain_selector: u64) -> Address {
    let verifier_id = env.register(MockOutboundCcvVerifier, ());
    let vvr_id = env.register(
        VersionedVerifierResolverContract,
        (owner, &Address::generate(env)),
    );
    let vvr = VersionedVerifierResolverContractClient::new(env, &vvr_id);
    vvr.apply_outbound_impl_updates(&vec![
        env,
        OutboundImplementationUpdate {
            dest_chain_selector,
            verifier: Some(verifier_id),
        },
    ]);
    vvr_id
}

/// Generalized `deploy_default_ccv_resolver`: deploy a VVR wired to the given
/// verifier implementation (e.g. a fee-charging mock) for `dest_chain_selector`.
/// The VVR address is what the OnRamp pays CCV fees to (the receipt `issuer`).
fn deploy_ccv_resolver_with_verifier(
    env: &Env,
    owner: &Address,
    dest_chain_selector: u64,
    verifier_id: &Address,
) -> Address {
    let vvr_id = env.register(
        VersionedVerifierResolverContract,
        (owner, &Address::generate(env)),
    );
    let vvr = VersionedVerifierResolverContractClient::new(env, &vvr_id);
    vvr.apply_outbound_impl_updates(&vec![
        env,
        OutboundImplementationUpdate {
            dest_chain_selector,
            verifier: Some(verifier_id.clone()),
        },
    ]);
    vvr_id
}

/// Mock outbound CCV verifier that charges a configurable non-zero fee (stored
/// in instance storage via `set_fee`), so H-3 CCV-fee-distribution tests can
/// observe non-trivial CCV fee slices. `MockOutboundCcvVerifier` above always
/// returns `fee: 0`.
#[contract]
pub struct MockOutboundCcvVerifierFee;

#[contractimpl]
impl MockOutboundCcvVerifierFee {
    pub fn set_fee(env: Env, fee: u32) {
        env.storage().instance().set(&symbol_short!("fee"), &fee);
    }
    pub fn get_fee(
        env: Env,
        _dest_chain_selector: u64,
        _message: Bytes,
        _extra_args: Bytes,
        _block_confirmations: u32,
        _fee_token: Address,
    ) -> Result<FeeResponse, CCIPError> {
        let fee: u32 = env
            .storage()
            .instance()
            .get(&symbol_short!("fee"))
            .unwrap_or(0);
        Ok(FeeResponse {
            dest_bytes_overhead: 0,
            dest_gas_limit: 0,
            fee,
        })
    }
    pub fn forward_to_verifier(
        env: Env,
        _dest_chain_selector: u64,
        _sender: Address,
        _message_id: BytesN<32>,
        _fee_token: Address,
        _fee_token_amount: i128,
        _verifier_args: Bytes,
    ) -> Result<Bytes, CCIPError> {
        Ok(Bytes::new(&env))
    }
}

/// Deploy a fee-charging CCV (VVR → `MockOutboundCcvVerifierFee` with `fee`
/// cents). Returns the VVR address (the CCV fee recipient / receipt issuer).
fn deploy_fee_charging_ccv(
    env: &Env,
    owner: &Address,
    dest_chain_selector: u64,
    fee_usd_cents: u32,
) -> Address {
    let verifier_id = env.register(MockOutboundCcvVerifierFee, ());
    let verifier = MockOutboundCcvVerifierFeeClient::new(env, &verifier_id);
    verifier.set_fee(&fee_usd_cents);
    deploy_ccv_resolver_with_verifier(env, owner, dest_chain_selector, &verifier_id)
}

/// Mock outbound CCV verifier that exercises the V3 Layer 2 capability: its
/// `get_fee` inspects the `fee_token` threaded in by the OnRamp and rejects
/// (fail-fast, at quote-time) any token other than its configured
/// `allowed_fee_token` — mirroring an EVM custom verifier that overrides
/// `BaseVerifier.getFee` to revert on a `message.feeToken` it does not accept.
/// The default `MockOutboundCcvVerifierFee` ignores the arg (EVM `BaseVerifier`
/// parity); this mock is the proof that the arg actually flows through and that
/// a verifier *can* gate on it.
#[contract]
pub struct MockOutboundCcvVerifierFeeTokenGate;

#[contractimpl]
impl MockOutboundCcvVerifierFeeTokenGate {
    pub fn set_fee(env: Env, fee: u32) {
        env.storage().instance().set(&symbol_short!("fee"), &fee);
    }
    /// The single fee token this verifier accepts. A custom verifier would
    /// hardcode its accept set (as on EVM, where there is no on-chain allowlist
    /// config — Layer 1 is out of scope); the setter just lets tests parameterize it.
    pub fn set_allowed_fee_token(env: Env, token: Address) {
        env.storage()
            .instance()
            .set(&symbol_short!("alwtok"), &token);
    }
    pub fn get_fee(
        env: Env,
        _dest_chain_selector: u64,
        _message: Bytes,
        _extra_args: Bytes,
        _block_confirmations: u32,
        fee_token: Address,
    ) -> Result<FeeResponse, CCIPError> {
        let allowed: Address = env
            .storage()
            .instance()
            .get(&symbol_short!("alwtok"))
            .unwrap_or_else(|| Address::generate(&env));
        if fee_token != allowed {
            // Quote-time reject — surfaces from OnRamp::get_ccv_fee_internal via
            // the `?` in compute_outbound_fee_breakdown, before any fee transfer.
            return Err(CCIPError::FeeTokenNotSupported);
        }
        let fee: u32 = env
            .storage()
            .instance()
            .get(&symbol_short!("fee"))
            .unwrap_or(0);
        Ok(FeeResponse {
            dest_bytes_overhead: 0,
            dest_gas_limit: 0,
            fee,
        })
    }
    pub fn forward_to_verifier(
        env: Env,
        _dest_chain_selector: u64,
        _sender: Address,
        _message_id: BytesN<32>,
        _fee_token: Address,
        _fee_token_amount: i128,
        _verifier_args: Bytes,
    ) -> Result<Bytes, CCIPError> {
        // Pay-time path is not gated (EVM reject is at quote-time via getFee);
        // the reject test never reaches here, and the accept test must complete.
        Ok(Bytes::new(&env))
    }
}

/// Deploy a fee-token-gated CCV (VVR → `MockOutboundCcvVerifierFeeTokenGate`
/// with `fee` cents, accepting only `allowed_fee_token`). Returns the VVR
/// address (the CCV fee recipient / receipt issuer).
fn deploy_fee_token_gated_ccv(
    env: &Env,
    owner: &Address,
    dest_chain_selector: u64,
    fee_usd_cents: u32,
    allowed_fee_token: &Address,
) -> Address {
    let verifier_id = env.register(MockOutboundCcvVerifierFeeTokenGate, ());
    let verifier = MockOutboundCcvVerifierFeeTokenGateClient::new(env, &verifier_id);
    verifier.set_fee(&fee_usd_cents);
    verifier.set_allowed_fee_token(&allowed_fee_token);
    deploy_ccv_resolver_with_verifier(env, owner, dest_chain_selector, &verifier_id)
}

/// Default fee-quoter setup for the non-LINK lanes: the fee token is a generic
/// SAC asset (not LINK), so a throwaway `link_token` is registered and
/// `link_premium_percent` is irrelevant (`premium_multiplier` is 100 whenever
/// `fee_token != link_token`). All existing H-3/non-LINK tests use this.
fn setup_fee_quoter(
    env: &Env,
    owner: &Address,
    dest_chain_selector: u64,
    fee_token: &Address,
    transfer_token: &Address,
) -> Address {
    let throwaway_link = Address::generate(env);
    setup_fee_quoter_with_link_premium(
        env,
        owner,
        dest_chain_selector,
        fee_token,
        transfer_token,
        &throwaway_link,
        90,
    )
}

/// `dest_gas_per_payload_byte` configured on every lane's FeeQuoter here.
const DEST_GAS_PER_PAYLOAD_BYTE: u32 = 16;

/// Per-byte payload gas `quote_gas_for_exec` adds for a send: Σ receipt
/// `dest_bytes_overhead` (EVM `bytesOverheadSum`) × the per-byte rate.
fn payload_gas(receipts: &Vec<Receipt>) -> u32 {
    let bytes: u32 = receipts.iter().map(|r| r.dest_bytes_overhead).sum();
    bytes * DEST_GAS_PER_PAYLOAD_BYTE
}

/// Fee-quoter setup that lets the caller bind `link_token` (so the fee token CAN
/// be LINK) and set `link_premium_percent`. Used by the INV-FEE-13 LINK-fee-token
/// lane to exercise the premium/discount on CCV/pool/executor-flat fees.
fn setup_fee_quoter_with_link_premium(
    env: &Env,
    owner: &Address,
    dest_chain_selector: u64,
    fee_token: &Address,
    transfer_token: &Address,
    link_token: &Address,
    link_premium_percent: u32,
) -> Address {
    env.ledger().with_mut(|li| {
        li.timestamp = 1000;
    });

    let static_config = FqStaticConfig {
        max_fee_juels_per_msg: 1_000_000_000_000_000_000_000, // 1e21 (1000 LINK) — sane cap that exceeds realistic per-message fees
        link_token: link_token.clone(),
    };

    let mut authorized_callers: Vec<Address> = Vec::new(env);
    authorized_callers.push_back(owner.clone());

    let fee_quoter_id = env.register(
        FeeQuoterContract,
        (owner, &static_config, &authorized_callers),
    );
    let fee_quoter_client = FeeQuoterContractClient::new(env, &fee_quoter_id);

    let dest_config = DestChainConfig {
        is_enabled: true,
        max_data_bytes: 50000,
        max_per_msg_gas_limit: 4_000_000,
        dest_gas_overhead: 350_000,
        dest_gas_per_payload_byte: DEST_GAS_PER_PAYLOAD_BYTE,
        default_token_fee_usd: 50,
        default_token_dest_gas: 50_000,
        default_tx_gas_limit: 200_000,
        network_fee_usd_cents: 100,
        link_premium_percent,
    };

    let mut config_args: Vec<FqDestChainConfigArgs> = Vec::new(env);
    config_args.push_back(FqDestChainConfigArgs {
        dest_chain_selector,
        config: dest_config,
    });
    fee_quoter_client.apply_dest_chain_configs(&config_args);

    let mut token_updates: Vec<TokenPriceUpdate> = Vec::new(env);
    token_updates.push_back(TokenPriceUpdate {
        token: link_token.clone(),
        usd_per_token: 15_000_000_000_000_000_000,
    });
    token_updates.push_back(TokenPriceUpdate {
        token: fee_token.clone(),
        usd_per_token: 15_000_000_000_000_000_000,
    });
    token_updates.push_back(TokenPriceUpdate {
        token: transfer_token.clone(),
        usd_per_token: 1_000_000_000_000_000_000,
    });

    let mut gas_updates: Vec<GasPriceUpdate> = Vec::new(env);
    gas_updates.push_back(GasPriceUpdate {
        dest_chain_selector,
        usd_per_unit_gas: 100_000_000_000_000,
    });

    fee_quoter_client.update_prices(
        owner,
        &PriceUpdates {
            token_price_updates: token_updates,
            gas_price_updates: gas_updates,
        },
    );

    let token_fee_args = vec![
        env,
        TokenFeeConfigArgs {
            dest_chain_selector,
            token: transfer_token.clone(),
            config: TokenTransferFeeConfig {
                fee_usd_cents: 5000,
                dest_gas_overhead: 75_000,
                dest_bytes_overhead: 64,
                is_enabled: true,
            },
        },
    ];
    fee_quoter_client.apply_token_fee_configs(&token_fee_args, &Vec::new(env));

    fee_quoter_id
}

/// Deploys a real `ExecutorContract`, constructs it (CCV allowlist off, with
/// the given `allowed_finality_config`), and enables `dest_chain_selector` with
/// `usd_cents_fee`. Returns the executor contract address, to use as a lane's
/// `default_executor`. Mirrors EVM `Executor` wiring: the OnRamp cross-contract
/// `get_fee` call hits this real contract, so the test exercises the actual
/// executor interface.
fn setup_executor(
    env: &Env,
    owner: &Address,
    dest_chain_selector: u64,
    usd_cents_fee: u32,
    allowed_finality_config: u32,
) -> Address {
    let dynamic_config = ExecDynamicConfig {
        fee_aggregator: Some(Address::generate(env)),
        // `allowed_finality_config` is the executor layer of the 5-layer FTF
        // opt-in matrix (H-8). 0 = WAIT_FOR_FINALITY only.
        allowed_finality_config,
        ccv_allowlist_enabled: false,
    };
    let executor_id = env.register(ExecutorContract, (owner, &2u32, &dynamic_config));
    let client = ExecutorContractClient::new(env, &executor_id);
    let to_add = vec![
        env,
        ExecRemoteChainConfigArgs {
            dest_chain_selector,
            config: ExecRemoteChainConfig {
                usd_cents_fee,
                enabled: true,
            },
        },
    ];
    client.apply_dest_chain_updates(&Vec::new(env), &to_add);
    executor_id
}

fn receipts_from_last_onramp_ccip_event(env: &Env, onramp: &Address) -> Vec<Receipt> {
    let evs = env.events().all().filter_by_contract(onramp);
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
        let Some(rval) = map.get(symbol_short!("receipts")) else {
            continue;
        };
        if let Ok(rvec) = Vec::<Receipt>::try_from_val(env, &rval) {
            return rvec;
        }
    }
    panic!("expected CCIPMessageSent event with receipts from onramp");
}

/// Extract the `encoded_message` field from the last `CCIPMessageSent` event emitted by
/// `onramp`. `encoded_message` is >9 chars so it is encoded as a long `Symbol`.
fn encoded_message_from_last_onramp_event(env: &Env, onramp: &Address) -> Bytes {
    let evs = env.events().all().filter_by_contract(onramp);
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
        let Some(mval) = map.get(Symbol::new(env, "encoded_message")) else {
            continue;
        };
        if let Ok(encoded) = Bytes::try_from_val(env, &mval) {
            return encoded;
        }
    }
    panic!("expected CCIPMessageSent event with encoded_message from onramp");
}

// ============================================================
// Mock pool that captures `token_args` from `get_fee` (H-13 / INV-POOL-8)
// ============================================================

mod mock_pool {
    use soroban_sdk::{contract, contractimpl, symbol_short, Address, Bytes, Env, Symbol, Vec};

    use common_error::CCIPError;
    use common_interfaces::token_pool::{
        LockOrBurnIn, LockOrBurnOut, MessageDirection, PoolFeeResult, PoolRequiredCCVs,
    };

    const CAPTURED_GET_FEE_TOKEN_ARGS_KEY: Symbol = symbol_short!("GFTA");

    /// A minimal `TokenPoolInterface` mock whose `get_fee` captures the
    /// `token_args` argument into instance storage, so a test can assert the
    /// OnRamp threads `extra_args.token_args` end-to-end to the pool's `get_fee`
    /// (EVM `IPoolV2.getFee(…, tokenArgs)` parity). `get_fee` returns a
    /// *disabled* `PoolFeeResult` so the OnRamp falls back to the FeeQuoter for
    /// the actual fee/overhead — the capture still happens because the OnRamp
    /// calls `pool.get_fee` before inspecting `is_enabled`.
    #[contract]
    pub struct MockPoolCapturesGetFeeTokenArgs;

    #[contractimpl]
    impl MockPoolCapturesGetFeeTokenArgs {
        pub fn get_captured_get_fee_token_args(env: Env) -> Bytes {
            env.storage()
                .instance()
                .get(&CAPTURED_GET_FEE_TOKEN_ARGS_KEY)
                .unwrap_or_else(|| Bytes::new(&env))
        }

        pub fn get_fee(
            env: Env,
            _dest_chain_selector: u64,
            _amount: i128,
            _requested_finality: u32,
            token_args: Bytes,
        ) -> Result<PoolFeeResult, CCIPError> {
            env.storage()
                .instance()
                .set(&CAPTURED_GET_FEE_TOKEN_ARGS_KEY, &token_args);
            Ok(PoolFeeResult {
                fee_usd_cents: 0,
                dest_gas_overhead: 0,
                dest_bytes_overhead: 0,
                token_fee_bps: 0,
                is_enabled: false,
            })
        }

        /// Minimal valid return for any `lock_or_burn` the send path may make.
        pub fn lock_or_burn(
            env: Env,
            _caller: Address,
            input: LockOrBurnIn,
            _requested_finality: u32,
            _token_args: Bytes,
        ) -> Result<LockOrBurnOut, CCIPError> {
            Ok(LockOrBurnOut {
                dest_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
                dest_token_amount: input.amount,
                dest_pool_data: Bytes::new(&env),
            })
        }

        /// No pool-mandated CCVs → the OnRamp uses lane defaults.
        pub fn is_supported_token(_env: Env, _token: Address) -> Result<bool, CCIPError> {
            Ok(true)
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
            Ok(PoolRequiredCCVs {
                ccvs: Vec::new(&env),
                include_defaults: true,
            })
        }
    }

    const CAPTURED_LOCK_OR_BURN_RECEIVER_KEY: Symbol = symbol_short!("LBR");

    /// A minimal `TokenPoolInterface` mock whose `lock_or_burn` captures the
    /// input `receiver` into instance storage, so a test can assert the OnRamp
    /// passes the *effective token receiver* — the wire `token_receiver` when
    /// specified, else the message receiver — into the pool, where preflight
    /// hooks evaluate it. On EVM the token receiver IS the message receiver
    /// (`OnRamp.sol:779-780`), so the pool trivially sees the true recipient;
    /// on Stellar the two can differ.
    #[contract]
    pub struct MockPoolCapturesLockOrBurnReceiver;

    #[contractimpl]
    impl MockPoolCapturesLockOrBurnReceiver {
        pub fn get_captured_receiver(env: Env) -> Bytes {
            env.storage()
                .instance()
                .get(&CAPTURED_LOCK_OR_BURN_RECEIVER_KEY)
                .unwrap_or_else(|| Bytes::new(&env))
        }

        pub fn get_fee(
            _env: Env,
            _dest_chain_selector: u64,
            _amount: i128,
            _requested_finality: u32,
            _token_args: Bytes,
        ) -> Result<PoolFeeResult, CCIPError> {
            Ok(PoolFeeResult {
                fee_usd_cents: 0,
                dest_gas_overhead: 0,
                dest_bytes_overhead: 0,
                token_fee_bps: 0,
                is_enabled: false,
            })
        }

        pub fn lock_or_burn(
            env: Env,
            _caller: Address,
            input: LockOrBurnIn,
            _requested_finality: u32,
            _token_args: Bytes,
        ) -> Result<LockOrBurnOut, CCIPError> {
            env.storage()
                .instance()
                .set(&CAPTURED_LOCK_OR_BURN_RECEIVER_KEY, &input.receiver);
            Ok(LockOrBurnOut {
                dest_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
                dest_token_amount: input.amount,
                dest_pool_data: Bytes::new(&env),
            })
        }

        pub fn is_supported_token(_env: Env, _token: Address) -> Result<bool, CCIPError> {
            Ok(true)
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
            Ok(PoolRequiredCCVs {
                ccvs: Vec::new(&env),
                include_defaults: true,
            })
        }
    }

    /// A minimal `TokenPoolInterface` mock whose `get_required_ccvs` returns an
    /// EMPTY CCV list with `include_defaults = false`. Combined with a token-only
    /// message (which skips the user-fallback defaults path in
    /// `build_merged_outbound_ccv_lists`) and a lane with no lane-mandated CCVs,
    /// this yields a zero-length merged CCV list — the exact H-1 / INV-CC-1
    /// scenario the OnRamp must reject. `get_fee` returns a *disabled*
    /// `PoolFeeResult` so the OnRamp falls back to the FeeQuoter; the H-1 guard
    /// fires inside `build_merged_outbound_ccv_lists` before `lock_or_burn` is
    /// ever reached, but a valid stub is included for completeness.
    #[contract]
    pub struct MockPoolEmptyRequiredNoDefaults;

    #[contractimpl]
    impl MockPoolEmptyRequiredNoDefaults {
        pub fn get_fee(
            _env: Env,
            _dest_chain_selector: u64,
            _amount: i128,
            _requested_finality: u32,
            _token_args: Bytes,
        ) -> Result<PoolFeeResult, CCIPError> {
            Ok(PoolFeeResult {
                fee_usd_cents: 0,
                dest_gas_overhead: 0,
                dest_bytes_overhead: 0,
                token_fee_bps: 0,
                is_enabled: false,
            })
        }

        /// Minimal valid return for any `lock_or_burn` the send path may make
        /// (unreached once H-1 lands, but kept for a complete interface stub).
        pub fn lock_or_burn(
            env: Env,
            _caller: Address,
            input: LockOrBurnIn,
            _requested_finality: u32,
            _token_args: Bytes,
        ) -> Result<LockOrBurnOut, CCIPError> {
            Ok(LockOrBurnOut {
                dest_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
                dest_token_amount: input.amount,
                dest_pool_data: Bytes::new(&env),
            })
        }

        /// No pool-mandated CCVs AND do NOT fold in lane defaults — the
        /// discriminator for H-1. With a token-only message (user-fallback
        /// defaults skipped) and no lane-mandated CCVs, the merged CCV list is
        /// empty, which the OnRamp must reject rather than emit unverified.
        pub fn is_supported_token(_env: Env, _token: Address) -> Result<bool, CCIPError> {
            Ok(true)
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
            Ok(PoolRequiredCCVs {
                ccvs: Vec::new(&env),
                include_defaults: false,
            })
        }
    }

    /// A `TokenPoolInterface` mock whose `get_required_ccvs` returns a NON-empty CCV list
    /// (a single, configurable `pool_ccv`) with `include_defaults = false`. Paired with
    /// `MockPoolEmptyRequiredNoDefaults` (empty list ⇒ defaults) to guard the M-13
    /// short-circuit's OVER-trigger boundary: a non-empty pool list that opts out of
    /// folding defaults must NOT fold in lane defaults, so the committed
    /// `ccv_and_executor_hash` is over `[pool_ccv]`, not over `default_ccvs`. `get_fee`
    /// returns a *disabled* `PoolFeeResult` so the OnRamp falls back to the FeeQuoter;
    /// `get_required_ccvs` reads the configured `pool_ccv` from instance storage.
    #[contract]
    pub struct MockPoolNonEmptyCcvsNoDefaults;

    #[contractimpl]
    impl MockPoolNonEmptyCcvsNoDefaults {
        pub fn set_pool_ccv(env: Env, ccv: Address) {
            env.storage()
                .instance()
                .set(&Symbol::new(&env, "pccv"), &ccv);
        }

        pub fn get_fee(
            _env: Env,
            _dest_chain_selector: u64,
            _amount: i128,
            _requested_finality: u32,
            _token_args: Bytes,
        ) -> Result<PoolFeeResult, CCIPError> {
            Ok(PoolFeeResult {
                fee_usd_cents: 0,
                dest_gas_overhead: 0,
                dest_bytes_overhead: 0,
                token_fee_bps: 0,
                is_enabled: false,
            })
        }

        /// Minimal valid return for any `lock_or_burn` the send path may make.
        pub fn lock_or_burn(
            env: Env,
            _caller: Address,
            input: LockOrBurnIn,
            _requested_finality: u32,
            _token_args: Bytes,
        ) -> Result<LockOrBurnOut, CCIPError> {
            Ok(LockOrBurnOut {
                dest_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
                dest_token_amount: input.amount,
                dest_pool_data: Bytes::new(&env),
            })
        }

        /// The pool mandates its OWN single CCV and does NOT fold in lane defaults — the
        /// M-13 over-trigger discriminator (a non-empty list must not fall back to defaults).
        pub fn is_supported_token(_env: Env, _token: Address) -> Result<bool, CCIPError> {
            Ok(true)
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
            let ccv: Address = env
                .storage()
                .instance()
                .get(&Symbol::new(&env, "pccv"))
                .expect("pool_ccv not set");
            let mut ccvs = Vec::new(&env);
            ccvs.push_back(ccv);
            Ok(PoolRequiredCCVs {
                ccvs,
                include_defaults: false,
            })
        }
    }

    /// A `TokenPoolInterface` mock whose `lock_or_burn` returns a `dest_pool_data` of a
    /// configured length, so M-15 / INV-POOL-21 can be exercised: when that length exceeds
    /// the FeeQuoter's `dest_bytes_overhead` (the bytes the sender paid for in the pool
    /// receipt), the OnRamp must reject with `SourceTokenDataTooLarge`. `get_fee` returns a
    /// *disabled* `PoolFeeResult` so the OnRamp falls back to the FeeQuoter (overhead 64 in
    /// the harness), and `get_required_ccvs` folds lane defaults so the merged CCV list is
    /// non-empty (clearing the H-1 zero-CCV guard before `lock_or_burn` runs).
    #[contract]
    pub struct MockPoolLargeDestPoolData;

    #[contractimpl]
    impl MockPoolLargeDestPoolData {
        pub fn set_dest_pool_data_len(env: Env, len: u32) {
            env.storage()
                .instance()
                .set(&Symbol::new(&env, "dplen"), &len);
        }

        pub fn get_fee(
            _env: Env,
            _dest_chain_selector: u64,
            _amount: i128,
            _requested_finality: u32,
            _token_args: Bytes,
        ) -> Result<PoolFeeResult, CCIPError> {
            Ok(PoolFeeResult {
                fee_usd_cents: 0,
                dest_gas_overhead: 0,
                dest_bytes_overhead: 0,
                token_fee_bps: 0,
                is_enabled: false,
            })
        }

        pub fn lock_or_burn(
            env: Env,
            _caller: Address,
            input: LockOrBurnIn,
            _requested_finality: u32,
            _token_args: Bytes,
        ) -> Result<LockOrBurnOut, CCIPError> {
            let len: u32 = env
                .storage()
                .instance()
                .get(&Symbol::new(&env, "dplen"))
                .unwrap_or(0);
            // `dest_pool_data` of `len` non-zero bytes (non-zero so a 0-len/empty carve-out
            // is distinguishable if ever needed). Length alone is what M-15 checks.
            let mut data = Bytes::new(&env);
            for _ in 0..len {
                data.push_back(0xABu8);
            }
            Ok(LockOrBurnOut {
                dest_token_address: Bytes::from_array(&env, &[0x22u8; 20]),
                dest_token_amount: input.amount,
                dest_pool_data: data,
            })
        }

        pub fn is_supported_token(_env: Env, _token: Address) -> Result<bool, CCIPError> {
            Ok(true)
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
            Ok(PoolRequiredCCVs {
                ccvs: Vec::new(&env),
                include_defaults: true,
            })
        }
    }

    /// A mock pool whose `lock_or_burn` returns a 32-byte left-padded
    /// `dest_token_address` — the shape a misconfigured remote-token entry
    /// (EVM chain, abi-encoded form) produces. The OnRamp must reject it on
    /// send (EVM `_validateDestChainAddress(poolReturnData.destTokenAddress)`,
    /// OnRamp.sol:778) instead of locking the sender's tokens into a message
    /// the EVM OffRamp can never execute (OffRamp.sol:320-322, != 20 bytes).
    #[contract]
    pub struct MockPoolPaddedDestToken;

    #[contractimpl]
    impl MockPoolPaddedDestToken {
        pub fn get_fee(
            _env: Env,
            _dest_chain_selector: u64,
            _amount: i128,
            _requested_finality: u32,
            _token_args: Bytes,
        ) -> Result<PoolFeeResult, CCIPError> {
            Ok(PoolFeeResult {
                fee_usd_cents: 0,
                dest_gas_overhead: 0,
                dest_bytes_overhead: 0,
                token_fee_bps: 0,
                is_enabled: false,
            })
        }

        pub fn lock_or_burn(
            env: Env,
            _caller: Address,
            input: LockOrBurnIn,
            _requested_finality: u32,
            _token_args: Bytes,
        ) -> Result<LockOrBurnOut, CCIPError> {
            let mut padded = [0u8; 32];
            padded[12..].copy_from_slice(&[0x22u8; 20]);
            Ok(LockOrBurnOut {
                dest_token_address: Bytes::from_array(&env, &padded),
                dest_token_amount: input.amount,
                dest_pool_data: Bytes::new(&env),
            })
        }

        pub fn is_supported_token(_env: Env, _token: Address) -> Result<bool, CCIPError> {
            Ok(true)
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
            Ok(PoolRequiredCCVs {
                ccvs: Vec::new(&env),
                include_defaults: true,
            })
        }
    }
}

mod mock_hooks {
    use soroban_sdk::{contract, contractimpl, Address, Bytes, Env, Symbol, Vec};

    use common_error::CCIPError;
    use common_interfaces::token_pool::{
        LockOrBurnIn, MessageDirection, PoolRequiredCCVs, ReleaseOrMintIn,
    };

    /// A pool-hooks mock with one recipient-sensitive policy: a configured
    /// blocked token receiver. `preflight_check` rejects with
    /// `TokenReceiverNotAllowed` iff `lock_or_burn_in.receiver` equals it — the
    /// policy shape the effective-token-receiver fix must feed B (not the
    /// message receiver A) into.
    #[contract]
    pub struct MockHooksRejectsTokenReceiver;

    #[contractimpl]
    impl MockHooksRejectsTokenReceiver {
        pub fn set_blocked_receiver(env: Env, blocked: Bytes) {
            env.storage()
                .instance()
                .set(&Symbol::new(&env, "blocked"), &blocked);
        }

        pub fn preflight_check(
            env: Env,
            _caller: Address,
            lock_or_burn_in: LockOrBurnIn,
            _requested_finality: u32,
            _token_args: Bytes,
            _amount: i128,
        ) -> Result<(), CCIPError> {
            let blocked: Option<Bytes> =
                env.storage().instance().get(&Symbol::new(&env, "blocked"));
            if blocked == Some(lock_or_burn_in.receiver) {
                return Err(CCIPError::TokenReceiverNotAllowed);
            }
            Ok(())
        }

        pub fn postflight_check(
            _env: Env,
            _caller: Address,
            _release_or_mint_in: ReleaseOrMintIn,
            _local_amount: i128,
            _requested_finality: u32,
        ) -> Result<(), CCIPError> {
            Ok(())
        }

        pub fn get_required_ccvs(
            env: Env,
            _local_token: Address,
            _remote_chain_selector: u64,
            _amount: i128,
            _requested_finality: u32,
            _extra_data: Bytes,
            _direction: MessageDirection,
        ) -> PoolRequiredCCVs {
            PoolRequiredCCVs {
                ccvs: Vec::new(&env),
                include_defaults: true,
            }
        }
    }
}

// ============================================================
// Token-transfer lane harness (H-5 / INV-SRC-5 fee-pricing tests)
// ============================================================
//
// A reusable one-token outbound lane with a real lock-release pool, real
// executor (auto-execute), and a FeeQuoter whose per-token
// `TokenTransferFeeConfig.dest_gas_overhead` is the pool receipt's gas. Used to
// prove the pool overhead is *priced* into the executor fee, not just
// advertised in `execution_gas_limit`.

struct TokenTransferLane {
    env: Env,
    sender: Address,
    evm_chain_selector: u64,
    router_client: RouterContractClient<'static>,
    onramp_id: Address,
    fee_token: Address,
    fee_token_sac: token::StellarAssetClient<'static>,
    transfer_token: Address,
    transfer_token_sac: token::StellarAssetClient<'static>,
    fee_quoter_client: FeeQuoterContractClient<'static>,
    /// Address of the token pool bound to this lane (the real lock-release pool
    /// when `mock_pool_id` is `None`, otherwise the mock pool). Reconstructing a
    /// `LockReleaseTokenPoolContractClient` over it lets tests reconfigure the
    /// pool's source-side finality minimum (`set_allowed_finality_config`).
    pool_id: Address,
    /// Address of the lane's default executor, so tests can reconfigure its
    /// `allowed_finality_config` (e.g. make it permissive to isolate the pool's
    /// own finality minimum as the binding gate).
    executor_id: Address,
    /// When set, the lane was wired with this mock pool (which captures
    /// `token_args` from `get_fee`) instead of the real lock-release pool.
    mock_pool_id: Option<Address>,
}

impl TokenTransferLane {
    /// Send a 1-token transfer with auto-execution (empty `extra_args` resolves
    /// to the lane's concrete `default_executor`) and return the receipts from
    /// the `CCIPMessageSent` event. Receipt extraction runs immediately after
    /// `ccip_send`, before any other contract call clears the event view.
    fn send(&self) -> Vec<Receipt> {
        let env = &self.env;
        let mut token_amounts: Vec<TokenAmount> = Vec::new(env);
        token_amounts.push_back(TokenAmount {
            token: self.transfer_token.clone(),
            amount: 1_000_000,
        });
        let message = StellarToAnyMessage {
            receiver: Bytes::from_array(env, &[0x33u8; 20]),
            data: Bytes::from_slice(env, b"token send with data"),
            token_amounts,
            fee_token: self.fee_token.clone(),
            extra_args: Bytes::new(env),
        };
        let required_fee = self
            .router_client
            .get_fee(&self.evm_chain_selector, &message);
        assert!(required_fee > 0, "quoted fee must be positive");
        self.fee_token_sac.mint(&self.sender, &(required_fee * 2));
        self.transfer_token_sac.mint(&self.sender, &1_000_000);
        self.router_client
            .ccip_send(&self.sender, &self.evm_chain_selector, &message);
        receipts_from_last_onramp_ccip_event(env, &self.onramp_id)
    }

    /// Send a 1-token transfer with an explicit `extra_args` payload (already
    /// XDR-encoded, e.g. a `GenericExtraArgsV3::to_xdr`) and return both the
    /// `CCIPMessageSent` receipts and the encoded on-wire message. Receipt /
    /// message extraction runs immediately after `ccip_send`, before any other
    /// contract call clears the event view.
    fn send_with_extra_args(&self, extra_args: Bytes) -> (Vec<Receipt>, Bytes) {
        let env = &self.env;
        let mut token_amounts: Vec<TokenAmount> = Vec::new(env);
        token_amounts.push_back(TokenAmount {
            token: self.transfer_token.clone(),
            amount: 1_000_000,
        });
        let message = StellarToAnyMessage {
            receiver: Bytes::from_array(env, &[0x33u8; 20]),
            data: Bytes::from_slice(env, b"token send with data"),
            token_amounts,
            fee_token: self.fee_token.clone(),
            extra_args,
        };
        let required_fee = self
            .router_client
            .get_fee(&self.evm_chain_selector, &message);
        assert!(required_fee > 0, "quoted fee must be positive");
        self.fee_token_sac.mint(&self.sender, &(required_fee * 2));
        self.transfer_token_sac.mint(&self.sender, &1_000_000);
        self.router_client
            .ccip_send(&self.sender, &self.evm_chain_selector, &message);
        let receipts = receipts_from_last_onramp_ccip_event(env, &self.onramp_id);
        let encoded = encoded_message_from_last_onramp_event(env, &self.onramp_id);
        (receipts, encoded)
    }

    /// Reconfigure the FeeQuoter's per-token transfer fee for this lane's
    /// `(dest, transfer_token)`, overwriting `dest_gas_overhead` (the pool
    /// receipt's gas). `apply_token_fee_configs` replaces an existing entry in
    /// place, so no remove is needed. `dest_bytes_overhead` stays at 64 (≥ the
    // `CCIP_LOCK_OR_BURN_V1_RET_BYTES` minimum enforced by the FeeQuoter).
    fn set_pool_dest_gas_overhead(&self, dest_gas_overhead: u32) {
        let env = &self.env;
        self.fee_quoter_client.apply_token_fee_configs(
            &vec![
                env,
                TokenFeeConfigArgs {
                    dest_chain_selector: self.evm_chain_selector,
                    token: self.transfer_token.clone(),
                    config: TokenTransferFeeConfig {
                        fee_usd_cents: 5000,
                        dest_gas_overhead,
                        dest_bytes_overhead: 64,
                        is_enabled: true,
                    },
                },
            ],
            &Vec::new(env),
        );
    }

    /// The executor receipt (index 2 = [CCV, Pool, Executor, NetworkFee]).
    fn executor_receipt(receipts: &Vec<Receipt>) -> Receipt {
        receipts
            .get(2)
            .expect("expected [CCV, Pool, Executor, NetworkFee]")
            .clone()
    }

    /// Reconstruct a client over the lane's real lock-release pool so a test can
    /// reconfigure its source-side finality minimum. Only meaningful when the
    /// lane was wired with the real pool (`mock_pool_id` is `None`).
    fn pool_client(&self) -> LockReleaseTokenPoolContractClient<'_> {
        LockReleaseTokenPoolContractClient::new(&self.env, &self.pool_id)
    }

    /// Set the pool-wide `allowed_finality_config` — the minimum source-chain
    /// finality the token issuer considers sufficient for outbound transfers on
    /// every lane from this source (EVM `TokenPool.setAllowedFinalityConfig`).
    fn set_pool_allowed_finality_config(&self, allowed_finality: u32) {
        self.pool_client()
            .set_allowed_finality_config(&allowed_finality);
    }

    /// Reconfigure the executor's `allowed_finality_config` post-init, preserving
    /// the rest of its dynamic config. Lets a test make the executor permissive
    /// so the pool's own (stricter) finality minimum is the binding gate.
    fn set_executor_allowed_finality_config(&self, allowed_finality: u32) {
        let client = ExecutorContractClient::new(&self.env, &self.executor_id);
        client.set_dynamic_config(&ExecDynamicConfig {
            fee_aggregator: Some(Address::generate(&self.env)),
            allowed_finality_config: allowed_finality,
            ccv_allowlist_enabled: false,
        });
    }
}

fn setup_token_transfer_lane() -> TokenTransferLane {
    setup_token_transfer_lane_with_pool(None)
}

/// Build a one-token outbound lane. When `mock_pool` is `None`, a real
/// lock-release pool (+ lockbox) is wired via the TAR. When `Some(addr)`, that
/// mock pool address is registered as the transfer token's pool instead (and no
/// lockbox is set up) — used by tests that need to observe `get_fee` arguments.
fn setup_token_transfer_lane_with_pool(mock_pool: Option<Address>) -> TokenTransferLane {
    let env = Env::default();
    env.mock_all_auths();
    // L-8: `Router::ccip_send` now quotes via `onramp.get_fee` itself before
    // `forward_from_router` (EVM `Router.ccipSend` parity), so a full send runs
    // the fee pipeline (pool + CCV + executor cross-contract quotes) twice —
    // on top of the whole deployment stack this setup accumulates into one
    // Env's budget. The heavier token-transfer sends exceed the default
    // Soroban test budget. Lift it here (same rationale as the H-3 fee-dist
    // lane below); the budget is per-test accumulated state, not a production
    // per-tx limit, so nothing is masked. Data-only lanes keep Env::default().
    env.budget().reset_unlimited();

    let owner = Address::generate(&env);
    let sender = Address::generate(&env);

    let stellar_chain_selector: u64 = 12345;
    let evm_chain_selector: u64 = 67890;

    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );
    let rmn_remote_client = RmnRemoteContractClient::new(&env, &rmn_remote_id);

    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));
    let rmn_proxy_client = RmnProxyContractClient::new(&env, &rmn_proxy_id);

    let router_id = env.register(RouterContract, (&owner, &rmn_proxy_id));
    let router_client = RouterContractClient::new(&env, &router_id);

    let fee_token_admin = Address::generate(&env);
    let fee_token_contract = env.register_stellar_asset_contract_v2(fee_token_admin.clone());
    let fee_token = fee_token_contract.address();
    let fee_token_sac = token::StellarAssetClient::new(&env, &fee_token);

    let transfer_token_admin = Address::generate(&env);
    let transfer_token_contract =
        env.register_stellar_asset_contract_v2(transfer_token_admin.clone());
    let transfer_token = transfer_token_contract.address();
    let transfer_token_sac = token::StellarAssetClient::new(&env, &transfer_token);

    let ramp_registry_id = env.register(RampRegistryContract, (&owner,));
    let ramp_registry_client = RampRegistryContractClient::new(&env, &ramp_registry_id);

    // Wire the pool: either the real lock-release pool (+ lockbox) or a
    // caller-supplied mock pool address (no lockbox needed for fee-only tests).
    let pool_id = if let Some(mp) = mock_pool.clone() {
        mp
    } else {
        // The lockbox is fixed at pool construction (EVM `i_lockBox` constructor arg):
        // stand it up first and pass its address to the pool constructor.
        let lockbox_id = env.register(TokenLockBox, (&owner, &transfer_token));
        let lockbox_client = TokenLockBoxClient::new(&env, &lockbox_id);
        let pool_id = env.register(
            LockReleaseTokenPoolContract,
            (
                &owner,
                &transfer_token,
                &7u32,
                &router_id,
                &ramp_registry_client.address,
                &rmn_proxy_id,
                &lockbox_id,
            ),
        );
        let pool_client = LockReleaseTokenPoolContractClient::new(&env, &pool_id);
        lockbox_client.add_allowed_callers(&vec![&env, pool_client.address.clone()]);

        let remote_pool = Bytes::from_slice(&env, &[0x11u8; 20]);
        let remote_token = Bytes::from_slice(&env, &[0x22u8; 20]);
        pool_client.apply_chain_updates(
            &vec![
                &env,
                ChainUpdate {
                    remote_chain_selector: evm_chain_selector,
                    remote_pool_addresses: vec![&env, remote_pool],
                    remote_token_address: remote_token,
                    outbound_rate_limiter_config: RateLimitConfig::disabled(),
                    inbound_rate_limiter_config: RateLimitConfig::disabled(),
                },
            ],
            &Vec::new(&env),
        );

        pool_id
    };

    let tar_id = env.register(TokenAdminRegistryContract, (&owner,));
    let tar_client = TokenAdminRegistryContractClient::new(&env, &tar_id);
    let token_registry_admin = Address::generate(&env);
    tar_client.propose_administrator(&owner, &transfer_token, &token_registry_admin);
    tar_client.accept_admin_role(&transfer_token);
    tar_client.set_pool(&transfer_token, &Some(pool_id.clone()));

    let fee_quoter_id = setup_fee_quoter(
        &env,
        &owner,
        evm_chain_selector,
        &fee_token,
        &transfer_token,
    );
    let fee_quoter_client = FeeQuoterContractClient::new(&env, &fee_quoter_id);

    let static_config = StaticConfig {
        chain_selector: stellar_chain_selector,
        token_admin_registry: tar_id.clone(),
        rmn_proxy: rmn_proxy_id.clone(),
        max_usd_cents_per_message: 100_000,
    };
    let dynamic_config = DynamicConfig {
        fee_quoter: fee_quoter_id,
        fee_aggregator: Address::generate(&env),
    };
    let onramp_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let onramp_client = OnRampContractClient::new(&env, &onramp_id);

    ramp_registry_client.apply_onramp_updates(&vec![
        &env,
        OnRampUpdate {
            dest_chain_selector: evm_chain_selector,
            onramp: Some(onramp_id.clone()),
        },
    ]);

    let default_ccv = deploy_default_ccv_resolver(&env, &owner, evm_chain_selector);
    let default_executor = setup_executor(&env, &owner, evm_chain_selector, 25, 0);
    let executor_id = default_executor.clone();

    let dest_chain_config = OnrampDestChainConfigArgs {
        dest_chain_selector: evm_chain_selector,
        router: router_id.clone(),
        address_bytes_length: 20,
        token_receiver_allowed: true,
        message_network_fee_usd_cents: 50,
        token_network_fee_usd_cents: 100,
        base_execution_gas_cost: 200_000,
        execution_fee_usd_cents: 25,
        default_executor: default_executor.clone(),
        lane_mandated_ccvs: Vec::new(&env),
        default_ccvs: vec![&env, default_ccv.clone()],
        off_ramp: Bytes::from_array(&env, &[0u8; 20]),
    };
    onramp_client.apply_dest_chain_config_updates(&vec![&env, dest_chain_config]);
    router_client.set_onramp(&evm_chain_selector, &onramp_id);

    TokenTransferLane {
        env,
        sender,
        evm_chain_selector,
        router_client,
        onramp_id,
        fee_token,
        fee_token_sac,
        transfer_token,
        transfer_token_sac,
        fee_quoter_client,
        pool_id,
        executor_id,
        mock_pool_id: mock_pool,
    }
}

/// H-5 / INV-FEE-10: the pool's `dest_gas_overhead` must be *priced* into the
/// executor fee, not merely advertised in `execution_gas_limit`. EVM
/// `OnRamp._getReceipts` (L1075-1097) calls `quoteGasForExec(gasLimitSum, …)`
/// where `gasLimitSum` includes the pool receipt's `destGasLimit` (L1055), and
/// the resulting `execCostInUSDCents` is added to the executor receipt
/// (L1096). Stellar mirrors this: `execution_gas_limit` (now including
/// `pool_dest_gas_limit`) is priced via `quote_gas_for_exec`, and the cost joins
/// the executor receipt's `fee_token_amount` (flat + exec cost). This test
/// proves the pricing is wired by showing the executor receipt fee strictly
/// increases with the pool overhead (75_000 → 0), holding everything else fixed.
#[test]
fn test_pool_dest_gas_overhead_is_priced_into_executor_fee() {
    let lane = setup_token_transfer_lane();

    // Baseline: pool dest_gas_overhead = 75_000 (the `setup_fee_quoter` default).
    let receipts_high = lane.send();
    let executor_fee_high = TokenTransferLane::executor_receipt(&receipts_high).fee_token_amount;

    // Drop the pool overhead to 0 (reconfigures the same (dest, token) entry),
    // then send an identical message. Only `execution_gas_limit`'s pool term
    // changes (75_000 → 0), so only the priced exec-gas cost changes.
    lane.set_pool_dest_gas_overhead(0);
    let receipts_low = lane.send();
    let executor_fee_low = TokenTransferLane::executor_receipt(&receipts_low).fee_token_amount;

    assert!(
        executor_fee_high > executor_fee_low,
        "executor receipt fee must include the priced pool dest_gas_overhead \
         (EVM OnRamp.sol:1096 parity): got high={:?} low={:?}",
        executor_fee_high,
        executor_fee_low
    );
}

/// INV-FEE-14 follow-up (§9.2 safe half; EVM `OnRamp.sol` L1066): EVM's
/// `bytesOverheadSum` includes the executor receipt's `destBytesOverhead`, whose
/// `executorArgs.length` portion is folded into the calldata size that
/// `quote_gas_for_exec` prices. Stellar now adds `extra_args.executor_args.len()`
/// to `calldata_size` in `compute_outbound_fee_breakdown`. This test proves the
/// wiring: holding every other input fixed, a non-empty `executor_args` strictly
/// raises the executor receipt's `fee_token_amount` over the empty-`executor_args`
/// baseline — i.e. `executor_args.len()` is priced into the execution-gas cost.
/// (The `BASE` portion of the executor `destBytesOverhead` is now ALSO added —
/// `MESSAGE_V1_STELLAR_SOURCE_BASE_SIZE` = 163; see
/// `test_message_base_priced_into_calldata_size`. The delta here isolates only the
/// `executor_args.len()` term because BASE is constant across both sends.) The
/// executor's own `get_fee` returns a constant flat fee independent of
/// `executor_args` (the param is `_extra_args`/unused, `Executor::get_fee` →
/// `Ok(cfg.usd_cents_fee)`), so the entire delta is attributable to `calldata_size`.
#[test]
fn test_executor_args_len_priced_into_calldata_size() {
    let lane = setup_token_transfer_lane();
    let env = &lane.env;

    // Baseline: empty executor_args ⇒ smaller calldata_size.
    let extra_args_empty = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: GenericExtraArgsV3::use_default_executor_address(env),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };
    let (receipts_empty, _) = lane.send_with_extra_args(extra_args_empty.to_xdr(env));
    let executor_fee_empty = TokenTransferLane::executor_receipt(&receipts_empty).fee_token_amount;

    // Identical message but with non-empty executor_args ⇒ calldata_size grows
    // by exactly executor_args.len() (here 128), raising the priced exec-gas
    // cost (dest_gas_per_payload_byte = 16 ⇒ +128*16 = +2048 gas → higher cost).
    let executor_args = Bytes::from_array(env, &[0xaau8; 128]);
    let extra_args_with = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: GenericExtraArgsV3::use_default_executor_address(env),
        executor_args: executor_args.clone(),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };
    let (receipts_with, _) = lane.send_with_extra_args(extra_args_with.to_xdr(env));
    let executor_fee_with = TokenTransferLane::executor_receipt(&receipts_with).fee_token_amount;

    assert!(
        executor_fee_with > executor_fee_empty,
        "executor receipt fee must include executor_args.len() in calldata_size \
         (EVM OnRamp.sol:1066 parity): got with_args={:?} empty={:?}",
        executor_fee_with,
        executor_fee_empty
    );
}

/// INV-FEE-14 BASE (EVM `OnRamp.sol` L1134-1138 executor `destBytesOverhead`):
/// EVM's `bytesOverheadSum` includes the fixed `MESSAGE_V1_EVM_SOURCE_BASE_SIZE`
/// = 143 (79 framing + 32-byte abi-padded sender + 32-byte onRamp). Stellar
/// derives its own base, 163 (79 framing + the account-sized 44-byte sender
/// and the 40-byte contract onramp `Address::to_xdr` fields
/// sender/onRamp fields — the bytes its wire format actually carries), from
/// `common_message::MESSAGE_V1_STELLAR_SOURCE_BASE_SIZE` and bills it into
/// `calldata_size`. This test proves the wiring in isolation.
///
/// EVM parity REQUIRES `base_execution_gas_cost != 0`: EVM `OnRamp.sol:633`
/// rejects `baseExecutionGasCost == 0` with `InvalidDestChainConfig`, and the
/// Stellar `DestChainConfigArgs::validate` mirrors that (types.rs #52). So BASE
/// cannot be isolated by zeroing the base gas (the original sketch's premise).
/// Instead we isolate it with a fee-quoter oracle: with executor flat fee 0,
/// `gas_limit` 0, the zero-overhead mock CCV, no pool, and empty `data` and
/// `executor_args`, the OnRamp's `calldata_size` is exactly
/// `MESSAGE_V1_STELLAR_SOURCE_BASE_SIZE` (163), so its executor receipt exec
/// cost must EQUAL the quoter's quote for `calldata_size = 163` and STRICTLY
/// EXCEED the quote for `calldata_size = 0` (the no-BASE counterfactual, only
/// reachable via a direct quoter call since the OnRamp always adds BASE). A
/// second send adding 100 bytes of `data` raises the receipt by the 100-byte
/// delta, confirming per-byte pricing on top of the constant base.
#[test]
fn test_message_base_priced_into_calldata_size() {
    // Non-zero base_execution_gas_cost (parity-safe) + executor flat fee 0 +
    // gas_limit 0 ⇒ the non-calldata gas sum == base_gas, and the executor receipt
    // fee is the priced exec-gas cost alone (flat 0, exec cost NOT
    // premium-discounted). Executor allows WAIT_FOR_FINALITY only.
    let base_gas: u32 = 50_000;
    let lane = setup_data_only_lane_with_base_gas(0, 0, base_gas);
    let env = &lane.env;
    let dest = lane.evm_chain_selector;
    let fee_token = lane.fee_token.clone();
    let default_executor = lane.default_executor.clone();

    let mk_args = |block_confirmations: u32| GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: default_executor.clone(),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };

    // Fee-quoter oracle: exec cost (USD cents) + fee-token price for the SAME
    // gas budget the OnRamp will pass (`gas_limit_sum = base_gas`), at
    // calldata_size = 0 (BASE not priced) vs. 203 (BASE priced in: 163 +
    // 2×`address_bytes_length` for the receiver/offRamp dest-address term).
    // Both use one `quote_gas_for_exec` call so the price is identical to the
    // OnRamp's.
    let data_only_overhead = MESSAGE_V1_STELLAR_SOURCE_BASE_SIZE + 2 * EVM_DEST_ADDRESS_BYTES;
    let oracle_zero = lane
        .fee_quoter_client
        .quote_gas_for_exec(&dest, &base_gas, &0, &fee_token);
    let oracle_base = lane.fee_quoter_client.quote_gas_for_exec(
        &dest,
        &base_gas,
        &data_only_overhead,
        &fee_token,
    );
    assert!(
        oracle_base.gas_cost_usd_cents > oracle_zero.gas_cost_usd_cents,
        "data-only executor overhead (BASE 163 + 2×20 = 203) must add exec-gas \
         cost at dest_gas_per_payload_byte=16: base={} zero={}",
        oracle_base.gas_cost_usd_cents,
        oracle_zero.gas_cost_usd_cents,
    );

    // Empty data + empty executor_args + zero CCV/pool overhead ⇒ the OnRamp's
    // calldata_size == BASE (163) + 2×20 (receiver/offRamp dest-address term)
    // = 203. With executor flat fee 0 the executor receipt is exactly the priced
    // execution-gas cost, converted BARE (no premium slice; OnRamp.sol:1094-1097
    // parity, report L-7). So it must EQUAL the quoter's quote for
    // calldata_size = 203 — converted with the same fee_math helper and the
    // oracle's own price — and STRICTLY EXCEED the converted quote for
    // calldata_size = 0 (the no-BASE counterfactual) — proving the OnRamp bills
    // BASE + the dest-address term into calldata_size.
    let receipts_base = lane.send_data_only_custom(Bytes::new(env), mk_args(0));
    assert_eq!(
        receipts_base.len(),
        3,
        "data-only ⇒ [CCV, Executor, Network]"
    );
    // L-7: receipts carry fee-token smallest units, so convert both oracle
    // quotes (USD cents) through fee_math with each oracle's own fee-token price.
    let expected_base = fee_math::usd_cents_to_fee_token(
        oracle_base.gas_cost_usd_cents,
        oracle_base.fee_token_price,
    )
    .expect("convert oracle(163) exec cost to fee token");
    let expected_zero = fee_math::usd_cents_to_fee_token(
        oracle_zero.gas_cost_usd_cents,
        oracle_zero.fee_token_price,
    )
    .expect("convert oracle(0) exec cost to fee token");
    let exec_fee_base = receipts_base.get(1).unwrap().fee_token_amount;
    assert_eq!(
        exec_fee_base, expected_base,
        "OnRamp must bill MESSAGE_V1_STELLAR_SOURCE_BASE_SIZE (163) + the \
         2×20 dest-address term into calldata_size: executor receipt (fee-token \
         units, flat fee 0)={} must equal oracle(203)={}, and exceed oracle(0)={}",
        exec_fee_base, expected_base, expected_zero,
    );
    assert!(
        exec_fee_base > expected_zero,
        "empty-data executor receipt must exceed the no-BASE (calldata_size = 0) \
         counterfactual: receipt={} oracle(0)={}",
        exec_fee_base,
        expected_zero,
    );

    // Adding 100 bytes of data grows calldata_size by 100 ⇒ fee strictly rises.
    let receipts_with_data =
        lane.send_data_only_custom(Bytes::from_array(env, &[0xbbu8; 100]), mk_args(0));
    let exec_fee_with_data = receipts_with_data.get(1).unwrap().fee_token_amount;
    assert!(
        exec_fee_with_data > exec_fee_base,
        "adding 100 bytes of data must raise the executor receipt fee by the \
         100-byte calldata delta on top of BASE: with_data={} base={}",
        exec_fee_with_data,
        exec_fee_base,
    );
}

/// INV-FEE-14 full-formula parity (EVM `OnRamp._getExecutionFee`,
/// `OnRamp.sol:1134-1139` + `MessageV1Codec.sol:19-36`): the executor receipt's
/// `dest_bytes_overhead` must equal the EVM formula
///   source BASE (Stellar: 163, EVM: 143)
///   + dataLength + executorArgs.length
///   + MESSAGE_V1_REMOTE_CHAIN_ADDRESSES (2) × addressBytesLength
///   + numberOfTokens × (source TOKEN_TRANSFER base (Stellar: 103, EVM: 103)
///                       + 2 × addressBytesLength)
/// computed independently here from the same inputs. The Stellar constants
/// stand in for the EVM ones: the formula shape is identical, and each
/// chain's base is its framing plus the on-wire bytes its source encoding
/// actually carries for the two source-address fields (EVM: 32+32
/// abi-padded; Stellar: 32+32 raw contract IDs, compile-time asserted
/// in `common-message`). Matrix: data-only vs 1-token send,
/// empty vs non-empty executor_args, on an EVM-dest lane
/// (`address_bytes_length` = 20). This is the validation the INV-FEE-14 design
/// gate required: the composition is pinned to the EVM formula term-by-term,
/// not a blind constant copy.
#[test]
fn test_executor_dest_bytes_overhead_matches_evm_formula() {
    // EVM OnRamp.sol:1134-1139, transcribed with the EVM source-size constants
    // replaced by their Stellar counterparts (163/103 — the actual Stellar
    // wire encoding, see the doc comment above).
    let evm_formula = |data_len: u32,
                       executor_args_len: u32,
                       number_of_tokens: u32,
                       address_bytes_length: u32| {
        MESSAGE_V1_STELLAR_SOURCE_BASE_SIZE
            + data_len
            + executor_args_len
            + 2 * address_bytes_length
            + number_of_tokens
                * (TOKEN_TRANSFER_V1_STELLAR_SOURCE_BASE_SIZE + 2 * address_bytes_length)
    };
    let data_len = b"token send with data".len() as u32; // 21

    // 1-token send with default extra_args (empty executor_args) ⇒
    // numberOfTokens = 1.
    let lane = setup_token_transfer_lane();
    let receipts = lane.send();
    let exec = TokenTransferLane::executor_receipt(&receipts);
    assert_eq!(
        exec.dest_bytes_overhead,
        evm_formula(data_len, 0, 1, EVM_DEST_ADDRESS_BYTES),
        "1-token send, empty executor_args: 163 + 21 + 0 + 2×20 + (103 + 2×20) = 367"
    );

    // Same send with 128 bytes of executor_args ⇒ +128.
    let env = &lane.env;
    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: GenericExtraArgsV3::use_default_executor_address(env),
        executor_args: Bytes::from_array(env, &[0xaau8; 128]),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };
    let (receipts_with_args, _) = lane.send_with_extra_args(extra_args.to_xdr(env));
    let exec_with_args = TokenTransferLane::executor_receipt(&receipts_with_args);
    assert_eq!(
        exec_with_args.dest_bytes_overhead,
        evm_formula(data_len, 128, 1, EVM_DEST_ADDRESS_BYTES),
        "1-token send, 128-byte executor_args: 367 + 128 = 495"
    );

    // Data-only send (numberOfTokens = 0), 100 bytes of data, empty
    // executor_args. Data-only ⇒ [CCV, Executor, Network] ⇒ executor at idx 1.
    let do_lane = setup_data_only_lane_with_base_gas(0, 0, 50_000);
    let do_env = &do_lane.env;
    let mk_args = |executor_args: Bytes| GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 0,
        ccvs: Vec::new(do_env),
        ccv_args: Vec::new(do_env),
        executor: do_lane.default_executor.clone(),
        executor_args,
        token_receiver: Bytes::new(do_env),
        token_args: Bytes::new(do_env),
    };
    let receipts_data_only = do_lane.send_data_only_custom(
        Bytes::from_array(do_env, &[0xbbu8; 100]),
        mk_args(Bytes::new(do_env)),
    );
    let exec_data_only = receipts_data_only.get(1).unwrap();
    assert_eq!(
        exec_data_only.dest_bytes_overhead,
        evm_formula(100, 0, 0, EVM_DEST_ADDRESS_BYTES),
        "data-only send, 100 bytes of data: 163 + 100 + 0 + 2×20 = 303"
    );
}

/// M-17 (keep source-side finality for EVM parity): a Stellar-source message
/// that requests FAST finality (non-zero `block_confirmations`, here
/// `WAIT_FOR_SAFE` = bit 16) must be ADMITTED and priced through the outbound
/// path when the executor's allowed-finality config permits it — not stripped or
/// rejected. This is the positive complement of
/// `test_disallowed_finality_reverts_end_to_end_via_executor` (which proves the
/// executor-layer FTF gate rejects WAIT_FOR_SAFE when only WAIT_FOR_FINALITY is
/// allowed). Together they pin the outbound FTF opt-in branch as reachable and
/// enforced, preserving INV-FIN-POOL-3 and the spec's opt-in matrix.
#[test]
fn test_outbound_fast_finality_admitted_and_priced() {
    // Executor ALLOWS WAIT_FOR_SAFE ⇒ the FTF request must be admitted.
    let lane = setup_data_only_lane(25, EXEC_TEST_WAIT_FOR_SAFE);
    let env = &lane.env;

    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: EXEC_TEST_WAIT_FOR_SAFE, // FTF request, allowed here
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: lane.default_executor.clone(),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };

    // Admitted: send_data_only_custom panics on revert inside ccip_send, so
    // reaching the assertions proves the FTF request was not rejected.
    // Clone before the move: `extra_args` is consumed by the first send below,
    // but we reuse a copy for the WAIT_FOR_FINALITY send later in this test.
    let mut extra_args_finality = extra_args.clone();
    let receipts = lane.send_data_only_custom(
        Bytes::from_slice(env, b"fast finality admitted"),
        extra_args,
    );
    assert_eq!(receipts.len(), 3, "data-only ⇒ [CCV, Executor, Network]");
    let exec_receipt = receipts.get(1).unwrap();
    assert_eq!(
        exec_receipt.issuer, lane.default_executor,
        "executor receipt issuer must be the lane's real default executor (auto-exec), \
         not a stripped/simplified path",
    );
    assert!(
        exec_receipt.fee_token_amount > 0,
        "an admitted FTF outbound message must carry a priced executor fee, got={}",
        exec_receipt.fee_token_amount,
    );

    // The same lane must still admit a WAIT_FOR_FINALITY (0) request — both
    // finality modes are accepted on the outbound path.
    extra_args_finality.block_confirmations = 0;
    let receipts_finality = lane.send_data_only_custom(
        Bytes::from_slice(env, b"wait for finality"),
        extra_args_finality,
    );
    assert_eq!(
        receipts_finality.len(),
        3,
        "WAIT_FOR_FINALITY outbound request must also be admitted",
    );
}

/// H-13 / INV-POOL-8: the sender-supplied `token_args` (carried in
/// `extra_args.token_args`) must reach the pool's `get_fee` byte-for-byte
/// (EVM `IPoolV2.getFee(localToken, destChainSelector, amount, feeToken,
/// requestedFinalityConfig, tokenArgs)` — `OnRamp.sol:1036-1043`). The Stellar
/// OnRamp resolves the pool via the TAR and calls `pool.get_fee(dest, amount,
/// requestedFinality, extra_args.token_args)` (`onramp/src/lib.rs:267-272`).
/// This test wires a mock pool that captures `token_args` from `get_fee` and
/// asserts, via `router.get_fee`, that the sender's payload arrives unchanged.
#[test]
fn test_get_fee_threads_token_args_to_pool() {
    let mut lane = setup_token_transfer_lane_with_pool(None);

    // Register the capturing mock pool and rebind the transfer token's pool
    // binding (in the OnRamp's TAR) to point at it. `rebind_pool_to_mock`
    // recovers the TAR address from the OnRamp's static config.
    let mock_pool_id = lane
        .env
        .register(mock_pool::MockPoolCapturesGetFeeTokenArgs, ());
    let mock_client =
        mock_pool::MockPoolCapturesGetFeeTokenArgsClient::new(&lane.env, &mock_pool_id);
    lane.mock_pool_id = Some(mock_pool_id.clone());
    rebind_pool_to_mock(&lane, &mock_pool_id);

    // Build a message with a non-empty `token_args` and otherwise-default
    // extra_args (use-default executor sentinel → resolves to the lane's
    // concrete default executor; empty CCVs → lane defaults).
    let env = &lane.env;
    let token_args = Bytes::from_array(env, &[0xde, 0xad, 0xbe, 0xef]);
    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: GenericExtraArgsV3::use_default_executor_address(env),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: token_args.clone(),
    };
    let mut token_amounts: Vec<TokenAmount> = Vec::new(env);
    token_amounts.push_back(TokenAmount {
        token: lane.transfer_token.clone(),
        amount: 1_000_000,
    });
    let message = StellarToAnyMessage {
        receiver: Bytes::from_array(env, &[0x33u8; 20]),
        data: Bytes::new(env),
        token_amounts,
        fee_token: lane.fee_token.clone(),
        extra_args: extra_args.to_xdr(env),
    };

    // Empty before the call proves the hook actually ran and captured.
    assert_eq!(
        mock_client.get_captured_get_fee_token_args(),
        Bytes::new(env),
        "capture must be empty before get_fee"
    );

    // `router.get_fee` is a view that drives `compute_outbound_fee_breakdown`,
    // which calls `pool.get_fee` with `extra_args.token_args`.
    let _ = lane
        .router_client
        .get_fee(&lane.evm_chain_selector, &message);

    assert_eq!(
        mock_client.get_captured_get_fee_token_args(),
        token_args,
        "pool.get_fee must receive the sender's extra_args.token_args unchanged (EVM IPoolV2.getFee parity)"
    );
}

/// M-13 / INV-SRC-12: a token-only transfer skips the user-fallback defaults path in
/// `build_merged_outbound_ccv_lists`, so when the pool returns `{ccvs:[],
/// include_defaults:false}` the merged CCV list would be empty — but an empty
/// pool-returned list is a request to use the lane defaults (EVM
/// `OnRamp.forwardFromRouter` `if (requiredCCVs.length == 0) return defaultCCVs;`,
/// OnRamp.sol:888-890), NOT a zero-CCV emission. So `get_fee` must now SUCCEED and
/// quote a fee for a message verified by the lane defaults, rather than revert with
/// `CCVQuorumNotMet` (#108). (The strong assertion that the defaults were actually
/// applied — vs. an empty set quoted — lives in the send-path test below, which
/// reads the committed `ccv_and_executor_hash`; `get_fee` only returns the amount.)
#[test]
fn test_get_fee_empty_pool_falls_back_to_defaults() {
    let mut lane = setup_token_transfer_lane_with_pool(None);

    // Rebind the transfer token's pool to a mock that returns no required CCVs
    // and asks the OnRamp NOT to fold in lane defaults. The lane itself still
    // carries a non-empty `default_ccvs` (so `DestChainConfigArgs::validate`
    // accepts it); the M-13 short-circuit upgrades the empty pool list to defaults.
    let mock_pool_id = lane
        .env
        .register(mock_pool::MockPoolEmptyRequiredNoDefaults, ());
    lane.mock_pool_id = Some(mock_pool_id.clone());
    rebind_pool_to_mock(&lane, &mock_pool_id);

    let env = &lane.env;
    // Token-only: empty data, one token amount, gas_limit 0, empty user CCVs.
    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: GenericExtraArgsV3::use_default_executor_address(env),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };
    let mut token_amounts: Vec<TokenAmount> = Vec::new(env);
    token_amounts.push_back(TokenAmount {
        token: lane.transfer_token.clone(),
        amount: 1_000_000,
    });
    let message = StellarToAnyMessage {
        receiver: Bytes::from_array(env, &[0x33u8; 20]),
        data: Bytes::new(env),
        token_amounts,
        fee_token: lane.fee_token.clone(),
        extra_args: extra_args.to_xdr(env),
    };

    // Was `CCVQuorumNotMet` (#108); now succeeds because the empty pool list ⇒ defaults.
    let fee = lane
        .router_client
        .get_fee(&lane.evm_chain_selector, &message);
    assert!(
        fee >= 0,
        "empty-pool⇒defaults must quote a non-negative fee, got {fee}"
    );
}

/// M-13 / INV-SRC-12 (send path): the strong complement to the `get_fee` test above.
/// The same token-only + empty-pool scenario is sent via `ccip_send` (funded with the
/// quoted fee, unlike the pre-M-13 direct `forward_from_router` call which relied on
/// the guard firing before fee validation), and the emitted `CCIPMessageSent` message's
/// `ccv_and_executor_hash` is asserted equal to `hash(lane default_ccvs, default_executor)`
/// (the use-default sentinel is resolved into `extra_args.executor` before hashing). This
/// proves the merged CCV set is exactly the lane defaults — distinguishing "defaults
/// applied" (correct) from "empty CCV set emitted" (the H-1 bug) — because an empty set
/// would hash differently.
#[test]
fn test_forward_from_router_empty_pool_falls_back_to_defaults() {
    let mut lane = setup_token_transfer_lane_with_pool(None);

    let mock_pool_id = lane
        .env
        .register(mock_pool::MockPoolEmptyRequiredNoDefaults, ());
    lane.mock_pool_id = Some(mock_pool_id.clone());
    rebind_pool_to_mock(&lane, &mock_pool_id);

    let env = &lane.env;
    // Token-only: empty data, one token amount, gas_limit 0, empty user CCVs, use-default
    // executor (resolved to the lane default before hashing/Executor::get_fee).
    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: GenericExtraArgsV3::use_default_executor_address(env),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };
    let mut token_amounts: Vec<TokenAmount> = Vec::new(env);
    token_amounts.push_back(TokenAmount {
        token: lane.transfer_token.clone(),
        amount: 1_000_000,
    });
    let message = StellarToAnyMessage {
        receiver: Bytes::from_array(env, &[0x33u8; 20]),
        data: Bytes::new(env),
        token_amounts,
        fee_token: lane.fee_token.clone(),
        extra_args: extra_args.to_xdr(env),
    };

    // Was `CCVQuorumNotMet` (#108); now quotes a real fee (the empty pool list ⇒ defaults).
    let required_fee = lane
        .router_client
        .get_fee(&lane.evm_chain_selector, &message);
    assert!(
        required_fee > 0,
        "empty-pool⇒defaults must quote a positive fee, got {required_fee}"
    );

    // Read the lane's default CCV + executor BEFORE sending — any contract call after
    // `ccip_send` clears the event view, so encoded-message extraction must run first.
    let onramp_client = OnRampContractClient::new(env, &lane.onramp_id);
    let stored = onramp_client.get_dest_chain_config(&lane.evm_chain_selector);
    let expected_hash = CcipMessageV1::compute_ccv_and_executor_hash(
        env,
        &stored.default_ccvs,
        &stored.default_executor,
    );

    // Fund the sender for the fee + the token transfer, then send.
    lane.fee_token_sac.mint(&lane.sender, &(required_fee * 2));
    lane.transfer_token_sac.mint(&lane.sender, &1_000_000);
    lane.router_client
        .ccip_send(&lane.sender, &lane.evm_chain_selector, &message);

    // Extract the encoded on-wire message IMMEDIATELY after `ccip_send` (before any
    // further contract call clears the event view) and assert the committed hash is
    // over the lane defaults, not over an empty CCV set.
    let encoded = encoded_message_from_last_onramp_event(env, &lane.onramp_id);
    let decoded = CcipMessageV1::from_bytes(env, &encoded).expect("decode encoded message");
    assert_eq!(
        decoded.ccv_and_executor_hash, expected_hash,
        "empty pool list must fall back to lane defaults — the committed \
         ccv_and_executor_hash must equal hash(default_ccvs, default_executor), not \
         hash of an empty CCV set"
    );
}

/// Regression (validated CCV-merge finding): on a lane with BOTH `default_ccvs`
/// and `lane_mandated_ccvs`, a non-token-only message with EMPTY user CCVs must
/// commit defaults + mandated — EVM `_resolveUserOrDefaultCCVs` (OnRamp.sol:802-810)
/// resolves defaults on user-list emptiness alone, `_mergeCCVLists` (OnRamp.sol:272)
/// merges mandated on top. The pre-fix code committed mandated alone; the
/// destination offramp folds defaults into the REQUIRED set for receivers without
/// a CCV policy and reverts `RequiredCCVMissing` — permanently stuck messages.
#[test]
fn test_forward_from_router_empty_user_ccvs_keeps_defaults_with_mandated() {
    let lane = setup_data_only_lane(25, 0);
    let env = &lane.env;

    // Add a mandated CCV: a real fee-charging VVR (the OnRamp calls `get_fee` on
    // every merged CCV), distinct from the lane default CCV. `mock_all_auths` is
    // on, so a throwaway owner suffices.
    let owner = Address::generate(env);
    let mandated_ccv = deploy_default_ccv_resolver(env, &owner, lane.evm_chain_selector);

    let stored = lane
        .onramp_client
        .get_dest_chain_config(&lane.evm_chain_selector);
    lane.onramp_client.apply_dest_chain_config_updates(&vec![
        env,
        OnrampDestChainConfigArgs {
            dest_chain_selector: lane.evm_chain_selector,
            router: stored.router.clone(),
            address_bytes_length: 20,
            token_receiver_allowed: true,
            message_network_fee_usd_cents: 50,
            token_network_fee_usd_cents: 100,
            base_execution_gas_cost: 200_000,
            execution_fee_usd_cents: 25,
            default_executor: stored.default_executor.clone(),
            lane_mandated_ccvs: vec![env, mandated_ccv.clone()],
            default_ccvs: stored.default_ccvs.clone(),
            off_ramp: stored.off_ramp.clone(),
        },
    ]);

    // Read the committed-set inputs BEFORE sending — any contract call after
    // `ccip_send` clears the event view. Expected: [default_ccv, mandated_ccv].
    let stored = lane
        .onramp_client
        .get_dest_chain_config(&lane.evm_chain_selector);
    let mut expected_ccvs = stored.default_ccvs.clone();
    expected_ccvs.push_back(mandated_ccv.clone());
    let expected_hash =
        CcipMessageV1::compute_ccv_and_executor_hash(env, &expected_ccvs, &stored.default_executor);

    // Data message (non-token-only), empty user CCVs, default-executor sentinel
    // (resolved to the lane default before hashing).
    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: GenericExtraArgsV3::use_default_executor_address(env),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };
    let (receipts, encoded) = lane.send_data_only_full(extra_args);

    let decoded = CcipMessageV1::from_bytes(env, &encoded).expect("decode encoded message");
    assert_eq!(
        decoded.ccv_and_executor_hash, expected_hash,
        "empty user CCVs on a mandated lane must still commit the lane defaults — \
         hash must equal hash([default_ccv, mandated_ccv], default_executor)"
    );

    // Data-only receipt layout [CCV_0..CCV_N, Executor, NetworkFee]: one CCV
    // receipt per committed CCV, issuers in merge order.
    assert_eq!(receipts.len(), 4, "expected [D, M, Executor, NetworkFee]");
    assert_eq!(
        receipts.get(0).unwrap().issuer,
        stored.default_ccvs.get(0).unwrap()
    );
    assert_eq!(receipts.get(1).unwrap().issuer, mandated_ccv);
}

/// M-13 / INV-SRC-12 over-trigger guard: the `include_defaults || ccvs.is_empty()`
/// short-circuit must fold defaults ONLY when the pool list is empty. A pool that
/// returns a NON-empty list with `include_defaults = false` must keep exactly that
/// list — lane defaults must NOT be folded in — so the committed
/// `ccv_and_executor_hash` is over `[pool_ccv]`, not over `default_ccvs`. Without
/// this guard the short-circuit could over-trigger (fold defaults whenever
/// `include_defaults == false`, ignoring the emptiness check) and silently swap the
/// verifier set the destination commits to.
#[test]
fn test_forward_from_router_nonempty_pool_does_not_fold_defaults() {
    let mut lane = setup_token_transfer_lane_with_pool(None);

    let mock_pool_id = lane
        .env
        .register(mock_pool::MockPoolNonEmptyCcvsNoDefaults, ());
    lane.mock_pool_id = Some(mock_pool_id.clone());
    rebind_pool_to_mock(&lane, &mock_pool_id);

    let env = &lane.env;
    // A pool-mandated CCV DISTINCT from the lane default_ccv — the discriminator.
    // It must be a REAL fee-charging CCV (a VVR wired to a verifier that answers
    // `get_fee`), not a bare address: the OnRamp calls `get_fee` on every merged
    // CCV during fee quoting, and a non-contract address panics with
    // `Error(Storage, MissingValue)`. A fresh `deploy_default_ccv_resolver` yields
    // a distinct VVR address from the lane's `default_ccv`, preserving the hash
    // discriminator. `mock_all_auths` is on, so a throwaway owner suffices.
    let pool_ccv =
        deploy_default_ccv_resolver(env, &Address::generate(env), lane.evm_chain_selector);
    mock_pool::MockPoolNonEmptyCcvsNoDefaultsClient::new(env, &mock_pool_id)
        .set_pool_ccv(&pool_ccv);

    // Token-only: empty data, one token amount, gas_limit 0, empty user CCVs,
    // use-default executor (resolved to the lane default before hashing).
    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: GenericExtraArgsV3::use_default_executor_address(env),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };
    let mut token_amounts: Vec<TokenAmount> = Vec::new(env);
    token_amounts.push_back(TokenAmount {
        token: lane.transfer_token.clone(),
        amount: 1_000_000,
    });
    let message = StellarToAnyMessage {
        receiver: Bytes::from_array(env, &[0x33u8; 20]),
        data: Bytes::new(env),
        token_amounts,
        fee_token: lane.fee_token.clone(),
        extra_args: extra_args.to_xdr(env),
    };

    let required_fee = lane
        .router_client
        .get_fee(&lane.evm_chain_selector, &message);
    assert!(
        required_fee > 0,
        "non-empty pool list must quote a positive fee, got {required_fee}"
    );

    // Read the lane's default CCV + executor BEFORE sending (event view clears on
    // any later contract call).
    let onramp_client = OnRampContractClient::new(env, &lane.onramp_id);
    let stored = onramp_client.get_dest_chain_config(&lane.evm_chain_selector);

    // Expected: hash over the pool's OWN list [pool_ccv], NOT over default_ccvs.
    let expected_hash = CcipMessageV1::compute_ccv_and_executor_hash(
        env,
        &vec![env, pool_ccv.clone()],
        &stored.default_executor,
    );
    // Discriminator: the pool_ccv hash must DIFFER from the default_ccv hash — if
    // defaults were wrongly folded the committed hash would equal this instead.
    let default_hash = CcipMessageV1::compute_ccv_and_executor_hash(
        env,
        &stored.default_ccvs,
        &stored.default_executor,
    );
    assert_ne!(
        expected_hash, default_hash,
        "test setup invariant: pool_ccv hash must differ from default_ccv hash"
    );

    lane.fee_token_sac.mint(&lane.sender, &(required_fee * 2));
    lane.transfer_token_sac.mint(&lane.sender, &1_000_000);
    lane.router_client
        .ccip_send(&lane.sender, &lane.evm_chain_selector, &message);

    let encoded = encoded_message_from_last_onramp_event(env, &lane.onramp_id);
    let decoded = CcipMessageV1::from_bytes(env, &encoded).expect("decode encoded message");
    assert_eq!(
        decoded.ccv_and_executor_hash, expected_hash,
        "non-empty pool list with include_defaults=false must NOT fold lane defaults — \
         the committed ccv_and_executor_hash must equal hash([pool_ccv], default_executor), \
         not hash(default_ccvs, default_executor)"
    );
}

/// Regression: `executor_args` carry security-critical dest-side execution params
/// (Solana account lists, Sui object IDs), so they must be committed into the signed
/// message via `dest_blob` — EVM `OnRamp.forwardFromRouter` parity (OnRamp.sol:253).
/// Previously `dest_blob` was hard-coded empty and executor_args lived only in the
/// unhashed executor receipt. This test proves commitment: the emitted message's
/// `dest_blob` equals the sender's executor_args, and recomputing the message ID
/// with an empty `dest_blob` yields a DIFFERENT hash than the committed message ID.
#[test]
fn test_forward_from_router_commits_executor_args_in_dest_blob() {
    let lane = setup_token_transfer_lane();
    let env = &lane.env;

    let executor_args = Bytes::from_slice(env, b"solana-accounts-v1");
    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: GenericExtraArgsV3::use_default_executor_address(env),
        executor_args: executor_args.clone(),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };
    let message = StellarToAnyMessage {
        receiver: Bytes::from_array(env, &[0x33u8; 20]),
        data: Bytes::from_slice(env, b"data-only message"),
        token_amounts: Vec::new(env),
        fee_token: lane.fee_token.clone(),
        extra_args: extra_args.to_xdr(env),
    };

    let required_fee = lane
        .router_client
        .get_fee(&lane.evm_chain_selector, &message);
    lane.fee_token_sac.mint(&lane.sender, &(required_fee * 2));
    let message_id = lane
        .router_client
        .ccip_send(&lane.sender, &lane.evm_chain_selector, &message);

    let encoded = encoded_message_from_last_onramp_event(env, &lane.onramp_id);
    let mut decoded = CcipMessageV1::from_bytes(env, &encoded).expect("decode encoded message");

    assert_eq!(
        decoded.dest_blob, executor_args,
        "executor_args must be committed into the signed message via dest_blob"
    );
    assert_eq!(
        decoded
            .compute_message_id(env)
            .expect("recompute message id"),
        message_id,
        "the emitted encoded message must hash to the committed message id"
    );

    decoded.dest_blob = Bytes::new(env);
    assert_ne!(
        decoded
            .compute_message_id(env)
            .expect("recompute message id with empty dest_blob"),
        message_id,
        "emptying dest_blob must change the message id — executor_args are part of the hash"
    );
}

/// Re-register the lane's transfer-token pool binding to point at `mock_pool`.
/// The OnRamp resolves the pool via the TAR it was initialized with; that TAR
/// is not exposed on `TokenTransferLane`, so this helper re-creates a TAR
/// client at the OnRamp's configured TAR address and rebinds the pool.
fn rebind_pool_to_mock(lane: &TokenTransferLane, mock_pool: &Address) {
    // The OnRamp's static_config.token_admin_registry is the TAR it queries.
    // The harness doesn't expose it, so recover it from the OnRamp's config.
    let onramp = OnRampContractClient::new(&lane.env, &lane.onramp_id);
    let tar_address = onramp.get_static_config().token_admin_registry;
    let tar = TokenAdminRegistryContractClient::new(&lane.env, &tar_address);
    tar.set_pool(&lane.transfer_token, &Some(mock_pool.clone()));
}

#[test]
fn test_ccip_send_emits_token_pool_receipt_before_executor_and_network_fee() {
    let env = Env::default();
    env.mock_all_auths();
    // Full token-transfer lane built inline (not via
    // `setup_token_transfer_lane_with_pool`) — same L-8 double-quote budget
    // rationale, so lift the budget here too.
    env.budget().reset_unlimited();

    let owner = Address::generate(&env);
    let sender = Address::generate(&env);

    let stellar_chain_selector: u64 = 12345;
    let evm_chain_selector: u64 = 67890;

    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );
    let rmn_remote_client = RmnRemoteContractClient::new(&env, &rmn_remote_id);

    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));
    let rmn_proxy_client = RmnProxyContractClient::new(&env, &rmn_proxy_id);

    let router_id = env.register(RouterContract, (&owner, &rmn_proxy_id));
    let router_client = RouterContractClient::new(&env, &router_id);

    let fee_token_admin = Address::generate(&env);
    let fee_token_contract = env.register_stellar_asset_contract_v2(fee_token_admin.clone());
    let fee_token = fee_token_contract.address();
    let fee_token_sac = token::StellarAssetClient::new(&env, &fee_token);

    let transfer_token_admin = Address::generate(&env);
    let transfer_token_contract =
        env.register_stellar_asset_contract_v2(transfer_token_admin.clone());
    let transfer_token = transfer_token_contract.address();
    let transfer_token_sac = token::StellarAssetClient::new(&env, &transfer_token);

    let ramp_registry_id = env.register(RampRegistryContract, (&owner,));
    let ramp_registry_client = RampRegistryContractClient::new(&env, &ramp_registry_id);

    // The lockbox is fixed at pool construction (EVM `i_lockBox` constructor arg):
    // stand it up first and pass its address to the pool constructor.
    let lockbox_id = env.register(TokenLockBox, (&owner, &transfer_token));
    let lockbox_client = TokenLockBoxClient::new(&env, &lockbox_id);
    let pool_id = env.register(
        LockReleaseTokenPoolContract,
        (
            &owner,
            &transfer_token,
            &7u32,
            &router_id,
            &ramp_registry_client.address,
            &rmn_proxy_id,
            &lockbox_id,
        ),
    );
    let pool_client = LockReleaseTokenPoolContractClient::new(&env, &pool_id);
    lockbox_client.add_allowed_callers(&vec![&env, pool_client.address.clone()]);
    // M-6: the pool's `lock_or_burn` curse check reads the RMN proxy from pool
    // storage (set in the constructor, mirroring EVM's immutable constructor arg), not
    // via `Router.get_config()` (which would re-enter the Router mid-`ccip_send`).
    // `rmn_proxy_id` is the same RMN proxy the Router was initialized with above.

    let remote_pool = Bytes::from_slice(&env, &[0x11u8; 20]);
    let remote_token = Bytes::from_slice(&env, &[0x22u8; 20]);
    pool_client.apply_chain_updates(
        &vec![
            &env,
            ChainUpdate {
                remote_chain_selector: evm_chain_selector,
                remote_pool_addresses: vec![&env, remote_pool],
                remote_token_address: remote_token,
                outbound_rate_limiter_config: RateLimitConfig::disabled(),
                inbound_rate_limiter_config: RateLimitConfig::disabled(),
            },
        ],
        &Vec::new(&env),
    );

    let tar_id = env.register(TokenAdminRegistryContract, (&owner,));
    let tar_client = TokenAdminRegistryContractClient::new(&env, &tar_id);

    let token_registry_admin = Address::generate(&env);
    tar_client.propose_administrator(&owner, &transfer_token, &token_registry_admin);
    tar_client.accept_admin_role(&transfer_token);
    tar_client.set_pool(&transfer_token, &Some(pool_id.clone()));

    let fee_quoter_id = setup_fee_quoter(
        &env,
        &owner,
        evm_chain_selector,
        &fee_token,
        &transfer_token,
    );

    let static_config = StaticConfig {
        chain_selector: stellar_chain_selector,
        token_admin_registry: tar_id.clone(),
        rmn_proxy: rmn_proxy_id.clone(),
        max_usd_cents_per_message: 100_000,
    };

    let fee_aggregator = Address::generate(&env);
    let dynamic_config = DynamicConfig {
        fee_quoter: fee_quoter_id,
        fee_aggregator: fee_aggregator.clone(),
    };

    let onramp_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let onramp_client = OnRampContractClient::new(&env, &onramp_id);

    ramp_registry_client.apply_onramp_updates(&vec![
        &env,
        OnRampUpdate {
            dest_chain_selector: evm_chain_selector,
            onramp: Some(onramp_id.clone()),
        },
    ]);

    let default_ccv = deploy_default_ccv_resolver(&env, &owner, evm_chain_selector);
    // Real Executor contract (EVM parity): the OnRamp cross-contract `get_fee`
    // call hits this contract. Configured with a 25-cent flat fee, matching the
    // legacy `execution_fee_usd_cents` so existing fee-magnitude expectations hold.
    let default_executor = setup_executor(&env, &owner, evm_chain_selector, 25, 0);

    let dest_chain_config = OnrampDestChainConfigArgs {
        dest_chain_selector: evm_chain_selector,
        router: router_id.clone(),
        address_bytes_length: 20,
        token_receiver_allowed: true,
        message_network_fee_usd_cents: 50,
        token_network_fee_usd_cents: 100,
        base_execution_gas_cost: 200_000,
        execution_fee_usd_cents: 25,
        default_executor: default_executor.clone(),
        lane_mandated_ccvs: Vec::new(&env),
        default_ccvs: vec![&env, default_ccv.clone()],
        off_ramp: Bytes::from_array(&env, &[0u8; 20]),
    };

    onramp_client.apply_dest_chain_config_updates(&vec![&env, dest_chain_config]);

    router_client.set_onramp(&evm_chain_selector, &onramp_id);

    let mut token_amounts: Vec<TokenAmount> = Vec::new(&env);
    token_amounts.push_back(TokenAmount {
        token: transfer_token.clone(),
        amount: 1_000_000,
    });

    let message = StellarToAnyMessage {
        receiver: Bytes::from_array(&env, &[0x33u8; 20]),
        data: Bytes::from_slice(&env, b"token send with data"),
        token_amounts,
        fee_token: fee_token.clone(),
        extra_args: Bytes::new(&env),
    };

    let required_fee = router_client.get_fee(&evm_chain_selector, &message);
    assert!(required_fee > 0, "quoted fee must be positive");

    fee_token_sac.mint(&sender, &(required_fee * 2));
    transfer_token_sac.mint(&sender, &1_000_000);

    let message_id = router_client.ccip_send(&sender, &evm_chain_selector, &message);
    assert_ne!(
        message_id,
        BytesN::from_array(&env, &[0u8; 32]),
        "message id must be non-zero"
    );

    let receipts = receipts_from_last_onramp_ccip_event(&env, &onramp_id);
    assert_eq!(
        receipts.len(),
        4,
        "expected 1 CCV + pool + executor + network"
    );

    assert_eq!(receipts.get(0).unwrap().issuer, default_ccv);
    assert_eq!(receipts.get(1).unwrap().issuer, pool_id);
    // H-5 / INV-SRC-5: the pool receipt no longer hardcodes dest_gas_limit /
    // dest_bytes_overhead to 0. The pool's own `get_fee` is disabled here, so the
    // OnRamp falls back to the FeeQuoter's per-token `TokenTransferFeeConfig`
    // (set in `setup_fee_quoter`: dest_gas_overhead=75_000, dest_bytes_overhead=64).
    assert_eq!(receipts.get(1).unwrap().dest_gas_limit, 75_000);
    assert_eq!(receipts.get(1).unwrap().dest_bytes_overhead, 64);

    assert_eq!(receipts.get(2).unwrap().issuer, default_executor);
    assert_eq!(receipts.get(3).unwrap().issuer, router_id);

    // H-3 / INV-FEE-19: the executor fee (flat 25 cents + priced exec gas) is
    // transferred to the Executor contract at send time. The executor receipt
    // carries the same amount (fee-token smallest units, L-7) and must be positive.
    let executor_receipt_fee = receipts.get(2).unwrap().fee_token_amount;
    assert!(
        executor_receipt_fee > 0,
        "executor receipt fee must be positive"
    );

    // H-2 / INV-TR-3: with empty `extra_args` (no `token_receiver`), the encoded token
    // transfer's `token_receiver` must default to `message.receiver` (EVM `OnRamp.sol:311`).
    // NOTE: this event extraction MUST run before any further contract invocation below —
    // `env.events()` in the test env only reflects events from the most-recent contract
    // call, so a `token::Client::balance` query would clear the CCIPMessageSent event.
    let encoded = encoded_message_from_last_onramp_event(&env, &onramp_id);
    let decoded = CcipMessageV1::from_bytes(&env, &encoded).expect("decode encoded message");

    // H-5 / INV-SRC-5: the on-wire `execution_gas_limit` must include the pool's
    // `dest_gas_overhead` (75_000 here) on top of the CCV gas (0, the mock
    // verifier returns no dest gas) and the lane's `base_execution_gas_cost`
    // (200_000), plus the receive gas limit — with empty `extra_args` on a
    // message carrying data this resolves to the FeeQuoter's
    // `default_tx_gas_limit` (200_000) instead of 0, mirroring EVM
    // `OnRamp._getReceipts` L1009/1055/1065 (CCV gas → pool gas → executor gas
    // → user gas), plus the per-byte payload gas added by
    // `quote_gas_for_exec`. Without this, an auto-executed message advertises and is
    // priced for less gas than the receiver call requires, stranding it.
    assert_eq!(
        decoded.execution_gas_limit,
        475_000 + payload_gas(&receipts),
        "execution_gas_limit must include pool dest_gas_overhead (75_000) + base_execution_gas_cost (200_000) + default_tx_gas_limit (200_000) + payload gas"
    );

    let token_transfer = CcipTokenTransferV1::from_bytes(&env, &decoded.token_transfer)
        .expect("decode token transfer");
    assert_eq!(
        token_transfer.token_receiver, message.receiver,
        "empty tokenReceiver must default to the message receiver"
    );

    // H-3 balance check (contract invocation) — deliberately last, after all event
    // extraction, for the reason noted above.
    let fee_token_client = token::Client::new(&env, &fee_token);
    assert!(
        fee_token_client.balance(&default_executor) > 0,
        "executor fee must be transferred to the executor contract (H-3)"
    );
}

// ============================================================
// H-3: send-time fee distribution (EVM `OnRamp._distributeFees` parity)
// ============================================================
//
// `forward_from_router` must, at send time, transfer each CCV fee → that CCV's
// VVR (the receipt `issuer`), the pool fee → the token pool, and the executor
// fee → the executor — and LEAVE the network fee on the OnRamp for the
// permissionless `withdraw_fee_tokens` sweep (INV-FEE-18/19/20/21). The three
// tests below share a full lane (`FeeDistLane`) wired with TWO fee-charging
// CCVs (30 & 70 USD-cent fees), a real lock-release pool (5000-cent pool fee
// via the FeeQuoter per-token config), and a real Executor (25-cent flat fee),
// so each fee slice is non-trivial and independently checkable.

struct FeeDistLane {
    env: Env,
    owner: Address,
    sender: Address,
    evm_chain_selector: u64,
    router_client: RouterContractClient<'static>,
    onramp_client: OnRampContractClient<'static>,
    onramp_id: Address,
    fee_token: Address,
    fee_token_sac: token::StellarAssetClient<'static>,
    transfer_token: Address,
    transfer_token_sac: token::StellarAssetClient<'static>,
    fee_quoter_client: FeeQuoterContractClient<'static>,
    fee_aggregator: Address,
    pool_id: Address,
    default_executor: Address,
    /// CCV VVR addresses (the CCV fee recipients / receipt issuers), configured
    /// as the lane's `default_ccvs` in this order: ccv_a charges 30, ccv_b 70.
    ccv_a: Address,
    ccv_b: Address,
}

impl FeeDistLane {
    /// Quote, fund, and `ccip_send` `message`; return `(receipts, message,
    /// required_fee)`. Receipt extraction runs immediately after the send,
    /// before any later contract call clears the test-env event view.
    fn send(&self, message: StellarToAnyMessage) -> (Vec<Receipt>, StellarToAnyMessage, i128) {
        let env = &self.env;
        let required_fee = self
            .router_client
            .get_fee(&self.evm_chain_selector, &message);
        assert!(required_fee > 0, "quoted fee must be positive");
        self.fee_token_sac.mint(&self.sender, &(required_fee * 2));
        if !message.token_amounts.is_empty() {
            self.transfer_token_sac.mint(&self.sender, &1_000_000);
        }
        self.router_client
            .ccip_send(&self.sender, &self.evm_chain_selector, &message);
        let receipts = receipts_from_last_onramp_ccip_event(env, &self.onramp_id);
        (receipts, message, required_fee)
    }

    /// 1-token transfer with default extra_args (use-default executor sentinel →
    /// lane default; empty CCVs → lane defaults ccv_a/ccv_b).
    fn send_token_transfer(&self) -> (Vec<Receipt>, StellarToAnyMessage, i128) {
        let env = &self.env;
        let mut token_amounts: Vec<TokenAmount> = Vec::new(env);
        token_amounts.push_back(TokenAmount {
            token: self.transfer_token.clone(),
            amount: 1_000_000,
        });
        let message = StellarToAnyMessage {
            receiver: Bytes::from_array(env, &[0x33u8; 20]),
            data: Bytes::from_slice(env, b"h3 token send"),
            token_amounts,
            fee_token: self.fee_token.clone(),
            extra_args: Bytes::new(env),
        };
        self.send(message)
    }

    /// Data-only message (no tokens → no pool receipt).
    fn send_data_only(&self) -> (Vec<Receipt>, StellarToAnyMessage, i128) {
        let env = &self.env;
        let message = StellarToAnyMessage {
            receiver: Bytes::from_array(env, &[0x33u8; 20]),
            data: Bytes::from_slice(env, b"h3 data only"),
            token_amounts: Vec::new(env),
            fee_token: self.fee_token.clone(),
            extra_args: Bytes::new(env),
        };
        self.send(message)
    }

    /// `message_fee.fee_token_price` for `message` — the exact price the OnRamp
    /// uses to convert USD-cent fee slices to fee-token units, so tests compute
    /// expected transferred amounts with the same `fee_math` helper the contract
    /// uses (no hand-rolled scaling). Must be called after receipt extraction.
    fn fee_token_price(&self, message: &StellarToAnyMessage) -> u128 {
        self.fee_quoter_client
            .get_message_fee(&self.evm_chain_selector, message)
            .fee_token_price
    }
}

fn setup_fee_dist_lane_with_ccv_factory<F>(
    fee_token_is_link: bool,
    link_premium_percent: u32,
    message_network_fee_usd_cents: u32,
    token_network_fee_usd_cents: u32,
    ccv_factory: F,
) -> FeeDistLane
where
    F: Fn(&Env, &Address, u64, u32, &Address) -> Address,
{
    let env = Env::default();
    env.mock_all_auths();
    // This lane wires two fee-charging CCVs (extra cross-contract get_fee /
    // forward_to_verifier calls) on top of the full token-transfer path, which
    // exceeds the default Soroban test budget. Lift the budget for the H-3
    // distribution tests (as `setup_token_transfer_lane_with_pool` also does
    // since L-8; the rest of the suite keeps `Env::default()`).
    env.budget().reset_unlimited();

    let owner = Address::generate(&env);
    let sender = Address::generate(&env);

    let stellar_chain_selector: u64 = 12345;
    let evm_chain_selector: u64 = 67890;

    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );
    let rmn_remote_client = RmnRemoteContractClient::new(&env, &rmn_remote_id);

    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));
    let rmn_proxy_client = RmnProxyContractClient::new(&env, &rmn_proxy_id);

    let router_id = env.register(RouterContract, (&owner, &rmn_proxy_id));
    let router_client = RouterContractClient::new(&env, &router_id);

    let fee_token_admin = Address::generate(&env);
    let fee_token_contract = env.register_stellar_asset_contract_v2(fee_token_admin.clone());
    let fee_token = fee_token_contract.address();
    let fee_token_sac = token::StellarAssetClient::new(&env, &fee_token);

    // EVM parity: when the fee token IS LINK, the fee-quoter's LINK premium
    // (`link_premium_percent`) applies to CCV/pool/executor-flat fees too
    // (INV-FEE-13). `link_token` is immutable post-init in FqStaticConfig, so
    // it must be passed in at setup; for the non-LINK lane it is a throwaway.
    let link_token = if fee_token_is_link {
        fee_token.clone()
    } else {
        Address::generate(&env)
    };

    let transfer_token_admin = Address::generate(&env);
    let transfer_token_contract =
        env.register_stellar_asset_contract_v2(transfer_token_admin.clone());
    let transfer_token = transfer_token_contract.address();
    let transfer_token_sac = token::StellarAssetClient::new(&env, &transfer_token);

    let ramp_registry_id = env.register(RampRegistryContract, (&owner,));
    let ramp_registry_client = RampRegistryContractClient::new(&env, &ramp_registry_id);

    // The lockbox is fixed at pool construction (EVM `i_lockBox` constructor arg):
    // stand it up first and pass its address to the pool constructor.
    let lockbox_id = env.register(TokenLockBox, (&owner, &transfer_token));
    let lockbox_client = TokenLockBoxClient::new(&env, &lockbox_id);
    let pool_id = env.register(
        LockReleaseTokenPoolContract,
        (
            &owner,
            &transfer_token,
            &7u32,
            &router_id,
            &ramp_registry_client.address,
            &rmn_proxy_id,
            &lockbox_id,
        ),
    );
    let pool_client = LockReleaseTokenPoolContractClient::new(&env, &pool_id);
    lockbox_client.add_allowed_callers(&vec![&env, pool_client.address.clone()]);

    let remote_pool = Bytes::from_slice(&env, &[0x11u8; 20]);
    let remote_token = Bytes::from_slice(&env, &[0x22u8; 20]);
    pool_client.apply_chain_updates(
        &vec![
            &env,
            ChainUpdate {
                remote_chain_selector: evm_chain_selector,
                remote_pool_addresses: vec![&env, remote_pool],
                remote_token_address: remote_token,
                outbound_rate_limiter_config: RateLimitConfig::disabled(),
                inbound_rate_limiter_config: RateLimitConfig::disabled(),
            },
        ],
        &Vec::new(&env),
    );

    let tar_id = env.register(TokenAdminRegistryContract, (&owner,));
    let tar_client = TokenAdminRegistryContractClient::new(&env, &tar_id);
    let token_registry_admin = Address::generate(&env);
    tar_client.propose_administrator(&owner, &transfer_token, &token_registry_admin);
    tar_client.accept_admin_role(&transfer_token);
    tar_client.set_pool(&transfer_token, &Some(pool_id.clone()));

    let fee_quoter_id = setup_fee_quoter_with_link_premium(
        &env,
        &owner,
        evm_chain_selector,
        &fee_token,
        &transfer_token,
        &link_token,
        link_premium_percent,
    );
    let fee_quoter_client = FeeQuoterContractClient::new(&env, &fee_quoter_id);

    let static_config = StaticConfig {
        chain_selector: stellar_chain_selector,
        token_admin_registry: tar_id.clone(),
        rmn_proxy: rmn_proxy_id.clone(),
        max_usd_cents_per_message: 100_000,
    };
    let fee_aggregator = Address::generate(&env);
    let dynamic_config = DynamicConfig {
        fee_quoter: fee_quoter_id,
        fee_aggregator: fee_aggregator.clone(),
    };
    let onramp_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let onramp_client = OnRampContractClient::new(&env, &onramp_id);

    ramp_registry_client.apply_onramp_updates(&vec![
        &env,
        OnRampUpdate {
            dest_chain_selector: evm_chain_selector,
            onramp: Some(onramp_id.clone()),
        },
    ]);

    // Two fee-charging CCVs (30 & 70 USD-cent fees) as the lane defaults. The
    // `ccv_factory` lets a test swap in a different verifier impl (e.g. the
    // fee-token-gated mock for the V3 Layer 2 capability tests) without
    // duplicating the lane scaffold; it receives the lane fee token so a gated
    // verifier can be configured to accept or reject it.
    let ccv_a = ccv_factory(&env, &owner, evm_chain_selector, 30, &fee_token);
    let ccv_b = ccv_factory(&env, &owner, evm_chain_selector, 70, &fee_token);
    let default_executor = setup_executor(&env, &owner, evm_chain_selector, 25, 0);

    let dest_chain_config = OnrampDestChainConfigArgs {
        dest_chain_selector: evm_chain_selector,
        router: router_id.clone(),
        address_bytes_length: 20,
        token_receiver_allowed: true,
        message_network_fee_usd_cents,
        token_network_fee_usd_cents,
        base_execution_gas_cost: 200_000,
        execution_fee_usd_cents: 25,
        default_executor: default_executor.clone(),
        lane_mandated_ccvs: Vec::new(&env),
        default_ccvs: vec![&env, ccv_a.clone(), ccv_b.clone()],
        off_ramp: Bytes::from_array(&env, &[0u8; 20]),
    };
    onramp_client.apply_dest_chain_config_updates(&vec![&env, dest_chain_config]);
    router_client.set_onramp(&evm_chain_selector, &onramp_id);

    FeeDistLane {
        env,
        owner,
        sender,
        evm_chain_selector,
        router_client,
        onramp_client,
        onramp_id,
        fee_token,
        fee_token_sac,
        transfer_token,
        transfer_token_sac,
        fee_quoter_client,
        fee_aggregator,
        pool_id,
        default_executor,
        ccv_a,
        ccv_b,
    }
}

/// Non-LINK lane (the H-3 default): a generic SAC fee token, `premium_multiplier`
/// is 100, so the premium helper is bit-identical to the bare conversion. All H-3
/// distribution tests build on this and stay unchanged.
/// Back-compat wrapper: existing callers use the historical 50/100 USD-cent
/// network fees. New tests that need to vary the per-lane network fee call
/// `setup_fee_dist_lane_impl_with_fees` directly.
fn setup_fee_dist_lane_impl(fee_token_is_link: bool, link_premium_percent: u32) -> FeeDistLane {
    setup_fee_dist_lane_impl_with_fees(fee_token_is_link, link_premium_percent, 50, 100)
}

fn setup_fee_dist_lane() -> FeeDistLane {
    setup_fee_dist_lane_impl(false, 90)
}

/// Full fee-distribution lane scaffold (identical to `setup_fee_dist_lane_impl`)
/// built with the fee-token-gated CCV mock. The default CCVs ignore `fee_token`
/// (EVM `BaseVerifier` parity); this lane wires verifiers that gate on it. When
/// `allow_lane_fee_token` is true both CCVs accept the lane fee token (accept
/// path); when false they accept a random token ≠ the lane fee token, so any
/// send whose `fee_token` is the lane token is rejected at quote-time (reject
/// path) — proving the V3 Layer 2 capability end-to-end through a real send.
fn setup_fee_token_gated_lane(allow_lane_fee_token: bool) -> FeeDistLane {
    setup_fee_dist_lane_with_ccv_factory(false, 90, 50, 100, |env, owner, dcs, fee, fee_token| {
        let allowed = if allow_lane_fee_token {
            fee_token.clone()
        } else {
            Address::generate(env)
        };
        deploy_fee_token_gated_ccv(env, owner, dcs, fee, &allowed)
    })
}

/// Back-compat wrapper preserved: full fee-distribution lane with the default
/// (fee-token-ignoring) CCV mock and historical 50/100 USD-cent network fees.
fn setup_fee_dist_lane_impl_with_fees(
    fee_token_is_link: bool,
    link_premium_percent: u32,
    message_network_fee_usd_cents: u32,
    token_network_fee_usd_cents: u32,
) -> FeeDistLane {
    setup_fee_dist_lane_with_ccv_factory(
        fee_token_is_link,
        link_premium_percent,
        message_network_fee_usd_cents,
        token_network_fee_usd_cents,
        |env, owner, dcs, fee, _fee_token| deploy_fee_charging_ccv(env, owner, dcs, fee),
    )
}

/// H-3 / INV-FEE-18: each CCV fee is transferred at send time to that CCV's VVR
/// (the receipt `issuer`), in the per-receipt fee-token amount. Two distinct
/// CCV fees (30 & 70 cents) prove per-recipient distribution — each VVR receives
/// exactly its own individually-converted slice, not a pooled share. Data-only
/// message isolates the CCV slice (no pool receipt).
#[test]
fn test_send_distributes_ccv_fees_to_resolvers() {
    let lane = setup_fee_dist_lane();
    let env = &lane.env;

    let (receipts, message, _required_fee) = lane.send_data_only();
    // Data-only: [CCV_a, CCV_b, Executor, NetworkFee] (no pool row).
    assert_eq!(receipts.len(), 4, "expected 2 CCV + executor + network");
    assert_eq!(receipts.get(0).unwrap().issuer, lane.ccv_a);
    assert_eq!(receipts.get(1).unwrap().issuer, lane.ccv_b);

    let price = lane.fee_token_price(&message);
    let expected_a = fee_math::usd_cents_to_fee_token(30_u128, price).expect("convert ccv_a fee");
    let expected_b = fee_math::usd_cents_to_fee_token(70_u128, price).expect("convert ccv_b fee");
    // L-7: receipts carry fee-token smallest units, premium-converted from the
    // verifier's USD-cent quote (non-LINK lane: pm = 100 ⇒ bare == premium).
    assert_eq!(receipts.get(0).unwrap().fee_token_amount, expected_a);
    assert_eq!(receipts.get(1).unwrap().fee_token_amount, expected_b);

    // Balance checks are contract calls — run after all event extraction.
    let fee_token_client = token::Client::new(env, &lane.fee_token);
    assert_eq!(
        fee_token_client.balance(&lane.ccv_a),
        expected_a,
        "ccv_a fee must be transferred to its VVR at send time (H-3)"
    );
    assert_eq!(
        fee_token_client.balance(&lane.ccv_b),
        expected_b,
        "ccv_b fee must be transferred to its VVR at send time (H-3)"
    );
}

/// V3 Layer 2 (EVM parity): a verifier can reject a fee token it does not
/// accept at *quote-time*, fail-fast, before any fee is charged — mirroring an
/// EVM custom verifier that overrides the virtual `BaseVerifier.getFee` to
/// revert on `message.feeToken`. The lane's CCVs gate on a token that is NOT
/// the lane fee token, so the standard data-only send (whose `fee_token` is the
/// lane token) reverts with `FeeTokenNotSupported` (#23) inside
/// `compute_outbound_fee_breakdown` → `get_ccv_fee_internal` → the verifier's
/// `get_fee`. The revert surfaces at the `router.get_fee` quote that `send`
/// issues first, proving the reject happens at quote-time, not pay-time.
#[test]
#[should_panic(expected = "Error(Contract, #23)")] // FeeTokenNotSupported
fn test_ccv_rejects_disallowed_fee_token_at_quote_time() {
    let lane = setup_fee_token_gated_lane(false);
    lane.send_data_only();
}

/// V3 Layer 2 (EVM parity): the same gated CCVs, now configured to accept the
/// lane fee token, let the send proceed and distribute each CCV's fee to its
/// own VVR at send time — identical to `test_send_distributes_ccv_fees_to_resolvers`,
/// but through a verifier that actually inspects `fee_token` (not the
/// fee-token-ignoring default). Proves the threaded arg is usable, not a no-op.
#[test]
fn test_ccv_accepts_allowed_fee_token_and_distributes() {
    let lane = setup_fee_token_gated_lane(true);
    let env = &lane.env;

    let (receipts, message, _required_fee) = lane.send_data_only();
    // Data-only: [CCV_a, CCV_b, Executor, NetworkFee] (no pool row).
    assert_eq!(receipts.len(), 4, "expected 2 CCV + executor + network");
    assert_eq!(receipts.get(0).unwrap().issuer, lane.ccv_a);
    assert_eq!(receipts.get(1).unwrap().issuer, lane.ccv_b);

    let price = lane.fee_token_price(&message);
    let expected_a = fee_math::usd_cents_to_fee_token(30_u128, price).expect("convert ccv_a fee");
    let expected_b = fee_math::usd_cents_to_fee_token(70_u128, price).expect("convert ccv_b fee");
    // L-7: receipts carry fee-token smallest units, premium-converted from the
    // verifier's USD-cent quote (non-LINK lane: pm = 100 ⇒ bare == premium).
    assert_eq!(receipts.get(0).unwrap().fee_token_amount, expected_a);
    assert_eq!(receipts.get(1).unwrap().fee_token_amount, expected_b);

    let fee_token_client = token::Client::new(env, &lane.fee_token);
    assert_eq!(
        fee_token_client.balance(&lane.ccv_a),
        expected_a,
        "ccv_a fee must transfer to its VVR at send time even through a fee-token-gating verifier"
    );
    assert_eq!(
        fee_token_client.balance(&lane.ccv_b),
        expected_b,
        "ccv_b fee must transfer to its VVR at send time even through a fee-token-gating verifier"
    );
}

/// CCV-7 / issuer-driven CCV selection, end-to-end through a real OnRamp send.
///
/// A token issuer (who is also the pool owner) deploys and owns an
/// `AdvancedPoolHooks` contract, wires it to their lock-release token pool, and
/// configures it to require THEIR OWN chosen CCV (a VVR they stand up) for
/// outbound transfers of their token — opting OUT of the lane default CCVs
/// (`include_defaults = false`). A real token-only `ccip_send` then requires
/// exactly the issuer's CCV: it appears in the send receipts (with its fee),
/// while the Chainlink-controlled lane defaults (`ccv_a`/`ccv_b`) are NOT
/// required for this issuer's token.
///
/// This proves the issuer — not Chainlink — controls the CCV set for their own
/// token/pool, exercised through the full Router→OnRamp→pool→hooks→merge→
/// receipts path (not just `get_required_ccvs` in isolation). The token-only
/// message (empty `data`, `gas_limit` 0) is what lets the pool-required CCVs
/// *replace* the lane defaults: with non-empty `data` the user-fallback path
/// would pull in the defaults regardless of the pool's `include_defaults`.
#[test]
fn test_token_issuer_uses_own_ccv_for_token_pool_via_advanced_hooks() {
    let lane = setup_fee_dist_lane();
    let env = &lane.env;
    let evm = lane.evm_chain_selector;

    // The issuer == the pool owner (the principal that created the pool).
    // They deploy + own an AdvancedPoolHooks contract.
    // Authorize the issuer's token pool as a hook caller so its
    // `preflight_check(caller=pool)` call passes the EVM `_validateCaller`
    // analogue (only authorized pools may invoke the hooks).
    let hooks_id = env.register(
        AdvancedPoolHooksContract,
        (
            &lane.owner,
            &Vec::<Address>::new(env),
            &0i128,
            &vec![env, lane.pool_id.clone()],
            &None::<Address>,
        ),
    );
    let hooks_client = AdvancedPoolHooksContractClient::new(env, &hooks_id);

    // Wire the issuer-owned hooks to their token pool (pool-owner-gated; auth is
    // mocked and the issuer IS the pool owner).
    let pool_client = LockReleaseTokenPoolContractClient::new(env, &lane.pool_id);
    pool_client.set_advanced_pool_hooks(&hooks_id);

    // The issuer's OWN CCV: a VVR charging 40 USD-cents — distinct from the lane
    // defaults ccv_a(30)/ccv_b(70), which Chainlink controls.
    let issuer_ccv = deploy_fee_charging_ccv(env, &lane.owner, evm, 40);

    // Require exactly the issuer's CCV for outbound transfers of their token to
    // the EVM lane, opting OUT of lane defaults.
    let config = CCVConfigArg {
        remote_chain_selector: evm,
        outbound_ccvs: vec![env, issuer_ccv.clone()],
        threshold_outbound_ccvs: Vec::new(env),
        inbound_ccvs: Vec::new(env),
        threshold_inbound_ccvs: Vec::new(env),
        outbound_include_defaults: false,
        inbound_include_defaults: true,
    };
    hooks_client.apply_ccv_config_updates(&vec![env, config]);

    // Token-only transfer (empty data, gas_limit 0): the pool-required CCVs
    // replace the lane defaults for this issuer's token.
    let mut token_amounts: Vec<TokenAmount> = Vec::new(env);
    token_amounts.push_back(TokenAmount {
        token: lane.transfer_token.clone(),
        amount: 1_000_000,
    });
    let message = StellarToAnyMessage {
        receiver: Bytes::from_array(env, &[0x33u8; 20]),
        data: Bytes::new(env),
        token_amounts,
        fee_token: lane.fee_token.clone(),
        extra_args: Bytes::new(env),
    };
    let (receipts, sent_message, _required_fee) = lane.send(message);

    // [issuer_ccv, Pool, Executor, Network] — the lane default CCVs are NOT
    // required for the issuer's token.
    assert_eq!(
        receipts.len(),
        4,
        "expected issuer-ccv + pool + executor + network (lane defaults excluded)"
    );
    assert_eq!(receipts.get(0).unwrap().issuer, issuer_ccv);
    // L-7: the issuer-CCV receipt carries its 40-USD-cent fee premium-converted
    // into fee-token smallest units (non-LINK lane: pm = 100 ⇒ bare == premium).
    assert_eq!(
        receipts.get(0).unwrap().fee_token_amount,
        fee_math::usd_cents_to_fee_token(40_u128, lane.fee_token_price(&sent_message))
            .expect("convert issuer ccv fee")
    );
    assert_eq!(receipts.get(1).unwrap().issuer, lane.pool_id);

    // The Chainlink-controlled lane defaults must not be required for the
    // issuer's token: the issuer's hooks replaced them.
    for r in receipts.iter() {
        assert_ne!(
            r.issuer, lane.ccv_a,
            "lane default ccv_a must not be required for the issuer's token"
        );
        assert_ne!(
            r.issuer, lane.ccv_b,
            "lane default ccv_b must not be required for the issuer's token"
        );
    }
}

/// True iff some receipt in `receipts` has `issuer == addr` (Soroban `Vec` has
/// no `contains`/`any`, so this is a linear scan).
fn receipt_issuers_contain(receipts: &Vec<Receipt>, addr: &Address) -> bool {
    for r in receipts.iter() {
        if r.issuer == *addr {
            return true;
        }
    }
    false
}

/// CCV-7 augment + coexistence (closes gap 1 + gap 2): two tokens on ONE lane
/// require DIFFERENT CCV sets, exercised in two separate `ccip_send` calls.
///
/// Token S (the "special" token, `lane.transfer_token`): its pool wires a real
/// `AdvancedPoolHooks` configured with the issuer's own CCV AND
/// `outbound_include_defaults = true` (augment). A token-only send of S must
/// require BOTH the issuer's special CCV and the lane defaults (ccv_a/ccv_b) —
/// proving `include_defaults = true` AUGMENTS (not replaces) lane defaults
/// end-to-end through Router→OnRamp→pool→hooks→merge→receipts (gap 2, the
/// augment case that was only ever proven at flag/merge-unit level before).
///
/// Token D (a second, default-only token): its pool has NO advanced hooks. A
/// token-only send of D must require ONLY the lane defaults (ccv_a/ccv_b) — the
/// special CCV is NOT required for D (gap 1: two tokens coexist on the lane,
/// each enforced against its own CCV set, in two distinct messages).
#[test]
fn test_special_ccv_augments_defaults_and_coexists_with_default_only_token() {
    let lane = setup_fee_dist_lane();
    let env = &lane.env;
    let evm = lane.evm_chain_selector;

    // The lane's default executor caps `max_ccvs_per_msg` at 2 (enforced in
    // `get_fee` as `ExceedsMaxCCVs` #804). The augment case merges the issuer's
    // special CCV + the two lane defaults = 3 CCVs, so swap in an executor with
    // a higher cap and re-apply the OnRamp dest-chain config against it. This is
    // test-only executor provisioning — no contract change — mirroring how a
    // production lane would size `i_maxCCVsPerMsg` for pools that augment.
    let exec_id = env.register(
        ExecutorContract,
        (
            &lane.owner,
            &4u32, // max_ccvs_per_msg, accommodates the augment merge (3 CCVs)
            &ExecDynamicConfig {
                fee_aggregator: Some(Address::generate(env)),
                allowed_finality_config: 0,
                ccv_allowlist_enabled: false,
            },
        ),
    );
    let exec_client = ExecutorContractClient::new(env, &exec_id);
    exec_client.apply_dest_chain_updates(
        &Vec::new(env),
        &vec![
            env,
            ExecRemoteChainConfigArgs {
                dest_chain_selector: evm,
                config: ExecRemoteChainConfig {
                    usd_cents_fee: 25,
                    enabled: true,
                },
            },
        ],
    );
    lane.onramp_client.apply_dest_chain_config_updates(&vec![
        env,
        OnrampDestChainConfigArgs {
            dest_chain_selector: evm,
            router: lane.router_client.address.clone(),
            address_bytes_length: 20,
            token_receiver_allowed: true,
            message_network_fee_usd_cents: 50,
            token_network_fee_usd_cents: 100,
            base_execution_gas_cost: 200_000,
            execution_fee_usd_cents: 25,
            default_executor: exec_id.clone(),
            lane_mandated_ccvs: Vec::new(env),
            default_ccvs: vec![env, lane.ccv_a.clone(), lane.ccv_b.clone()],
            off_ramp: Bytes::from_array(env, &[0u8; 20]),
        },
    ]);

    // --- Token S: wire AdvancedPoolHooks on lane.pool_id in AUGMENT mode ---
    let hooks_id = env.register(
        AdvancedPoolHooksContract,
        (
            &lane.owner,
            &Vec::<Address>::new(env),
            &0i128,
            &vec![env, lane.pool_id.clone()],
            &None::<Address>,
        ),
    );
    let hooks_client = AdvancedPoolHooksContractClient::new(env, &hooks_id);
    let pool_client = LockReleaseTokenPoolContractClient::new(env, &lane.pool_id);
    pool_client.set_advanced_pool_hooks(&hooks_id);

    // Issuer's special CCV charges 40 USD-cents (distinct from lane defaults 30/70).
    let special_ccv = deploy_fee_charging_ccv(env, &lane.owner, evm, 40);
    let config = CCVConfigArg {
        remote_chain_selector: evm,
        outbound_ccvs: vec![env, special_ccv.clone()],
        threshold_outbound_ccvs: Vec::new(env),
        inbound_ccvs: Vec::new(env),
        threshold_inbound_ccvs: Vec::new(env),
        outbound_include_defaults: true, // AUGMENT: special CCV + lane defaults
        inbound_include_defaults: true,
    };
    hooks_client.apply_ccv_config_updates(&vec![env, config]);

    // --- Token D: a second token + pool with NO hooks (default-only) ---
    let second_token_admin = Address::generate(env);
    let second_token_contract = env.register_stellar_asset_contract_v2(second_token_admin.clone());
    let second_token = second_token_contract.address();
    let second_token_sac = token::StellarAssetClient::new(env, &second_token);

    // The second pool needs a ramp-registry that authorizes the lane's onramp
    // for `evm`, plus an uncursed RMN. (The pool resolves RMN via the router at
    // lock_or_burn; a fresh uncursed RMN is safe either way.)
    let second_ramp_registry_id = env.register(RampRegistryContract, (&lane.owner,));
    let second_ramp_registry_client =
        RampRegistryContractClient::new(env, &second_ramp_registry_id);
    second_ramp_registry_client.apply_onramp_updates(&vec![
        env,
        OnRampUpdate {
            dest_chain_selector: evm,
            onramp: Some(lane.onramp_id.clone()),
        },
    ]);

    let second_rmn_remote_id = env.register(
        RmnRemoteContract,
        (&lane.owner, &soroban_sdk::Vec::<Address>::new(env)),
    );
    let second_rmn_remote_client = RmnRemoteContractClient::new(env, &second_rmn_remote_id);
    let second_rmn_proxy_id = env.register(RmnProxyContract, (&lane.owner, &second_rmn_remote_id));
    let second_rmn_proxy_client = RmnProxyContractClient::new(env, &second_rmn_proxy_id);

    // The lockbox is fixed at pool construction (EVM `i_lockBox` constructor arg):
    // stand it up first and pass its address to the pool constructor.
    let second_lockbox_id = env.register(TokenLockBox, (&lane.owner, &second_token));
    let second_lockbox_client = TokenLockBoxClient::new(env, &second_lockbox_id);
    let second_pool_id = env.register(
        LockReleaseTokenPoolContract,
        (
            &lane.owner,
            &second_token,
            &7u32,
            &lane.router_client.address.clone(),
            &second_ramp_registry_client.address,
            &second_rmn_proxy_id,
            &second_lockbox_id,
        ),
    );
    let second_pool_client = LockReleaseTokenPoolContractClient::new(env, &second_pool_id);
    second_lockbox_client.add_allowed_callers(&vec![env, second_pool_client.address.clone()]);
    second_pool_client.apply_chain_updates(
        &vec![
            env,
            ChainUpdate {
                remote_chain_selector: evm,
                remote_pool_addresses: vec![env, Bytes::from_slice(env, &[0x11u8; 20])],
                remote_token_address: Bytes::from_slice(env, &[0x22u8; 20]),
                outbound_rate_limiter_config: RateLimitConfig::disabled(),
                inbound_rate_limiter_config: RateLimitConfig::disabled(),
            },
        ],
        &Vec::new(env),
    );

    // Register second_token -> second_pool in the OnRamp's TokenAdminRegistry
    // (resolved from the onramp's static config) so the send path can resolve
    // token D to its (hookless) pool.
    let tar_id = lane.onramp_client.get_static_config().token_admin_registry;
    let tar_client = TokenAdminRegistryContractClient::new(env, &tar_id);
    let second_registry_admin = Address::generate(env);
    tar_client.propose_administrator(&lane.owner, &second_token, &second_registry_admin);
    tar_client.accept_admin_role(&second_token);
    tar_client.set_pool(&second_token, &Some(second_pool_id.clone()));

    // Price + per-token fee config for token D. `update_prices` MERGES into the
    // existing price map (it does not wipe the lane's fee/transfer-token prices
    // that token S depends on), so a single-token update is safe.
    lane.fee_quoter_client.update_prices(
        &lane.owner,
        &PriceUpdates {
            token_price_updates: vec![
                env,
                TokenPriceUpdate {
                    token: second_token.clone(),
                    usd_per_token: 1_000_000_000_000_000_000,
                },
            ],
            gas_price_updates: Vec::new(env),
        },
    );
    lane.fee_quoter_client.apply_token_fee_configs(
        &vec![
            env,
            TokenFeeConfigArgs {
                dest_chain_selector: evm,
                token: second_token.clone(),
                config: TokenTransferFeeConfig {
                    fee_usd_cents: 5000,
                    dest_gas_overhead: 75_000,
                    dest_bytes_overhead: 64,
                    is_enabled: true,
                },
            },
        ],
        &Vec::new(env),
    );

    // --- Message A: special token S (augment) ---
    let mut amounts_s: Vec<TokenAmount> = Vec::new(env);
    amounts_s.push_back(TokenAmount {
        token: lane.transfer_token.clone(),
        amount: 1_000_000,
    });
    let msg_s = StellarToAnyMessage {
        receiver: Bytes::from_array(env, &[0x33u8; 20]),
        data: Bytes::new(env), // token-only: pool CCVs drive the merge
        token_amounts: amounts_s,
        fee_token: lane.fee_token.clone(),
        extra_args: Bytes::new(env),
    };
    let (receipts_s, _msg_s, _fee_s) = lane.send(msg_s);

    // Augment: special CCV + BOTH lane defaults are required for token S.
    // [special_ccv, ccv_a, ccv_b, pool, executor, network] (order not asserted).
    assert_eq!(
        receipts_s.len(),
        6,
        "expected special_ccv + ccv_a + ccv_b + pool + executor + network (augment)"
    );
    assert!(
        receipt_issuers_contain(&receipts_s, &special_ccv),
        "augment: the issuer's special CCV must be required for token S"
    );
    assert!(
        receipt_issuers_contain(&receipts_s, &lane.ccv_a),
        "augment: lane default ccv_a must ALSO be required (include_defaults=true)"
    );
    assert!(
        receipt_issuers_contain(&receipts_s, &lane.ccv_b),
        "augment: lane default ccv_b must ALSO be required (include_defaults=true)"
    );

    // --- Message B: default-only token D (no hooks) ---
    // `lane.send` only mints `lane.transfer_token`; mint token D for the sender.
    second_token_sac.mint(&lane.sender, &1_000_000);
    let mut amounts_d: Vec<TokenAmount> = Vec::new(env);
    amounts_d.push_back(TokenAmount {
        token: second_token.clone(),
        amount: 1_000_000,
    });
    let msg_d = StellarToAnyMessage {
        receiver: Bytes::from_array(env, &[0x44u8; 20]),
        data: Bytes::new(env),
        token_amounts: amounts_d,
        fee_token: lane.fee_token.clone(),
        extra_args: Bytes::new(env),
    };
    let (receipts_d, _msg_d, _fee_d) = lane.send(msg_d);

    // Default-only: just ccv_a + ccv_b (NO special CCV) + pool + executor + network.
    assert_eq!(
        receipts_d.len(),
        5,
        "expected ccv_a + ccv_b + pool + executor + network (default-only)"
    );
    assert!(
        receipt_issuers_contain(&receipts_d, &lane.ccv_a),
        "default-only: lane default ccv_a required for token D"
    );
    assert!(
        receipt_issuers_contain(&receipts_d, &lane.ccv_b),
        "default-only: lane default ccv_b required for token D"
    );
    assert!(
        !receipt_issuers_contain(&receipts_d, &special_ccv),
        "coexistence: the special CCV must NOT be required for the default-only token D"
    );
}

/// H-3 / INV-FEE-20: the token-pool fee is transferred at send time to the pool
/// (the pool receipt `issuer`). Stellar pools are all V2 post-H-13, so the fee
/// is always moved (EVM's V1 leave-it-for-sweep branch is N/A). The pool fee
/// here is the FeeQuoter per-token config (5000 cents, `is_enabled` fallback
/// since the real pool's `get_fee` is disabled). Token transfer exercises the
/// full receipt row [CCV_a, CCV_b, Pool, Executor, NetworkFee].
#[test]
fn test_send_distributes_pool_fee_to_pool() {
    let lane = setup_fee_dist_lane();
    let env = &lane.env;

    let (receipts, message, _required_fee) = lane.send_token_transfer();
    assert_eq!(
        receipts.len(),
        5,
        "expected 2 CCV + pool + executor + network"
    );
    assert_eq!(receipts.get(2).unwrap().issuer, lane.pool_id);

    let price = lane.fee_token_price(&message);
    let expected_pool =
        fee_math::usd_cents_to_fee_token(5000_u128, price).expect("convert pool fee");
    // L-7: the pool receipt carries the premium-converted fee-token amount
    // (non-LINK lane: pm = 100 ⇒ bare == premium).
    assert_eq!(receipts.get(2).unwrap().fee_token_amount, expected_pool);

    let fee_token_client = token::Client::new(env, &lane.fee_token);
    assert_eq!(
        fee_token_client.balance(&lane.pool_id),
        expected_pool,
        "pool fee must be transferred to the token pool at send time (H-3)"
    );
}

/// H-3 / INV-FEE-21: the network fee is LEFT on the OnRamp at send time (EVM:
/// "network fee receipt which must remain in the onRamp") and the
/// permissionless `withdraw_fee_tokens` later sweeps exactly that residual to
/// `fee_aggregator`. After distribution the OnRamp holds `required_fee` minus
/// the sum of the CCV/pool/executor slices transferred — i.e. the network-fee
/// slice + floor-division rounding dust, all of which belongs to
/// `fee_aggregator`. End-to-end leave-and-sweep proof.
#[test]
fn test_withdraw_fee_tokens_sweeps_network_fee_residual() {
    let lane = setup_fee_dist_lane();
    let env = &lane.env;

    let (_receipts, _message, required_fee) = lane.send_token_transfer();
    let fee_token_client = token::Client::new(env, &lane.fee_token);

    // The four slices transferred at send time.
    let ccv_a_bal = fee_token_client.balance(&lane.ccv_a);
    let ccv_b_bal = fee_token_client.balance(&lane.ccv_b);
    let pool_bal = fee_token_client.balance(&lane.pool_id);
    let exec_bal = fee_token_client.balance(&lane.default_executor);

    // Conservation: the OnRamp received `required_fee`; after distribution it
    // holds only the network-fee slice + rounding dust.
    let residual = required_fee - ccv_a_bal - ccv_b_bal - pool_bal - exec_bal;
    assert!(
        residual > 0,
        "network fee residual must remain on the OnRamp"
    );
    assert_eq!(
        fee_token_client.balance(&lane.onramp_id),
        residual,
        "OnRamp must hold only the network-fee residual after distribution"
    );
    assert_eq!(
        fee_token_client.balance(&lane.fee_aggregator),
        0,
        "fee aggregator must have received nothing yet (network fee is left, not eagerly sent)"
    );

    // Permissionless sweep moves exactly the residual to the fee aggregator.
    lane.onramp_client
        .withdraw_fee_tokens(&vec![env, lane.fee_token.clone()]);
    assert_eq!(
        fee_token_client.balance(&lane.onramp_id),
        0,
        "withdraw_fee_tokens must sweep the full residual off the OnRamp"
    );
    assert_eq!(
        fee_token_client.balance(&lane.fee_aggregator),
        residual,
        "the network-fee residual must reach the fee aggregator via the sweep"
    );
}

// ---------------------------------------------------------------------------
// INV-FEE-13 / M-10: LINK premium must apply to CCV / pool / executor-flat fees
// ---------------------------------------------------------------------------
// EVM `OnRamp._getReceipts` applies `feeMultiplier = percentMultiplier * 1e32 /
// feeTokenPrice` to EVERY receipt (OnRamp.sol:1090), then adds exec cost WITHOUT
// the multiplier (:1096). Stellar previously applied the LINK premium only to the
// message fee (gas + network) via the fee-quoter, converting the additional
// (CCV/pool/executor-flat) slices with the BARE helper — over-charging and
// over-distributing them for a LINK fee token. The fix routes those slices
// through `usd_cents_to_fee_token_with_premium`. These tests build a LINK lane
// (`fee_token == link_token`, `link_premium_percent = 90` ⇒ 10% discount) and
// assert the discounted, premium-aware amounts land on-chain. The non-LINK
// regression guard is the existing H-3 suite above (`setup_fee_dist_lane()` ⇒
// `premium_multiplier = 100` ⇒ the premium helper is bit-identical to the bare
// one, so those tests still assert the bare amounts and stay green).

/// INV-FEE-13: with a LINK fee token (premium 90), each CCV fee is transferred to
/// its VVR in the DISCOUNTED fee-token amount `usd_cents_to_fee_token_with_premium(
/// fee, 90, price)`, not the bare conversion. L-7: the receipt also carries the
/// discounted fee-token amount (EVM `_getReceipts` converts every receipt through
/// the `feeMultiplier`). Data-only isolates the CCV slice (no pool row).
#[test]
fn test_send_distributes_ccv_fees_with_link_premium() {
    let lane = setup_fee_dist_lane_impl(true, 90);
    let env = &lane.env;

    let (receipts, message, _required_fee) = lane.send_data_only();
    assert_eq!(receipts.len(), 4, "expected 2 CCV + executor + network");
    assert_eq!(receipts.get(0).unwrap().issuer, lane.ccv_a);
    assert_eq!(receipts.get(1).unwrap().issuer, lane.ccv_b);

    let price = lane.fee_token_price(&message);
    // Discounted (premium 90) — strictly less than the bare conversion.
    let expected_a =
        fee_math::usd_cents_to_fee_token_with_premium(30_u128, 90, price).expect("convert ccv_a");
    let expected_b =
        fee_math::usd_cents_to_fee_token_with_premium(70_u128, 90, price).expect("convert ccv_b");
    let bare_a = fee_math::usd_cents_to_fee_token(30_u128, price).expect("bare ccv_a");
    assert!(
        expected_a < bare_a,
        "LINK premium must discount the CCV fee vs the bare conversion"
    );

    // L-7: receipts carry the DISCOUNTED fee-token amount (INV-FEE-13).
    assert_eq!(
        receipts.get(0).unwrap().fee_token_amount,
        expected_a,
        "ccv_a receipt must carry the premium-discounted fee-token amount"
    );
    assert_eq!(
        receipts.get(1).unwrap().fee_token_amount,
        expected_b,
        "ccv_b receipt must carry the premium-discounted fee-token amount"
    );

    let fee_token_client = token::Client::new(env, &lane.fee_token);
    assert_eq!(
        fee_token_client.balance(&lane.ccv_a),
        expected_a,
        "ccv_a fee must be the premium-discounted amount (INV-FEE-13)"
    );
    assert_eq!(
        fee_token_client.balance(&lane.ccv_b),
        expected_b,
        "ccv_b fee must be the premium-discounted amount (INV-FEE-13)"
    );
}

/// INV-FEE-13: with a LINK fee token (premium 90), the pool fee is transferred to
/// the token pool in the DISCOUNTED amount. Token transfer exercises the full
/// receipt row [CCV_a, CCV_b, Pool, Executor, NetworkFee].
#[test]
fn test_send_distributes_pool_fee_with_link_premium() {
    let lane = setup_fee_dist_lane_impl(true, 90);
    let env = &lane.env;

    let (receipts, message, _required_fee) = lane.send_token_transfer();
    assert_eq!(
        receipts.len(),
        5,
        "expected 2 CCV + pool + executor + network"
    );
    assert_eq!(receipts.get(2).unwrap().issuer, lane.pool_id);

    let price = lane.fee_token_price(&message);
    let expected_pool =
        fee_math::usd_cents_to_fee_token_with_premium(5000_u128, 90, price).expect("convert pool");
    let bare_pool = fee_math::usd_cents_to_fee_token(5000_u128, price).expect("bare pool");
    assert!(
        expected_pool < bare_pool,
        "LINK premium must discount the pool fee vs the bare conversion"
    );

    // L-7: the pool receipt carries the DISCOUNTED fee-token amount.
    assert_eq!(
        receipts.get(2).unwrap().fee_token_amount,
        expected_pool,
        "pool receipt must carry the premium-discounted fee-token amount"
    );

    let fee_token_client = token::Client::new(env, &lane.fee_token);
    assert_eq!(
        fee_token_client.balance(&lane.pool_id),
        expected_pool,
        "pool fee must be the premium-discounted amount (INV-FEE-13)"
    );
}

/// INV-FEE-13 (quote path): `get_fee` must quote the premium-aware (discounted)
/// total for a LINK fee token. Two lanes with identical USD fee configs — one
/// non-LINK (`premium_multiplier = 100`), one LINK (premium 90) — quote the same
/// data-only message; the LINK total must be strictly lower. This proves the
/// discount reaches the quoted total (not only the distribution), without
/// coupling the assertion to gas-pricing internals.
#[test]
fn test_get_fee_link_total_is_discounted_vs_non_link() {
    let non_link_lane = setup_fee_dist_lane_impl(false, 90);
    let link_lane = setup_fee_dist_lane_impl(true, 90);

    // Each message must be built from its OWN lane's env — Soroban objects
    // (Bytes/Vec/Address) cannot cross `Env` instances ("unknown object
    // reference"). Both lanes use identical USD fee configs; only the fee token
    // differs (non-LINK ⇒ `premium_multiplier = 100`, LINK ⇒ 90).
    let nl_env = &non_link_lane.env;
    let non_link_message = StellarToAnyMessage {
        receiver: Bytes::from_array(nl_env, &[0x33u8; 20]),
        data: Bytes::from_slice(nl_env, b"inv-fee-13 quote"),
        token_amounts: Vec::new(nl_env),
        fee_token: non_link_lane.fee_token.clone(),
        extra_args: Bytes::new(nl_env),
    };
    let non_link_fee = non_link_lane
        .router_client
        .get_fee(&non_link_lane.evm_chain_selector, &non_link_message);

    let lk_env = &link_lane.env;
    let link_message = StellarToAnyMessage {
        receiver: Bytes::from_array(lk_env, &[0x33u8; 20]),
        data: Bytes::from_slice(lk_env, b"inv-fee-13 quote"),
        token_amounts: Vec::new(lk_env),
        fee_token: link_lane.fee_token.clone(),
        extra_args: Bytes::new(lk_env),
    };
    let link_fee = link_lane
        .router_client
        .get_fee(&link_lane.evm_chain_selector, &link_message);

    assert!(
        link_fee < non_link_fee,
        "LINK fee-token quote must be discounted vs the non-LINK quote (INV-FEE-13): \
         link={link_fee} non_link={non_link_fee}"
    );
    assert!(
        non_link_fee > 0 && link_fee > 0,
        "both quotes must be positive"
    );
}

/// INV-FEE-13 × H-3 overdraw coupling: with a LINK fee token the charged
/// `additional_in_fee_token` is the DISCOUNTED sum, and the per-receipt
/// distribution is also discounted. The floor-division invariant
/// `Σ premium_convert(each) ≤ premium_convert(Σ)` keeps the distributed sum ≤ the
/// funded additional, so the OnRamp is never over-drawn — the residual left on it
/// is exactly the network-fee slice + rounding dust, swept by
/// `withdraw_fee_tokens`. This is the LINK-fee-token analogue of
/// `test_withdraw_fee_tokens_sweeps_network_fee_residual`.
#[test]
fn test_link_lane_no_overdraw_conservation() {
    let lane = setup_fee_dist_lane_impl(true, 90);
    let env = &lane.env;

    let (_receipts, _message, required_fee) = lane.send_token_transfer();
    let fee_token_client = token::Client::new(env, &lane.fee_token);

    let ccv_a_bal = fee_token_client.balance(&lane.ccv_a);
    let ccv_b_bal = fee_token_client.balance(&lane.ccv_b);
    let pool_bal = fee_token_client.balance(&lane.pool_id);
    let exec_bal = fee_token_client.balance(&lane.default_executor);

    // No overdraw: the four distributed slices never exceed the funded fee, and
    // the OnRamp holds the (positive) network-fee residual + dust.
    let residual = required_fee - ccv_a_bal - ccv_b_bal - pool_bal - exec_bal;
    assert!(
        residual > 0,
        "network fee residual must remain on the OnRamp under the LINK discount (no overdraw)"
    );
    assert_eq!(
        fee_token_client.balance(&lane.onramp_id),
        residual,
        "OnRamp must hold only the network-fee residual after LINK-premium distribution"
    );
    assert_eq!(
        fee_token_client.balance(&lane.fee_aggregator),
        0,
        "fee aggregator must have received nothing yet (network fee is left, not eagerly sent)"
    );

    // Permissionless sweep moves exactly the residual to the fee aggregator.
    lane.onramp_client
        .withdraw_fee_tokens(&vec![env, lane.fee_token.clone()]);
    assert_eq!(
        fee_token_client.balance(&lane.onramp_id),
        0,
        "withdraw_fee_tokens must sweep the full residual off the OnRamp"
    );
    assert_eq!(
        fee_token_client.balance(&lane.fee_aggregator),
        residual,
        "the network-fee residual must reach the fee aggregator via the sweep"
    );
}

/// INV-FEE-14: the executor receipt's `dest_bytes_overhead` is the full EVM
/// `_getExecutionFee` formula (`OnRamp.sol:1134-1139`): BASE (163) + dataLength +
/// executorArgs.length + 2×`address_bytes_length` + the token-transfer framing
/// term — for a data-only send with empty executor_args on this EVM-dest lane
/// (`address_bytes_length` = 20), that is `data.len() + 163 + 40`. The payload
/// bytes are priced — non-premium — into the executor exec-cost: two data-only
/// sends that differ ONLY in `data.len()` must produce executor receipts whose
/// USD-cent value (flat + exec_cost) is strictly higher for the larger payload.
/// Data-only ⇒ no pool receipt; the mock CCVs report zero `dest_bytes_overhead`,
/// so `calldata_size` = the executor formula alone.
#[test]
fn test_executor_receipt_prices_payload_bytes() {
    let lane = setup_fee_dist_lane(); // non-LINK, premium_multiplier = 100
    let env = &lane.env;

    let mk = |data: Bytes| -> StellarToAnyMessage {
        StellarToAnyMessage {
            receiver: Bytes::from_array(env, &[0x33u8; 20]),
            data,
            token_amounts: Vec::new(env),
            fee_token: lane.fee_token.clone(),
            extra_args: Bytes::new(env),
        }
    };
    let (receipts_small, _, _) = lane.send(mk(Bytes::from_slice(env, b"short")));
    let (receipts_large, _, _) = lane.send(mk(Bytes::from_slice(env, &[0u8; 500])));

    // Data-only receipt row: [ccv_a, ccv_b, executor, network] ⇒ executor at idx 2.
    let exec_small = receipts_small.get(2).unwrap();
    let exec_large = receipts_large.get(2).unwrap();

    // INV-FEE-14 executor-receipt parity: dest_bytes_overhead = data.len() + BASE
    // + 2×address_bytes_length (data-only: no token term, empty executor_args).
    let expected_overhead =
        |data_len: u32| data_len + MESSAGE_V1_STELLAR_SOURCE_BASE_SIZE + 2 * EVM_DEST_ADDRESS_BYTES;
    assert_eq!(
        exec_small.dest_bytes_overhead,
        expected_overhead(5),
        "short payload = 5 bytes"
    );
    assert_eq!(
        exec_large.dest_bytes_overhead,
        expected_overhead(500),
        "large payload = 500 bytes"
    );

    // Both share the same executor flat fee (25); the exec-cost grows with
    // payload bytes (data.len() × dest_gas_per_payload_byte), so the larger
    // payload's executor receipt USD (flat + exec_cost) must be strictly higher.
    assert!(
        exec_large.fee_token_amount > exec_small.fee_token_amount,
        "executor receipt must price payload bytes (INV-FEE-14): \
         small={} large={}",
        exec_small.fee_token_amount,
        exec_large.fee_token_amount
    );
}

/// INV-FEE-14: gas routes to the EXECUTOR (non-premium), not to the fee
/// aggregator. After a data-only send:
///   - the executor's fee-token balance == the executor receipt's
///     `fee_token_amount`, which IS `executor_fee_tokens` = `with_premium(flat,
///     pm, price)` + `bare(exec_cost, price)` (L-7: receipts carry fee-token
///     units; the exec-cost/gas slice is converted with the BARE helper, no
///     LINK discount) and is transferred verbatim at distribution;
///   - the OnRamp holds the NETWORK-only message fee + flat-fee floor dust (NO gas
///     term — gas is no longer in `get_message_fee`), i.e. the residual equals
///     `with_premium(message_network_fee_usd_cents) + (with_premium(125) -
///     with_premium(30) - with_premium(70) - with_premium(25))` where 125 =
///     ccv(100) + flat(25) and `message_network_fee_usd_cents = 50` is the OnRamp
///     split selected for a data-only send (M-11 / INV-FEE-11/12: the charge sources
///     the OnRamp split, not the fee-quoter legacy single);
///   - the fee aggregator has received nothing yet (the network fee is left, not
///     eagerly sent), and the permissionless sweep moves exactly the residual.
/// The non-LINK lane (`pm = 100`) doubles as the INV-FEE-13/14 regression guard:
/// `with_premium(_, 100, _)` is bit-identical to `bare`, so CCV/pool/flat amounts
/// are unchanged from the pre-FEE-14 distribution.
#[test]
fn test_gas_routes_to_executor_not_fee_aggregator() {
    let lane = setup_fee_dist_lane(); // non-LINK, pm = 100
    let env = &lane.env;

    let (receipts, message, required_fee) = lane.send_data_only();
    let price = lane.fee_token_price(&message);
    let pm: u32 = 100;

    // Executor receipt at idx 2 (data-only: [ccv_a, ccv_b, executor, network]).
    let exec_receipt = receipts.get(2).unwrap();
    // Executor flat fee (from `Executor::get_fee` = 25, per `setup_executor`).
    const EXECUTOR_FLAT_USD: u128 = 25;
    // L-7: the receipt IS executor_fee_tokens = flat (premium; pm = 100 ⇒
    // bare) + exec_cost (BARE, non-premium) in fee-token units — the gas
    // slice routes to the executor, not to the fee aggregator. (The bare-vs-
    // premium split itself is proven on the LINK lane in
    // `test_link_gas_not_discounted`, where the two helpers diverge; here
    // pm = 100 makes them bit-identical.)
    let flat_tokens =
        fee_math::usd_cents_to_fee_token_with_premium(EXECUTOR_FLAT_USD, pm, price).expect("flat");
    assert!(
        exec_receipt.fee_token_amount > flat_tokens as i128,
        "executor receipt must carry the priced exec-cost (gas) slice on top of the flat fee"
    );

    let fee_token_client = token::Client::new(env, &lane.fee_token);
    assert_eq!(
        fee_token_client.balance(&lane.default_executor),
        exec_receipt.fee_token_amount,
        "executor must receive its receipt's fee-token amount (flat premium + exec_cost BARE) — gas routes to executor"
    );

    // Residual = network-only message fee + flat-fee floor dust (no gas term).
    // M-11 / INV-FEE-11/12: the charged network fee is sourced from the OnRamp's own
    // split (`message_network_fee_usd_cents = 50` for a data-only send), premium-
    // converted — NOT the fee-quoter's legacy single `network_fee_usd_cents` (100).
    // The residual left on the OnRamp is that split-sourced network fee + the flat
    // dust (premium floor rounding), with no gas term.
    const MESSAGE_NETWORK_FEE_USD: u128 = 50;
    let network_fee_tokens =
        fee_math::usd_cents_to_fee_token_with_premium(MESSAGE_NETWORK_FEE_USD, pm, price).unwrap();
    let dust = fee_math::usd_cents_to_fee_token_with_premium(125_u128, pm, price).unwrap()
        - fee_math::usd_cents_to_fee_token_with_premium(30_u128, pm, price).unwrap()
        - fee_math::usd_cents_to_fee_token_with_premium(70_u128, pm, price).unwrap()
        - fee_math::usd_cents_to_fee_token_with_premium(EXECUTOR_FLAT_USD, pm, price).unwrap();
    let expected_residual = network_fee_tokens + dust;

    let ccv_a_bal = fee_token_client.balance(&lane.ccv_a);
    let ccv_b_bal = fee_token_client.balance(&lane.ccv_b);
    let exec_bal = fee_token_client.balance(&lane.default_executor);
    let onramp_bal = fee_token_client.balance(&lane.onramp_id);

    assert_eq!(
        onramp_bal, expected_residual,
        "OnRamp residual must be network-only message fee + flat dust (NO gas)"
    );
    assert_eq!(
        required_fee - ccv_a_bal - ccv_b_bal - exec_bal,
        onramp_bal,
        "fee conservation: residual = funded - distributed"
    );
    assert_eq!(
        fee_token_client.balance(&lane.fee_aggregator),
        0,
        "fee aggregator must have received nothing yet (network fee left, not eagerly sent)"
    );

    // Permissionless sweep moves exactly the network-only residual to the aggregator.
    lane.onramp_client
        .withdraw_fee_tokens(&vec![env, lane.fee_token.clone()]);
    assert_eq!(
        fee_token_client.balance(&lane.onramp_id),
        0,
        "sweep must drain the OnRamp residual"
    );
    assert_eq!(
        fee_token_client.balance(&lane.fee_aggregator),
        expected_residual,
        "the network-only residual must reach the fee aggregator via the sweep"
    );
}

/// M-11 / INV-FEE-11/12: the charged network fee is sourced from the OnRamp's own
/// split, selected by token presence — `message_network_fee_usd_cents` (50) for a
/// data-only send, `token_network_fee_usd_cents` (100) for a token-transfer send —
/// NOT a single fee-quoter `network_fee_usd_cents`. The network receipt is always
/// last and carries the premium-converted value of the selected slice (L-7; the
/// non-LINK lane's pm = 100 makes the premium helper bit-identical to the bare
/// one), so asserting convert(50) (data-only) then convert(100) (token-transfer)
/// on the same lane directly pins the source-selection switch. A regression to
/// the legacy single-source model (or a swap of the two split fields) would flip
/// one of these.
#[test]
fn test_network_fee_source_selected_by_token_presence() {
    let lane = setup_fee_dist_lane(); // non-LINK, pm = 100

    // Data-only: receipts are [ccv_a, ccv_b, executor, network] (len 4); the network
    // receipt (idx 3) carries the message_network_fee_usd_cents slice = 50.
    let (data_receipts, data_message, _) = lane.send_data_only();
    assert_eq!(
        data_receipts.len(),
        4,
        "data-only: 2 CCV + executor + network"
    );
    let price = lane.fee_token_price(&data_message);
    let expected_message_network =
        fee_math::usd_cents_to_fee_token(50_u128, price).expect("convert message network fee");
    let expected_token_network =
        fee_math::usd_cents_to_fee_token(100_u128, price).expect("convert token network fee");
    let data_network = data_receipts.get(3).unwrap();
    assert_eq!(
        data_network.fee_token_amount, expected_message_network,
        "data-only network receipt must carry message_network_fee_usd_cents (50), \
         not token_network_fee_usd_cents (100) — source selected by token ABSENCE"
    );

    // Token transfer: receipts are [ccv_a, ccv_b, pool, executor, network] (len 5);
    // the network receipt (idx 4) carries the token_network_fee_usd_cents slice = 100.
    let (token_receipts, _, _) = lane.send_token_transfer();
    assert_eq!(
        token_receipts.len(),
        5,
        "token transfer: 2 CCV + pool + executor + network"
    );
    let token_network = token_receipts.get(4).unwrap();
    assert_eq!(
        token_network.fee_token_amount, expected_token_network,
        "token-transfer network receipt must carry token_network_fee_usd_cents (100), \
         not message_network_fee_usd_cents (50) — source selected by token PRESENCE"
    );
}

/// PF-1(b): the protocol (network) fee is variable BY LANE. Two lanes with
/// different per-destination `message_network_fee_usd_cents` (50 vs 200) charge
/// different network fees for an identical data-only send — proving the protocol
/// fee is sourced per-destination-chain, not a single global constant. The TT-vs-
/// messaging axis is covered by `test_network_fee_source_selected_by_token_presence`;
/// this isolates the per-lane axis. Non-LINK fee token ⇒ premium multiplier 100, so
/// each network receipt's `fee_token_amount` is the bare premium conversion of its
/// lane's configured USD-cents value (matching the assertion style of the
/// TT-vs-messaging test above).
#[test]
fn test_protocol_network_fee_is_variable_by_lane() {
    // Lane A: message network fee = 50 (the historical default-lane value).
    let lane_a = setup_fee_dist_lane_impl_with_fees(false, 90, 50, 100);
    // Lane B: identical to A EXCEPT a higher per-lane message network fee = 200.
    let lane_b = setup_fee_dist_lane_impl_with_fees(false, 90, 200, 100);

    // Data-only isolates the network slice — receipts are [ccv_a, ccv_b, executor,
    // network]; the network receipt is the last (index 3).
    let (receipts_a, msg_a, _) = lane_a.send_data_only();
    let (receipts_b, msg_b, _) = lane_b.send_data_only();

    let net_a = receipts_a.get(3).unwrap().fee_token_amount;
    let net_b = receipts_b.get(3).unwrap().fee_token_amount;

    let expected_a = fee_math::usd_cents_to_fee_token(50_u128, lane_a.fee_token_price(&msg_a))
        .expect("50 cents");
    let expected_b = fee_math::usd_cents_to_fee_token(200_u128, lane_b.fee_token_price(&msg_b))
        .expect("200 cents");

    assert_eq!(
        net_a, expected_a,
        "lane A network receipt must carry its per-lane message_network_fee_usd_cents (50)"
    );
    assert_eq!(
        net_b, expected_b,
        "lane B network receipt must carry its per-lane message_network_fee_usd_cents (200)"
    );
    assert_ne!(
        net_a, net_b,
        "the protocol fee MUST differ across lanes with different per-lane network-fee configs"
    );
}

/// INV-FEE-14: for a LINK fee token (premium 90), the GAS (exec-cost) slice is NOT
/// discounted — it is converted with the BARE helper — while the network slice IS
/// discounted. Proved by:
///   - executor balance == `with_premium(flat=25, 90, price)` + `bare(exec_cost,
///     price)` (flat discounted, exec-cost bare);
///   - executor balance > `with_premium(flat + exec_cost, 90, price)` — if the
///     exec-cost were also discounted the balance would equal (or be below) this
///     lower value, so strict-greater proves the gas slice escapes the discount;
///   - `get_message_fee` quotes the network fee discounted (100 × 90% = 90 cents),
///     confirming the premium still applies to the network slice.
#[test]
fn test_link_gas_not_discounted() {
    let lane = setup_fee_dist_lane_impl(true, 90); // LINK fee token, pm = 90
    let env = &lane.env;

    let (receipts, message, _required_fee) = lane.send_data_only();
    let price = lane.fee_token_price(&message);
    const PM: u32 = 90;
    const EXECUTOR_FLAT_USD: u128 = 25;

    let exec_receipt = receipts.get(2).unwrap();
    // L-7: the executor receipt carries fee-token units = flat (premium 90 ⇒
    // discounted) + exec-cost (BARE, not discounted). Recover the exec-cost USD
    // cents from the token amount for the counterfactual below:
    // exec_cost_tokens = floor(exec_cents * 1e34 / price), so
    // recovered = floor(exec_cost_tokens * price / 1e34) is exec_cents or
    // exec_cents − 1 — at most one cent of floor dust.
    let flat_discounted =
        fee_math::usd_cents_to_fee_token_with_premium(EXECUTOR_FLAT_USD, PM, price).expect("flat");
    let exec_cost_tokens = exec_receipt.fee_token_amount - flat_discounted;
    assert!(
        exec_cost_tokens > 0,
        "exec-cost must be positive for the not-discounted assertion to be meaningful"
    );
    const SCALE: u128 = 10_u128.pow(34);
    let exec_cost_usd = (exec_cost_tokens as u128) * price / SCALE;
    // The 10% discount margin (0.1 × exec_cost) must exceed the ≤1-cent
    // recovery dust for the strict-greater proof below to be sound.
    assert!(
        exec_cost_usd >= 20,
        "exec-cost ({} cents) must be ≥ 20 cents so the discount margin dwarfs the recovery dust",
        exec_cost_usd
    );

    // The distribution transfers the receipt value verbatim (L-7).
    let executor_balance = exec_receipt.fee_token_amount;
    let fee_token_client = token::Client::new(env, &lane.fee_token);
    assert_eq!(
        fee_token_client.balance(&lane.default_executor),
        executor_balance,
        "executor = receipt = flat (discounted) + exec_cost (BARE) — gas not discounted (INV-FEE-14)"
    );

    // If the gas slice were discounted too, the executor balance would be at most
    // `with_premium(flat + exec_cost, 90, price)`. Strict-greater proves it is not.
    let fully_discounted =
        fee_math::usd_cents_to_fee_token_with_premium(EXECUTOR_FLAT_USD + exec_cost_usd, PM, price)
            .expect("fully discounted");
    assert!(
        executor_balance > fully_discounted,
        "gas slice must escape the LINK discount: executor={} fully_discounted={}",
        executor_balance,
        fully_discounted
    );

    // The network slice IS discounted: get_message_fee is network-only (100 cents
    // × 90% = 90 cents).
    let message_fee = lane
        .fee_quoter_client
        .get_message_fee(&lane.evm_chain_selector, &message);
    assert_eq!(
        message_fee.fee_usd_cents, 90,
        "network slice is LINK-discounted (100 × 90%)"
    );
}

#[test]
#[should_panic(expected = "Error(Contract, #44)")] // FeeExceedsMaxAllowed
fn test_get_fee_reverts_when_fee_exceeds_max_usd_cents_per_message() {
    // H-4: the OnRamp per-message fee cap (`max_usd_cents_per_message`) must be
    // enforced on the TOTAL user-paid fee, mirroring EVM `OnRamp.sol:1104`
    // (`FeeExceedsMaxAllowed`). Here the cap is set to 1 cent ($0.01) while the
    // quoted fee (network fee alone is 50 cents) far exceeds it, so `get_fee`
    // must revert. A data-only message with empty `default_ccvs` avoids the
    // pool / token-admin-registry / router / ramp-registry setup, exercising the
    // cap in isolation. The positive case (fee under cap) is already covered by
    // `test_ccip_send_emits_token_pool_receipt_before_executor_and_network_fee`,
    // which uses a $1000 cap and sends successfully.
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let stellar_chain_selector: u64 = 12345;
    let evm_chain_selector: u64 = 67890;

    // RMN (required by the OnRamp curse check in `get_fee`).
    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );
    let rmn_remote_client = RmnRemoteContractClient::new(&env, &rmn_remote_id);

    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));
    let rmn_proxy_client = RmnProxyContractClient::new(&env, &rmn_proxy_id);

    // `get_fee` only prices the fee token (no transfer), so a bare address that
    // `setup_fee_quoter` registers a price for is sufficient.
    let fee_token = Address::generate(&env);
    let transfer_token = Address::generate(&env);

    let fee_quoter_id = setup_fee_quoter(
        &env,
        &owner,
        evm_chain_selector,
        &fee_token,
        &transfer_token,
    );

    let static_config = StaticConfig {
        chain_selector: stellar_chain_selector,
        token_admin_registry: Address::generate(&env),
        rmn_proxy: rmn_proxy_id.clone(),
        // Deliberately tiny: $0.01. Any realistic quote (network fee = 50 cents)
        // exceeds it, so the cap must trip.
        max_usd_cents_per_message: 1,
    };
    let dynamic_config = DynamicConfig {
        fee_quoter: fee_quoter_id,
        fee_aggregator: Address::generate(&env),
    };
    let onramp_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let onramp_client = OnRampContractClient::new(&env, &onramp_id);

    let default_ccv = deploy_default_ccv_resolver(&env, &owner, evm_chain_selector);
    // Real Executor (25-cent flat fee) so the OnRamp `get_fee` cross-contract call
    // succeeds; the cap then trips on the total (network 50 cents alone already
    // exceeds the 1-cent cap).
    let default_executor = setup_executor(&env, &owner, evm_chain_selector, 25, 0);

    let dest_chain_config = OnrampDestChainConfigArgs {
        dest_chain_selector: evm_chain_selector,
        router: Address::generate(&env),
        address_bytes_length: 20,
        token_receiver_allowed: true,
        message_network_fee_usd_cents: 50,
        token_network_fee_usd_cents: 100,
        base_execution_gas_cost: 200_000,
        execution_fee_usd_cents: 25,
        default_executor: default_executor.clone(),
        lane_mandated_ccvs: Vec::new(&env),
        default_ccvs: vec![&env, default_ccv.clone()],
        off_ramp: Bytes::from_array(&env, &[0u8; 20]),
    };
    onramp_client.apply_dest_chain_config_updates(&vec![&env, dest_chain_config]);

    let message = StellarToAnyMessage {
        receiver: Bytes::from_array(&env, &[0x33u8; 20]),
        data: Bytes::from_slice(&env, b"trips the per-message fee cap"),
        token_amounts: Vec::new(&env),
        fee_token: fee_token.clone(),
        extra_args: Bytes::new(&env),
    };

    // Must revert with FeeExceedsMaxAllowed (#44), not quote a fee.
    onramp_client.get_fee(&evm_chain_selector, &message);
}

#[test]
#[should_panic(expected = "Error(Contract, #43)")] // InvalidDestChainAddress
fn test_get_fee_reverts_when_receiver_length_mismatch() {
    // M-2 / INV-MSG-8: the destination `receiver` must be exactly
    // `dest_config.address_bytes_length` bytes, mirroring EVM `OnRamp._validateDestChainAddress`
    // (`if (len != addressBytesLength) revert InvalidDestChainAddress`, OnRamp.sol:471-503). Here
    // the lane is configured with `address_bytes_length: 20` but the message carries a 19-byte
    // receiver, so `get_fee` must revert before quoting. The per-message fee cap is set high so
    // the address-length check is the only thing that can trip.
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let stellar_chain_selector: u64 = 12345;
    let evm_chain_selector: u64 = 67890;

    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );
    let rmn_remote_client = RmnRemoteContractClient::new(&env, &rmn_remote_id);

    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));
    let rmn_proxy_client = RmnProxyContractClient::new(&env, &rmn_proxy_id);

    let fee_token = Address::generate(&env);
    let transfer_token = Address::generate(&env);

    let fee_quoter_id = setup_fee_quoter(
        &env,
        &owner,
        evm_chain_selector,
        &fee_token,
        &transfer_token,
    );

    let static_config = StaticConfig {
        chain_selector: stellar_chain_selector,
        token_admin_registry: Address::generate(&env),
        rmn_proxy: rmn_proxy_id.clone(),
        // High cap so the address-length check is the sole revert reason.
        max_usd_cents_per_message: 100_000,
    };
    let dynamic_config = DynamicConfig {
        fee_quoter: fee_quoter_id,
        fee_aggregator: Address::generate(&env),
    };
    let onramp_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let onramp_client = OnRampContractClient::new(&env, &onramp_id);

    let default_ccv = deploy_default_ccv_resolver(&env, &owner, evm_chain_selector);

    let dest_chain_config = OnrampDestChainConfigArgs {
        dest_chain_selector: evm_chain_selector,
        router: Address::generate(&env),
        address_bytes_length: 20,
        token_receiver_allowed: true,
        message_network_fee_usd_cents: 50,
        token_network_fee_usd_cents: 100,
        base_execution_gas_cost: 200_000,
        execution_fee_usd_cents: 25,
        default_executor: Address::generate(&env),
        lane_mandated_ccvs: Vec::new(&env),
        default_ccvs: vec![&env, default_ccv.clone()],
        off_ramp: Bytes::from_array(&env, &[0u8; 20]),
    };
    onramp_client.apply_dest_chain_config_updates(&vec![&env, dest_chain_config]);

    let message = StellarToAnyMessage {
        // 19 bytes ≠ address_bytes_length (20) ⇒ InvalidDestChainAddress.
        receiver: Bytes::from_array(&env, &[0x33u8; 19]),
        data: Bytes::from_slice(&env, b"receiver length mismatch"),
        token_amounts: Vec::new(&env),
        fee_token: fee_token.clone(),
        extra_args: Bytes::new(&env),
    };

    onramp_client.get_fee(&evm_chain_selector, &message);
}

#[test]
#[should_panic(expected = "Error(Contract, #316)")] // RequestedFinalityCanOnlyHaveOneMode
fn test_get_fee_reverts_when_requested_finality_malformed() {
    // M-8 / INV-FIN-SRC-1/3: a requested finality combining a flag with a block depth
    // (here WAIT_FOR_SAFE_FLAG | 5 = 0x1_0005) must be rejected before it is committed
    // verbatim into the message ID for data-only messages. Mirrors EVM
    // `FinalityCodec._validateRequestedFinality`, invoked on the parsed extraArgs. The
    // receiver is a valid 20-byte address and the per-message fee cap is high, so the
    // finality-shape check is the sole revert reason.
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let stellar_chain_selector: u64 = 12345;
    let evm_chain_selector: u64 = 67890;

    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );
    let rmn_remote_client = RmnRemoteContractClient::new(&env, &rmn_remote_id);

    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));
    let rmn_proxy_client = RmnProxyContractClient::new(&env, &rmn_proxy_id);

    let fee_token = Address::generate(&env);
    let transfer_token = Address::generate(&env);

    let fee_quoter_id = setup_fee_quoter(
        &env,
        &owner,
        evm_chain_selector,
        &fee_token,
        &transfer_token,
    );

    let default_executor = Address::generate(&env);
    let static_config = StaticConfig {
        chain_selector: stellar_chain_selector,
        token_admin_registry: Address::generate(&env),
        rmn_proxy: rmn_proxy_id.clone(),
        // High cap so the finality-shape check is the sole revert reason.
        max_usd_cents_per_message: 100_000,
    };
    let dynamic_config = DynamicConfig {
        fee_quoter: fee_quoter_id,
        fee_aggregator: Address::generate(&env),
    };
    let onramp_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let onramp_client = OnRampContractClient::new(&env, &onramp_id);

    let default_ccv = deploy_default_ccv_resolver(&env, &owner, evm_chain_selector);

    let dest_chain_config = OnrampDestChainConfigArgs {
        dest_chain_selector: evm_chain_selector,
        router: Address::generate(&env),
        address_bytes_length: 20,
        token_receiver_allowed: true,
        message_network_fee_usd_cents: 50,
        token_network_fee_usd_cents: 100,
        base_execution_gas_cost: 200_000,
        execution_fee_usd_cents: 25,
        default_executor: default_executor.clone(),
        lane_mandated_ccvs: Vec::new(&env),
        default_ccvs: vec![&env, default_ccv.clone()],
        off_ramp: Bytes::from_array(&env, &[0u8; 20]),
    };
    onramp_client.apply_dest_chain_config_updates(&vec![&env, dest_chain_config]);

    // WAIT_FOR_SAFE_FLAG (1 << 16) | 5 ⇒ a flag combined with a block depth ⇒ malformed.
    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 0x1_0005,
        ccvs: Vec::new(&env),
        ccv_args: Vec::new(&env),
        executor: default_executor.clone(),
        executor_args: Bytes::new(&env),
        token_receiver: Bytes::new(&env),
        token_args: Bytes::new(&env),
    };

    let message = StellarToAnyMessage {
        // Valid 20-byte receiver (== address_bytes_length) so validate_dest_address passes.
        receiver: Bytes::from_array(&env, &[0x33u8; 20]),
        data: Bytes::from_slice(&env, b"malformed requested finality"),
        token_amounts: Vec::new(&env),
        fee_token: fee_token.clone(),
        extra_args: extra_args.to_xdr(&env),
    };

    onramp_client.get_fee(&evm_chain_selector, &message);
}

// ============================================================
// Executor sentinel + executor-layer finality tests (H-3/H-5/H-8/M-5/M-7)
// ============================================================

// WAIT_FOR_SAFE flag (single mode, valid shape) — requesting this against an
// executor that only allows WAIT_FOR_FINALITY must trip the executor-layer FTF
// opt-in check (#315).
const EXEC_TEST_WAIT_FOR_SAFE: u32 = 1 << 16;

/// A data-only (no token transfer) Stellar→EVM lane with a real `Executor`
/// contract wired as `default_executor`. Avoids the pool / ramp-registry /
/// token-admin-registry setup so the executor slice can be exercised in
/// isolation. Fields are held by value (soroban clients own their `Env`).
struct DataOnlyLane {
    env: Env,
    sender: Address,
    evm_chain_selector: u64,
    onramp_id: Address,
    onramp_client: OnRampContractClient<'static>,
    router_client: RouterContractClient<'static>,
    fee_token: Address,
    fee_token_sac: token::StellarAssetClient<'static>,
    default_executor: Address,
    /// Fee-quoter client so tests can query the quoter directly as an oracle —
    /// e.g. to obtain the `calldata_size = 0` counterfactual exec cost when
    /// isolating the constant `MESSAGE_V1_STELLAR_SOURCE_BASE_SIZE` contribution
    /// (the OnRamp always adds BASE, so the no-BASE baseline is only reachable
    /// via a direct quoter call).
    fee_quoter_client: FeeQuoterContractClient<'static>,
}

impl DataOnlyLane {
    /// Send a data-only message with the given extra args; return the receipts
    /// emitted in the `CCIPMessageSent` event. Receipt extraction MUST run
    /// immediately after `ccip_send` — `env.events()` reflects only the most
    /// recent top-level contract invocation, so any intervening contract call
    /// (e.g. a `balance` query) would wipe the event view.
    fn send_data_only(&self, extra_args: GenericExtraArgsV3) -> Vec<Receipt> {
        self.send_data_only_full(extra_args).0
    }

    /// Like `send_data_only` but with a caller-supplied `data` payload, so a test
    /// can send an empty-data message (to isolate the constant
    /// `MESSAGE_V1_STELLAR_SOURCE_BASE_SIZE` contribution to `calldata_size`).
    fn send_data_only_custom(&self, data: Bytes, extra_args: GenericExtraArgsV3) -> Vec<Receipt> {
        let env = &self.env;
        let message = StellarToAnyMessage {
            receiver: Bytes::from_array(env, &[0x33u8; 20]),
            data,
            token_amounts: Vec::new(env),
            fee_token: self.fee_token.clone(),
            extra_args: extra_args.to_xdr(env),
        };
        let required_fee = self
            .router_client
            .get_fee(&self.evm_chain_selector, &message);
        assert!(required_fee > 0, "quoted fee must be positive");
        self.fee_token_sac.mint(&self.sender, &(required_fee * 2));
        self.router_client
            .ccip_send(&self.sender, &self.evm_chain_selector, &message);
        receipts_from_last_onramp_ccip_event(env, &self.onramp_id)
    }

    /// Like `send_data_only` but also returns the `encoded_message` (canonical
    /// `CcipMessageV1` bytes) from the same `CCIPMessageSent` event, so callers
    /// can inspect fields committed to the message ID (e.g. the
    /// `ccv_and_executor_hash`) without a second event extraction that would
    /// race the event view. Both extractions run back-to-back right after
    /// `ccip_send`, before any other contract call.
    fn send_data_only_full(&self, extra_args: GenericExtraArgsV3) -> (Vec<Receipt>, Bytes) {
        let env = &self.env;
        let message = StellarToAnyMessage {
            receiver: Bytes::from_array(env, &[0x33u8; 20]),
            data: Bytes::from_slice(env, b"data-only send"),
            token_amounts: Vec::new(env),
            fee_token: self.fee_token.clone(),
            extra_args: extra_args.to_xdr(env),
        };
        let required_fee = self
            .router_client
            .get_fee(&self.evm_chain_selector, &message);
        assert!(required_fee > 0, "quoted fee must be positive");
        self.fee_token_sac.mint(&self.sender, &(required_fee * 2));
        self.router_client
            .ccip_send(&self.sender, &self.evm_chain_selector, &message);
        let receipts = receipts_from_last_onramp_ccip_event(env, &self.onramp_id);
        let encoded = encoded_message_from_last_onramp_event(env, &self.onramp_id);
        (receipts, encoded)
    }
}

fn setup_data_only_lane(
    executor_usd_cents_fee: u32,
    executor_allowed_finality: u32,
) -> DataOnlyLane {
    setup_data_only_lane_with_base_gas(executor_usd_cents_fee, executor_allowed_finality, 200_000)
}

/// Same as `setup_data_only_lane` but with a configurable
/// `base_execution_gas_cost`. Setting it to 0 (with executor flat fee 0 and the
/// zero-overhead mock CCV) makes the executor receipt's priced exec-gas depend
/// SOLELY on `calldata_size`, isolating the constant `MESSAGE_V1_STELLAR_SOURCE_BASE_SIZE`.
fn setup_data_only_lane_with_base_gas(
    executor_usd_cents_fee: u32,
    executor_allowed_finality: u32,
    base_execution_gas_cost: u32,
) -> DataOnlyLane {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let sender = Address::generate(&env);
    let stellar_chain_selector: u64 = 12345;
    let evm_chain_selector: u64 = 67890;

    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (&owner, &soroban_sdk::Vec::<Address>::new(&env)),
    );
    let rmn_remote_client = RmnRemoteContractClient::new(&env, &rmn_remote_id);

    let rmn_proxy_id = env.register(RmnProxyContract, (&owner, &rmn_remote_id));
    let rmn_proxy_client = RmnProxyContractClient::new(&env, &rmn_proxy_id);

    let router_id = env.register(RouterContract, (&owner, &rmn_proxy_id));
    let router_client = RouterContractClient::new(&env, &router_id);

    let fee_token_admin = Address::generate(&env);
    let fee_token_contract = env.register_stellar_asset_contract_v2(fee_token_admin.clone());
    let fee_token = fee_token_contract.address();
    let fee_token_sac = token::StellarAssetClient::new(&env, &fee_token);

    // `transfer_token` is unused for a data-only send, but `setup_fee_quoter`
    // registers a price for it.
    let transfer_token = Address::generate(&env);
    let fee_quoter_id = setup_fee_quoter(
        &env,
        &owner,
        evm_chain_selector,
        &fee_token,
        &transfer_token,
    );
    let fee_quoter_client = FeeQuoterContractClient::new(&env, &fee_quoter_id);

    let static_config = StaticConfig {
        chain_selector: stellar_chain_selector,
        token_admin_registry: Address::generate(&env),
        rmn_proxy: rmn_proxy_id.clone(),
        max_usd_cents_per_message: 100_000, // $1000 cap
    };
    let dynamic_config = DynamicConfig {
        fee_quoter: fee_quoter_id,
        fee_aggregator: Address::generate(&env),
    };
    let onramp_id = env.register(OnRampContract, (&owner, &static_config, &dynamic_config));
    let onramp_client = OnRampContractClient::new(&env, &onramp_id);

    let default_ccv = deploy_default_ccv_resolver(&env, &owner, evm_chain_selector);
    let default_executor = setup_executor(
        &env,
        &owner,
        evm_chain_selector,
        executor_usd_cents_fee,
        executor_allowed_finality,
    );

    let dest_chain_config = OnrampDestChainConfigArgs {
        dest_chain_selector: evm_chain_selector,
        router: router_id.clone(),
        address_bytes_length: 20,
        token_receiver_allowed: true,
        message_network_fee_usd_cents: 50,
        token_network_fee_usd_cents: 100,
        base_execution_gas_cost,
        execution_fee_usd_cents: 25,
        default_executor: default_executor.clone(),
        lane_mandated_ccvs: Vec::new(&env),
        default_ccvs: vec![&env, default_ccv.clone()],
        off_ramp: Bytes::from_array(&env, &[0u8; 20]),
    };
    onramp_client.apply_dest_chain_config_updates(&vec![&env, dest_chain_config]);
    router_client.set_onramp(&evm_chain_selector, &onramp_id);

    DataOnlyLane {
        env,
        sender,
        evm_chain_selector,
        onramp_id,
        onramp_client,
        router_client,
        fee_token,
        fee_token_sac,
        default_executor,
        fee_quoter_client,
    }
}

/// M-7 / INV-NOEXEC-1/2, INV-FEE-9: a message whose `executor` field is the
/// no-execution sentinel must (a) leave the sentinel in place as the executor
/// receipt issuer, (b) zero the executor flat fee AND the execution-gas cost,
/// and (c) NOT transfer any fee token to the sentinel (no auto-execution). The
/// OnRamp must not call `Executor::get_fee` on the sentinel.
#[test]
fn test_no_execution_sentinel_zero_executor_fee_and_no_transfer() {
    let lane = setup_data_only_lane(25, 0);
    let env = &lane.env;

    let no_exec = GenericExtraArgsV3::no_execution_address(env);
    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: no_exec.clone(),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };

    let receipts = lane.send_data_only(extra_args);
    // Data-only: [CCV, Executor, NetworkFee] (no pool row).
    assert_eq!(receipts.len(), 3, "expected 1 CCV + executor + network");
    assert_eq!(
        receipts.get(1).unwrap().issuer,
        no_exec,
        "executor receipt issuer must be the no-execution sentinel"
    );
    assert_eq!(
        receipts.get(1).unwrap().fee_token_amount,
        0,
        "no-execution sentinel must yield zero executor fee (flat + exec gas)"
    );

    // No H-3 transfer to the sentinel. (Contract call — run last, after event
    // extraction, since it clears the event view.)
    let fee_token_client = token::Client::new(env, &lane.fee_token);
    assert_eq!(
        fee_token_client.balance(&no_exec),
        0,
        "no-execution sentinel must receive no fee token transfer (M-7)"
    );
}

/// H-5 / INV-SRC-5 + M-7: the token-transfer counterpart to the data-only
/// no-exec test. With the no-execution sentinel as the message executor, the
/// executor fee (flat + exec-gas) and the H-3 fee transfer must both be zeroed
/// (no auto-execution), BUT `execution_gas_limit` is a *message property*,
/// not a priced cost — it is still computed as Σ CCV gas (0) + pool
/// `dest_gas_overhead` (75_000) + `base_execution_gas_cost` (200_000) + user
/// `gas_limit` (0) = 275_000, plus the per-byte payload gas, exactly as for an
/// auto-executed transfer. This
/// pins EVM parity: `OnRamp._getReceipts` builds `gasLimitSum` (CCV + pool +
/// executor gas) and writes it to `message.header.executionGasLimit`
/// regardless of whether the executor is the no-exec sentinel, while the
/// no-exec branch (`Executor.isNoExecution`) zeroes only the executor *fee*.
#[test]
fn test_no_execution_sentinel_token_transfer_keeps_pool_gas_in_message() {
    let lane = setup_token_transfer_lane();
    let env = &lane.env;

    let no_exec = GenericExtraArgsV3::no_execution_address(env);
    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: no_exec.clone(),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };

    let (receipts, encoded) = lane.send_with_extra_args(extra_args.to_xdr(env));

    // Token transfer: [CCV, Pool, Executor, NetworkFee].
    assert_eq!(
        receipts.len(),
        4,
        "expected 1 CCV + pool + executor + network"
    );
    // The pool receipt still carries its dest_gas_overhead (75_000) — the pool
    // ran `get_fee` regardless of the executor sentinel.
    assert_eq!(receipts.get(1).unwrap().dest_gas_limit, 75_000);

    let exec_receipt = TokenTransferLane::executor_receipt(&receipts);
    assert_eq!(
        exec_receipt.issuer, no_exec,
        "executor receipt issuer must be the no-execution sentinel"
    );
    assert_eq!(
        exec_receipt.fee_token_amount, 0,
        "no-execution sentinel must yield zero executor fee (flat + exec gas)"
    );

    // The on-wire message still advertises the full execution_gas_limit —
    // pool gas included — even though nothing is priced for it.
    let decoded = CcipMessageV1::from_bytes(env, &encoded).expect("decode encoded message");
    assert_eq!(
        decoded.execution_gas_limit,
        275_000 + payload_gas(&receipts),
        "execution_gas_limit is a message property: it must include the pool \
         dest_gas_overhead (75_000) + base_execution_gas_cost (200_000) + \
         payload gas even with the no-execution sentinel"
    );

    // No H-3 transfer to the sentinel. (Contract call — run last, after event
    // extraction, since it clears the event view.)
    let fee_token_client = token::Client::new(env, &lane.fee_token);
    assert_eq!(
        fee_token_client.balance(&no_exec),
        0,
        "no-execution sentinel must receive no fee token transfer (M-7)"
    );
}

/// H-5 / INV-SRC-5 complement to `test_ccip_send_emits_token_pool_receipt...`:
/// a data-only send has no pool receipt, so `pool_dest_gas_limit` is 0 and the
/// on-wire `execution_gas_limit` must be just CCV gas (0, mock verifier) +
/// `base_execution_gas_cost` (200_000) + user `gas_limit` (0) + payload gas
/// ((163 base + 2×20 dest addresses + 14 data) × 16 = 3_472) = 203_472. This
/// pins that the pool-overhead term added to `execution_gas_limit` is scoped to
/// token transfers only and does not inflate data-only messages.
#[test]
fn test_data_only_execution_gas_limit_excludes_pool_overhead() {
    let lane = setup_data_only_lane(25, 0);
    let env = &lane.env;

    let extra_args = GenericExtraArgsV3::new(env, lane.default_executor.clone());
    let (_, encoded) = lane.send_data_only_full(extra_args);
    let decoded = CcipMessageV1::from_bytes(env, &encoded).expect("decode encoded message");

    assert_eq!(
        decoded.execution_gas_limit, 203_472,
        "data-only execution_gas_limit must be base_execution_gas_cost + payload gas (no pool overhead)"
    );
}

/// NONEVM-7558 / OZ L09: the on-wire `execution_gas_limit` must be the total
/// returned by `quote_gas_for_exec`, payload gas included (EVM OnRamp.sol:1075-1078
/// `updatedGasLimitSum`). The executor sizes the destination transaction from this
/// field, so omitting the payload gas strands large messages out of gas.
#[test]
fn test_execution_gas_limit_includes_payload_gas_for_large_payload() {
    const DATA_LEN: u32 = 12_252;
    let lane = setup_data_only_lane(25, 0);
    let env = &lane.env;

    let data = Bytes::from_array(env, &[0xABu8; DATA_LEN as usize]);
    let extra_args = GenericExtraArgsV3::new(env, lane.default_executor.clone());
    lane.send_data_only_custom(data, extra_args);
    // Extract before any further contract call, which would clear the event view.
    let encoded = encoded_message_from_last_onramp_event(env, &lane.onramp_id);
    let decoded = CcipMessageV1::from_bytes(env, &encoded).expect("decode encoded message");

    // 200_000 base + (163 base + 2×20 dest addresses + 12_252 data) × 16.
    assert_eq!(decoded.execution_gas_limit, 399_280);

    let quote = lane.fee_quoter_client.quote_gas_for_exec(
        &lane.evm_chain_selector,
        &200_000,
        &(MESSAGE_V1_STELLAR_SOURCE_BASE_SIZE + 2 * EVM_DEST_ADDRESS_BYTES + DATA_LEN),
        &lane.fee_token,
    );
    assert_eq!(
        decoded.execution_gas_limit, quote.total_gas,
        "advertised gas must equal the gas the sender was charged for"
    );
}

/// M-5 / INV-ENC-5: a non-empty `extra_args` whose `executor` field is the
/// "use default" sentinel must resolve to the lane's concrete `default_executor`
/// BEFORE hashing and before `Executor::get_fee`. Proved by the send succeeding
/// (the sentinel address itself has no `get_fee` contract, so an unresolved
/// sentinel would panic) and the executor receipt issuer being the real
/// default executor with a positive fee.
#[test]
fn test_use_default_sentinel_resolves_to_default_executor() {
    let lane = setup_data_only_lane(25, 0);
    let env = &lane.env;

    let use_default = GenericExtraArgsV3::use_default_executor_address(env);
    // Non-empty extra_args customizing gas_limit while requesting the default
    // executor via the sentinel (the ergonomic gap closed by M-5).
    let extra_args = GenericExtraArgsV3 {
        gas_limit: 100_000,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: use_default,
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };

    let receipts = lane.send_data_only(extra_args);
    assert_eq!(receipts.len(), 3, "expected 1 CCV + executor + network");
    assert_eq!(
        receipts.get(1).unwrap().issuer,
        lane.default_executor,
        "use-default sentinel must resolve to the lane default_executor before receipt"
    );
    assert!(
        receipts.get(1).unwrap().fee_token_amount > 0,
        "resolved default executor must charge a positive fee (flat + exec gas)"
    );

    // H-3: the executor fee is transferred to the resolved (concrete) executor.
    let fee_token_client = token::Client::new(env, &lane.fee_token);
    assert!(
        fee_token_client.balance(&lane.default_executor) > 0,
        "resolved default executor must receive the fee transfer (H-3)"
    );
}

/// M-5 / INV-ENC-5 (hash-stability half): the OnRamp must resolve the
/// "use default" sentinel to `default_executor` BEFORE computing
/// `ccv_and_executor_hash`, so a message sent with the sentinel commits the
/// SAME hash as a message sent with the concrete `default_executor` directly
/// (identical CCVs, identical gas). The companion test above proves the
/// resolution (receipt issuer + fee); this one proves the hash consequence —
/// the part that keeps the message ID stable across the `address(0)→default`
/// parity. `ccv_and_executor_hash` excludes the sequence number, so the two
/// sends (which increment the sequence) still produce comparable hashes,
/// isolating the executor-resolution effect.
#[test]
fn test_use_default_sentinel_hash_matches_concrete_default() {
    let lane = setup_data_only_lane(25, 0);
    let env = &lane.env;

    // Send with the use-default sentinel.
    let use_default = GenericExtraArgsV3::use_default_executor_address(env);
    let sentinel_args = GenericExtraArgsV3 {
        gas_limit: 100_000,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: use_default,
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };
    let (_, encoded_sentinel) = lane.send_data_only_full(sentinel_args);
    let hash_sentinel = CcipMessageV1::from_bytes(env, &encoded_sentinel)
        .expect("decode sentinel send")
        .ccv_and_executor_hash;

    // Send the same message with the concrete default_executor directly.
    let concrete_args = GenericExtraArgsV3 {
        gas_limit: 100_000,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: lane.default_executor.clone(),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };
    let (_, encoded_concrete) = lane.send_data_only_full(concrete_args);
    let hash_concrete = CcipMessageV1::from_bytes(env, &encoded_concrete)
        .expect("decode concrete send")
        .ccv_and_executor_hash;

    assert_eq!(
        hash_sentinel, hash_concrete,
        "use-default sentinel must hash identically to the concrete default_executor \
         (resolution before hashing — M-5 message-ID-stability parity)"
    );
}

/// H-8 / INV-FIN-EXEC-1/2, INV-FEE-8: the executor layer of the 5-layer FTF
/// opt-in matrix is enforced end-to-end through the cross-contract
/// `Executor::get_fee` call. The executor allows only WAIT_FOR_FINALITY (0);
/// requesting WAIT_FOR_SAFE (a valid single mode, so the OnRamp's own
/// malformed-finality check passes) must make the executor revert with
/// InvalidRequestedFinality (#315).
#[test]
#[should_panic(expected = "Error(Contract, #315)")] // InvalidRequestedFinality
fn test_disallowed_finality_reverts_end_to_end_via_executor() {
    let lane = setup_data_only_lane(25, 0); // executor allows WAIT_FOR_FINALITY only
    let env = &lane.env;

    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: EXEC_TEST_WAIT_FOR_SAFE, // valid shape, but disallowed by executor
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: lane.default_executor.clone(),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };

    let message = StellarToAnyMessage {
        receiver: Bytes::from_array(env, &[0x33u8; 20]),
        data: Bytes::from_slice(env, b"disallowed finality"),
        token_amounts: Vec::new(env),
        fee_token: lane.fee_token.clone(),
        extra_args: extra_args.to_xdr(env),
    };

    lane.onramp_client
        .get_fee(&lane.evm_chain_selector, &message);
}

// ================================================================
// Source-side pool finality minimum — integration coverage via a real
// OnRamp→lock-release-pool token lane (closes the gap where finality
// tests were data-only / executor-layer only). The token issuer (pool
// owner) sets `allowed_finality_config` to a block depth, the minimum
// source-chain finality for outbound transfers on every lane from this
// source (EVM `TokenPool.setAllowedFinalityConfig` parity). A user
// requesting FASTER finality than that minimum reverts on source (#315);
// a SLOWER request is admitted with the user's value honored verbatim.
// ================================================================

/// Shared setup: a real lock-release token-pool lane whose executor is made
/// permissive (`allowed_finality_config = 1` ⇒ admits any block depth ≥ 1) so
/// the executor is NOT the finality gate, and whose pool enforces a
/// 10-confirmation source-side minimum. This isolates the POOL's minimum as the
/// binding constraint — the property under test.
fn setup_pool_finality_lane() -> TokenTransferLane {
    let lane = setup_token_transfer_lane();
    // Executor: admit any block depth ≥ 1. The default (0 = WAIT_FOR_FINALITY
    // only) would reject every fast-finality request before the pool is
    // consulted, masking the pool's own gate.
    lane.set_executor_allowed_finality_config(1u32);
    // Pool: issuer sets a 10-confirmation minimum for all lanes from this source.
    lane.set_pool_allowed_finality_config(10u32);
    lane
}

/// Claim (2) end-to-end via the OnRamp→pool path: a token transfer requesting
/// finality FASTER than the pool's configured minimum (5 < 10) reverts on source
/// with InvalidRequestedFinality (#315). The executor is permissive (admits
/// depth ≥ 1), so the revert is attributable to the pool's minimum, not the
/// executor's own gate. EVM `FinalityCodec._ensureRequestedFinalityAllowed` parity.
#[test]
#[should_panic(expected = "Error(Contract, #315)")] // InvalidRequestedFinality
fn test_outbound_pool_finality_faster_than_minimum_reverts_end_to_end() {
    let lane = setup_pool_finality_lane();
    let env = &lane.env;

    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 5, // faster than the pool's 10-confirmation minimum
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: GenericExtraArgsV3::use_default_executor_address(env),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };

    let mut token_amounts: Vec<TokenAmount> = Vec::new(env);
    token_amounts.push_back(TokenAmount {
        token: lane.transfer_token.clone(),
        amount: 1_000_000,
    });
    let message = StellarToAnyMessage {
        receiver: Bytes::from_array(env, &[0x33u8; 20]),
        data: Bytes::from_slice(env, b"pool min finality faster"),
        token_amounts,
        fee_token: lane.fee_token.clone(),
        extra_args: extra_args.to_xdr(env),
    };

    // Quoting routes through OnRamp.get_fee → pool.get_fee, which enforces the
    // pool's allowed_finality_config and reverts with #315.
    lane.router_client
        .get_fee(&lane.evm_chain_selector, &message);
}

/// Claim (3) end-to-end via the OnRamp→pool path: a token transfer requesting
/// finality SLOWER than the pool's configured minimum (20 > 10) is admitted, and
/// the user's (slower) value is honored verbatim in the emitted on-wire
/// `CcipMessageV1.finality` — not clamped to the pool minimum. EVM `OnRamp`
/// writes the user finality as-is (no clamping) parity.
#[test]
fn test_outbound_pool_finality_slower_than_minimum_admits_user_value_end_to_end() {
    let lane = setup_pool_finality_lane();
    let env = &lane.env;

    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 20, // slower than the pool's 10-confirmation minimum
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: GenericExtraArgsV3::use_default_executor_address(env),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };

    let (_receipts, encoded) = lane.send_with_extra_args(extra_args.to_xdr(env));
    let decoded = CcipMessageV1::from_bytes(env, &encoded).expect("decode encoded message");
    assert_eq!(
        decoded.finality, 20u32,
        "user-requested finality slower than the pool minimum must be honored \
         verbatim in the emitted message (no clamping to the pool minimum)"
    );
    let _ = env; // keep env alive
}

/// A lane's `default_executor` may not be the no-execution sentinel — the
/// default must be a real, auto-executing contract (EVM `OnRamp.sol:653-656`).
/// `apply_dest_chain_config_updates` must reject it with InvalidAddress (#56).
#[test]
#[should_panic(expected = "Error(Contract, #56)")] // InvalidAddress
fn test_apply_dest_chain_updates_rejects_no_exec_sentinel_default_executor() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let contract_id = env.register(
        OnRampContract,
        (
            &owner,
            &create_test_static_config(&env),
            &create_test_dynamic_config(&env),
        ),
    );
    let client = OnRampContractClient::new(&env, &contract_id);

    let mut args = create_test_dest_chain_config_args(&env, 67890);
    args.default_executor = GenericExtraArgsV3::no_execution_address(&env);
    client.apply_dest_chain_config_updates(&vec![&env, args]);
}

/// A lane's `default_executor` may not be the zero account (EVM `address(0)`
/// parity). `apply_dest_chain_config_updates` must reject it with
/// InvalidAddress (#56).
#[test]
#[should_panic(expected = "Error(Contract, #56)")] // InvalidAddress
fn test_apply_dest_chain_updates_rejects_zero_account_default_executor() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let contract_id = env.register(
        OnRampContract,
        (
            &owner,
            &create_test_static_config(&env),
            &create_test_dynamic_config(&env),
        ),
    );
    let client = OnRampContractClient::new(&env, &contract_id);

    let mut args = create_test_dest_chain_config_args(&env, 67890);
    args.default_executor = Address::from_str(
        &env,
        "GAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAWHF",
    );
    client.apply_dest_chain_config_updates(&vec![&env, args]);
}

// ============================================================
// H-11 / INV-CFG-7: config-time CCV set validation
// ============================================================
//
// `DestChainConfigArgs::validate` must reject a CCV configuration where either
// `default_ccvs` or `lane_mandated_ccvs` contains a duplicate, and where a CCV is
// classified as BOTH a default and lane-mandated (EVM
// `CCVConfigValidation._assertNoDuplicates`). Within-list duplicates surface as
// `DuplicateCCVNotAllowed` (#320); cross-list overlap surfaces as `InvalidConfig`
// (#52). A valid unique configuration applies cleanly.

/// Two identical CCVs in `default_ccvs` are rejected with `DuplicateCCVNotAllowed`
/// (#320) at config-apply time.
#[test]
#[should_panic(expected = "Error(Contract, #320)")] // DuplicateCCVNotAllowed
fn test_dest_chain_config_rejects_duplicate_default_ccvs() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let contract_id = env.register(
        OnRampContract,
        (
            &owner,
            &create_test_static_config(&env),
            &create_test_dynamic_config(&env),
        ),
    );
    let client = OnRampContractClient::new(&env, &contract_id);

    let dup = Address::generate(&env);
    let mut args = create_test_dest_chain_config_args(&env, 67890);
    args.default_ccvs = vec![&env, dup.clone(), dup.clone()];
    client.apply_dest_chain_config_updates(&vec![&env, args]);
}

/// Two identical CCVs in `lane_mandated_ccvs` are rejected with
/// `DuplicateCCVNotAllowed` (#320) at config-apply time.
#[test]
#[should_panic(expected = "Error(Contract, #320)")] // DuplicateCCVNotAllowed
fn test_dest_chain_config_rejects_duplicate_mandated_ccvs() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let contract_id = env.register(
        OnRampContract,
        (
            &owner,
            &create_test_static_config(&env),
            &create_test_dynamic_config(&env),
        ),
    );
    let client = OnRampContractClient::new(&env, &contract_id);

    let dup = Address::generate(&env);
    let mut args = create_test_dest_chain_config_args(&env, 67890);
    args.lane_mandated_ccvs = vec![&env, dup.clone(), dup.clone()];
    client.apply_dest_chain_config_updates(&vec![&env, args]);
}

/// A CCV present in BOTH `default_ccvs` and `lane_mandated_ccvs` is rejected with
/// `InvalidConfig` (#52) at config-apply time — a CCV must not be double-classified.
#[test]
#[should_panic(expected = "Error(Contract, #52)")] // InvalidConfig - cross-list CCV overlap
fn test_dest_chain_config_rejects_cross_list_ccv_overlap() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let contract_id = env.register(
        OnRampContract,
        (
            &owner,
            &create_test_static_config(&env),
            &create_test_dynamic_config(&env),
        ),
    );
    let client = OnRampContractClient::new(&env, &contract_id);

    let shared = Address::generate(&env);
    let mut args = create_test_dest_chain_config_args(&env, 67890);
    args.default_ccvs = vec![&env, shared.clone()];
    args.lane_mandated_ccvs = vec![&env, shared];
    client.apply_dest_chain_config_updates(&vec![&env, args]);
}

/// A CCV set with non-empty, distinct `default_ccvs` and `lane_mandated_ccvs` applies
/// cleanly (positive control for the H-11 validation path).
#[test]
fn test_dest_chain_config_accepts_unique_ccv_set() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let contract_id = env.register(
        OnRampContract,
        (
            &owner,
            &create_test_static_config(&env),
            &create_test_dynamic_config(&env),
        ),
    );
    let client = OnRampContractClient::new(&env, &contract_id);

    let mut args = create_test_dest_chain_config_args(&env, 67890);
    args.default_ccvs = vec![&env, Address::generate(&env), Address::generate(&env)];
    args.lane_mandated_ccvs = vec![&env, Address::generate(&env)];
    client.apply_dest_chain_config_updates(&vec![&env, args.clone()]);

    // Sanity: round-trips through storage.
    let stored = client.get_dest_chain_config(&67890);
    assert_eq!(stored.default_ccvs, args.default_ccvs);
    assert_eq!(stored.lane_mandated_ccvs, args.lane_mandated_ccvs);
}

// ============================================================
// M-15 / INV-POOL-21: bound dest_pool_data ≤ dest_bytes_overhead
// ============================================================

/// M-15 / INV-POOL-21: the pool's `dest_pool_data` (wire `extraData`) must not exceed the
/// `dest_bytes_overhead` quoted and paid for in the pool receipt. Mirrors EVM
/// `OnRamp.sol:317-323` (`actualExtraDataLength > maxExtraDataLength` ⇒ `SourceTokenDataTooLarge`).
/// The harness FeeQuoter advertises `dest_bytes_overhead = 64`; a mock pool returning 100 bytes
/// of `dest_pool_data` from `lock_or_burn` must make `ccip_send` revert with #35.
#[test]
#[should_panic(expected = "Error(Contract, #35)")] // SourceTokenDataTooLarge
fn test_ccip_send_rejects_dest_pool_data_exceeding_overhead() {
    let mut lane = setup_token_transfer_lane_with_pool(None);

    // Mock pool that returns 100 bytes of dest_pool_data ( > the 64-byte overhead).
    let mock_pool_id = lane.env.register(mock_pool::MockPoolLargeDestPoolData, ());
    let mock_client = mock_pool::MockPoolLargeDestPoolDataClient::new(&lane.env, &mock_pool_id);
    mock_client.set_dest_pool_data_len(&100);
    lane.mock_pool_id = Some(mock_pool_id.clone());
    rebind_pool_to_mock(&lane, &mock_pool_id);

    // `send` quotes a fee (pool.get_fee disabled ⇒ FeeQuoter overhead 64), funds the
    // sender, and calls `ccip_send` → `forward_from_router` → `lock_or_burn` returns 100
    // bytes ⇒ the M-15 guard reverts SourceTokenDataTooLarge before the message is emitted.
    let _ = lane.send();
}

/// M-15 boundary: `dest_pool_data` length exactly equal to `dest_bytes_overhead` (64) is
/// accepted (EVM uses strict `>`). Reuses the same mock pool with len = 64.
#[test]
fn test_ccip_send_accepts_dest_pool_data_equal_to_overhead() {
    let mut lane = setup_token_transfer_lane_with_pool(None);

    let mock_pool_id = lane.env.register(mock_pool::MockPoolLargeDestPoolData, ());
    let mock_client = mock_pool::MockPoolLargeDestPoolDataClient::new(&lane.env, &mock_pool_id);
    mock_client.set_dest_pool_data_len(&64); // == overhead ⇒ accepted (strict >)
    lane.mock_pool_id = Some(mock_pool_id.clone());
    rebind_pool_to_mock(&lane, &mock_pool_id);

    // Must not trap: the message is emitted and a token-pool receipt is present.
    let receipts = lane.send();
    let want: u32 = 4; // [CCV, Pool, Executor, NetworkFee]
    assert_eq!(
        receipts.len(),
        want,
        "equal-length dest_pool_data must be accepted (EVM strict `>` parity)"
    );
}

/// EVM parity (OnRamp.sol:778): the pool-returned `dest_token_address` must
/// match the destination's `address_bytes_length` on send, like the token
/// receiver. A wrong-length remote-token config (e.g. 32-byte padded for a
/// 20-byte EVM dest) would otherwise lock the sender's tokens into a message
/// the destination can never execute (EVM OffRamp requires exactly 20 bytes,
/// OffRamp.sol:320-322).
#[test]
#[should_panic(expected = "Error(Contract, #43)")] // InvalidDestChainAddress
fn test_ccip_send_rejects_wrong_length_dest_token_address() {
    let mut lane = setup_token_transfer_lane_with_pool(None);

    let mock_pool_id = lane.env.register(mock_pool::MockPoolPaddedDestToken, ());
    lane.mock_pool_id = Some(mock_pool_id.clone());
    rebind_pool_to_mock(&lane, &mock_pool_id);

    // `lock_or_burn` returns a 32-byte padded dest token (≠ 20) ⇒ the send
    // reverts atomically before the message is emitted.
    let _ = lane.send();
}

// ============================================================
// Empty extra args: default receive gas limit (EVM parity)
// ============================================================

/// EVM parity (FeeQuoter.sol:511-513 via OnRamp `resolveLegacyArgs`): a message
/// carrying data and empty extra args must resolve its receive gas limit from
/// the FeeQuoter's `default_tx_gas_limit` (200_000 in this lane) — not 0,
/// which no destination could auto-execute.
#[test]
fn test_ccip_send_empty_extra_args_data_message_uses_default_gas_limit() {
    let lane = setup_token_transfer_lane_with_pool(None);
    let env = &lane.env;

    let (_, encoded) = lane.send_with_extra_args(Bytes::new(env));
    let decoded = CcipMessageV1::from_bytes(env, &encoded).expect("decode encoded message");
    assert_eq!(
        decoded.ccip_receive_gas_limit, 200_000,
        "empty extra args on a data message must resolve to the FeeQuoter default_tx_gas_limit"
    );
}

/// A token-only message (no data) with empty extra args keeps receive gas 0 —
/// pure-token transfers invoke no receiver callback, so the default must not
/// apply (deliberate divergence from EVM, which classifies empty-args sends as
/// non-pure; Stellar has no legacy formats to fold in).
#[test]
fn test_ccip_send_empty_extra_args_token_only_keeps_zero_gas_limit() {
    let lane = setup_token_transfer_lane_with_pool(None);
    let env = &lane.env;

    let mut token_amounts: Vec<TokenAmount> = Vec::new(env);
    token_amounts.push_back(TokenAmount {
        token: lane.transfer_token.clone(),
        amount: 1_000_000,
    });
    let message = StellarToAnyMessage {
        receiver: Bytes::from_array(env, &[0x33u8; 20]),
        data: Bytes::new(env),
        token_amounts,
        fee_token: lane.fee_token.clone(),
        extra_args: Bytes::new(env),
    };
    let required_fee = lane
        .router_client
        .get_fee(&lane.evm_chain_selector, &message);
    lane.fee_token_sac.mint(&lane.sender, &(required_fee * 2));
    lane.transfer_token_sac.mint(&lane.sender, &1_000_000);
    lane.router_client
        .ccip_send(&lane.sender, &lane.evm_chain_selector, &message);

    let encoded = encoded_message_from_last_onramp_event(env, &lane.onramp_id);
    let decoded = CcipMessageV1::from_bytes(env, &encoded).expect("decode encoded message");
    assert_eq!(
        decoded.ccip_receive_gas_limit, 0,
        "token-only with empty extra args keeps gas 0 (no receiver callback)"
    );
}

/// An explicit `gas_limit: 0` in V3 extra args on a data message is the
/// sender's manual-execution choice and must never be overridden by the
/// FeeQuoter default (EVM: explicit 0 in decoded args stays 0).
#[test]
fn test_ccip_send_explicit_zero_gas_limit_stands() {
    let lane = setup_token_transfer_lane_with_pool(None);
    let env = &lane.env;

    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: GenericExtraArgsV3::use_default_executor_address(env),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::new(env),
        token_args: Bytes::new(env),
    };
    let (_, encoded) = lane.send_with_extra_args(extra_args.to_xdr(env));
    let decoded = CcipMessageV1::from_bytes(env, &encoded).expect("decode encoded message");
    assert_eq!(
        decoded.ccip_receive_gas_limit, 0,
        "explicit gas_limit 0 in V3 args must stand (manual execution choice)"
    );
}

// ============================================================
// M-2 / INV-MSG-8: validate token_receiver length on send
// ============================================================

/// M-2 / INV-MSG-8 / INV-LCFG-3: a sender-specified `token_receiver` whose length does not
/// match the destination's `address_bytes_length` must be rejected on send. EVM validates the
/// token receiver in `_lockOrBurnSingleToken` via `_validateDestChainAddress(receiver,
/// destAddressBytesLength)` (OnRamp.sol:779). The lane's `address_bytes_length` is 20; a
/// 15-byte `token_receiver` ⇒ `InvalidDestChainAddress` (#43).
#[test]
#[should_panic(expected = "Error(Contract, #43)")] // InvalidDestChainAddress
fn test_ccip_send_rejects_wrong_length_token_receiver() {
    let lane = setup_token_transfer_lane();
    let env = &lane.env;

    // 15-byte token_receiver ≠ address_bytes_length (20). token_receiver_allowed is true,
    // so the allowed-flag gate passes and the length gate fires.
    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: GenericExtraArgsV3::use_default_executor_address(env),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::from_array(env, &[0x44u8; 15]),
        token_args: Bytes::new(env),
    };

    let mut token_amounts: Vec<TokenAmount> = Vec::new(env);
    token_amounts.push_back(TokenAmount {
        token: lane.transfer_token.clone(),
        amount: 1_000_000,
    });
    let message = StellarToAnyMessage {
        receiver: Bytes::from_array(env, &[0x33u8; 20]), // valid 20-byte receiver
        data: Bytes::from_slice(env, b"token send with data"),
        token_amounts,
        fee_token: lane.fee_token.clone(),
        extra_args: extra_args.to_xdr(env),
    };

    let required_fee = lane
        .router_client
        .get_fee(&lane.evm_chain_selector, &message);
    assert!(required_fee > 0, "quoted fee must be positive");
    lane.fee_token_sac.mint(&lane.sender, &(required_fee * 2));
    lane.transfer_token_sac.mint(&lane.sender, &1_000_000);
    let _ = lane
        .router_client
        .ccip_send(&lane.sender, &lane.evm_chain_selector, &message);
}

/// M-2 positive: a sender-specified `token_receiver` of the correct length (20) is accepted.
#[test]
fn test_ccip_send_accepts_correct_length_token_receiver() {
    let lane = setup_token_transfer_lane();
    let env = &lane.env;

    let extra_args = GenericExtraArgsV3 {
        gas_limit: 0,
        block_confirmations: 0,
        ccvs: Vec::new(env),
        ccv_args: Vec::new(env),
        executor: GenericExtraArgsV3::use_default_executor_address(env),
        executor_args: Bytes::new(env),
        token_receiver: Bytes::from_array(env, &[0x55u8; 20]), // matches address_bytes_length
        token_args: Bytes::new(env),
    };

    let mut token_amounts: Vec<TokenAmount> = Vec::new(env);
    token_amounts.push_back(TokenAmount {
        token: lane.transfer_token.clone(),
        amount: 1_000_000,
    });
    let message = StellarToAnyMessage {
        receiver: Bytes::from_array(env, &[0x33u8; 20]),
        data: Bytes::from_slice(env, b"token send with data"),
        token_amounts,
        fee_token: lane.fee_token.clone(),
        extra_args: extra_args.to_xdr(env),
    };

    let required_fee = lane
        .router_client
        .get_fee(&lane.evm_chain_selector, &message);
    assert!(required_fee > 0, "quoted fee must be positive");
    lane.fee_token_sac.mint(&lane.sender, &(required_fee * 2));
    lane.transfer_token_sac.mint(&lane.sender, &1_000_000);
    lane.router_client
        .ccip_send(&lane.sender, &lane.evm_chain_selector, &message);

    // ccip_send did not trap; a full 4-receipt token send was emitted.
    let receipts = receipts_from_last_onramp_ccip_event(env, &lane.onramp_id);
    let want: u32 = 4; // [CCV, Pool, Executor, NetworkFee]
    assert_eq!(
        receipts.len(),
        want,
        "correct-length token_receiver must be accepted and emit a full token-send receipt set"
    );
}

/// The pool's `lock_or_burn` must receive the *effective token receiver* — the
/// wire `token_receiver` when specified, else the message receiver — so the
/// pool's preflight hooks evaluate the account that will actually receive the
/// tokens on the destination. On EVM the token receiver IS the message
/// receiver (`OnRamp.sol:779-780`), so passing the message receiver suffices
/// there; on Stellar the two can differ, and the pre-fix code always passed
/// the message receiver, letting a receiver-keyed hooks policy be bypassed by
/// setting `token_receiver` to a different account.
#[test]
fn test_lock_or_burn_receives_effective_token_receiver() {
    // Lane with the real pool, then rebound to a capture mock registered on
    // the lane's own Env (the harness creates its Env internally).
    let lane = setup_token_transfer_lane();
    let env = &lane.env;

    let mock_pool_id = env.register(mock_pool::MockPoolCapturesLockOrBurnReceiver, ());
    let mock_client = mock_pool::MockPoolCapturesLockOrBurnReceiverClient::new(env, &mock_pool_id);
    rebind_pool_to_mock(&lane, &mock_pool_id);

    let message_receiver = Bytes::from_array(env, &[0x33u8; 20]);
    let token_receiver = Bytes::from_array(env, &[0x55u8; 20]);

    let send_with_token_receiver = |token_receiver: Bytes| {
        let extra_args = GenericExtraArgsV3 {
            gas_limit: 0,
            block_confirmations: 0,
            ccvs: Vec::new(env),
            ccv_args: Vec::new(env),
            executor: GenericExtraArgsV3::use_default_executor_address(env),
            executor_args: Bytes::new(env),
            token_receiver,
            token_args: Bytes::new(env),
        };
        let mut token_amounts: Vec<TokenAmount> = Vec::new(env);
        token_amounts.push_back(TokenAmount {
            token: lane.transfer_token.clone(),
            amount: 1_000_000,
        });
        let message = StellarToAnyMessage {
            receiver: message_receiver.clone(),
            data: Bytes::from_slice(env, b"preflight receiver capture"),
            token_amounts,
            fee_token: lane.fee_token.clone(),
            extra_args: extra_args.to_xdr(env),
        };
        let required_fee = lane
            .router_client
            .get_fee(&lane.evm_chain_selector, &message);
        lane.fee_token_sac.mint(&lane.sender, &(required_fee * 2));
        lane.router_client
            .ccip_send(&lane.sender, &lane.evm_chain_selector, &message);
    };

    // Sender-specified token_receiver: the pool must see IT, not the message
    // receiver.
    send_with_token_receiver(token_receiver.clone());
    assert_eq!(
        mock_client.get_captured_receiver(),
        token_receiver,
        "lock_or_burn must receive the effective token receiver when specified"
    );

    // Default (empty token_receiver): the pool must see the message receiver.
    send_with_token_receiver(Bytes::new(&env));
    assert_eq!(
        mock_client.get_captured_receiver(),
        message_receiver,
        "lock_or_burn must receive the message receiver when token_receiver is unset"
    );
}

/// Policy-level regression for the audit finding: a recipient-sensitive source
/// hook that prohibits B must reject a send whose message receiver A is allowed
/// but whose `extra_args.token_receiver` is B — BEFORE any tokens are locked.
/// Pre-fix the hooks saw A and the send went through naming B on the wire.
#[test]
fn test_preflight_policy_rejects_prohibited_token_receiver() {
    let lane = setup_token_transfer_lane();
    let env = &lane.env;

    // Real lane pool + mock hooks holding the recipient policy.
    let hooks_id = env.register(mock_hooks::MockHooksRejectsTokenReceiver, ());
    let hooks_client = mock_hooks::MockHooksRejectsTokenReceiverClient::new(env, &hooks_id);
    lane.pool_client().set_advanced_pool_hooks(&hooks_id);

    let message_receiver = Bytes::from_array(env, &[0x33u8; 20]);
    let blocked_receiver = Bytes::from_array(env, &[0x55u8; 20]);
    let allowed_receiver = Bytes::from_array(env, &[0x77u8; 20]);
    hooks_client.set_blocked_receiver(&blocked_receiver);

    let send_with_token_receiver = |token_receiver: Bytes| {
        let extra_args = GenericExtraArgsV3 {
            gas_limit: 0,
            block_confirmations: 0,
            ccvs: Vec::new(env),
            ccv_args: Vec::new(env),
            executor: GenericExtraArgsV3::use_default_executor_address(env),
            executor_args: Bytes::new(env),
            token_receiver,
            token_args: Bytes::new(env),
        };
        let mut token_amounts: Vec<TokenAmount> = Vec::new(env);
        token_amounts.push_back(TokenAmount {
            token: lane.transfer_token.clone(),
            amount: 1_000_000,
        });
        let message = StellarToAnyMessage {
            receiver: message_receiver.clone(),
            data: Bytes::from_slice(env, b"preflight policy"),
            token_amounts,
            fee_token: lane.fee_token.clone(),
            extra_args: extra_args.to_xdr(env),
        };
        let required_fee = lane
            .router_client
            .get_fee(&lane.evm_chain_selector, &message);
        lane.fee_token_sac.mint(&lane.sender, &(required_fee * 2));
        lane.transfer_token_sac.mint(&lane.sender, &1_000_000);
        lane.router_client
            .try_ccip_send(&lane.sender, &lane.evm_chain_selector, &message)
    };

    // message.receiver = A (allowed), token_receiver = B (blocked): the hook
    // must evaluate B and reject the send.
    assert!(
        send_with_token_receiver(blocked_receiver).is_err(),
        "hooks must see the effective token receiver B, not message receiver A"
    );

    // Controls: an unblocked token receiver succeeds, and the default (empty ⇒
    // message receiver A) succeeds.
    assert!(
        send_with_token_receiver(allowed_receiver).is_ok(),
        "an unblocked token receiver must pass the hook"
    );
    assert!(
        send_with_token_receiver(Bytes::new(env)).is_ok(),
        "the default path (message receiver A) must pass the hook"
    );
}
