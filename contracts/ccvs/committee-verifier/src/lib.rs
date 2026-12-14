#![no_std]

mod events;
pub mod types;

use common_authorization::allowlist::{
    set_allowlist_enabled, AllowListHooks, AllowListUpdate, AllowListable,
};
use common_authorization::{Ownable, Upgradeable};
use common_error::CCIPError;
use common_guard::initializable::Initializable;
use common_helpers::{
    curse_checkable::CurseCheckable,
    finality_codec,
    try_call::try_call,
    validation::{is_zero_address, Validatable},
    verifier_versioning,
};
use common_interfaces::router::RouterClient;
use common_signature::config::{
    SignatureConfig, SignatureConfigManager, SignatureVerificationConfig,
};
use common_signature::quorum::{SignatureQuorum, PER_SIGNATURE_BYTES};
use soroban_sdk::{
    contract, contractimpl, symbol_short, token, Address, Bytes, BytesN, Env, Map, Symbol, Vec,
};
use types::{DynamicConfig, QuorumConfigKey, RemoteChainConfig, SignatureQuorumConfig};

use crate::types::FeeResponse;

// ============================================================
// Storage Keys
// ============================================================

const INITIALIZED: Symbol = symbol_short!("INIT");
const OWNER: Symbol = symbol_short!("OWNER");
const PENDING_OWNER: Symbol = symbol_short!("PNDGOWNR");
const DYNAMIC_CONFIG: Symbol = symbol_short!("DYNCFG");
const SIGNATURE_CONFIGS: Symbol = symbol_short!("SIGCFGS");
const STORAGE_LOC_ADMIN: Symbol = symbol_short!("STORADM");
const PENDING_STORAGE_LOC_ADMIN: Symbol = symbol_short!("PSTORADM");
const STORAGE_LOCATIONS: Symbol = symbol_short!("STORLOC");
const RMN_PROXY: Symbol = symbol_short!("RMNPROXY");
const REMOTE_CHAINS: Symbol = symbol_short!("RCHAINS");
const ALLOWLIST: Symbol = symbol_short!("ALLOWLST");
/// Instance storage key for the immutable verifier version tag (`bytes4`), set by the constructor.
const VERIFIER_VERSION_TAG_KEY: Symbol = symbol_short!("CVRTAG");
/// Instance storage key for the verifier-global allowed finality config (`u32`),
/// mirroring EVM `BaseVerifier.s_allowedFinalityConfig`. Defaults to
/// `finality_codec::WAIT_FOR_FINALITY_FLAG` (0) when unset.
const ALLOWED_FINALITY: Symbol = symbol_short!("ALWDFIN");

// ============================================================
// Constants
// ============================================================

/// Default CCIP committee verifier version tag (matches common EVM/Stellar devenv wiring).
/// Deployments may pass a different non-zero `version_tag` to the constructor for domain separation.
/// bytes4(keccak256("CommitteeVerifier 2.0.0")) — aligned with EVM `CommitteeVerifierV2`.
pub const DEFAULT_VERIFIER_VERSION_TAG: [u8; 4] = [0xe9, 0xa0, 0x5a, 0x20];
const VERIFIER_VERSION_BYTES: u32 = 4;
const SIGNATURE_LENGTH_BYTES: u32 = 2;

// ============================================================
// Contract
// ============================================================

#[contract]
pub struct CommitteeVerifierContract;

#[contractimpl]
impl Initializable for CommitteeVerifierContract {
    const INITIALIZED: Symbol = INITIALIZED;
}

#[contractimpl]
impl Ownable for CommitteeVerifierContract {
    const OWNER: Symbol = OWNER;
    const PENDING_OWNER: Symbol = PENDING_OWNER;
}

#[contractimpl(contracttrait)]
impl Upgradeable for CommitteeVerifierContract {}

#[contractimpl]
impl CurseCheckable for CommitteeVerifierContract {
    const RMN_PROXY: Symbol = RMN_PROXY;
}

#[contractimpl]
impl AllowListable for CommitteeVerifierContract {
    const ALLOW_LIST: Symbol = ALLOWLIST;
}

// Plain impl, NOT `#[contractimpl]`: keeps the hooks out of the exported
// entrypoints, so no account can call them directly to forge allowlist events.
impl AllowListHooks for CommitteeVerifierContract {
    // EVM `CommitteeVerifier`: `allowlistAdmin` from the dynamic config may manage
    // the allowlist alongside the owner.
    fn allowlist_admin(env: &Env) -> Option<Address> {
        env.storage()
            .instance()
            .get(&DYNAMIC_CONFIG)
            .and_then(|config: DynamicConfig| config.allowlist_admin)
    }

    fn emit_allowlist_updated_events(
        env: &Env,
        key: u64,
        new_enabled_state: Option<bool>,
        added_addresses: &Vec<Address>,
        removed_addresses: &Vec<Address>,
    ) {
        // EVM parity (`BaseVerifier._applyAllowlistUpdates`): state-changed only on an
        // actual flag flip; per-sender events only for actual set changes.
        if let Some(allowlist_enabled) = new_enabled_state {
            events::AllowListStateChangedEvent {
                dest_chain_selector: key,
                allowlist_enabled,
            }
            .publish(env);
        }

        for sender in removed_addresses.iter() {
            events::AllowListSendersRemovedEvent {
                dest_chain_selector: key,
                sender,
            }
            .publish(env);
        }

        for sender in added_addresses.iter() {
            events::AllowListSendersAddedEvent {
                dest_chain_selector: key,
                sender,
            }
            .publish(env);
        }
    }
}

impl SignatureConfigManager for CommitteeVerifierContract {
    const SIGNATURE_CONFIGS: Symbol = SIGNATURE_CONFIGS;
    const IS_PERSISTENT: bool = true;
    type Error = CCIPError;
    type DataKey = QuorumConfigKey;

    fn validate_config(_env: &Env, config: &SignatureConfig) -> Result<(), Self::Error> {
        let threshold = config.verification.threshold();
        if threshold == 0 || threshold > config.signers.len() {
            return Err(CCIPError::InvalidSignatureThreshold);
        }

        // EVM parity: signers are native `address` there with an explicit
        // zero-address rejection (SignatureQuorumValidator.sol:165). Recovery
        // always yields a left-zero-padded identity, so any other encoding can
        // never match and would silently block quorum for the source chain.
        let signers = &config.signers;
        for i in 0..signers.len() {
            let arr = signers
                .get(i)
                .ok_or(CCIPError::InvalidSignaturePubkey)?
                .to_array();
            if arr[..12] != [0u8; 12] || arr == [0u8; 32] {
                return Err(CCIPError::InvalidSignaturePubkey);
            }
        }

        // Signers must be strictly ascending: rejects duplicates and makes the
        // set deterministic (mirrors the ordering enforced in verification).
        let mut j = 1u32;
        while j < signers.len() {
            let prev = signers
                .get(j - 1)
                .ok_or(CCIPError::InvalidSignaturePubkey)?;
            let curr = signers.get(j).ok_or(CCIPError::InvalidSignaturePubkey)?;
            if prev == curr {
                return Err(CCIPError::DuplicateOnchainPublicKey);
            }
            if prev > curr {
                return Err(CCIPError::InvalidSignerOrder);
            }
            j += 1;
        }

        Ok(())
    }
}

// Internal quorum-verification mixin; not exported as contract entrypoints.
impl SignatureQuorum for CommitteeVerifierContract {}

#[contractimpl]
impl CommitteeVerifierContract {
    pub fn owner(env: Env) -> Option<Address> {
        <Self as Ownable>::owner(&env)
    }

    pub fn transfer_ownership(env: Env, new_owner: Address) -> Result<(), CCIPError> {
        <Self as Ownable>::transfer_ownership(&env, &new_owner)
    }

    pub fn accept_ownership(env: Env) -> Result<(), CCIPError> {
        <Self as Ownable>::accept_ownership(&env)
    }

    fn load_verifier_version_tag(env: &Env) -> Result<BytesN<4>, CCIPError> {
        env.storage()
            .instance()
            .get(&VERIFIER_VERSION_TAG_KEY)
            .ok_or(CCIPError::NotInitialized)
    }

    /// Initializes CommitteeVerifier with owner/dynamic config/storage locations/RMN proxy
    /// and immutable `version_tag` (non-zero `bytes4`, same role as EVM `BaseVerifier` `i_versionTag`).
    pub fn __constructor(
        env: Env,
        owner: Address,
        dynamic_config: DynamicConfig,
        storage_locations: Vec<Bytes>,
        rmn_proxy: Address,
        version_tag: BytesN<4>,
    ) -> Result<(), CCIPError> {
        let zero = BytesN::from_array(&env, &[0u8; 4]);
        if version_tag == zero {
            return Err(CCIPError::InvalidVersionTag);
        }

        <Self as Initializable>::init(&env)?;
        <Self as Ownable>::init_owner(&env, &owner)?;
        <Self as CurseCheckable>::init(&env, &rmn_proxy)?;
        <Self as AllowListable>::init_allowlist(&env, Map::new(&env));

        env.storage()
            .instance()
            .set(&VERIFIER_VERSION_TAG_KEY, &version_tag);

        env.storage()
            .instance()
            .set(&STORAGE_LOCATIONS, &storage_locations);

        let remote_chains: Map<u64, RemoteChainConfig> = Map::new(&env);
        env.storage().instance().set(&REMOTE_CHAINS, &remote_chains);

        env.storage()
            .instance()
            .set(&DYNAMIC_CONFIG, &dynamic_config);
        env.storage().instance().set(&STORAGE_LOC_ADMIN, &owner);

        events::ConfigSetEvent {
            dynamic_config: dynamic_config.clone(),
        }
        .publish(&env);
        Ok(())
    }

    pub fn type_and_version(_env: Env) -> soroban_sdk::String {
        soroban_sdk::String::from_str(&_env, "CommitteeVerifier 2.0.0")
    }

    // ========================================
    // Core verifier methods
    // ========================================

    pub fn apply_allowlist_updates(
        env: Env,
        caller: Address,
        updates: Vec<AllowListUpdate>,
    ) -> Result<(), CCIPError> {
        <Self as AllowListable>::apply_allowlist_updates(&env, &caller, &updates)
    }

    /// Source-side hook that checks sender permissions and returns version tag.
    ///
    /// Reverts `CursedByRMN` if the RMN has cursed globally or cursed `dest_chain_selector`.
    ///
    /// Allowlist: when enabled for `dest_chain_selector`, `sender` must be on the stored list
    /// (`AllowListable::require_in_allowlist` — membership only, no `require_auth` on `sender`).
    /// OnRamp binds `original_sender` on `forward_from_router`; binding auth on this nested
    /// `forward_to_verifier` call for `sender` is optional and needs matching sub-invocation auth
    /// in the transaction (see `common_authorization::allowlist::require_in_allowlist_authorized`).
    ///
    /// Lane gating (EVM `BaseVerifier._assertSenderIsAllowed`): reverts `RemoteChainNotSupported`
    /// when `dest_chain_selector` has no remote chain config or its `router` is `None` (paused),
    /// and requires the caller to be the OnRamp that `router` maps `dest_chain_selector` to.
    pub fn forward_to_verifier(
        env: Env,
        dest_chain_selector: u64,
        sender: Address,
        _message_id: BytesN<32>,
        _fee_token: Address,
        _fee_token_amount: i128,
        _verifier_args: Bytes,
    ) -> Result<Bytes, CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;

        let mut verification_blob = Bytes::new(&env);

        <Self as CurseCheckable>::require_chain_not_cursed(&env, dest_chain_selector)?;
        assert_sender_is_allowed(&env, dest_chain_selector, &sender)?;
        
        let tag = Self::load_verifier_version_tag(&env)?;
        verification_blob.append(&Bytes::from_slice(&env, &tag.to_array()));
        
        Ok(verification_blob)
    }

    /// Destination-side hook that parses verifier result payload and validates signatures.
    ///
    /// Reverts `CursedByRMN` if the RMN has cursed globally or cursed `source_chain_selector`.
    ///
    /// TODO: bind to canonical inbound message struct instead of `(source_chain_selector, message_hash)`.
    pub fn verify_message(
        env: Env,
        source_chain_selector: u64,
        message_hash: BytesN<32>,
        verifier_results: Bytes,
    ) -> Result<(), CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        <Self as CurseCheckable>::require_chain_not_cursed(&env, source_chain_selector)?;

        if verifier_results.len() < VERIFIER_VERSION_BYTES + SIGNATURE_LENGTH_BYTES {
            return Err(CCIPError::InvalidVerifierResults);
        }

        let version = verifier_versioning::extract_version_tag(&env, &verifier_results)?;
        let expected_tag = Self::load_verifier_version_tag(&env)?;
        verifier_versioning::ensure_version_tag_matches(&expected_tag, &version)?;

        let signature_len = extract_signature_len(&verifier_results)?;
        let expected = VERIFIER_VERSION_BYTES + SIGNATURE_LENGTH_BYTES + signature_len;
        if verifier_results.len() < expected {
            return Err(CCIPError::InvalidVerifierResults);
        }

        // The signed payload is keccak256(version_tag || message_hash) — centralized in
        // `verifier_versioning` so the #72-bug-class invariant (the version tag the resolver
        // dispatches on is the same bytes signed over) cannot drift across verifiers.
        let signed_hash: BytesN<32> =
            verifier_versioning::signed_payload_hash(&env, &version, &message_hash);

        // Slice the raw signature blob into EIP-2098 compact 64-byte signatures.
        let sig_blob =
            verifier_results.slice(VERIFIER_VERSION_BYTES + SIGNATURE_LENGTH_BYTES..expected);
        if sig_blob.len() % PER_SIGNATURE_BYTES != 0 {
            return Err(CCIPError::InvalidSignatureLength);
        }
        let mut signatures: Vec<BytesN<64>> = Vec::new(&env);
        let mut offset = 0u32;
        while offset < sig_blob.len() {
            let mut raw = [0u8; PER_SIGNATURE_BYTES as usize];
            let mut i = 0u32;
            while i < PER_SIGNATURE_BYTES {
                raw[i as usize] = sig_blob
                    .get(offset + i)
                    .ok_or(CCIPError::InvalidSignature)?;
                i += 1;
            }
            signatures.push_back(BytesN::from_array(&env, &raw));
            offset += PER_SIGNATURE_BYTES;
        }

        let key = QuorumConfigKey::SourceChainSelector(source_chain_selector);
        <Self as SignatureQuorum>::validate_signatures(&env, &key, signed_hash, signatures)
    }

    /// Returns the configured verifier version tag (`bytes4`), matching EVM `versionTag()`.
    pub fn version_tag(env: Env) -> BytesN<4> {
        <Self as Initializable>::require_initialized(&env).unwrap();
        Self::load_verifier_version_tag(&env)
            .unwrap_or_else(|_| panic!("invariant: version tag is set by the constructor"))
    }

    /// Returns the RMN proxy set by the constructor. It is immutable afterwards.
    pub fn get_rmn_proxy(env: Env) -> Option<Address> {
        env.storage().instance().get(&RMN_PROXY)
    }

    // ========================================
    // Signature configs
    // ========================================

    /// Owner-only batch update of per-source-chain signer sets.
    ///
    /// Removals are applied first, then upserts. Each upsert is validated and
    /// persisted through `SignatureConfigManager` (see `validate_config`).
    pub fn apply_signature_configs(
        env: Env,
        source_chains_to_remove: Vec<u64>,
        signature_configs: Vec<SignatureQuorumConfig>,
    ) -> Result<(), CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        <Self as Ownable>::require_owner(&env)?;

        for source_chain_selector in source_chains_to_remove.iter() {
            let key = QuorumConfigKey::SourceChainSelector(source_chain_selector);
            <Self as SignatureConfigManager>::remove_config(&env, &key);

            events::SignatureConfigSetEvent {
                source_chain_selector,
                signers: Vec::new(&env),
                threshold: 0,
            }
            .publish(&env);
        }

        for update in signature_configs.iter() {
            let cfg = SignatureConfig {
                signers: update.signers.clone(),
                verification: SignatureVerificationConfig::Threshold(update.threshold),
            };
            let key = QuorumConfigKey::SourceChainSelector(update.source_chain_selector);
            <Self as SignatureConfigManager>::set_config(&env, &key, &cfg)?;

            events::SignatureConfigSetEvent {
                source_chain_selector: update.source_chain_selector,
                signers: update.signers.clone(),
                threshold: update.threshold,
            }
            .publish(&env);
        }

        Ok(())
    }

    /// Returns the configured signer set for `source_chain_selector`.
    pub fn get_signature_config(
        env: Env,
        source_chain_selector: u64,
    ) -> Result<SignatureQuorumConfig, CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;

        let key = QuorumConfigKey::SourceChainSelector(source_chain_selector);
        let cfg = <Self as SignatureConfigManager>::get_config(&env, &key)
            .ok_or(CCIPError::SourceSignersNotConfigured)?;

        Ok(SignatureQuorumConfig {
            source_chain_selector,
            threshold: cfg.verification.threshold(),
            signers: cfg.signers,
        })
    }

    // ========================================
    // Dynamic config
    // ========================================

    pub fn get_dynamic_config(env: Env) -> Result<DynamicConfig, CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        env.storage()
            .instance()
            .get(&DYNAMIC_CONFIG)
            .ok_or(CCIPError::NotInitialized)
    }

    pub fn set_dynamic_config(env: Env, dynamic_config: DynamicConfig) -> Result<(), CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        <Self as Ownable>::require_owner(&env)?;
        env.storage()
            .instance()
            .set(&DYNAMIC_CONFIG, &dynamic_config);
        events::ConfigSetEvent {
            dynamic_config: dynamic_config.clone(),
        }
        .publish(&env);
        Ok(())
    }

    // ========================================
    // Base verifier config
    // ========================================

    pub fn get_storage_locations(env: Env) -> Result<Vec<Bytes>, CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        env.storage()
            .instance()
            .get(&STORAGE_LOCATIONS)
            .ok_or(CCIPError::NotInitialized)
    }

    pub fn apply_remote_chain_cfg_updates(
        env: Env,
        remote_chain_config_args: Vec<RemoteChainConfig>,
    ) -> Result<(), CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        <Self as Ownable>::require_owner(&env)?;

        let mut remote_chains: Map<u64, RemoteChainConfig> = env
            .storage()
            .instance()
            .get(&REMOTE_CHAINS)
            .unwrap_or(Map::new(&env));

        for update in remote_chain_config_args.iter() {
            update.validate()?;

            // EVM parity: the flag goes into the same stored slot that enforcement reads.
            set_allowlist_enabled::<Self>(
                &env,
                update.remote_chain_selector,
                update.allowlist_enabled,
            );

            remote_chains.set(update.remote_chain_selector, update.clone());

            events::RemoteChainConfigSetEvent {
                remote_chain_selector: update.remote_chain_selector,
                router: update.router.clone(),
                allowlist_enabled: update.allowlist_enabled,
            }
            .publish(&env);
        }

        env.storage().instance().set(&REMOTE_CHAINS, &remote_chains);

        Ok(())
    }

    pub fn get_remote_chain_config(
        env: Env,
        remote_chain_selector: u64,
    ) -> Result<RemoteChainConfig, CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        let remote_chains: Map<u64, RemoteChainConfig> = env
            .storage()
            .instance()
            .get(&REMOTE_CHAINS)
            .unwrap_or(Map::new(&env));

        let mut cfg = remote_chains
            .get(remote_chain_selector)
            .ok_or(CCIPError::RemoteChainNotSupported)?;
        // ALLOW_LIST is the enforced copy; return it so this getter cannot report a stale flag.
        cfg.allowlist_enabled =
            <Self as AllowListable>::is_allowlist_enabled(&env, remote_chain_selector);
        Ok(cfg)
    }

    /// EVM-equivalent fee quote shape.
    ///
    /// Enforces the CCV layer of the FTF opt-in matrix (M-9 / INV-FIN-CCV-1/2):
    /// `requested_finality` is validated against the verifier-global allowed
    /// finality config, mirroring EVM `BaseVerifier.getFee` →
    /// `FinalityCodec._ensureRequestedFinalityAllowed` (`BaseVerifier.sol:303`).
    /// The policy is verifier-global (one `u32`), not per-remote-chain, and
    /// enforcement is at fee-quote time only — the sign/verify path is
    /// finality-agnostic, exactly as in EVM. On instant-final Stellar as the
    /// source chain this gate is vacuous (senders always request
    /// `WAIT_FOR_FINALITY`), but it is kept for EVM parity and as a separate
    /// trust boundary from the OnRamp's own finality check (M-8).
    pub fn get_fee(
        env: Env,
        dest_chain_selector: u64,
        _message: Bytes,
        _extra_args: Bytes,
        requested_finality: u32,
        _fee_token: Address,
    ) -> Result<FeeResponse, CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;

        // EVM `BaseVerifier.getFee`: a missing config or a `None` router (paused lane)
        // reverts `RemoteChainNotSupported`.
        let cfg = require_remote_chain_enabled(&env, dest_chain_selector)?;

        finality_codec::ensure_requested_finality_allowed(
            requested_finality,
            load_allowed_finality_config(&env),
        )?;

        Ok(FeeResponse {
            fee: cfg.fee_usd_cents,
            dest_gas_limit: cfg.gas_for_verification,
            dest_bytes_overhead: cfg.payload_size_bytes,
        })
    }

    // ========================================
    // Allowed finality config (M-9 / INV-FIN-CCV-1/2)
    // ========================================

    /// Returns the verifier-global allowed finality config (EVM
    /// `getAllowedFinalityConfig` / `BaseVerifier.s_allowedFinalityConfig`).
    /// Defaults to `finality_codec::WAIT_FOR_FINALITY_FLAG` (0 = wait-for-finality,
    /// the most restrictive) when unset. This is the CCV layer of the FTF opt-in
    /// matrix.
    pub fn get_allowed_finality_config(env: Env) -> Result<u32, CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        Ok(load_allowed_finality_config(&env))
    }

    /// Owner-only setter for the verifier-global allowed finality config (EVM
    /// `setAllowedFinalityConfig`, `BaseVerifier.sol:177`). `allowed_finality` is
    /// a `u32` finality-codec value (flag bits in the upper half, block depth in
    /// the lower 16 bits); `0` = wait-for-finality (default, most restrictive).
    pub fn set_allowed_finality_config(env: Env, allowed_finality: u32) -> Result<(), CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        <Self as Ownable>::require_owner(&env)?;
        env.storage()
            .instance()
            .set(&ALLOWED_FINALITY, &allowed_finality);
        events::FinalityConfigSetEvent { allowed_finality }.publish(&env);
        Ok(())
    }

    // ========================================
    // Storage locations
    // ========================================

    pub fn get_storage_locations_admin(env: Env) -> Result<Address, CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        env.storage()
            .instance()
            .get(&STORAGE_LOC_ADMIN)
            .ok_or(CCIPError::NotInitialized)
    }

    pub fn get_pending_storage_loc_admin(env: Env) -> Result<Option<Address>, CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        Ok(env.storage().instance().get(&PENDING_STORAGE_LOC_ADMIN))
    }

    pub fn transfer_storage_locations_admin(env: Env, to: Address) -> Result<(), CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        let current_admin = Self::get_storage_locations_admin(env.clone())?;
        current_admin.require_auth();

        env.storage()
            .instance()
            .set(&PENDING_STORAGE_LOC_ADMIN, &to);

        events::StorageAdminTransferReqEvent {
            from: current_admin,
            to: to.clone(),
        }
        .publish(&env);
        Ok(())
    }

    pub fn accept_storage_locations_admin(env: Env) -> Result<(), CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;

        let pending: Address = env
            .storage()
            .instance()
            .get(&PENDING_STORAGE_LOC_ADMIN)
            .ok_or(CCIPError::NoPendingOwner)?;

        pending.require_auth();

        let from = Self::get_storage_locations_admin(env.clone())?;

        env.storage().instance().set(&STORAGE_LOC_ADMIN, &pending);
        env.storage().instance().remove(&PENDING_STORAGE_LOC_ADMIN);

        events::StorageAdminTransferredEvent {
            from,
            to: pending.clone(),
        }
        .publish(&env);
        Ok(())
    }

    pub fn update_storage_locations(env: Env, new_locations: Vec<Bytes>) -> Result<(), CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        let admin = Self::get_storage_locations_admin(env.clone())?;
        admin.require_auth();

        let old_locations = Self::get_storage_locations(env.clone())?;

        env.storage()
            .instance()
            .set(&STORAGE_LOCATIONS, &new_locations);

        events::StorageLocationsUpdatedEvent {
            old_locations,
            new_locations: new_locations.clone(),
        }
        .publish(&env);
        Ok(())
    }

    // ========================================
    // Fees
    // ========================================

    /// Withdraws outstanding fee token balances to the configured fee aggregator.
    ///
    /// Permissionless: only transfers to the trusted aggregator address (same model as EVM).
    ///
    /// # Errors
    /// * [`CCIPError::ZeroFeeAggregatorNotAllowed`] — dynamic config has no fee aggregator or it is the zero account.
    pub fn withdraw_fee_tokens(env: Env, fee_tokens: Vec<Address>) -> Result<(), CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;

        let dynamic = Self::get_dynamic_config(env.clone())?;
        let fee_agg = dynamic
            .fee_aggregator
            .ok_or(CCIPError::ZeroFeeAggregatorNotAllowed)?;
        if is_zero_address(&env, &fee_agg) {
            return Err(CCIPError::ZeroFeeAggregatorNotAllowed);
        }

        let cv_address = env.current_contract_address();
        for i in 0..fee_tokens.len() {
            if let Some(fee_token) = fee_tokens.get(i) {
                let token_client = token::Client::new(&env, &fee_token);
                let balance = token_client.balance(&cv_address);
                if balance > 0 {
                    token_client.transfer(&cv_address, &fee_agg, &balance);
                }
            }
        }

        Ok(())
    }
}

/// Reads the big-endian `u16` signature-payload length that follows the version tag.
fn extract_signature_len(verifier_results: &Bytes) -> Result<u32, CCIPError> {
    if verifier_results.len() < VERIFIER_VERSION_BYTES + SIGNATURE_LENGTH_BYTES {
        return Err(CCIPError::InvalidVerifierResults);
    }
    let b0 = verifier_results
        .get(VERIFIER_VERSION_BYTES)
        .ok_or(CCIPError::InvalidVerifierResults)?;
    let b1 = verifier_results
        .get(VERIFIER_VERSION_BYTES + 1)
        .ok_or(CCIPError::InvalidVerifierResults)?;
    Ok(((b0 as u32) << 8) | (b1 as u32))
}

/// Reads the verifier-global allowed finality config from instance storage,
/// defaulting to `finality_codec::WAIT_FOR_FINALITY_FLAG` (0) when unset.
/// Mirrors EVM `BaseVerifier.getAllowedFinalityConfig`'s default.
fn load_allowed_finality_config(env: &Env) -> u32 {
    env.storage()
        .instance()
        .get(&ALLOWED_FINALITY)
        .unwrap_or(finality_codec::WAIT_FOR_FINALITY_FLAG)
}

/// Returns the remote chain config for `remote_chain_selector` if the lane is open.
///
/// EVM parity (`BaseVerifier.getFee` / `_assertSenderIsAllowed`): a chain with no config, or
/// one whose `router` is `None` (the pause value, EVM `address(0)`), reverts
/// `RemoteChainNotSupported`.
fn require_remote_chain_enabled(
    env: &Env,
    remote_chain_selector: u64,
) -> Result<RemoteChainConfig, CCIPError> {
    let remote_chains: Map<u64, RemoteChainConfig> = env
        .storage()
        .instance()
        .get(&REMOTE_CHAINS)
        .unwrap_or(Map::new(env));
    match remote_chains.get(remote_chain_selector) {
        Some(cfg) if cfg.router.is_some() => Ok(cfg),
        _ => Err(CCIPError::RemoteChainNotSupported),
    }
}

/// Source-side lane gate, mirroring EVM `BaseVerifier._assertSenderIsAllowed`:
///
/// 1. the lane must be configured and not paused (`require_remote_chain_enabled`);
/// 2. the caller must be the OnRamp the configured `router` maps `dest_chain_selector` to;
/// 3. when the allowlist is enabled for the lane, `sender` must be on it.
///
/// Soroban has no `msg.sender`, so (2) is `require_auth` on the expected OnRamp, the same
/// pattern as the token pools' `require_authorized_onramp`. A contract address only
/// satisfies `require_auth` when it is the direct invoker, which is how the OnRamp calls
/// `forward_to_verifier`. An unmapped destination reverts `CallerIsNotRamp`, as EVM's
/// `getOnRamp` returns `address(0)` there and fails with `CallerIsNotARampOnRouter`.
fn assert_sender_is_allowed(
    env: &Env,
    dest_chain_selector: u64,
    sender: &Address,
) -> Result<(), CCIPError> {
    let cfg = require_remote_chain_enabled(env, dest_chain_selector)?;
    let router = cfg.router.ok_or(CCIPError::RemoteChainNotSupported)?;

    let onramp = match try_call(
        RouterClient::new(env, &router).try_get_onramp(&dest_chain_selector),
        CCIPError::CallerIsNotRamp,
    ) {
        Ok(onramp) => onramp,
        Err(CCIPError::UnsupportedDestinationChain) => return Err(CCIPError::CallerIsNotRamp),
        Err(e) => return Err(e),
    };
    onramp.require_auth();

    <CommitteeVerifierContract as AllowListable>::require_in_allowlist(
        env,
        dest_chain_selector,
        sender,
    )
}

mod test;
