#![cfg(test)]

extern crate alloc;

use super::*;
use alloc::vec::Vec as HostVec;
use common_authorization::allowlist::{AllowListEntry, AllowListable};
use k256::ecdsa::{signature::hazmat::PrehashSigner, SigningKey};
use sha3::{Digest, Keccak256};
use soroban_sdk::{
    symbol_short, testutils::Address as _, testutils::Events as _, token, vec, Address, Bytes,
    BytesN, Env, IntoVal, Map, Symbol, TryFromVal, TryIntoVal, Val, Vec as SorobanVec,
};

use crate::types::{DynamicConfig, RemoteChainConfig, SignatureQuorumConfig};
use crate::{
    CommitteeVerifierContract, CommitteeVerifierContractClient, DEFAULT_VERIFIER_VERSION_TAG,
};
use rmn_proxy::RmnProxyContract;
use rmn_remote::RmnRemoteContract;

fn make_signing_key(seed: u8) -> SigningKey {
    let mut bytes = [0u8; 32];
    bytes[0] = seed;
    SigningKey::from_slice(&bytes).expect("valid secp256k1 secret key")
}

/// Derive the left-zero-padded 32-byte Ethereum address from a secp256k1 signing key.
fn eth_address_padded(sk: &SigningKey) -> [u8; 32] {
    let vk = sk.verifying_key();
    let uncompressed = vk.to_encoded_point(false);
    let hash = Keccak256::digest(&uncompressed.as_bytes()[1..]);
    let mut padded = [0u8; 32];
    padded[12..].copy_from_slice(&hash[12..]);
    padded
}

/// Deterministic secp256k1 keys from seeds, sorted by Ethereum address (ascending).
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

fn signers_to_soroban_vec(
    env: &Env,
    pairs: &HostVec<(SigningKey, [u8; 32])>,
) -> SorobanVec<BytesN<32>> {
    let mut out = SorobanVec::new(env);
    for (_, addr) in pairs {
        out.push_back(BytesN::from_array(env, addr));
    }
    out
}

/// `keccak256(version_tag || message_hash)` — must match `verify_message` signed payload hashing.
fn keccak_signed_hash(env: &Env, message_hash: &BytesN<32>) -> BytesN<32> {
    keccak_signed_hash_with_tag(env, &DEFAULT_VERIFIER_VERSION_TAG, message_hash)
}

fn keccak_signed_hash_with_tag(env: &Env, tag: &[u8; 4], message_hash: &BytesN<32>) -> BytesN<32> {
    let mut signed_payload = Bytes::new(env);
    signed_payload.append(&Bytes::from_array(env, tag));
    signed_payload.append(&Bytes::from_array(env, &message_hash.to_array()));
    env.crypto().keccak256(&signed_payload).into()
}

fn build_verifier_results(env: &Env, sig_payload: &[u8]) -> Bytes {
    build_verifier_results_with_tag(env, &DEFAULT_VERIFIER_VERSION_TAG, sig_payload)
}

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

/// Produce an EIP-2098 compact ECDSA signature (64 bytes) for a prehashed message.
fn sign_compact(sk: &SigningKey, prehash: &[u8; 32]) -> [u8; 64] {
    let (sig, recid) = sk.sign_prehash(prehash).expect("signing must succeed");
    let sig_bytes = sig.to_bytes();
    let mut compact = [0u8; 64];
    compact[..32].copy_from_slice(&sig_bytes[..32]); // r
    compact[32..].copy_from_slice(&sig_bytes[32..]); // s
                                                     // Pack recovery ID into bit 255 of yParityAndS
    compact[32] |= (recid.to_byte() & 1) << 7;
    compact
}

/// Build EIP-2098 compact ECDSA signature payload, ordered by the caller.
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

fn default_dynamic_config(env: &Env) -> DynamicConfig {
    DynamicConfig {
        fee_aggregator: Some(Address::generate(env)),
        allowlist_admin: None,
    }
}

// ============================================================
// Router / OnRamp mocks (lane gating, NONEVM-7323 / OZ L03)
// ============================================================

/// Router stand-in exposing only `get_onramp`, the one call `forward_to_verifier` makes.
/// Unmapped destinations return `UnsupportedDestinationChain`, like the real Router.
#[contract]
pub struct MockRouter;

#[contractimpl]
impl MockRouter {
    pub fn set_onramp(env: Env, dest_chain_selector: u64, onramp: Address) {
        env.storage().instance().set(&dest_chain_selector, &onramp);
    }

    pub fn get_onramp(env: Env, dest_chain_selector: u64) -> Result<Address, CCIPError> {
        env.storage()
            .instance()
            .get(&dest_chain_selector)
            .ok_or(CCIPError::UnsupportedDestinationChain)
    }
}

/// OnRamp stand-in that calls `forward_to_verifier` as the direct invoker, which is how the
/// real OnRamp satisfies the verifier's `require_auth` on it without any signed auth entry.
#[contract]
pub struct MockOnRamp;

#[contractimpl]
impl MockOnRamp {
    pub fn forward(
        env: Env,
        verifier: Address,
        dest_chain_selector: u64,
        sender: Address,
    ) -> Bytes {
        CommitteeVerifierContractClient::new(&env, &verifier).forward_to_verifier(
            &dest_chain_selector,
            &sender,
            &BytesN::from_array(&env, &[0u8; 32]),
            &sender, // fee token: unused by the verifier, any address will do
            &0,
            &Bytes::new(&env),
        )
    }
}

/// Registers a `MockRouter` that maps `dest_chain_selector` to `onramp`.
fn register_router(env: &Env, dest_chain_selector: u64, onramp: &Address) -> Address {
    let router = env.register(MockRouter, ());
    MockRouterClient::new(env, &router).set_onramp(&dest_chain_selector, onramp);
    router
}

/// Opens the lane to `dest_chain_selector`: a remote chain config whose router maps the
/// destination to a freshly registered `MockOnRamp`. Returns that OnRamp.
fn configure_lane(
    env: &Env,
    client: &CommitteeVerifierContractClient<'static>,
    dest_chain_selector: u64,
) -> Address {
    let onramp = env.register(MockOnRamp, ());
    let mut cfg = default_remote_chain_config(env, dest_chain_selector);
    cfg.router = Some(register_router(env, dest_chain_selector, &onramp));
    client.apply_remote_chain_cfg_updates(&vec![env, cfg]);
    onramp
}

/// A config whose router maps `remote_chain_selector` to a generated OnRamp address, so
/// `forward_to_verifier` passes the lane gate under `mock_all_auths`.
fn default_remote_chain_config(env: &Env, remote_chain_selector: u64) -> RemoteChainConfig {
    RemoteChainConfig {
        remote_chain_selector,
        router: Some(register_router(
            env,
            remote_chain_selector,
            &Address::generate(env),
        )),
        allowlist_enabled: false,
        fee_usd_cents: 10,
        gas_for_verification: 100_000,
        payload_size_bytes: 256,
    }
}

fn register_rmn_proxy(env: &Env, owner: &Address) -> Address {
    let rmn_remote_id = env.register(
        RmnRemoteContract,
        (owner, soroban_sdk::Vec::<Address>::new(env)),
    );
    env.register(RmnProxyContract, (owner, &rmn_remote_id))
}

fn setup_with_version_tag(
    version_tag: &[u8; 4],
) -> (
    Env,
    CommitteeVerifierContractClient<'static>,
    Address,
    Address,
    SorobanVec<Bytes>,
) {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let storage_locations: SorobanVec<Bytes> = vec![&env];

    // Initialize RMN Remote and Proxy (required for require_not_cursed / is_cursed)
    let rmn_proxy = register_rmn_proxy(&env, &owner);

    let dynamic_config = default_dynamic_config(&env);
    let tag = BytesN::from_array(&env, version_tag);
    let contract_id = env.register(
        CommitteeVerifierContract,
        (
            &owner,
            &dynamic_config,
            &storage_locations,
            &rmn_proxy,
            &tag,
        ),
    );
    let client = CommitteeVerifierContractClient::new(&env, &contract_id);

    (env, client, owner, rmn_proxy, storage_locations)
}

fn setup() -> (
    Env,
    CommitteeVerifierContractClient<'static>,
    Address,
    Address,
    SorobanVec<Bytes>,
) {
    setup_with_version_tag(&DEFAULT_VERIFIER_VERSION_TAG)
}

// ============================================================
// Initialization Tests
// ============================================================

#[test]
fn test_constructor_sets_state() {
    let env = Env::default();
    let owner = Address::generate(&env);
    let storage_locations = vec![&env, Bytes::from_slice(&env, b"https://storage.example")];
    let rmn_proxy = register_rmn_proxy(&env, &owner);
    let dynamic_config = default_dynamic_config(&env);
    let tag = BytesN::from_array(&env, &DEFAULT_VERIFIER_VERSION_TAG);
    let contract_id = env.register(
        CommitteeVerifierContract,
        (
            &owner,
            &dynamic_config,
            &storage_locations,
            &rmn_proxy,
            &tag,
        ),
    );
    let client = CommitteeVerifierContractClient::new(&env, &contract_id);

    assert_eq!(client.owner(), Some(owner));
    assert_eq!(client.get_dynamic_config(), dynamic_config);
    assert_eq!(client.get_storage_locations(), storage_locations);
    assert_eq!(client.get_rmn_proxy(), Some(rmn_proxy));
    assert_eq!(client.version_tag(), tag);
}

#[test]
fn test_initialize_is_not_exported() {
    let (env, client, owner, rmn_proxy, storage_locations) = setup();

    let args = soroban_sdk::vec![
        &env,
        owner.to_val(),
        default_dynamic_config(&env).into_val(&env),
        storage_locations.to_val(),
        rmn_proxy.to_val(),
        BytesN::from_array(&env, &DEFAULT_VERIFIER_VERSION_TAG).to_val(),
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
#[should_panic(expected = "Error(Contract, #13)")] // InvalidVersionTag
fn test_constructor_rejects_zero_version_tag() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let storage_locations: SorobanVec<Bytes> = vec![&env];

    let rmn_proxy = register_rmn_proxy(&env, &owner);

    let dynamic_config = default_dynamic_config(&env);
    let zero = BytesN::from_array(&env, &[0u8; 4]);
    let contract_id = env.register(
        CommitteeVerifierContract,
        (
            &owner,
            &dynamic_config,
            &storage_locations,
            &rmn_proxy,
            &zero,
        ),
    );
    let client = CommitteeVerifierContractClient::new(&env, &contract_id);
}

// ============================================================
// Version Tag Tests
// ============================================================

#[test]
fn test_version_tag() {
    let (env, client, ..) = setup();

    let expected = BytesN::from_array(&env, &DEFAULT_VERIFIER_VERSION_TAG);
    assert_eq!(client.version_tag(), expected);
}

// ============================================================
// Dynamic Config Tests
// ============================================================

#[test]
fn test_get_and_set_dynamic_config() {
    let (env, client, _owner, ..) = setup();

    let new_fee_aggregator = Address::generate(&env);
    let new_config = DynamicConfig {
        fee_aggregator: Some(new_fee_aggregator.clone()),
        allowlist_admin: Some(Address::generate(&env)),
    };

    client.set_dynamic_config(&new_config);

    let stored = client.get_dynamic_config();
    assert_eq!(stored.fee_aggregator, Some(new_fee_aggregator));
}

// ============================================================
// Remote Chain Config Tests
// ============================================================

#[test]
fn test_apply_remote_chain_config_and_get_fee() {
    let (env, client, _owner, ..) = setup();

    let dest_chain: u64 = 12345;
    let remote_config = default_remote_chain_config(&env, dest_chain);

    client.apply_remote_chain_cfg_updates(&vec![&env, remote_config.clone()]);

    let retrieved = client.get_remote_chain_config(&dest_chain);
    assert_eq!(retrieved.remote_chain_selector, dest_chain);
    assert_eq!(retrieved.fee_usd_cents, 10);
    assert_eq!(retrieved.gas_for_verification, 100_000);

    let FeeResponse {
        fee,
        dest_gas_limit,
        dest_bytes_overhead,
    } = client.get_fee(
        &dest_chain,
        &Bytes::new(&env),
        &Bytes::new(&env),
        &0u32,
        &Address::generate(&env),
    );
    assert_eq!(fee, 10);
    assert_eq!(dest_gas_limit, 100_000);
    assert_eq!(dest_bytes_overhead, 256);
}

// REQ: "Cross-chain Verifiers must be able to set their own fees… set and modify
// them for a given lane." `apply_remote_chain_cfg_updates` is an upsert, so a
// second call for an already-configured lane is the *modify* path. This test
// asserts that re-applying with a different `fee_usd_cents` for the SAME lane
// is reflected by both `get_remote_chain_config` and `get_fee`.
#[test]
fn test_apply_remote_chain_cfg_updates_modifies_existing_lane_fee() {
    let (env, client, _owner, ..) = setup();

    let dest_chain: u64 = 12345;
    let mut config = default_remote_chain_config(&env, dest_chain);

    // Initial per-lane fee = 10 (from default_remote_chain_config).
    client.apply_remote_chain_cfg_updates(&vec![&env, config.clone()]);
    let FeeResponse {
        fee: fee_before, ..
    } = client.get_fee(
        &dest_chain,
        &Bytes::new(&env),
        &Bytes::new(&env),
        &0u32,
        &Address::generate(&env),
    );
    assert_eq!(fee_before, 10);

    // Owner modifies ONLY the per-lane fee for the same lane (10 → 20).
    config.fee_usd_cents = 20;
    client.apply_remote_chain_cfg_updates(&vec![&env, config]);

    let retrieved = client.get_remote_chain_config(&dest_chain);
    assert_eq!(
        retrieved.fee_usd_cents, 20,
        "lane fee must reflect the modification, not the initial value"
    );

    let FeeResponse { fee: fee_after, .. } = client.get_fee(
        &dest_chain,
        &Bytes::new(&env),
        &Bytes::new(&env),
        &0u32,
        &Address::generate(&env),
    );
    assert_eq!(
        fee_after, 20,
        "get_fee must return the modified per-lane fee"
    );
}

// REQ: "…without interacting with Chainlink Labs" — the per-lane fee setter is
// owner-gated (`require_owner` in apply_remote_chain_cfg_updates), where the
// owner is the verifier contract's own owner, not the protocol. This asserts a
// non-owner caller is rejected, mirroring `test_set_allowed_finality_config_is_owner_only`.
#[test]
fn test_apply_remote_chain_cfg_updates_is_owner_only() {
    let (env, client, ..) = setup();
    // Turn off mock_all_auths so the owner's require_auth() is not satisfied.
    env.mock_auths(&[]);
    let r = client
        .try_apply_remote_chain_cfg_updates(&vec![&env, default_remote_chain_config(&env, 12345)]);
    assert!(
        r.is_err(),
        "non-owner must be rejected from setting per-lane verifier fees"
    );
}

// REQ (Claim 3): adding/configuring a CCV's signer set is owner-gated
// (`require_owner` in `apply_signature_configs`, lib.rs:307). A non-owner must
// be rejected — mirroring `test_apply_remote_chain_cfg_updates_is_owner_only`.
// The args are intentionally empty so the only gate exercised is the auth check.
#[test]
fn test_apply_signature_configs_is_owner_only() {
    let (env, client, ..) = setup();
    // Turn off mock_all_auths so the owner's require_auth() is not satisfied.
    env.mock_auths(&[]);
    let r = client.try_apply_signature_configs(&vec![&env], &vec![&env]);
    assert!(
        r.is_err(),
        "non-owner must be rejected from configuring a CCV's signer set"
    );
}

#[test]
#[should_panic(expected = "Error(Contract, #48)")] // RemoteChainNotSupported
fn test_get_remote_chain_config_fails_when_not_configured() {
    let (_env, client, ..) = setup();

    client.get_remote_chain_config(&99999);
}

#[test]
#[should_panic(expected = "Error(Contract, #48)")] // RemoteChainNotSupported
fn test_get_fee_fails_when_chain_not_configured() {
    let (env, client, ..) = setup();

    client.get_fee(
        &99999,
        &Bytes::new(&env),
        &Bytes::new(&env),
        &0u32,
        &Address::generate(&env),
    );
}

// ============================================================
// Allowed Finality Config Tests (M-9 / INV-FIN-CCV-1/2)
//
// The CCV enforces the last layer of the FTF opt-in matrix at fee-quote time,
// mirroring EVM `BaseVerifier.getFee` → `FinalityCodec._ensureRequestedFinalityAllowed`.
// The policy is verifier-global (one u32), defaulting to WAIT_FOR_FINALITY (0).
// On instant-final Stellar as the source chain this gate is vacuous, but the
// behavior is kept for EVM parity and defense-in-depth vs the OnRamp (M-8).
// ============================================================

const FINALITY_DEST_CHAIN: u64 = 12345;
const WAIT_FOR_FINALITY: u32 = 0;
const WAIT_FOR_SAFE: u32 = 1 << 16; // 0x00010000

/// Helper: set up a verifier with `FINALITY_DEST_CHAIN` configured for `get_fee`.
fn setup_with_finality_chain() -> (Env, CommitteeVerifierContractClient<'static>, Address) {
    let (env, client, owner, ..) = setup();
    client.apply_remote_chain_cfg_updates(&vec![
        &env,
        default_remote_chain_config(&env, FINALITY_DEST_CHAIN),
    ]);
    (env, client, owner)
}

#[test]
fn test_get_allowed_finality_config_defaults_to_wait_for_finality() {
    let (_env, client, ..) = setup();
    // Unset → defaults to WAIT_FOR_FINALITY_FLAG (0), the most restrictive policy.
    assert_eq!(client.get_allowed_finality_config(), WAIT_FOR_FINALITY);
}

#[test]
fn test_get_fee_accepts_wait_for_finality_under_default_policy() {
    let (env, client, ..) = setup_with_finality_chain();
    // Default policy (0) always admits WAIT_FOR_FINALITY (0).
    let FeeResponse { fee, .. } = client.get_fee(
        &FINALITY_DEST_CHAIN,
        &Bytes::new(&env),
        &Bytes::new(&env),
        &0u32,
        &Address::generate(&env),
    );
    assert_eq!(fee, 10);
}

#[test]
#[should_panic(expected = "Error(Contract, #315)")] // InvalidRequestedFinality
fn test_get_fee_rejects_fast_finality_under_default_policy() {
    let (env, client, ..) = setup_with_finality_chain();
    // Default policy (0): a block-depth request (5) has no matching flag and
    // allowed_depth == 0 → rejected.
    client.get_fee(
        &FINALITY_DEST_CHAIN,
        &Bytes::new(&env),
        &Bytes::new(&env),
        &5u32,
        &Address::generate(&env),
    );
}

#[test]
#[should_panic(expected = "Error(Contract, #316)")] // RequestedFinalityCanOnlyHaveOneMode
fn test_get_fee_rejects_malformed_finality_two_modes() {
    let (env, client, ..) = setup_with_finality_chain();
    // A flag combined with a block depth is not a single mode → malformed.
    let malformed: u32 = WAIT_FOR_SAFE | 5;
    client.get_fee(
        &FINALITY_DEST_CHAIN,
        &Bytes::new(&env),
        &Bytes::new(&env),
        &malformed,
        &Address::generate(&env),
    );
}

#[test]
fn test_set_allowed_finality_config_allows_matching_flag_request() {
    let (env, client, _owner) = setup_with_finality_chain();
    // Owner permits the WAIT_FOR_SAFE flag.
    client.set_allowed_finality_config(&WAIT_FOR_SAFE);
    assert_eq!(client.get_allowed_finality_config(), WAIT_FOR_SAFE);
    // A request carrying that flag is now admitted.
    let FeeResponse { fee, .. } = client.get_fee(
        &FINALITY_DEST_CHAIN,
        &Bytes::new(&env),
        &Bytes::new(&env),
        &WAIT_FOR_SAFE,
        &Address::generate(&env),
    );
    assert_eq!(fee, 10);
}

#[test]
fn test_get_fee_allows_depth_meeting_allowed_minimum() {
    let (env, client, _owner) = setup_with_finality_chain();
    // Owner sets a minimum block depth of 10.
    client.set_allowed_finality_config(&10u32);
    // A request at exactly the minimum depth is admitted (>= allowed_depth).
    let FeeResponse { fee, .. } = client.get_fee(
        &FINALITY_DEST_CHAIN,
        &Bytes::new(&env),
        &Bytes::new(&env),
        &10u32,
        &Address::generate(&env),
    );
    assert_eq!(fee, 10);
}

#[test]
#[should_panic(expected = "Error(Contract, #315)")] // InvalidRequestedFinality
fn test_get_fee_rejects_depth_below_allowed_minimum() {
    let (env, client, _owner) = setup_with_finality_chain();
    // Owner sets a minimum block depth of 10; a request for depth 5 is rejected.
    client.set_allowed_finality_config(&10u32);
    client.get_fee(
        &FINALITY_DEST_CHAIN,
        &Bytes::new(&env),
        &Bytes::new(&env),
        &5u32,
        &Address::generate(&env),
    );
}

#[test]
fn test_set_allowed_finality_config_is_owner_only() {
    let (_env, client, ..) = setup();
    // Turn off mock_all_auths so the owner's require_auth() is not satisfied.
    _env.mock_auths(&[]);
    let r = client.try_set_allowed_finality_config(&WAIT_FOR_SAFE);
    assert!(r.is_err(), "non-owner must be rejected");
}

// ============================================================
// Storage Locations Tests
// ============================================================

#[test]
fn test_update_storage_locations() {
    let (env, client, _owner, ..) = setup();

    let new_locations = vec![
        &env,
        Bytes::from_slice(&env, b"location1"),
        Bytes::from_slice(&env, b"location2"),
    ];

    client.update_storage_locations(&new_locations);

    let stored = client.get_storage_locations();
    assert_eq!(stored.len(), 2);
}

#[test]
fn test_storage_locations_admin_two_step_transfer() {
    let (env, client, owner, ..) = setup();
    let new_admin = Address::generate(&env);

    assert_eq!(client.get_storage_locations_admin(), owner);

    client.transfer_storage_locations_admin(&new_admin);
    assert_eq!(
        client.get_pending_storage_loc_admin(),
        Some(new_admin.clone())
    );

    client.accept_storage_locations_admin();
    assert_eq!(client.get_storage_locations_admin(), new_admin);
    assert_eq!(client.get_pending_storage_loc_admin(), None);
}

// ============================================================
// Ownership Tests
// ============================================================

#[test]
fn test_transfer_ownership() {
    let (env, client, owner, ..) = setup();

    let new_owner = Address::generate(&env);
    client.transfer_ownership(&new_owner);
    env.as_contract(&client.address, || {
        assert_eq!(
            <CommitteeVerifierContract as common_authorization::Ownable>::get_pending_owner(&env),
            Some(new_owner.clone())
        );
        assert_eq!(
            <CommitteeVerifierContract as common_authorization::Ownable>::owner(&env),
            Some(owner.clone())
        );

        <CommitteeVerifierContract as common_authorization::Ownable>::cancel_ownership_transfer(
            &env,
        )
        .unwrap();
        assert_eq!(
            <CommitteeVerifierContract as common_authorization::Ownable>::get_pending_owner(&env),
            None
        );
    });

    client.transfer_ownership(&new_owner);
    client.accept_ownership();
    assert_eq!(client.owner(), Some(new_owner));
}

// ============================================================
// Forward to Verifier Tests
// ============================================================

#[test]
fn test_forward_to_verifier_passes_when_allowlist_not_enabled_for_chain() {
    let (env, client, _owner, ..) = setup();

    let dest_chain: u64 = 12345;
    configure_lane(&env, &client, dest_chain);
    let sender = Address::generate(&env);
    let message_id = BytesN::from_array(&env, &[0u8; 32]);
    let fee_token = Address::generate(&env);
    let verifier_args = Bytes::new(&env);

    client.forward_to_verifier(
        &dest_chain,
        &sender,
        &message_id,
        &fee_token,
        &0,
        &verifier_args,
    );
}

#[test]
#[should_panic(expected = "Error(Contract, #6)")] // CallerNotAuthorized
fn test_forward_to_verifier_fails_when_sender_not_in_allowlist() {
    let (env, client, owner, ..) = setup();

    let dest_chain: u64 = 12345;
    configure_lane(&env, &client, dest_chain);
    let sender = Address::generate(&env);
    let message_id = BytesN::from_array(&env, &[0u8; 32]);
    let fee_token = Address::generate(&env);
    let verifier_args = Bytes::new(&env);

    client.apply_allowlist_updates(
        &owner,
        &vec![
            &env,
            AllowListUpdate {
                dest_chain_selector: dest_chain,
                allowlist_enabled: true,
                added_allowlisted_senders: vec![&env],
                removed_allowlisted_senders: vec![&env],
            },
        ],
    );

    client.forward_to_verifier(
        &dest_chain,
        &sender,
        &message_id,
        &fee_token,
        &0,
        &verifier_args,
    );
}

// ============================================================
// Lane gating: router pause + OnRamp caller (EVM `BaseVerifier`), NONEVM-7323 / OZ L03
// ============================================================

fn try_forward(
    env: &Env,
    client: &CommitteeVerifierContractClient<'static>,
    dest_chain: u64,
    sender: &Address,
) -> Result<Result<Bytes, soroban_sdk::ConversionError>, Result<CCIPError, soroban_sdk::InvokeError>>
{
    client.try_forward_to_verifier(
        &dest_chain,
        sender,
        &BytesN::from_array(env, &[0u8; 32]),
        &Address::generate(env),
        &0,
        &Bytes::new(env),
    )
}

fn try_fee(
    env: &Env,
    client: &CommitteeVerifierContractClient<'static>,
    dest_chain: u64,
) -> Result<
    Result<crate::types::FeeResponse, soroban_sdk::ConversionError>,
    Result<CCIPError, soroban_sdk::InvokeError>,
> {
    client.try_get_fee(
        &dest_chain,
        &Bytes::new(env),
        &Bytes::new(env),
        &0u32,
        &Address::generate(env),
    )
}

/// Rewrites the lane's config with `router = None`, the EVM `address(0)` pause value.
fn pause_lane(env: &Env, client: &CommitteeVerifierContractClient<'static>, dest_chain: u64) {
    let mut cfg = client.get_remote_chain_config(&dest_chain);
    cfg.router = None;
    client.apply_remote_chain_cfg_updates(&vec![env, cfg]);
}

#[test]
fn test_forward_to_verifier_fails_when_chain_not_configured() {
    let (env, client, ..) = setup();
    assert_eq!(
        try_forward(&env, &client, 12345, &Address::generate(&env))
            .unwrap_err()
            .unwrap(),
        CCIPError::RemoteChainNotSupported
    );
}

#[test]
fn test_paused_lane_rejects_forward_and_fee() {
    let (env, client, ..) = setup();
    let dest_chain: u64 = 12345;
    configure_lane(&env, &client, dest_chain);
    pause_lane(&env, &client, dest_chain);

    // The getter still reports the stored (paused) config, as EVM's does.
    assert_eq!(client.get_remote_chain_config(&dest_chain).router, None);
    assert_eq!(
        try_forward(&env, &client, dest_chain, &Address::generate(&env))
            .unwrap_err()
            .unwrap(),
        CCIPError::RemoteChainNotSupported
    );
    assert_eq!(
        try_fee(&env, &client, dest_chain).unwrap_err().unwrap(),
        CCIPError::RemoteChainNotSupported
    );
}

#[test]
fn test_paused_lane_reopens_when_router_restored() {
    let (env, client, ..) = setup();
    let dest_chain: u64 = 12345;
    configure_lane(&env, &client, dest_chain);
    let router = client.get_remote_chain_config(&dest_chain).router;
    pause_lane(&env, &client, dest_chain);

    let mut cfg = client.get_remote_chain_config(&dest_chain);
    cfg.router = router;
    client.apply_remote_chain_cfg_updates(&vec![&env, cfg]);

    assert!(try_forward(&env, &client, dest_chain, &Address::generate(&env)).is_ok());
    assert!(try_fee(&env, &client, dest_chain).is_ok());
}

#[test]
fn test_paused_lane_checked_before_allowlist() {
    // EVM `_assertSenderIsAllowed` order: the router check reverts before the allowlist.
    let (env, client, owner, ..) = setup();
    let dest_chain: u64 = 12345;
    configure_lane(&env, &client, dest_chain);
    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(&env, dest_chain, true, vec![&env], vec![&env]),
    );
    pause_lane(&env, &client, dest_chain);

    assert_eq!(
        try_forward(&env, &client, dest_chain, &Address::generate(&env))
            .unwrap_err()
            .unwrap(),
        CCIPError::RemoteChainNotSupported
    );
}

#[test]
fn test_pausing_restricted_lane_keeps_allowlist_on_restore() {
    // EVM accepts `router = 0` with `allowlistEnabled = true`; pausing must not force the
    // allowlist off, or the lane would come back unrestricted.
    let (env, client, owner, ..) = setup();
    let dest_chain: u64 = 12345;
    configure_lane(&env, &client, dest_chain);
    let router = client.get_remote_chain_config(&dest_chain).router;
    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(&env, dest_chain, true, vec![&env], vec![&env]),
    );

    pause_lane(&env, &client, dest_chain);
    assert!(
        client
            .get_remote_chain_config(&dest_chain)
            .allowlist_enabled
    );

    let mut cfg = client.get_remote_chain_config(&dest_chain);
    cfg.router = router;
    client.apply_remote_chain_cfg_updates(&vec![&env, cfg]);
    assert_eq!(
        try_forward(&env, &client, dest_chain, &Address::generate(&env))
            .unwrap_err()
            .unwrap(),
        CCIPError::CallerNotAuthorized
    );
}

#[test]
fn test_pausing_one_lane_leaves_others_open() {
    let (env, client, ..) = setup();
    configure_lane(&env, &client, 111);
    configure_lane(&env, &client, 222);
    pause_lane(&env, &client, 111);

    assert!(try_forward(&env, &client, 222, &Address::generate(&env)).is_ok());
    assert!(try_fee(&env, &client, 222).is_ok());
}

#[test]
fn test_forward_to_verifier_accepts_configured_onramp_without_mocked_auth() {
    let (env, client, ..) = setup();
    let dest_chain: u64 = 12345;
    let onramp = configure_lane(&env, &client, dest_chain);

    // Enforce real auth: the OnRamp must pass purely as the direct invoker.
    env.set_auths(&[]);
    let blob = MockOnRampClient::new(&env, &onramp).forward(
        &client.address,
        &dest_chain,
        &Address::generate(&env),
    );
    assert_eq!(blob, Bytes::from_array(&env, &DEFAULT_VERIFIER_VERSION_TAG));
}

#[test]
fn test_forward_to_verifier_rejects_caller_that_is_not_the_onramp() {
    let (env, client, ..) = setup();
    let dest_chain: u64 = 12345;
    configure_lane(&env, &client, dest_chain);

    env.set_auths(&[]);
    // A direct (non-OnRamp) caller cannot produce the OnRamp's authorization.
    assert!(matches!(
        try_forward(&env, &client, dest_chain, &Address::generate(&env)),
        Err(Err(_))
    ));
}

#[test]
fn test_forward_to_verifier_rejects_onramp_of_another_lane() {
    let (env, client, ..) = setup();
    configure_lane(&env, &client, 111);
    let other_onramp = configure_lane(&env, &client, 222);

    env.set_auths(&[]);
    // The OnRamp registered for 222 is not the router's OnRamp for 111.
    assert!(MockOnRampClient::new(&env, &other_onramp)
        .try_forward(&client.address, &111, &Address::generate(&env))
        .is_err());
}

#[test]
fn test_forward_to_verifier_fails_when_router_has_no_onramp() {
    // EVM: `getOnRamp` returns address(0) for an unmapped destination, failing the
    // caller check with `CallerIsNotARampOnRouter`.
    let (env, client, ..) = setup();
    let dest_chain: u64 = 12345;
    let mut cfg = default_remote_chain_config(&env, dest_chain);
    cfg.router = Some(env.register(MockRouter, ()));
    client.apply_remote_chain_cfg_updates(&vec![&env, cfg]);

    assert_eq!(
        try_forward(&env, &client, dest_chain, &Address::generate(&env))
            .unwrap_err()
            .unwrap(),
        CCIPError::CallerIsNotRamp
    );
}

// ============================================================
// Allowlist Event Parity Tests (EVM `BaseVerifier._applyAllowlistUpdates`)
// ============================================================

/// True iff any of the event's topics is the symbol `name`.
fn event_has_topic(env: &Env, e: &soroban_sdk::xdr::ContractEvent, name: &str) -> bool {
    let soroban_sdk::xdr::ContractEventBody::V0(ref v0) = e.body;
    for t in v0.topics.iter() {
        let s: Symbol = t.clone().try_into_val(env).unwrap_or(Symbol::new(env, ""));
        if s == Symbol::new(env, name) {
            return true;
        }
    }
    false
}

/// Decode the event data map (`#[contractevent]` serializes the struct as a
/// `Map<Symbol, Val>` keyed by field name) and extract field `field` as `T`.
fn event_field<T: TryFromVal<Env, Val>>(
    env: &Env,
    e: &soroban_sdk::xdr::ContractEvent,
    field: &str,
) -> T {
    let soroban_sdk::xdr::ContractEventBody::V0(ref v0) = e.body;
    let val: Val = v0
        .data
        .clone()
        .try_into_val(env)
        .expect("event data ScVal to Val");
    let map = Map::<Symbol, Val>::try_from_val(env, &val).expect("event data map");
    let field_val = map
        .get(Symbol::new(env, field))
        .expect("event field present");
    T::try_from_val(env, &field_val).expect("event field type")
}

/// The `allowlist_enabled` payload of every `ccv_AllowListStateChanged` event from
/// `contract`, in emission order.
fn allowlist_state_changed_flags(env: &Env, contract: &Address) -> HostVec<bool> {
    env.events()
        .all()
        .filter_by_contract(contract)
        .events()
        .iter()
        .filter(|e| event_has_topic(env, e, "ccv_AllowListStateChanged"))
        .map(|e| event_field(env, e, "allowlist_enabled"))
        .collect()
}

/// The `sender` payload of every `name` event from `contract`, in emission order.
fn allowlist_senders(env: &Env, contract: &Address, name: &str) -> HostVec<Address> {
    env.events()
        .all()
        .filter_by_contract(contract)
        .events()
        .iter()
        .filter(|e| event_has_topic(env, e, name))
        .map(|e| event_field(env, e, "sender"))
        .collect()
}

fn stored_allowlist_entry(
    env: &Env,
    contract: &Address,
    dest_chain: u64,
) -> Option<AllowListEntry> {
    env.as_contract(contract, || {
        <CommitteeVerifierContract as AllowListable>::get_allowlist_entry(env, dest_chain)
    })
}

fn allowlist_update(
    env: &Env,
    dest_chain: u64,
    enabled: bool,
    adds: SorobanVec<Address>,
    removes: SorobanVec<Address>,
) -> SorobanVec<AllowListUpdate> {
    vec![
        env,
        AllowListUpdate {
            dest_chain_selector: dest_chain,
            allowlist_enabled: enabled,
            added_allowlisted_senders: adds,
            removed_allowlisted_senders: removes,
        },
    ]
}

#[test]
fn test_allowlist_adds_rejected_when_update_disables_enabled_chain() {
    // EVM parity (`BaseVerifier.InvalidAllowListRequest`): an update that disables
    // the allowlist must not carry additions.
    let (env, client, owner, ..) = setup();

    let dest_chain: u64 = 12345;
    let sender = Address::generate(&env);

    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(&env, dest_chain, true, vec![&env], vec![&env]),
    );

    let r = client.try_apply_allowlist_updates(
        &owner,
        &allowlist_update(
            &env,
            dest_chain,
            false,
            vec![&env, sender.clone()],
            vec![&env],
        ),
    );
    assert_eq!(r.unwrap_err().unwrap(), CCIPError::InvalidAllowListRequest);

    // State unchanged: still enabled, sender not listed.
    let entry = stored_allowlist_entry(&env, &client.address, dest_chain).unwrap();
    assert!(entry.allowlist_enabled);
    assert!(!entry.allowlist.contains(&sender));
}

#[test]
fn test_allowlist_adds_rejected_when_previously_disabled() {
    // EVM parity: an already-disabled chain has an entry, so the no-op skip does not
    // apply and the additions hit the `InvalidAllowListRequest` guard (as on EVM).
    let (env, client, owner, ..) = setup();

    let dest_chain: u64 = 12345;
    let sender = Address::generate(&env);

    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(&env, dest_chain, true, vec![&env], vec![&env]),
    );
    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(&env, dest_chain, false, vec![&env], vec![&env]),
    );

    let r = client.try_apply_allowlist_updates(
        &owner,
        &allowlist_update(
            &env,
            dest_chain,
            false,
            vec![&env, sender.clone()],
            vec![&env],
        ),
    );
    assert_eq!(r.unwrap_err().unwrap(), CCIPError::InvalidAllowListRequest);
}

#[test]
fn test_allowlist_state_changed_emitted_only_on_flip() {
    // EVM parity: `AllowListStateChanged` fires only when the flag actually changes.
    // `env.events()` reflects only the most recent top-level call, so assert the
    // per-update delta immediately after each call.
    let (env, client, owner, ..) = setup();

    let dest_chain: u64 = 12345;

    // First-time enable: an absent config reads as disabled, so this is a flip.
    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(&env, dest_chain, true, vec![&env], vec![&env]),
    );
    assert_eq!(allowlist_state_changed_flags(&env, &client.address), [true]);

    // Re-enable: no flip, no event.
    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(&env, dest_chain, true, vec![&env], vec![&env]),
    );
    assert!(allowlist_state_changed_flags(&env, &client.address).is_empty());

    // Disable: flip.
    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(&env, dest_chain, false, vec![&env], vec![&env]),
    );
    assert_eq!(
        allowlist_state_changed_flags(&env, &client.address),
        [false]
    );
}

#[test]
fn test_allowlist_sender_events_only_on_actual_change() {
    // EVM parity: per-sender Added/Removed events fire only when set membership
    // actually changes. `env.events()` reflects only the most recent top-level
    // call, so assert the per-update delta immediately after each call.
    let (env, client, owner, ..) = setup();

    let dest_chain: u64 = 12345;
    let a = Address::generate(&env);
    let b = Address::generate(&env);

    // Adds [a, a, b]: dedup → one Added event each for a and b.
    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(
            &env,
            dest_chain,
            true,
            vec![&env, a.clone(), a.clone(), b.clone()],
            vec![&env],
        ),
    );
    assert_eq!(
        allowlist_senders(&env, &client.address, "ccv_AllowListSendersAdded"),
        [a.clone(), b.clone()]
    );
    assert!(allowlist_senders(&env, &client.address, "ccv_AllowListSendersRemoved").is_empty());

    // Re-add [a]: no set change → no events.
    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(&env, dest_chain, true, vec![&env, a.clone()], vec![&env]),
    );
    assert!(allowlist_senders(&env, &client.address, "ccv_AllowListSendersAdded").is_empty());

    // Remove [a, missing]: one Removed event (a only).
    let missing = Address::generate(&env);
    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(
            &env,
            dest_chain,
            true,
            vec![&env],
            vec![&env, a.clone(), missing],
        ),
    );
    assert_eq!(
        allowlist_senders(&env, &client.address, "ccv_AllowListSendersRemoved"),
        core::slice::from_ref(&a)
    );

    // Remove [a] again: no-op → no events.
    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(&env, dest_chain, true, vec![&env], vec![&env, a.clone()]),
    );
    assert!(allowlist_senders(&env, &client.address, "ccv_AllowListSendersRemoved").is_empty());
}

#[test]
fn test_allowlist_disable_existing_entry_updates_flag() {
    // Audit regression: the enabled flag must be rewritten from the payload on every
    // update (EVM `_applyAllowlistUpdates`), not only when the entry is first created.
    let (env, client, owner, ..) = setup();

    let dest_chain: u64 = 12345;
    configure_lane(&env, &client, dest_chain);
    let sender = Address::generate(&env);
    let message_id = BytesN::from_array(&env, &[0u8; 32]);
    let fee_token = Address::generate(&env);
    let verifier_args = Bytes::new(&env);

    // Enable with an empty list: flag set, all senders blocked.
    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(&env, dest_chain, true, vec![&env], vec![&env]),
    );
    assert!(
        stored_allowlist_entry(&env, &client.address, dest_chain)
            .unwrap()
            .allowlist_enabled
    );
    assert_eq!(
        client
            .try_forward_to_verifier(
                &dest_chain,
                &sender,
                &message_id,
                &fee_token,
                &0,
                &verifier_args,
            )
            .unwrap_err()
            .unwrap(),
        CCIPError::CallerNotAuthorized
    );

    // Disable with empty adds/removes: the stored flag must flip and access reopen.
    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(&env, dest_chain, false, vec![&env], vec![&env]),
    );
    // `env.events()` reflects only the most recent top-level call, so read it
    // before the direct trait storage read below.
    assert_eq!(
        allowlist_state_changed_flags(&env, &client.address),
        [false]
    );
    assert!(
        !stored_allowlist_entry(&env, &client.address, dest_chain)
            .unwrap()
            .allowlist_enabled
    );

    client.forward_to_verifier(
        &dest_chain,
        &sender,
        &message_id,
        &fee_token,
        &0,
        &verifier_args,
    );

    // Re-enabling gates the chain again for the same non-member sender.
    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(&env, dest_chain, true, vec![&env], vec![&env]),
    );
    assert_eq!(allowlist_state_changed_flags(&env, &client.address), [true]);
    assert!(
        stored_allowlist_entry(&env, &client.address, dest_chain)
            .unwrap()
            .allowlist_enabled
    );
    assert_eq!(
        client
            .try_forward_to_verifier(
                &dest_chain,
                &sender,
                &message_id,
                &fee_token,
                &0,
                &verifier_args,
            )
            .unwrap_err()
            .unwrap(),
        CCIPError::CallerNotAuthorized
    );
}

#[test]
fn test_remote_chain_cfg_enable_drives_enforcement() {
    let (env, client, owner, ..) = setup();

    let dest_chain: u64 = 12345;
    let listed = Address::generate(&env);
    let unlisted = Address::generate(&env);
    let message_id = BytesN::from_array(&env, &[0u8; 32]);
    let fee_token = Address::generate(&env);
    let verifier_args = Bytes::new(&env);

    let mut remote_config = default_remote_chain_config(&env, dest_chain);
    remote_config.allowlist_enabled = true;
    client.apply_remote_chain_cfg_updates(&vec![&env, remote_config]);

    assert!(
        stored_allowlist_entry(&env, &client.address, dest_chain)
            .unwrap()
            .allowlist_enabled
    );
    assert!(
        client
            .get_remote_chain_config(&dest_chain)
            .allowlist_enabled
    );
    assert_eq!(
        client
            .try_forward_to_verifier(
                &dest_chain,
                &unlisted,
                &message_id,
                &fee_token,
                &0,
                &verifier_args,
            )
            .unwrap_err()
            .unwrap(),
        CCIPError::CallerNotAuthorized
    );

    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(
            &env,
            dest_chain,
            true,
            vec![&env, listed.clone()],
            vec![&env],
        ),
    );
    client.forward_to_verifier(
        &dest_chain,
        &listed,
        &message_id,
        &fee_token,
        &0,
        &verifier_args,
    );
}

#[test]
fn test_remote_chain_cfg_disable_reopens_lane() {
    let (env, client, owner, ..) = setup();

    let dest_chain: u64 = 12345;
    let listed = Address::generate(&env);
    let unlisted = Address::generate(&env);
    let message_id = BytesN::from_array(&env, &[0u8; 32]);
    let fee_token = Address::generate(&env);
    let verifier_args = Bytes::new(&env);

    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(
            &env,
            dest_chain,
            true,
            vec![&env, listed.clone()],
            vec![&env],
        ),
    );

    let mut remote_config = default_remote_chain_config(&env, dest_chain);
    remote_config.allowlist_enabled = false;
    client.apply_remote_chain_cfg_updates(&vec![&env, remote_config]);

    assert!(
        !stored_allowlist_entry(&env, &client.address, dest_chain)
            .unwrap()
            .allowlist_enabled
    );
    assert!(
        !client
            .get_remote_chain_config(&dest_chain)
            .allowlist_enabled
    );
    client.forward_to_verifier(
        &dest_chain,
        &unlisted,
        &message_id,
        &fee_token,
        &0,
        &verifier_args,
    );
}

#[test]
fn test_remote_chain_cfg_flag_keeps_existing_senders() {
    let (env, client, owner, ..) = setup();

    let dest_chain: u64 = 12345;
    let listed = Address::generate(&env);
    let unlisted = Address::generate(&env);
    let message_id = BytesN::from_array(&env, &[0u8; 32]);
    let fee_token = Address::generate(&env);
    let verifier_args = Bytes::new(&env);

    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(
            &env,
            dest_chain,
            true,
            vec![&env, listed.clone()],
            vec![&env],
        ),
    );

    let mut remote_config = default_remote_chain_config(&env, dest_chain);
    remote_config.allowlist_enabled = false;
    client.apply_remote_chain_cfg_updates(&vec![&env, remote_config.clone()]);

    remote_config.allowlist_enabled = true;
    client.apply_remote_chain_cfg_updates(&vec![&env, remote_config]);

    assert_eq!(
        stored_allowlist_entry(&env, &client.address, dest_chain)
            .unwrap()
            .allowlist
            .len(),
        1
    );
    client.forward_to_verifier(
        &dest_chain,
        &listed,
        &message_id,
        &fee_token,
        &0,
        &verifier_args,
    );
    assert_eq!(
        client
            .try_forward_to_verifier(
                &dest_chain,
                &unlisted,
                &message_id,
                &fee_token,
                &0,
                &verifier_args,
            )
            .unwrap_err()
            .unwrap(),
        CCIPError::CallerNotAuthorized
    );
}

#[test]
fn test_allowlist_removal_only_update_applies_on_disabled_chain() {
    // EVM applies removals regardless of the enabled flag (BaseVerifier.sol:264-270),
    // so a removal-only update on a disabled chain must not error.
    let (env, client, owner, ..) = setup();
    let dest_chain: u64 = 12345;
    let sender = Address::generate(&env);

    client.apply_allowlist_updates(
        &owner,
        &vec![
            &env,
            AllowListUpdate {
                dest_chain_selector: dest_chain,
                allowlist_enabled: true,
                added_allowlisted_senders: vec![&env, sender.clone()],
                removed_allowlisted_senders: vec![&env],
            },
        ],
    );
    client.apply_allowlist_updates(
        &owner,
        &vec![
            &env,
            AllowListUpdate {
                dest_chain_selector: dest_chain,
                allowlist_enabled: false,
                added_allowlisted_senders: vec![&env],
                removed_allowlisted_senders: vec![&env],
            },
        ],
    );

    client.apply_allowlist_updates(
        &owner,
        &vec![
            &env,
            AllowListUpdate {
                dest_chain_selector: dest_chain,
                allowlist_enabled: false,
                added_allowlisted_senders: vec![&env],
                removed_allowlisted_senders: vec![&env, sender.clone()],
            },
        ],
    );

    let entry = stored_allowlist_entry(&env, &client.address, dest_chain).unwrap();
    assert!(!entry.allowlist_enabled);
    assert!(!entry.allowlist.contains(&sender));
}

#[test]
fn test_allowlist_disable_never_set_chain_is_noop() {
    // EVM parity: disabling a chain with no prior entry is a silent no-op — no
    // state change, nothing persisted.
    let (env, client, owner, ..) = setup();

    client.apply_allowlist_updates(
        &owner,
        &vec![
            &env,
            AllowListUpdate {
                dest_chain_selector: 12345,
                allowlist_enabled: false,
                added_allowlisted_senders: vec![&env],
                removed_allowlisted_senders: vec![&env],
            },
        ],
    );

    assert!(stored_allowlist_entry(&env, &client.address, 12345).is_none());
}

#[test]
fn test_allowlist_admin_can_apply_updates() {
    // EVM parity (`CommitteeVerifier.applyAllowlistUpdates`): the configured
    // allowlistAdmin may manage the allowlist alongside the owner.
    let (env, client, owner, ..) = setup();

    let admin = Address::generate(&env);
    client.set_dynamic_config(&DynamicConfig {
        fee_aggregator: None,
        allowlist_admin: Some(admin.clone()),
    });

    let dest_chain: u64 = 12345;
    client.apply_allowlist_updates(
        &admin,
        &allowlist_update(&env, dest_chain, true, vec![&env], vec![&env]),
    );
    assert!(
        stored_allowlist_entry(&env, &client.address, dest_chain)
            .unwrap()
            .allowlist_enabled
    );

    // The owner keeps working with an admin configured.
    client.apply_allowlist_updates(
        &owner,
        &allowlist_update(&env, dest_chain, false, vec![&env], vec![&env]),
    );
    assert!(
        !stored_allowlist_entry(&env, &client.address, dest_chain)
            .unwrap()
            .allowlist_enabled
    );
}

#[test]
fn test_apply_allowlist_updates_rejects_unauthorized_caller() {
    // Neither owner nor admin: rejected before any auth check, no state change.
    let (env, client, _owner, ..) = setup();

    let admin = Address::generate(&env);
    client.set_dynamic_config(&DynamicConfig {
        fee_aggregator: None,
        allowlist_admin: Some(admin),
    });

    let stranger = Address::generate(&env);
    let r = client.try_apply_allowlist_updates(
        &stranger,
        &allowlist_update(&env, 12345, true, vec![&env], vec![&env]),
    );
    assert_eq!(r.unwrap_err().unwrap(), CCIPError::CallerNotAuthorized);
    assert!(stored_allowlist_entry(&env, &client.address, 12345).is_none());
}

// ============================================================
// Verify Message Tests
// ============================================================

#[test]
#[should_panic(expected = "Error(Contract, #20)")] // InvalidVerifierResults
fn test_verify_message_fails_when_verifier_results_too_short() {
    let (env, client, ..) = setup();

    let source_chain: u64 = 1;
    let message_hash = BytesN::from_array(&env, &[0u8; 32]);
    let short_results = Bytes::from_slice(&env, &[0xe9, 0xa0]); // Only 2 bytes, need at least 6

    client.verify_message(&source_chain, &message_hash, &short_results);
}

/// Legacy CommitteeVerifier 1.7.x tag — used to test init + blob tag mismatch vs default 2.0.
const VERSION_TAG_LEGACY_V1_7: [u8; 4] = [0x49, 0xff, 0x34, 0xed];

#[test]
fn test_verify_message_accepts_alternate_initialized_version_tag() {
    let (env, client, _owner, ..) = setup_with_version_tag(&VERSION_TAG_LEGACY_V1_7);

    let source_chain: u64 = 400;
    let pairs = sorted_signers_from_seeds(&[29, 31, 37]);
    let signers = signers_to_soroban_vec(&env, &pairs);
    let cfg = SignatureQuorumConfig {
        source_chain_selector: source_chain,
        threshold: 2,
        signers,
    };
    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);

    let message_hash = BytesN::from_array(&env, &[0xabu8; 32]);
    let signed_hash = keccak_signed_hash_with_tag(&env, &VERSION_TAG_LEGACY_V1_7, &message_hash);
    let signed_bytes: [u8; 32] = signed_hash.to_array();

    let wire_subset = [pairs[0].clone(), pairs[1].clone()];
    let sig_payload = signature_payload_valid(&wire_subset, &signed_bytes);
    let verifier_results =
        build_verifier_results_with_tag(&env, &VERSION_TAG_LEGACY_V1_7, &sig_payload);

    client.verify_message(&source_chain, &message_hash, &verifier_results);
}

#[test]
#[should_panic(expected = "Error(Contract, #19)")] // SourceNotConfigured
fn test_verify_message_fails_when_source_chain_not_configured() {
    let (env, client, ..) = setup();

    let source_chain: u64 = 99999; // Not configured
    let message_hash = BytesN::from_array(&env, &[0u8; 32]);
    // Correct version + sig len (0, 0) + no signatures - will fail at validate_signatures
    let verifier_results = Bytes::from_slice(
        &env,
        &[
            DEFAULT_VERIFIER_VERSION_TAG[0],
            DEFAULT_VERIFIER_VERSION_TAG[1],
            DEFAULT_VERIFIER_VERSION_TAG[2],
            DEFAULT_VERIFIER_VERSION_TAG[3],
            0x00,
            0x00,
        ],
    );

    client.verify_message(&source_chain, &message_hash, &verifier_results);
}

// ============================================================
// SignatureQuorum — config management
// ============================================================

#[test]
fn test_apply_signature_configs_and_get() {
    let (env, client, _owner, ..) = setup();

    let source_chain: u64 = 100;
    let pairs = sorted_signers_from_seeds(&[3, 7, 11]);
    let signers = signers_to_soroban_vec(&env, &pairs);
    let cfg = SignatureQuorumConfig {
        source_chain_selector: source_chain,
        threshold: 2,
        signers: signers.clone(),
    };

    client.apply_signature_configs(&vec![&env], &vec![&env, cfg.clone()]);

    let got = client.get_signature_config(&source_chain);
    assert_eq!(got.source_chain_selector, source_chain);
    assert_eq!(got.threshold, 2);
    assert_eq!(got.signers.len(), 3);
    for i in 0..3 {
        assert_eq!(got.signers.get(i).unwrap(), signers.get(i).unwrap());
    }
}

#[test]
#[should_panic(expected = "Error(Contract, #19)")] // SourceSignersNotConfigured
fn test_apply_signature_configs_remove() {
    let (env, client, _owner, ..) = setup();

    let source_chain: u64 = 101;
    let pairs = sorted_signers_from_seeds(&[5, 9, 13]);
    let cfg = SignatureQuorumConfig {
        source_chain_selector: source_chain,
        threshold: 2,
        signers: signers_to_soroban_vec(&env, &pairs),
    };

    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);
    client.apply_signature_configs(&vec![&env, source_chain], &vec![&env]);

    client.get_signature_config(&source_chain);
}

#[test]
#[should_panic(expected = "Error(Contract, #17)")] // InvalidSignatureThreshold
fn test_apply_signature_configs_rejects_zero_threshold() {
    let (env, client, _owner, ..) = setup();

    let pairs = sorted_signers_from_seeds(&[17, 19]);
    let cfg = SignatureQuorumConfig {
        source_chain_selector: 300,
        threshold: 0,
        signers: signers_to_soroban_vec(&env, &pairs),
    };

    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);
}

#[test]
#[should_panic(expected = "Error(Contract, #17)")] // InvalidSignatureThreshold
fn test_apply_signature_configs_rejects_threshold_exceeding_signers() {
    let (env, client, _owner, ..) = setup();

    let pairs = sorted_signers_from_seeds(&[21, 23]);
    let cfg = SignatureQuorumConfig {
        source_chain_selector: 301,
        threshold: 3,
        signers: signers_to_soroban_vec(&env, &pairs),
    };

    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);
}

#[test]
#[should_panic(expected = "Error(Contract, #66)")] // DuplicateOnchainPublicKey
fn test_apply_signature_configs_rejects_duplicate_signers() {
    let (env, client, _owner, ..) = setup();

    let mut pk = [0u8; 32];
    pk[12..].fill(7);
    let pk = BytesN::from_array(&env, &pk);
    let mut signers = SorobanVec::new(&env);
    signers.push_back(pk.clone());
    signers.push_back(pk);

    let cfg = SignatureQuorumConfig {
        source_chain_selector: 302,
        threshold: 1,
        signers,
    };

    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);
}

#[test]
#[should_panic(expected = "Error(Contract, #67)")] // InvalidSignerOrder
fn test_apply_signature_configs_rejects_unordered_signers() {
    let (env, client, _owner, ..) = setup();

    let mut hi = [0u8; 32];
    hi[12..].fill(0xFF);
    let mut lo = [0u8; 32];
    lo[12..].fill(0x07);
    let mut signers = SorobanVec::new(&env);
    signers.push_back(BytesN::from_array(&env, &hi));
    signers.push_back(BytesN::from_array(&env, &lo));

    let cfg = SignatureQuorumConfig {
        source_chain_selector: 303,
        threshold: 1,
        signers,
    };

    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);
}

#[test]
#[should_panic(expected = "Error(Contract, #18)")] // InvalidSignaturePubkey
fn test_apply_signature_configs_rejects_non_padded_signer() {
    let (env, client, _owner, ..) = setup();

    // Right-padded encoding of the last signer: sorts ascending, but recovery
    // only ever yields left-zero-padded identities, so it can never match.
    let pairs = sorted_signers_from_seeds(&[21, 23]);
    let mut signers = SorobanVec::new(&env);
    for (i, (_, addr)) in pairs.iter().enumerate() {
        let mut entry = *addr;
        if i == pairs.len() - 1 {
            entry = [0u8; 32];
            entry[..20].copy_from_slice(&addr[12..]);
        }
        signers.push_back(BytesN::from_array(&env, &entry));
    }

    let cfg = SignatureQuorumConfig {
        source_chain_selector: 304,
        threshold: 2,
        signers,
    };

    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);
}

#[test]
#[should_panic(expected = "Error(Contract, #18)")] // InvalidSignaturePubkey
fn test_apply_signature_configs_rejects_zero_signer() {
    let (env, client, _owner, ..) = setup();

    // All-zero sorts first, so ordering checks pass; EVM parity rejects it
    // (SignatureQuorumValidator.sol SignerCannotBeZeroAddress).
    let pairs = sorted_signers_from_seeds(&[21, 23]);
    let mut signers = SorobanVec::new(&env);
    signers.push_back(BytesN::from_array(&env, &[0u8; 32]));
    for (_, addr) in pairs.iter() {
        signers.push_back(BytesN::from_array(&env, addr));
    }

    let cfg = SignatureQuorumConfig {
        source_chain_selector: 305,
        threshold: 2,
        signers,
    };

    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);
}

// ============================================================
// SignatureQuorum — verify_message (Ed25519 quorum)
// ============================================================

#[test]
fn test_verify_message_with_valid_signatures() {
    let (env, client, _owner, ..) = setup();

    let source_chain: u64 = 400;
    let pairs = sorted_signers_from_seeds(&[29, 31, 37]);
    let signers = signers_to_soroban_vec(&env, &pairs);
    let cfg = SignatureQuorumConfig {
        source_chain_selector: source_chain,
        threshold: 2,
        signers,
    };
    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);

    let message_hash = BytesN::from_array(&env, &[0xabu8; 32]);
    let signed_hash = keccak_signed_hash(&env, &message_hash);
    let signed_bytes: [u8; 32] = signed_hash.to_array();

    let wire_subset = [pairs[0].clone(), pairs[1].clone()];
    let sig_payload = signature_payload_valid(&wire_subset, &signed_bytes);
    let verifier_results = build_verifier_results(&env, &sig_payload);

    client.verify_message(&source_chain, &message_hash, &verifier_results);
}

#[test]
#[should_panic(expected = "Error(Contract, #71)")] // ThresholdNotMet
fn test_verify_message_fails_below_threshold() {
    let (env, client, _owner, ..) = setup();

    let source_chain: u64 = 401;
    let pairs = sorted_signers_from_seeds(&[41, 43, 47]);
    let cfg = SignatureQuorumConfig {
        source_chain_selector: source_chain,
        threshold: 2,
        signers: signers_to_soroban_vec(&env, &pairs),
    };
    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);

    let message_hash = BytesN::from_array(&env, &[0xcd_u8; 32]);
    let signed_hash = keccak_signed_hash(&env, &message_hash);
    let signed_bytes: [u8; 32] = signed_hash.to_array();

    let wire_subset = [pairs[0].clone()];
    let sig_payload = signature_payload_valid(&wire_subset, &signed_bytes);
    let verifier_results = build_verifier_results(&env, &sig_payload);

    client.verify_message(&source_chain, &message_hash, &verifier_results);
}

#[test]
#[should_panic(expected = "Error(Contract, #70)")] // OutOfOrderSignatures
fn test_verify_message_fails_with_out_of_order_signatures() {
    let (env, client, _owner, ..) = setup();

    let source_chain: u64 = 402;
    let pairs = sorted_signers_from_seeds(&[53, 59, 61]);
    let cfg = SignatureQuorumConfig {
        source_chain_selector: source_chain,
        threshold: 2,
        signers: signers_to_soroban_vec(&env, &pairs),
    };
    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);

    let message_hash = BytesN::from_array(&env, &[0x11u8; 32]);
    let signed_hash = keccak_signed_hash(&env, &message_hash);
    let signed_bytes: [u8; 32] = signed_hash.to_array();

    // Wire order: larger pubkey first (descending) — violates strictly ascending requirement.
    let wire_desc = [pairs[2].clone(), pairs[0].clone()];
    let sig_payload = signature_payload_valid(&wire_desc, &signed_bytes);
    let verifier_results = build_verifier_results(&env, &sig_payload);

    client.verify_message(&source_chain, &message_hash, &verifier_results);
}

#[test]
#[should_panic(expected = "Error(Contract, #70)")] // OutOfOrderSignatures
fn test_verify_message_fails_with_duplicate_signatures() {
    let (env, client, _owner, ..) = setup();

    let source_chain: u64 = 403;
    let pairs = sorted_signers_from_seeds(&[67, 71, 73]);
    let cfg = SignatureQuorumConfig {
        source_chain_selector: source_chain,
        threshold: 2,
        signers: signers_to_soroban_vec(&env, &pairs),
    };
    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);

    let message_hash = BytesN::from_array(&env, &[0x22u8; 32]);
    let signed_hash = keccak_signed_hash(&env, &message_hash);
    let signed_bytes: [u8; 32] = signed_hash.to_array();

    let p0 = pairs[0].clone();
    let wire_dup = [p0.clone(), p0];
    let sig_payload = signature_payload_valid(&wire_dup, &signed_bytes);
    let verifier_results = build_verifier_results(&env, &sig_payload);

    client.verify_message(&source_chain, &message_hash, &verifier_results);
}

#[test]
#[should_panic(expected = "Error(Contract, #72)")] // UnexpectedSigner
fn test_verify_message_fails_with_unknown_signer() {
    let (env, client, _owner, ..) = setup();

    let source_chain: u64 = 404;
    let pairs = sorted_signers_from_seeds(&[79, 83, 89]);
    let cfg = SignatureQuorumConfig {
        source_chain_selector: source_chain,
        threshold: 1,
        signers: signers_to_soroban_vec(&env, &pairs),
    };
    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);

    let outsider = sorted_signers_from_seeds(&[97]);
    let message_hash = BytesN::from_array(&env, &[0x33u8; 32]);
    let signed_hash = keccak_signed_hash(&env, &message_hash);
    let signed_bytes: [u8; 32] = signed_hash.to_array();

    let wire = [outsider[0].clone()];
    let sig_payload = signature_payload_valid(&wire, &signed_bytes);
    let verifier_results = build_verifier_results(&env, &sig_payload);

    client.verify_message(&source_chain, &message_hash, &verifier_results);
}

#[test]
fn test_verify_message_ignores_extra_signers_beyond_threshold() {
    // EVM SignatureQuorumValidator parity: only the first `threshold`
    // signatures are validated, so a rotation-skew extra signer sorting
    // beyond the window must not reject an otherwise-quorate result.
    let (env, client, _owner, ..) = setup();

    let source_chain: u64 = 406;
    // 4 signers sorted by address; the on-chain set drops the largest.
    let pairs = sorted_signers_from_seeds(&[151, 157, 163, 167]);
    let mut onchain = pairs.clone();
    onchain.pop();
    let cfg = SignatureQuorumConfig {
        source_chain_selector: source_chain,
        threshold: 2,
        signers: signers_to_soroban_vec(&env, &onchain),
    };
    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);

    let message_hash = BytesN::from_array(&env, &[0x44u8; 32]);
    let signed_hash = keccak_signed_hash(&env, &message_hash);
    let signed_bytes: [u8; 32] = signed_hash.to_array();

    // Aggregator sends all four; the extra signer sorts last, beyond the window.
    let wire = [
        pairs[0].clone(),
        pairs[1].clone(),
        pairs[2].clone(),
        pairs[3].clone(),
    ];
    let sig_payload = signature_payload_valid(&wire, &signed_bytes);
    let verifier_results = build_verifier_results(&env, &sig_payload);

    client.verify_message(&source_chain, &message_hash, &verifier_results);
}

#[test]
#[should_panic(expected = "Error(Contract, #72)")] // UnexpectedSigner
fn test_verify_message_fails_with_extra_signer_inside_threshold_window() {
    // EVM parity is positional, not skip-and-continue: an out-of-set signer
    // among the first `threshold` signatures still rejects the result.
    let (env, client, _owner, ..) = setup();

    let source_chain: u64 = 407;
    // 4 signers sorted by address; the on-chain set drops the smallest.
    let pairs = sorted_signers_from_seeds(&[173, 179, 181, 191]);
    let mut onchain = pairs.clone();
    onchain.remove(0);
    let cfg = SignatureQuorumConfig {
        source_chain_selector: source_chain,
        threshold: 2,
        signers: signers_to_soroban_vec(&env, &onchain),
    };
    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);

    let message_hash = BytesN::from_array(&env, &[0x55u8; 32]);
    let signed_hash = keccak_signed_hash(&env, &message_hash);
    let signed_bytes: [u8; 32] = signed_hash.to_array();

    // The extra signer sorts first, inside the first-threshold window.
    let wire = [
        pairs[0].clone(),
        pairs[1].clone(),
        pairs[2].clone(),
        pairs[3].clone(),
    ];
    let sig_payload = signature_payload_valid(&wire, &signed_bytes);
    let verifier_results = build_verifier_results(&env, &sig_payload);

    client.verify_message(&source_chain, &message_hash, &verifier_results);
}

#[test]
#[should_panic]
fn test_verify_message_fails_with_invalid_signature() {
    let (env, client, _owner, ..) = setup();

    let source_chain: u64 = 405;
    let pairs = sorted_signers_from_seeds(&[101, 103, 107]);
    let cfg = SignatureQuorumConfig {
        source_chain_selector: source_chain,
        threshold: 1,
        signers: signers_to_soroban_vec(&env, &pairs),
    };
    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);

    let message_hash = BytesN::from_array(&env, &[0x44u8; 32]);
    // Bogus 64-byte compact signature — will recover a wrong/invalid address
    let mut sig_payload = HostVec::with_capacity(64);
    sig_payload.extend_from_slice(&[0xEEu8; 64]);

    let verifier_results = build_verifier_results(&env, &sig_payload);
    client.verify_message(&source_chain, &message_hash, &verifier_results);
}

#[test]
#[should_panic(expected = "Error(Contract, #14)")] // InvalidSignatureLength
fn test_verify_message_fails_with_malformed_payload() {
    let (env, client, _owner, ..) = setup();

    let source_chain: u64 = 406;
    let pairs = sorted_signers_from_seeds(&[109, 113]);
    let cfg = SignatureQuorumConfig {
        source_chain_selector: source_chain,
        threshold: 1,
        signers: signers_to_soroban_vec(&env, &pairs),
    };
    client.apply_signature_configs(&vec![&env], &vec![&env, cfg]);

    let message_hash = BytesN::from_array(&env, &[0x55u8; 32]);
    let signed_hash = keccak_signed_hash(&env, &message_hash);
    let signed_bytes: [u8; 32] = signed_hash.to_array();

    let mut sig_payload = signature_payload_valid(&[pairs[0].clone()], &signed_bytes);
    sig_payload.truncate(63); // not a multiple of 64

    let verifier_results = build_verifier_results(&env, &sig_payload);
    client.verify_message(&source_chain, &message_hash, &verifier_results);
}

// ============================================================
// Withdraw Fee Tokens (EVM FeeTokenHandler parity)
// ============================================================

#[test]
fn test_withdraw_fee_tokens_transfers_balance() {
    let (env, client, ..) = setup();

    let fee_aggregator = client
        .get_dynamic_config()
        .fee_aggregator
        .expect("fee aggregator");

    let token_admin = Address::generate(&env);
    let token_contract = env.register_stellar_asset_contract_v2(token_admin.clone());
    let token_address = token_contract.address();
    let sac_client = token::StellarAssetClient::new(&env, &token_address);
    let token_client = token::Client::new(&env, &token_address);

    sac_client.mint(&client.address, &1000);
    assert_eq!(token_client.balance(&client.address), 1000);

    client.withdraw_fee_tokens(&vec![&env, token_address.clone()]);

    assert_eq!(token_client.balance(&client.address), 0);
    assert_eq!(token_client.balance(&fee_aggregator), 1000);
}

#[test]
#[should_panic(expected = "Error(Contract, #803)")]
fn test_withdraw_fee_tokens_reverts_without_fee_aggregator() {
    let env = Env::default();
    env.mock_all_auths();

    let owner = Address::generate(&env);
    let storage_locations: SorobanVec<Bytes> = vec![&env];

    let rmn_proxy = register_rmn_proxy(&env, &owner);

    let dynamic_config = DynamicConfig {
        fee_aggregator: None,
        allowlist_admin: None,
    };
    let tag = BytesN::from_array(&env, &DEFAULT_VERIFIER_VERSION_TAG);
    let contract_id = env.register(
        CommitteeVerifierContract,
        (
            &owner,
            &dynamic_config,
            &storage_locations,
            &rmn_proxy,
            &tag,
        ),
    );
    let client = CommitteeVerifierContractClient::new(&env, &contract_id);

    let token_admin = Address::generate(&env);
    let token_contract = env.register_stellar_asset_contract_v2(token_admin.clone());
    let token_address = token_contract.address();
    let sac_client = token::StellarAssetClient::new(&env, &token_address);
    sac_client.mint(&client.address, &100);

    client.withdraw_fee_tokens(&vec![&env, token_address]);
}

// ============================================================
// Upgrade tests (shared `common_authorization::Upgradeable` opt-in)
// ============================================================

// Reuse the checked-in data-feeds fixture that exposes `peek() -> u32`.
// CommitteeVerifier has no `peek`, so a successful `peek` at the CV address
// after `upgrade` proves the executable was swapped in place. No `stellar` CLI
// in this env, so we reuse this fixture instead of adding one.
const UPGRADE_TARGET_WASM: &[u8] =
    include_bytes!("../../../data-feeds/data-feeds-common/test_fixtures/upgrade_target.wasm");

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
    let (env, client, _owner, _rmn_proxy, _storage_locations) = setup();

    // `setup` mocked all auths, so `require_owner` -> `owner.require_auth()` passes.
    let hash = env.deployer().upload_contract_wasm(UPGRADE_TARGET_WASM);
    client.upgrade(&hash);

    // The Upgraded event carries the new Wasm hash.
    assert_eq!(upgraded_event_hash(&env, &client.address), hash);

    // CommitteeVerifier has no `peek`; the fixture does. A successful `peek` at
    // the CV address proves the executable was swapped in place. Instance
    // storage is preserved by `update_current_contract_wasm` (host guarantee),
    // and the CV never wrote the fixture's "slot" key, so peek reads back 0.
    let peeked: u32 = env.invoke_contract(
        &client.address,
        &symbol_short!("peek"),
        SorobanVec::<Val>::new(&env),
    );
    assert_eq!(
        peeked, 0,
        "fixture peek must run at the committee verifier address after upgrade"
    );
}

#[test]
#[should_panic(expected = "Error(Auth, InvalidAction)")]
fn test_upgrade_by_non_owner_rejected() {
    let env = Env::default();
    // No `mock_all_auths`: nobody is authorized, so `require_owner` ->
    // `owner.require_auth()` fails. Registering with constructors needs no auth,
    // so the contract is set up with the owner stored.

    let owner = Address::generate(&env);
    let storage_locations: SorobanVec<Bytes> = vec![&env];

    let rmn_proxy = register_rmn_proxy(&env, &owner);

    let dynamic_config = default_dynamic_config(&env);
    let tag = BytesN::from_array(&env, &DEFAULT_VERIFIER_VERSION_TAG);
    let contract_id = env.register(
        CommitteeVerifierContract,
        (
            &owner,
            &dynamic_config,
            &storage_locations,
            &rmn_proxy,
            &tag,
        ),
    );
    let client = CommitteeVerifierContractClient::new(&env, &contract_id);

    let hash = env.deployer().upload_contract_wasm(UPGRADE_TARGET_WASM);
    // Caller is not the owner and the owner does not authorize -> reject before
    // the executable is touched.
    client.upgrade(&hash);
}

// ============================================================
// RMN curse checks (global + lane) — NONEVM-7322 / OZ L02
// ============================================================

/// EVM `GLOBAL_CURSE_SUBJECT = 0x01000000000000000000000000000001`.
const GLOBAL_CURSE_SUBJECT: [u8; 16] = [
    0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01,
];

/// 16-byte RMN subject for a chain selector (selector in the low 8 bytes), exactly as
/// `CurseCheckable::require_chain_not_cursed` constructs it.
fn rmn_subject(env: &Env, chain_selector: u64) -> BytesN<16> {
    let mut subject = [0u8; 16];
    subject[8..16].copy_from_slice(&chain_selector.to_be_bytes());
    BytesN::from_array(env, &subject)
}

/// Curse `subject` on the RMN Remote behind `rmn_proxy`.
fn curse_subject(env: &Env, rmn_proxy: &Address, owner: &Address, subject: BytesN<16>) {
    let rmn_remote = rmn_proxy::RmnProxyContractClient::new(env, rmn_proxy).get_rmn();
    rmn_remote::RmnRemoteContractClient::new(env, &rmn_remote).curse(owner, &vec![env, subject]);
}

fn call_forward_to_verifier(
    env: &Env,
    client: &CommitteeVerifierContractClient<'static>,
    dest_chain: u64,
) {
    client.forward_to_verifier(
        &dest_chain,
        &Address::generate(env),
        &BytesN::from_array(env, &[0u8; 32]),
        &Address::generate(env),
        &0,
        &Bytes::new(env),
    );
}

/// Configure a 2-of-3 quorum for `source_chain` and return `(message_hash, verifier_results)`
/// that pass `verify_message` absent any curse, so a curse is the only possible failure reason.
fn valid_verify_inputs(
    env: &Env,
    client: &CommitteeVerifierContractClient<'static>,
    source_chain: u64,
) -> (BytesN<32>, Bytes) {
    let pairs = sorted_signers_from_seeds(&[29, 31, 37]);
    let signers = signers_to_soroban_vec(env, &pairs);
    let cfg = SignatureQuorumConfig {
        source_chain_selector: source_chain,
        threshold: 2,
        signers,
    };
    client.apply_signature_configs(&vec![env], &vec![env, cfg]);

    let message_hash = BytesN::from_array(env, &[0xabu8; 32]);
    let signed_hash = keccak_signed_hash(env, &message_hash);
    let signed_bytes: [u8; 32] = signed_hash.to_array();
    let wire_subset = [pairs[0].clone(), pairs[1].clone()];
    let sig_payload = signature_payload_valid(&wire_subset, &signed_bytes);
    (message_hash, build_verifier_results(env, &sig_payload))
}

#[test]
#[should_panic(expected = "Error(Contract, #47)")] // CursedByRMN
fn test_forward_to_verifier_reverts_when_dest_chain_cursed() {
    let (env, client, owner, rmn_proxy, _) = setup();
    let dest_chain: u64 = 12345;
    curse_subject(&env, &rmn_proxy, &owner, rmn_subject(&env, dest_chain));
    call_forward_to_verifier(&env, &client, dest_chain);
}

#[test]
#[should_panic(expected = "Error(Contract, #47)")] // CursedByRMN
fn test_forward_to_verifier_reverts_when_globally_cursed() {
    let (env, client, owner, rmn_proxy, _) = setup();
    curse_subject(
        &env,
        &rmn_proxy,
        &owner,
        BytesN::from_array(&env, &GLOBAL_CURSE_SUBJECT),
    );
    call_forward_to_verifier(&env, &client, 12345);
}

#[test]
fn test_forward_to_verifier_passes_when_other_chain_cursed() {
    let (env, client, owner, rmn_proxy, _) = setup();
    curse_subject(&env, &rmn_proxy, &owner, rmn_subject(&env, 99999));
    call_forward_to_verifier(&env, &client, 12345);
}

#[test]
#[should_panic(expected = "Error(Contract, #47)")] // CursedByRMN
fn test_verify_message_reverts_when_source_chain_cursed() {
    let (env, client, owner, rmn_proxy, _) = setup();
    let source_chain: u64 = 400;
    let (message_hash, verifier_results) = valid_verify_inputs(&env, &client, source_chain);
    curse_subject(&env, &rmn_proxy, &owner, rmn_subject(&env, source_chain));
    client.verify_message(&source_chain, &message_hash, &verifier_results);
}

#[test]
#[should_panic(expected = "Error(Contract, #47)")] // CursedByRMN
fn test_verify_message_reverts_when_globally_cursed() {
    let (env, client, owner, rmn_proxy, _) = setup();
    let source_chain: u64 = 400;
    let (message_hash, verifier_results) = valid_verify_inputs(&env, &client, source_chain);
    curse_subject(
        &env,
        &rmn_proxy,
        &owner,
        BytesN::from_array(&env, &GLOBAL_CURSE_SUBJECT),
    );
    client.verify_message(&source_chain, &message_hash, &verifier_results);
}

#[test]
fn test_verify_message_passes_when_other_chain_cursed() {
    let (env, client, owner, rmn_proxy, _) = setup();
    let source_chain: u64 = 400;
    let (message_hash, verifier_results) = valid_verify_inputs(&env, &client, source_chain);
    curse_subject(&env, &rmn_proxy, &owner, rmn_subject(&env, 401));
    client.verify_message(&source_chain, &message_hash, &verifier_results);
}
