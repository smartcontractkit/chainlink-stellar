#![no_std]

mod events;
pub mod types;

use common_interfaces::{
    ccip_receiver::CcvsAndFinalityConfig,
    cross_chain_verifier::CrossChainVerifierClient,
    token_admin_registry::TokenAdminRegistryClient,
    token_pool::{MessageDirection, ReleaseOrMintIn, TokenPoolClient},
    versioned_verifier_resolver::VersionedVerifierResolverClient,
};
// `finality_codec` lives in `common-pool` (the inbound pools already use it in `release_or_mint`);
// OffRamp reuses it for the receiver allowed-finality check (H-7) so the rule stays identical.
use common_pool::{calculate_local_amount, finality_codec, parse_remote_decimals};
use soroban_sdk::{
    contract, contractimpl, symbol_short, Address, Bytes, BytesN, Env, Executable, IntoVal,
    InvokeError, Map, Symbol, Vec,
};
use stellar_strkey::Strkey;

use common_authorization::{Ownable, Upgradeable};
use common_error::CCIPError;
use common_guard::{initializable::Initializable, ReentrancyGuard};
use common_helpers::{
    curse_checkable::CurseCheckable, try_call::try_call, validation::Validatable,
};
use common_message::{
    AnyToStellarMessage, CcipMessageV1, CcipTokenTransferV1, FromBytes, MessageIdCompute,
    TokenAmount,
};
use events::{ExecutionStateChangedEvent, SourceChainConfigSetEvent, StaticConfigSetEvent};
use types::{
    DataKey, MessageExecutionState, SourceChainConfig, SourceChainConfigArgs, StaticConfig,
};

// ============================================================
// Storage Keys
// ============================================================

const INITIALIZED: Symbol = symbol_short!("INIT");
const OWNER: Symbol = symbol_short!("OWNER");
const PENDING_OWNER: Symbol = symbol_short!("PNDGOWNR");
const STATIC_CONFIG: Symbol = symbol_short!("STATIC");
const SOURCE_CHAINS: Symbol = symbol_short!("SRCCHNS");
const RMN_PROXY: Symbol = symbol_short!("RMN_PROXY");

// Extend persistent entry TTL if it drops below ~30 days (at 5s/ledger)
const TTL_THRESHOLD: u32 = 518_400;
// Extend to ~180 days (at 5s/ledger)
const TTL_EXTEND_TO: u32 = 3_110_400;
// Default max number of CCVs for verification
const MAX_CCV_COUNT: u8 = 128;

/// A destination address decoded from its ASCII strkey wire encoding
/// ([`OffRampContract::receiver_from_strkey_bytes`]): `C…` ⇒
/// [`ResolvedReceiver::Contract`], `G…` ⇒ [`ResolvedReceiver::Account`]. The
/// strkey version byte — inside the CCV-signed message — is the type
/// discriminator (docs/token-receiver-encoding-options.md, Option B); ledger
/// existence is never consulted for typing.
enum ResolvedReceiver {
    Contract(Address),
    Account(Address),
}

/// How a verified message is delivered. `TokenOnly` releases the tokens and never calls the
/// receiver. `Route` calls the receiver, after its merged CCVs (receiver config plus pool and
/// lane CCVs) are verified and its finality is checked against the receiver's config.
enum MessageDelivery {
    TokenOnly,
    Route {
        required: Vec<Address>,
        optional: Vec<Address>,
        optional_threshold: u32,
        allowed_finality: u32,
    },
}

// ============================================================
// Contract
// ============================================================

#[contract]
pub struct OffRampContract;

#[contractimpl]
impl Initializable for OffRampContract {
    const INITIALIZED: Symbol = INITIALIZED;
}

#[contractimpl]
impl Ownable for OffRampContract {
    const OWNER: Symbol = OWNER;
    const PENDING_OWNER: Symbol = PENDING_OWNER;
}

#[contractimpl(contracttrait)]
impl Upgradeable for OffRampContract {}

#[contractimpl]
impl CurseCheckable for OffRampContract {
    const RMN_PROXY: Symbol = RMN_PROXY;
}

#[contractimpl]
impl OffRampContract {
    pub fn owner(env: Env) -> Option<Address> {
        <Self as Ownable>::owner(&env)
    }

    pub fn transfer_ownership(env: Env, new_owner: Address) -> Result<(), CCIPError> {
        <Self as Ownable>::transfer_ownership(&env, &new_owner)
    }

    pub fn accept_ownership(env: Env) -> Result<(), CCIPError> {
        <Self as Ownable>::accept_ownership(&env)
    }

    // ========================================
    // Initialization
    // ========================================

    /// Initialize the OffRamp contract with static configuration.
    ///
    /// # Arguments
    /// * `owner` - The owner address (typically MCMS, can be the deployer initially)
    /// * `static_config` - Immutable configuration (chain selector, RMN proxy, token admin registry)
    pub fn __constructor(
        env: Env,
        owner: Address,
        static_config: StaticConfig,
    ) -> Result<(), CCIPError> {
        <Self as Ownable>::init_owner(&env, &owner)?;
        <Self as Initializable>::init(&env)?;
        <Self as CurseCheckable>::init(&env, &static_config.rmn_proxy)?;

        if static_config.chain_selector == 0 {
            return Err(CCIPError::InvalidConfig);
        }

        env.storage().instance().set(&STATIC_CONFIG, &static_config);

        let source_chains: Map<u64, SourceChainConfig> = Map::new(&env);
        env.storage().instance().set(&SOURCE_CHAINS, &source_chains);

        StaticConfigSetEvent { static_config }.publish(&env);

        Ok(())
    }

    pub fn type_and_version(_env: Env) -> soroban_sdk::String {
        soroban_sdk::String::from_str(&_env, "OffRamp-dev 2.0.0")
    }

    // ========================================
    // Core Execution
    // ========================================

    /// Execute a cross-chain message that has been committed and attested.
    ///
    /// This is permissionless — anyone can call it. Security comes from
    /// CCV attestations, not caller identity.
    ///
    /// # Arguments
    /// * `encoded_message` - Canonical CcipMessageV1 wire-format bytes
    /// * `ccvs` - CCV resolver addresses that produced the attestations
    /// * `verifier_results` - Attestation blobs from each CCV (parallel to `ccvs`)
    /// * `gas_limit_override` - If non-zero, must be >= message's ccip_receive_gas_limit
    pub fn execute(
        env: Env,
        encoded_message: Bytes,
        ccvs: Vec<Address>,
        verifier_results: Vec<Bytes>,
        gas_limit_override: u32,
    ) -> Result<(), CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;

        ReentrancyGuard::enter(&env)?;

        let static_config = Self::get_static_config_internal(&env)?;

        // Decode the canonical message
        let message = CcipMessageV1::from_bytes(&env, &encoded_message)?;

        // Check if the source chain is cursed (both global and source-specific curse).
        // The non-try RMN call inside was reviewed and stays: it runs before the
        // per-message catch, and EVM's curse modifier likewise reverts the whole
        // `execute` — already parity.
        <Self as CurseCheckable>::require_chain_not_cursed(&env, message.source_chain_selector)?;

        // Source chain must be enabled
        let source_config =
            Self::get_source_chain_config_internal(&env, message.source_chain_selector)?;
        if !source_config.is_enabled {
            return Err(CCIPError::SourceChainNotEnabled);
        }

        // OnRamp must be in the allowed set
        Self::verify_onramp_allowed(
            &env,
            message.source_chain_selector,
            &message.onramp_address,
            &source_config,
        )?;

        // OffRamp address in the message must match this contract. Option B:
        // every destination address on a Stellar lane — this field included —
        // is the ASCII strkey, so decode and compare addresses.
        match Self::receiver_from_strkey_bytes(&env, &message.offramp_address) {
            Ok(ResolvedReceiver::Contract(address))
                if address == env.current_contract_address() => {}
            _ => return Err(CCIPError::InvalidOffRampAddress),
        }

        // Destination chain must match local chain selector
        if message.dest_chain_selector != static_config.chain_selector {
            return Err(CCIPError::InvalidMessageDestination);
        }

        // CCV arrays must have matching lengths
        if ccvs.len() != verifier_results.len() {
            return Err(CCIPError::CCVLengthMismatch);
        }

        // Gas limit override validation
        if gas_limit_override != 0 && gas_limit_override < message.ccip_receive_gas_limit {
            return Err(CCIPError::GasLimitOverrideTooLow);
        }

        // Compute message ID = keccak256(encoded_message)
        let message_id: BytesN<32> =
            CcipMessageV1::compute_message_id_from_bytes(&env, &encoded_message);

        // Check execution state: only UNTOUCHED or FAILURE can be (re-)executed
        let current_state = Self::get_execution_state_internal(&env, &message_id);
        match current_state {
            MessageExecutionState::Untouched | MessageExecutionState::Failure => {}
            MessageExecutionState::InProgress | MessageExecutionState::Success => {
                return Err(CCIPError::MessageAlreadyExecuted);
            }
        }

        // Set state to InProgress (replay protection)
        // TODO: is it actually necessary to set the state to InProgress? If yes, can temp storage by used instead?
        Self::set_execution_state(&env, &message_id, MessageExecutionState::InProgress);

        // Verify CCVs and execute message
        let execution_result = Self::execute_single_message(
            &env,
            &message,
            &message_id,
            &ccvs,
            &verifier_results,
            &source_config,
            &static_config,
            gas_limit_override,
        );

        // INV-EXEC-7 / EVM parity (`OffRamp.sol:249-253`): a retry of an
        // already-FAILED message that fails again has made no progress —
        // revert instead of rewriting Failure→InProgress→Failure and
        // re-emitting `ExecutionStateChangedEvent`, so event-indexed
        // consumers (executors, explorers, monitoring) never double-count a
        // failure and wallets/tools relying on transaction reverts get a
        // clean no-progress signal. Returning `Err` rolls back this
        // invocation, including the `InProgress` write above, mirroring the
        // EVM `revert NoStateProgressMade(messageId, err)`.
        if execution_result.is_err() && current_state == MessageExecutionState::Failure {
            return Err(CCIPError::NoStateProgressMade);
        }

        // Set final state based on outcome
        let (final_state, return_data) = match execution_result {
            Ok(()) => (MessageExecutionState::Success, Bytes::new(&env)),
            Err(_e) => {
                // Capture the error code as return data for debugging
                let mut data = Bytes::new(&env);
                data.append(&Bytes::from_array(&env, &(_e as u32).to_be_bytes()));
                (MessageExecutionState::Failure, data)
            }
        };

        Self::set_execution_state(&env, &message_id, final_state.clone());

        ExecutionStateChangedEvent {
            source_chain_selector: message.source_chain_selector,
            sequence_number: message.sequence_number,
            message_id,
            state: final_state,
            return_data,
        }
        .publish(&env);

        ReentrancyGuard::exit(&env);

        // Instance only: extending the code entry here would bill its rent, which scales with
        // module size, to whichever executor crosses the threshold.
        env.deployer().extend_ttl_for_contract_instance(
            env.current_contract_address(),
            TTL_THRESHOLD,
            TTL_EXTEND_TO,
        );

        Ok(())
    }

    // ========================================
    // Query Functions
    // ========================================

    /// Get the execution state for a message.
    pub fn get_execution_state(
        env: Env,
        message_id: BytesN<32>,
    ) -> Result<MessageExecutionState, CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        Ok(Self::get_execution_state_internal(&env, &message_id))
    }

    /// Extends the persistent TTL of the execution-state entry for `message_id`, using the same
    /// threshold and target as writes from [`Self::execute`]. Permissionless so keepers can bump rent.
    ///
    /// Soroban does not expose reading a persistent entry's `live_until_ledger_seq` from guest
    /// code, and rent can also be extended outside this contract (same ledger entry). So there is
    /// no authoritative on-chain "get TTL" — use RPC / ledger APIs on the contract-data entry instead.
    pub fn extend_execution_state_ttl(env: Env, message_id: BytesN<32>) -> Result<(), CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        let state_key = DataKey::ExecState(message_id.clone());
        if !env.storage().persistent().has(&state_key) {
            return Err(CCIPError::InvalidExecutionState);
        }
        env.storage()
            .persistent()
            .extend_ttl(&state_key, TTL_THRESHOLD, TTL_EXTEND_TO);
        Ok(())
    }

    /// Get the static configuration.
    pub fn get_static_config(env: Env) -> Result<StaticConfig, CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        Self::get_static_config_internal(&env)
    }

    /// Get configuration for a specific source chain.
    pub fn get_source_chain_config(
        env: Env,
        source_chain_selector: u64,
    ) -> Result<SourceChainConfig, CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        Self::get_source_chain_config_internal(&env, source_chain_selector)
    }

    /// Get all source chain configurations.
    pub fn get_all_source_chain_configs(
        env: Env,
    ) -> Result<(Vec<u64>, Vec<SourceChainConfig>), CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;

        let source_chains: Map<u64, SourceChainConfig> = env
            .storage()
            .instance()
            .get(&SOURCE_CHAINS)
            .unwrap_or(Map::new(&env));

        let mut selectors: Vec<u64> = Vec::new(&env);
        let mut configs: Vec<SourceChainConfig> = Vec::new(&env);

        for (selector, config) in source_chains.iter() {
            selectors.push_back(selector);
            configs.push_back(config);
        }

        Ok((selectors, configs))
    }

    // ========================================
    // Admin Functions
    // ========================================

    /// Apply source chain configuration updates. Only callable by owner.
    ///
    /// Creates or updates per-source-chain configs that control which
    /// lanes are enabled and which OnRamps/CCVs are allowed.
    pub fn apply_source_chain_cfg_updates(
        env: Env,
        source_chain_config_args: Vec<SourceChainConfigArgs>,
    ) -> Result<(), CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        <Self as Ownable>::require_owner(&env)?;

        let static_config = Self::get_static_config_internal(&env)?;

        let mut source_chains: Map<u64, SourceChainConfig> = env
            .storage()
            .instance()
            .get(&SOURCE_CHAINS)
            .unwrap_or(Map::new(&env));

        for args in source_chain_config_args.iter() {
            args.validate()?;

            if args.source_chain_selector == static_config.chain_selector {
                return Err(CCIPError::InvalidConfig);
            }

            let new_config = SourceChainConfig {
                router: args.router.clone(),
                is_enabled: args.is_enabled,
                on_ramps: args.on_ramps.clone(),
                default_ccvs: args.default_ccvs.clone(),
                lane_mandated_ccvs: args.lane_mandated_ccvs.clone(),
            };

            source_chains.set(args.source_chain_selector, new_config.clone());

            SourceChainConfigSetEvent {
                source_chain_selector: args.source_chain_selector,
                source_config: new_config,
            }
            .publish(&env);
        }

        env.storage().instance().set(&SOURCE_CHAINS, &source_chains);

        Ok(())
    }

    // ========================================
    // Internal — Execution Logic
    // ========================================

    /// Inner execution logic: verify CCVs, handle tokens, route message.
    /// Separated from `execute` so the outer function can catch errors
    /// and record them as `Failure` state.
    fn execute_single_message(
        env: &Env,
        message: &CcipMessageV1,
        message_id: &BytesN<32>,
        ccvs: &Vec<Address>,
        verifier_results: &Vec<Bytes>,
        source_config: &SourceChainConfig,
        static_config: &StaticConfig,
        _gas_limit_override: u32,
    ) -> Result<(), CCIPError> {
        // A malformed receiver fails here, before any CCV is verified or token moves.
        let is_token_only = Self::is_token_only_transfer(env, message)?;

        // --- CCV Verification ---
        // The quorum and the routing decision come from one `MessageDelivery` value, so they
        // cannot disagree.
        let route_receiver = Self::verify_ccv_quorum(
            env,
            message.source_chain_selector,
            message_id,
            message,
            ccvs,
            verifier_results,
            source_config,
            static_config,
            is_token_only,
        )?;

        // --- Token Handling ---
        let dest_token_amounts: Vec<TokenAmount> = if message.token_transfer.len() > 0 {
            Self::release_or_mint_single_token(
                env,
                &message.token_transfer,
                &message.sender,
                &message.receiver,
                message.source_chain_selector,
                message.finality,
                static_config,
            )?
        } else {
            Vec::new(env)
        };

        // --- Message Routing ---
        if route_receiver {
            let routing_result = Self::route_verified_message(
                env,
                message,
                message_id,
                dest_token_amounts,
                source_config,
            );

            if let Err(e) = routing_result {
                if message.token_transfer.len() > 0 {
                    // L-10 / EVM parity (`OffRamp.sol:401-402`: "If CCIP receiver
                    // execution is not successful, revert the call including token
                    // transfers"): tokens were already released/minted above, and a
                    // Soroban `Err` return does NOT roll back those writes — only a
                    // host trap reverts the transaction. Returning the error here
                    // would record a retryable `Failure` with the tokens still
                    // committed, so a re-execution (allowed from `Failure`) would
                    // release/mint them a SECOND time. Trapping instead rolls the
                    // whole transaction back — the release/mint included — leaving
                    // the message `Untouched` and retryable by resubmission, which
                    // is exactly EVM's semantics (EVM's receiver-error revert undoes
                    // the token transfers; only the outer frame's FAILURE write
                    // survives, and there is nothing left to double-spend on retry).
                    env.panic_with_error(e);
                }
                // Token-less (data-only) messages: nothing was released, so
                // recording a retryable `Failure` is safe and matches EVM, where a
                // receiver error on a message with no token transfers reverts the
                // execution sub-call (rolling back nothing) and the outer frame
                // records FAILURE.
                return Err(e);
            }
        }

        Ok(())
    }

    /// Validate the receiver and route a verified message through the Router
    /// (EVM `_callReceiver` analogue). Returns `Err` for `execute_single_message`
    /// to either trap on (tokens already released — full rollback required) or
    /// record as a retryable `Failure` (token-less).
    fn route_verified_message(
        env: &Env,
        message: &CcipMessageV1,
        message_id: &BytesN<32>,
        dest_token_amounts: Vec<TokenAmount>,
        source_config: &SourceChainConfig,
    ) -> Result<(), CCIPError> {
        let receiver_contract = Self::contract_address_from_strkey_bytes(env, &message.receiver)?;

        // Fail before touching the Router: receiver must exist on-ledger and be a Wasm contract
        // (plain accounts / Stellar asset contracts cannot implement `ccip_receive`).
        match receiver_contract.executable() {
            Some(Executable::Wasm(_)) => {}
            None => return Err(CCIPError::ReceiverDoesNotExist),
            Some(Executable::Account) | Some(Executable::StellarAsset) => {
                return Err(CCIPError::ReceiverNotWasmContract);
            }
        }

        let any2stellar = AnyToStellarMessage {
            message_id: message_id.clone(),
            source_chain_selector: message.source_chain_selector,
            sender: message.sender.clone(),
            data: message.data.clone(),
            dest_token_amounts,
        };

        Self::route_message(
            env,
            &source_config.router,
            &env.current_contract_address(),
            message.source_chain_selector,
            &receiver_contract,
            &any2stellar,
        )
    }

    /// Decode a destination address that must be a contract (`C…` strkey): the
    /// routing receiver of a payload-carrying message, or a `dest_token_address`.
    fn contract_address_from_strkey_bytes(
        env: &Env,
        receiver: &Bytes,
    ) -> Result<Address, CCIPError> {
        match Self::receiver_from_strkey_bytes(env, receiver)? {
            ResolvedReceiver::Contract(address) => Ok(address),
            ResolvedReceiver::Account(_) => Err(CCIPError::ReceiverIsAccount),
        }
    }

    /// EVM `_isTokenOnlyTransfer`: an account (`G…`) receiver has no code, so its payload is
    /// dropped and only the tokens are delivered (EVM EOA parity). A contract receiver is
    /// token-only when the message has no data and a zero receive gas limit. Any other contract
    /// message is classified by `get_ccvs_for_message_internal`.
    fn is_token_only_transfer(env: &Env, message: &CcipMessageV1) -> Result<bool, CCIPError> {
        let no_payload = message.data.is_empty() && message.ccip_receive_gas_limit == 0;
        match Self::receiver_from_strkey_bytes(env, &message.receiver)? {
            ResolvedReceiver::Account(_) => Ok(true),
            ResolvedReceiver::Contract(_) => Ok(no_payload),
        }
    }

    /// Pool-required CCVs for an inbound token transfer (EVM `OffRamp._getCCVsFromPool`).
    /// Flattens [`PoolRequiredCCVs`] into a single `Vec<Address>` by appending `default_ccvs`
    /// when the pool reports `include_defaults = true` (or returned no CCVs at all, matching
    /// EVM's "empty list ⇒ use defaults" fallback).
    fn get_inbound_pool_required_ccvs(
        env: &Env,
        source_chain_selector: u64,
        requested_finality: u32,
        token_transfer_bytes: &Bytes,
        static_config: &StaticConfig,
        default_ccvs: &Vec<Address>,
    ) -> Result<Vec<Address>, CCIPError> {
        if token_transfer_bytes.is_empty() {
            return Ok(Vec::new(env));
        }

        let token_transfer = CcipTokenTransferV1::from_bytes(env, token_transfer_bytes)?;
        let registry = TokenAdminRegistryClient::new(env, &static_config.token_admin_registry);
        let dest_token =
            Self::contract_address_from_strkey_bytes(env, &token_transfer.dest_token_address)?;
        // `try_call` (`try_*`): registry/pool failures become per-message
        // `Failure`s instead of aborting the whole execute tx.
        let pool_address = try_call(
            registry.try_get_pool(&dest_token),
            CCIPError::TokenHandlingError,
        )?
        .ok_or(CCIPError::UnsupportedToken)?;
        let pool_client = TokenPoolClient::new(env, &pool_address);
        let amount = Self::bytes32_to_i128(env, &token_transfer.amount)?;
        let required = try_call(
            pool_client.try_get_required_ccvs(
                &dest_token,
                &source_chain_selector,
                &amount,
                &requested_finality,
                &token_transfer.extra_data,
                &MessageDirection::Inbound,
            ),
            CCIPError::TokenHandlingError,
        )?;

        let mut flattened: Vec<Address> = required.ccvs.clone();

        // M-13 / INV-DST-9: an empty pool-returned CCV list is a request to use the lane
        // defaults (EVM `OffRamp._getCCVsForMessage` treats an empty required list as
        // "use defaults"), NOT a request to verify nothing. Without this, a token-only
        // inbound message whose pool returns `{ccvs:[], include_defaults:false}` would
        // yield an empty `flattened` set and — combined with no lane-mandated CCVs — be
        // executed with ZERO verifier checks (verification bypass). Inbound
        // `SourceChainConfigArgs::validate` always configures non-empty `default_ccvs`,
        // so upgrading the empty pool list to defaults guarantees a non-empty verify set.
        // The `include_defaults` flag only layers defaults ON TOP of a non-empty pool list.
        if required.include_defaults || required.ccvs.is_empty() {
            for i in 0..default_ccvs.len() {
                if let Some(ccv) = default_ccvs.get(i) {
                    if !Self::is_in_list(&ccv, &flattened) {
                        flattened.push_back(ccv);
                    }
                }
            }
        }

        Ok(flattened)
    }

    /// The CCVs a token-only message must have, as in EVM `_getCCVsForMessage`'s token-only arm:
    /// the pool's required CCVs (lane defaults when the message carries no token) plus the
    /// lane-mandated CCVs. The receiver is not consulted, so there is no optional set.
    fn token_only_required_ccvs(
        env: &Env,
        message: &CcipMessageV1,
        source_config: &SourceChainConfig,
        static_config: &StaticConfig,
    ) -> Result<Vec<Address>, CCIPError> {
        let pool_required = if message.token_transfer.is_empty() {
            source_config.default_ccvs.clone()
        } else {
            Self::get_inbound_pool_required_ccvs(
                env,
                message.source_chain_selector,
                message.finality,
                &message.token_transfer,
                static_config,
                &source_config.default_ccvs,
            )?
        };
        let mut required: Vec<Address> = Vec::new(env);
        Self::dedup_append(&mut required, &pool_required);
        Self::dedup_append(&mut required, &source_config.lane_mandated_ccvs);
        Ok(required)
    }

    /// Off-chain counterpart of EVM `OffRamp.getCCVsForMessage`: the executor uses it to learn
    /// which CCVs `execute` checks. It makes the same receiver and pool calls as `execute`, so it
    /// is not read-only and costs as much on-chain.
    ///
    /// Returns `(required, optional, optional_threshold)`. A token-only message returns
    /// `token_only_required_ccvs`, no optional CCVs and a threshold of 0. A routed message returns
    /// the receiver's config merged with the pool and lane CCVs. Allowed finality is not returned,
    /// as on EVM; `execute` enforces it.
    pub fn get_ccvs_for_message(
        env: Env,
        encoded_message: Bytes,
    ) -> Result<(Vec<Address>, Vec<Address>, u32), CCIPError> {
        <Self as Initializable>::require_initialized(&env)?;
        let static_config = Self::get_static_config_internal(&env)?;
        let message = CcipMessageV1::from_bytes(&env, &encoded_message)?;
        let source_config =
            Self::get_source_chain_config_internal(&env, message.source_chain_selector)?;

        let delivery = if Self::is_token_only_transfer(&env, &message)? {
            MessageDelivery::TokenOnly
        } else {
            Self::get_ccvs_for_message_internal(&env, &message, &source_config, &static_config)?
        };
        match delivery {
            MessageDelivery::TokenOnly => Ok((
                Self::token_only_required_ccvs(&env, &message, &source_config, &static_config)?,
                Vec::new(&env),
                0,
            )),
            MessageDelivery::Route {
                required,
                optional,
                optional_threshold,
                ..
            } => Ok((required, optional, optional_threshold)),
        }
    }

    /// Decide how a message that is not token-only by `is_token_only_transfer` is delivered, by
    /// calling the receiver's `get_ccvs_and_finality_config` (EVM `_getCCVsFromReceiver` plus the
    /// merge in `_getCCVsForMessage`).
    ///
    /// A message with no data is token-only when the receiver has no Wasm code, or when the call
    /// aborts. Soroban reports a missing function and a trap the same way, as `Abort`, so both
    /// count. A message with data fails instead. A contract error from the receiver always fails
    /// the message: with that error if it is a `CCIPError` code, else with `ReceiverError`.
    ///
    /// Purity: Soroban has no `staticcall`, so this consult can write. It runs before token release
    /// and a trap rolls back, so only a config-returning receiver keeps writes on a rejected message.
    fn get_ccvs_for_message_internal(
        env: &Env,
        message: &CcipMessageV1,
        source_config: &SourceChainConfig,
        static_config: &StaticConfig,
    ) -> Result<MessageDelivery, CCIPError> {
        let receiver = Self::contract_address_from_strkey_bytes(env, &message.receiver)?;

        match receiver.executable() {
            Some(Executable::Wasm(_)) => {}
            _ if message.data.is_empty() => return Ok(MessageDelivery::TokenOnly),
            None => return Err(CCIPError::ReceiverDoesNotExist),
            Some(Executable::Account) | Some(Executable::StellarAsset) => {
                return Err(CCIPError::ReceiverNotWasmContract);
            }
        }

        // `get_ccvs_and_finality_config(source_chain_selector, sender)`: the second arg is the
        // message sender on the source chain (EVM `bytes sender`, forwarded by `OffRamp._getCCVsFromReceiver`).
        // Receivers may key required/optional CCVs or allowed finality off the sender, so forward the real
        // `message.sender` — not an empty `Bytes`, which would silently bypass sender-dependent policies.
        let mut args = soroban_sdk::Vec::new(env);
        args.push_back(message.source_chain_selector.into_val(env));
        args.push_back(message.sender.clone().into_val(env));

        // Every non-success arm below returns early, so these are assigned exactly once on the
        // only fall-through path (the `Ok(Ok(Ok(config)))` arm) — no pre-init / dead store.
        let required: Vec<Address>;
        let optional: Vec<Address>;
        let optional_threshold: u32;
        let allowed_finality: u32;

        match env.try_invoke_contract::<Result<CcvsAndFinalityConfig, CCIPError>, InvokeError>(
            &receiver,
            &Symbol::new(env, "get_ccvs_and_finality_config"),
            args,
        ) {
            Ok(Ok(Ok(config))) => {
                allowed_finality = config.allowed_finality_config;
                let pool_required = Self::get_inbound_pool_required_ccvs(
                    env,
                    message.source_chain_selector,
                    message.finality,
                    &message.token_transfer,
                    static_config,
                    &source_config.default_ccvs,
                )?;
                let (req, opt, thr) =
                    Self::merge_receiver_ccvs(env, &config, &pool_required, source_config)?;
                required = req;
                optional = opt;
                optional_threshold = thr;
            }
            Ok(Ok(Err(e))) => return Err(e),
            // A receiver contract error that is a `CCIPError` code keeps it; any other is `ReceiverError`.
            Err(Ok(InvokeError::Contract(code))) => {
                return Err(
                    CCIPError::try_from(soroban_sdk::Error::from_contract_error(code))
                        .unwrap_or(CCIPError::ReceiverError),
                )
            }
            Ok(Err(_)) => return Err(CCIPError::MessageDecodingError),
            Err(Ok(InvokeError::Abort)) if message.data.is_empty() => {
                return Ok(MessageDelivery::TokenOnly)
            }
            _ => return Err(CCIPError::ReceiverError),
        }

        Ok(MessageDelivery::Route {
            required,
            optional,
            optional_threshold,
            allowed_finality,
        })
    }

    /// Reject within-list duplicate CCVs (EVM `CCVConfigValidation._assertNoDuplicates`). Returns
    /// `InvalidConfig` on the first duplicate. Cross-list (required↔optional) overlap is intentionally
    /// NOT rejected here — EVM handles that by removing an optional that is also required and
    /// decrementing the threshold (see the optional-minus-required loop below).
    fn assert_no_duplicates(list: &Vec<Address>) -> Result<(), CCIPError> {
        for i in 0..list.len() {
            if let Some(a) = list.get(i) {
                for j in (i + 1)..list.len() {
                    if let Some(b) = list.get(j) {
                        if a == b {
                            return Err(CCIPError::InvalidConfig);
                        }
                    }
                }
            }
        }
        Ok(())
    }

    /// Append each address from `src` to `dst` unless already present (dedup via `is_in_list`).
    fn dedup_append(dst: &mut Vec<Address>, src: &Vec<Address>) {
        for i in 0..src.len() {
            if let Some(a) = src.get(i) {
                if !Self::is_in_list(&a, dst) {
                    dst.push_back(a);
                }
            }
        }
    }

    /// Pure merge of a receiver-reported `CcvsAndFinalityConfig` with the pool-required and
    /// lane CCV lists (EVM `_getCCVsFromReceiver` validation + the `_getCCVsForMessage` merge).
    /// Factored out of `get_ccvs_for_message` so the merge/threshold/defaults logic is unit-
    /// testable without a deployed receiver contract.
    ///
    /// Returns `(required, optional, optional_threshold)`.
    fn merge_receiver_ccvs(
        env: &Env,
        config: &CcvsAndFinalityConfig,
        pool_required: &Vec<Address>,
        source_config: &SourceChainConfig,
    ) -> Result<(Vec<Address>, Vec<Address>, u32), CCIPError> {
        // EVM `_getCCVsFromReceiver` calls `CCVConfigValidation._assertNoDuplicates` on both the
        // required and optional lists before the threshold check. Without this, a duplicate optional
        // (e.g. optional=[A,A], threshold=2) lets `ensure_quorum_present` count one attestation twice,
        // accepting a 2-of-2 policy with a single CCV. Reuse `InvalidConfig` (no dedicated code yet;
        // the EVM `DuplicateCCVNotAllowed` slot, 119, stays reserved for a future FIX-GROUP-D pass).
        Self::assert_no_duplicates(&config.required_ccvs)?;
        Self::assert_no_duplicates(&config.optional_ccvs)?;

        // EVM `_getCCVsFromReceiver`: optionalThreshold must be ≤ optionalCCVs.length.
        if config.optional_threshold > config.optional_ccvs.len() {
            return Err(CCIPError::InvalidOptionalThreshold);
        }

        // required = receiver.required + pool-required + lane-mandated, deduped.
        let mut required: Vec<Address> = Vec::new(env);
        Self::dedup_append(&mut required, &config.required_ccvs);
        Self::dedup_append(&mut required, pool_required);
        Self::dedup_append(&mut required, &source_config.lane_mandated_ccvs);

        // Stellar "include defaults" sentinel (EVM uses an `address(0)` marker): an empty
        // receiver-required list with threshold 0 ⇒ fold in the lane default CCVs.
        if config.required_ccvs.is_empty() && config.optional_threshold == 0 {
            Self::dedup_append(&mut required, &source_config.default_ccvs);
        }

        // optional = receiver.optional minus any entry already in required; for each removed
        // optional, decrement the threshold (≥0) — EVM :589-614.
        let mut optional: Vec<Address> = Vec::new(env);
        let mut optional_threshold = config.optional_threshold;
        for i in 0..config.optional_ccvs.len() {
            if let Some(opt) = config.optional_ccvs.get(i) {
                if Self::is_in_list(&opt, &required) {
                    optional_threshold = optional_threshold.saturating_sub(1);
                } else {
                    optional.push_back(opt);
                }
            }
        }

        Ok((required, optional, optional_threshold))
    }

    /// Pure quorum-presence check: every `required` CCV must be in `ccvs` (`RequiredCCVMissing`),
    /// and at least `optional_threshold` of `optional` must be present (`OptionalCCVQuorumNotReached`).
    /// Factored out of `verify_ccv_quorum` so the quorum logic is unit-testable without a live
    /// verifier. Does not invoke any verifier (the `verify_message` loop runs separately, after).
    fn ensure_quorum_present(
        required: &Vec<Address>,
        optional: &Vec<Address>,
        optional_threshold: u32,
        ccvs: &Vec<Address>,
    ) -> Result<(), CCIPError> {
        for i in 0..required.len() {
            if let Some(req) = required.get(i) {
                if !Self::is_in_list(&req, ccvs) {
                    return Err(CCIPError::RequiredCCVMissing);
                }
            }
        }

        let mut optional_present: u32 = 0;
        for i in 0..optional.len() {
            if let Some(opt) = optional.get(i) {
                if Self::is_in_list(&opt, ccvs) {
                    optional_present += 1;
                }
            }
        }
        if optional_present < optional_threshold {
            return Err(CCIPError::OptionalCCVQuorumNotReached);
        }

        Ok(())
    }

    /// Build the indices into the executor-supplied `ccvs` array that must actually be
    /// verified — mirroring EVM `_ensureCCVQuorumIsReached`'s `ccvsToQuery`/`dataIndexes`
    /// (OffRamp.sol:624-683). Only the required CCVs and the first `optional_threshold`
    /// present optional CCVs are queued; any other supplied CCV (an extra) is dropped and
    /// never forwarded to a verifier, so a reverting/slow extra CCV cannot grief or block
    /// delivery even when every required CCV attested correctly (INV-DST-20 / M-12 parity
    /// with EVM).
    ///
    /// Reuses `ensure_quorum_present` for the presence checks (`RequiredCCVMissing` /
    /// `OptionalCCVQuorumNotReached`), then records the matching supplied indices.
    /// `required` and `optional` are disjoint and deduped (see `get_ccvs_for_message`),
    /// and the supplied `ccvs` is deduped upstream, so each queued index is unique.
    fn build_verify_indices(
        env: &Env,
        required: &Vec<Address>,
        optional: &Vec<Address>,
        optional_threshold: u32,
        ccvs: &Vec<Address>,
    ) -> Result<Vec<u32>, CCIPError> {
        Self::ensure_quorum_present(required, optional, optional_threshold, ccvs)?;

        let mut indices: Vec<u32> = Vec::new(env);

        // Required: each is guaranteed present above; record its first index in `ccvs`.
        for i in 0..required.len() {
            if let Some(req) = required.get(i) {
                if let Some(idx) = Self::index_in_list(&req, ccvs) {
                    indices.push_back(idx);
                }
            }
        }

        // Optional: collect first matches only up to `optional_threshold` (EVM L658-669),
        // so once the threshold is met an over-supplied optional that would revert is not
        // queried and cannot grief delivery.
        let mut optional_present: u32 = 0;
        for i in 0..optional.len() {
            if optional_present >= optional_threshold {
                break;
            }
            if let Some(opt) = optional.get(i) {
                if let Some(idx) = Self::index_in_list(&opt, ccvs) {
                    indices.push_back(idx);
                    optional_present += 1;
                }
            }
        }

        Ok(indices)
    }

    /// Verify exactly the CCVs at `indices` into the supplied `ccvs`/`verifier_results`
    /// (EVM `executeSingleMessage` iterates only `ccvsToQuery`, OffRamp.sol:342-351).
    /// `indices` is produced by `build_verify_indices`, so extras are already excluded.
    fn verify_ccvs_at(
        env: &Env,
        source_chain_selector: u64,
        message_id: &BytesN<32>,
        ccvs: &Vec<Address>,
        verifier_results: &Vec<Bytes>,
        indices: &Vec<u32>,
    ) -> Result<(), CCIPError> {
        // Validate the total number of CCVs specified
        if indices.len() >= MAX_CCV_COUNT.into() {
            return Err(CCIPError::CCVLengthTooLarge);
        }

        for n in 0..indices.len() {
            let i = indices.get(n).ok_or(CCIPError::CCVLengthMismatch)?;
            let ccv = ccvs.get(i).ok_or(CCIPError::CCVLengthMismatch)?;
            let result = verifier_results
                .get(i)
                .ok_or(CCIPError::CCVLengthMismatch)?;

            let vvr = VersionedVerifierResolverClient::new(env, &ccv);
            // A trap maps to `CCVQuorumNotMet`, matching the verifier-failure
            // mapping below.
            let verifier_address = try_call(
                vvr.try_get_inbound_implementation(&result),
                CCIPError::CCVQuorumNotMet,
            )?;

            // Typed, compile-time-checked dispatch to the resolved verifier — EVM-parity with
            // `ICrossChainVerifierV1(implAddress).verifyMessage(...)`. Retires the prior
            // magic-string `env.invoke_contract(.., &Symbol::new(env, "verify_message"), ..)`.
            //
            // `try_verify_message` catches BOTH a typed CCIPError returned by the verifier (e.g.
            // #71 ThresholdNotMet / #72 UnexpectedSigner) AND a host trap (e.g. secp256k1_recover
            // trapping on a non-matching signature). This mirrors EVM `OffRamp.executeSingleMessage`'s
            // per-message try/catch: any verifier failure becomes a retryable `Failure` (recorded by
            // `execute`'s per-message catch, lib.rs:216-224) rather than reverting the whole tx — the
            // prior `invoke_contract` only surfaced returned errors and let host traps revert.
            let verifier = CrossChainVerifierClient::new(env, &verifier_address);
            match verifier.try_verify_message(&source_chain_selector, message_id, &result) {
                Ok(Ok(())) => {}
                // The verifier returned a CCIPError (its error code cannot decode to `()`) or a
                // non-convertible value ⇒ it rejected the message. The specific code is not
                // recoverable through the typed client (EVM `try/catch` likewise drops the revert
                // reason); we surface a generic verification-failure code as a retryable `Failure`.
                Ok(Err(_decode)) => return Err(CCIPError::CCVQuorumNotMet),
                // Host trap (e.g. `secp256k1_recover` trapping on a non-matching signature) ⇒ the
                // verifier failed to verify this message. Caught here (rather than reverting the
                // whole tx) so `execute` records a retryable `Failure` — EVM `executeSingleMessage`
                // try/catch parity.
                Err(_invoke) => return Err(CCIPError::CCVQuorumNotMet),
            }
        }
        Ok(())
    }

    /// Verify the CCV quorum for a message (EVM `_getCCVsForMessage` and
    /// `_ensureCCVQuorumIsReached`), and return whether the receiver should be called.
    ///
    /// A token-only message needs every CCV in `token_only_required_ccvs`. A routed message first
    /// has its finality checked against the receiver's config. It then needs every required CCV
    /// and at least `optional_threshold` of the optional ones. Only the required CCVs and the
    /// first `optional_threshold` optional CCVs present are verified. Any other CCV the executor
    /// supplies is never called, so it cannot block delivery.
    fn verify_ccv_quorum(
        env: &Env,
        source_chain_selector: u64,
        message_id: &BytesN<32>,
        message: &CcipMessageV1,
        ccvs: &Vec<Address>,
        verifier_results: &Vec<Bytes>,
        source_config: &SourceChainConfig,
        static_config: &StaticConfig,
        is_token_only: bool,
    ) -> Result<bool, CCIPError> {
        let delivery = if is_token_only {
            MessageDelivery::TokenOnly
        } else {
            Self::get_ccvs_for_message_internal(env, message, source_config, static_config)?
        };

        match delivery {
            MessageDelivery::TokenOnly => {
                let required =
                    Self::token_only_required_ccvs(env, message, source_config, static_config)?;
                let verify_indices =
                    Self::build_verify_indices(env, &required, &Vec::new(env), 0, ccvs)?;
                Self::verify_ccvs_at(
                    env,
                    source_chain_selector,
                    message_id,
                    ccvs,
                    verifier_results,
                    &verify_indices,
                )?;
                Ok(false)
            }
            MessageDelivery::Route {
                required,
                optional,
                optional_threshold,
                allowed_finality,
            } => {
                finality_codec::ensure_requested_finality_allowed(
                    message.finality,
                    allowed_finality,
                )?;
                let verify_indices = Self::build_verify_indices(
                    env,
                    &required,
                    &optional,
                    optional_threshold,
                    ccvs,
                )?;
                Self::verify_ccvs_at(
                    env,
                    source_chain_selector,
                    message_id,
                    ccvs,
                    verifier_results,
                    &verify_indices,
                )?;
                Ok(true)
            }
        }
    }

    /// Route a verified message through the Router to the receiver contract (EVM `_callReceiver` analogue).
    fn route_message(
        env: &Env,
        router: &Address,
        offramp: &Address,
        source_chain_selector: u64,
        receiver: &Address,
        message: &AnyToStellarMessage,
    ) -> Result<(), CCIPError> {
        let mut args = soroban_sdk::Vec::new(env);
        args.push_back(offramp.into_val(env));
        args.push_back(source_chain_selector.into_val(env));
        args.push_back(receiver.into_val(env));
        args.push_back(message.clone().into_val(env));

        // `try_invoke_contract` at the offramp→router seam mirrors EVM's outer-frame
        // try/catch around `_callReceiver` (`OffRamp.sol:399-409`): the Router surfaces
        // receiver failures as typed `CCIPError`s (its own `try_invoke_contract` on
        // `ccip_receive`, router/src/lib.rs:273-282), and those must reach
        // `execute_single_message` as typed errors — recorded as a retryable `Failure`
        // for token-less messages (EVM parity) or trapped by the L-10 post-release
        // guard for token-carrying ones. The prior non-try `invoke_contract` PANICS on
        // ANY callee error — typed `Err` returns included (a host-level failure
        // carrying the callee's error status; caller writes made before the invoke
        // roll back with it) — so the `?` that followed was unreachable dead code:
        // every router-returned error already trapped the whole `execute` tx, silently
        // skipping EVM's FAILURE recording. Same idiom as the receiver consult
        // (`get_ccvs_and_finality_config`, lib.rs:763).
        match env.try_invoke_contract::<Result<(), CCIPError>, InvokeError>(
            router,
            &Symbol::new(env, "route_message"),
            args,
        ) {
            Ok(Ok(Ok(()))) => Ok(()),
            // The router returned a typed error — receiver failure surfaced by
            // `Router.route_message`, curse check, authorization, ... — propagate it.
            Ok(Ok(Err(e))) => Err(e),
            // The router trapped or returned a non-convertible value — mirror EVM's
            // catch-all (`OffRamp.sol` catches any revert/panic from `_callReceiver`)
            // as a generic `ReceiverError`, recorded/trapped like any other routing
            // failure rather than reverting the whole `execute` tx.
            _ => Err(CCIPError::ReceiverError),
        }
    }

    // ========================================
    // Internal — Token Handling
    // ========================================

    /// Decode the token transfer, resolve the destination pool via
    /// TokenAdminRegistry, call `release_or_mint`, and return the
    /// resulting `TokenAmount` for the receiver.
    ///
    /// `requested_finality` is forwarded from the cross-chain message and drives
    /// FTF inbound rate limit bucket selection in the pool. When the source is an
    /// EVM chain, this may be non-zero (WAIT_FOR_SAFE, block depth, etc.),
    /// reflecting higher reorg risk that the pool's FTF inbound limits guard.
    ///
    /// `message_receiver` is the message-level receiver (an ASCII `C…`/`G…`
    /// strkey on this destination chain). When the transfer's `token_receiver`
    /// is empty, tokens are released/minted to `message_receiver` — EVM parity
    /// (INV-TR-3): EVM defaults an empty `tokenReceiver` to `message.receiver`
    /// outbound (`OnRamp.sol:311`); this defends inbound for sources that
    /// don't default. The fallback decodes through the same strkey typing.
    fn release_or_mint_single_token(
        env: &Env,
        token_transfer_bytes: &Bytes,
        original_sender: &Bytes,
        message_receiver: &Bytes,
        source_chain_selector: u64,
        requested_finality: u32,
        static_config: &StaticConfig,
    ) -> Result<Vec<TokenAmount>, CCIPError> {
        let token_transfer = CcipTokenTransferV1::from_bytes(env, token_transfer_bytes)?;

        let registry = TokenAdminRegistryClient::new(env, &static_config.token_admin_registry);

        let dest_token =
            Self::contract_address_from_strkey_bytes(env, &token_transfer.dest_token_address)?;

        // `try_call` on the registry lookup; the pool call below deliberately
        // stays non-try (documented divergence).
        let pool_address = try_call(
            registry.try_get_pool(&dest_token),
            CCIPError::TokenHandlingError,
        )?
        .ok_or(CCIPError::UnsupportedToken)?;

        let pool_client = TokenPoolClient::new(env, &pool_address);

        let amount = Self::bytes32_to_i128(env, &token_transfer.amount)?;

        // EVM parity (INV-TR-3): empty tokenReceiver ⇒ message receiver.
        let receiver_bytes = if token_transfer.token_receiver.len() != 0 {
            &token_transfer.token_receiver
        } else {
            message_receiver
        };
        // Option B: the strkey version byte types the token destination. A `G…`
        // account receives tokens with NO existence check — SEP-41 balances
        // live in the token contract keyed by `Address`, so the keyholder
        // recovers them by creating the account (nothing is lost even if the
        // account does not exist yet). A `C…` contract must be a deployed Wasm
        // contract: undeployed receivers fail retryably
        // (`ReceiverDoesNotExist`) so deterministic deploy-later flows still
        // deliver on re-execution instead of minting into the void
        // (docs/token-receiver-encoding-options.md).
        let receiver_address = match Self::receiver_from_strkey_bytes(env, receiver_bytes)? {
            ResolvedReceiver::Account(address) => address,
            ResolvedReceiver::Contract(address) => match address.executable() {
                Some(Executable::Wasm(_)) => address,
                None => return Err(CCIPError::ReceiverDoesNotExist),
                // A SAC id is a contract, not an account; it stays a rejected receiver.
                Some(Executable::StellarAsset) | Some(Executable::Account) => {
                    return Err(CCIPError::ReceiverNotWasmContract);
                }
            },
        };

        // Deliberate divergence from EVM's letter, documented so a future parity
        // sweep doesn't re-flag it: EVM `OffRamp._releaseOrMintSingleToken`
        // (`OffRamp.sol:820-835`) wraps `releaseOrMint` in try/catch and re-raises
        // `TokenHandlingError`, which the outer `execute` catches to record a
        // retryable FAILURE. Here the pool call stays NON-try (user-confirmed
        // decision; the registry lookup above IS try-converted — only the pool
        // call diverges): a pool failure — host trap OR typed `Err` (non-try
        // client methods panic on ANY callee error, including typed errors; only
        // `try_` variants receive them as values) — reverts the whole `execute`
        // transaction (message stays `Untouched`, retryable by resubmission) —
        // outcome-equivalent retryability, at the cost of no on-chain FAILURE
        // record/event for pool errors.
        //
        let local_decimals = soroban_sdk::token::Client::new(env, &dest_token).decimals();
        let remote_decimals = parse_remote_decimals(&token_transfer.extra_data, local_decimals)
            .unwrap_or_else(|e| env.panic_with_error(e));
        let expected_amount = calculate_local_amount(amount, remote_decimals, local_decimals)
            .unwrap_or_else(|e| env.panic_with_error(e));

        // Verify actual delivery: snapshot the receiver balance before calling the
        // pool so a malicious/faulty pool cannot claim success without delivering.
        let pre_balance =
            soroban_sdk::token::Client::new(env, &dest_token).balance(&receiver_address);
        let release_result = pool_client.release_or_mint(
            &env.current_contract_address(),
            &ReleaseOrMintIn {
                original_sender: original_sender.clone(),
                remote_chain_selector: source_chain_selector,
                receiver: receiver_address.clone(),
                amount,
                local_token: dest_token.clone(),
                source_pool_address: token_transfer.source_pool_address,
                source_pool_data: token_transfer.extra_data,
            },
            &requested_finality,
        );

        // Post-call: measure the delivered amount and require it to match both the
        // pool-reported amount and the signed message amount. A mismatch traps,
        // rolling back the whole transaction (message stays `Untouched`, retryable).
        let delivered = if receiver_address == pool_address {
            release_result.destination_amount
        } else {
            let post_balance =
                soroban_sdk::token::Client::new(env, &dest_token).balance(&receiver_address);
            if post_balance < pre_balance {
                env.panic_with_error(CCIPError::TokenHandlingError);
            }
            post_balance - pre_balance
        };
        if delivered != release_result.destination_amount || delivered != expected_amount {
            env.panic_with_error(CCIPError::TokenHandlingError);
        }

        let mut amounts = Vec::new(env);
        amounts.push_back(TokenAmount {
            token: dest_token,
            amount: delivered,
        });
        Ok(amounts)
    }

    /// Decode a destination address from its wire bytes: the ASCII strkey
    /// string (`C…` contract / `G…` account) — Option B,
    /// docs/token-receiver-encoding-options.md. `Strkey::from_slice` validates
    /// the base32 encoding and the CRC16 checksum, so a malformed address
    /// fails here, before quorum, token movement, or routing. Other strkey
    /// families (muxed, pre-auth, …) are not CCIP receivers.
    fn receiver_from_strkey_bytes(env: &Env, bytes: &Bytes) -> Result<ResolvedReceiver, CCIPError> {
        let len = bytes.len() as usize;
        if len == 0 || len > Strkey::MAX_ENCODED_LEN {
            return Err(CCIPError::InvalidReceiverAddress);
        }
        let mut buf = [0u8; Strkey::MAX_ENCODED_LEN];
        for i in 0..len {
            buf[i] = bytes
                .get(i as u32)
                .ok_or(CCIPError::InvalidReceiverAddress)? as u8;
        }
        let sk = Strkey::from_slice(&buf[..len]).map_err(|_| CCIPError::InvalidReceiverAddress)?;
        let encoded = sk.to_string();
        match sk {
            Strkey::Contract(_) => Ok(ResolvedReceiver::Contract(Address::from_str(
                env,
                encoded.as_str(),
            ))),
            Strkey::PublicKeyEd25519(_) => Ok(ResolvedReceiver::Account(Address::from_str(
                env,
                encoded.as_str(),
            ))),
            _ => Err(CCIPError::UnsupportedReceiverStrkey),
        }
    }

    /// Convert a 32-byte big-endian uint256 to i128 (lower 16 bytes).
    ///
    /// EVM carries token amounts as `uint256`; Stellar narrows to `i128`. Two
    /// ranges are out of `i128`'s non-negative envelope and must be rejected
    /// cleanly rather than silently mis-decoded (INV-ENC-10/12):
    ///   * upper 16 bytes non-zero  ⇒ value ≥ 2^128 (far above `i128::MAX`)
    ///   * bit 127 set (`arr[16] & 0x80 != 0`) ⇒ value ∈ [2^127, 2^128), which
    ///     `i128::from_be_bytes` would re-interpret as a *negative* amount.
    fn bytes32_to_i128(_env: &Env, bytes: &BytesN<32>) -> Result<i128, CCIPError> {
        let arr = bytes.to_array();
        // Ensure upper 16 bytes are zero (value fits in i128)
        for b in &arr[..16] {
            if *b != 0 {
                return Err(CCIPError::TokenHandlingError);
            }
        }
        // INV-ENC-10/12: reject the sign bit. A high bit set on byte 16 means the
        // value is ≥ 2^127, which is outside `i128`'s positive range and would
        // decode to a negative amount if copied verbatim into `from_be_bytes`.
        if arr[16] & 0x80 != 0 {
            return Err(CCIPError::TokenHandlingError);
        }
        let mut amount_bytes = [0u8; 16];
        amount_bytes.copy_from_slice(&arr[16..]);
        Ok(i128::from_be_bytes(amount_bytes))
    }

    // ========================================
    // Internal — Storage Helpers
    // ========================================

    fn get_static_config_internal(env: &Env) -> Result<StaticConfig, CCIPError> {
        env.storage()
            .instance()
            .get(&STATIC_CONFIG)
            .ok_or(CCIPError::NotInitialized)
    }

    fn get_source_chain_config_internal(
        env: &Env,
        source_chain_selector: u64,
    ) -> Result<SourceChainConfig, CCIPError> {
        let source_chains: Map<u64, SourceChainConfig> = env
            .storage()
            .instance()
            .get(&SOURCE_CHAINS)
            .ok_or(CCIPError::SourceChainNotEnabled)?;

        source_chains
            .get(source_chain_selector)
            .ok_or(CCIPError::SourceChainNotEnabled)
    }

    fn get_execution_state_internal(env: &Env, message_id: &BytesN<32>) -> MessageExecutionState {
        let key = DataKey::ExecState(message_id.clone());
        env.storage()
            .persistent()
            .get(&key)
            .unwrap_or(MessageExecutionState::Untouched)
    }

    fn set_execution_state(env: &Env, message_id: &BytesN<32>, state: MessageExecutionState) {
        let key = DataKey::ExecState(message_id.clone());
        env.storage().persistent().set(&key, &state);
        env.storage()
            .persistent()
            .extend_ttl(&key, TTL_THRESHOLD, TTL_EXTEND_TO);
    }

    /// Verify the onramp address is in the allowed set for the source chain.
    /// Compares keccak256 hashes of the onramp bytes against stored allowed hashes.
    fn verify_onramp_allowed(
        env: &Env,
        _source_chain_selector: u64,
        onramp_address: &Bytes,
        source_config: &SourceChainConfig,
    ) -> Result<(), CCIPError> {
        let onramp_hash: BytesN<32> = env.crypto().keccak256(onramp_address).into();

        for allowed_onramp in source_config.on_ramps.iter() {
            let allowed_hash: BytesN<32> = env.crypto().keccak256(&allowed_onramp).into();
            if onramp_hash == allowed_hash {
                return Ok(());
            }
        }

        Err(CCIPError::InvalidOnRampAddress)
    }

    /// Check if an address is in a list.
    fn is_in_list(addr: &Address, list: &Vec<Address>) -> bool {
        for item in list.iter() {
            if &item == addr {
                return true;
            }
        }
        false
    }

    /// Index of the first list entry equal to `addr`, if any (EVM
    /// `_ensureCCVQuorumIsReached` builds the same kind of `dataIndexes` mapping from required
    /// CCV addresses to their supplied positions). Used by `build_verify_indices` to queue
    /// only the required + counted-optional CCVs for verification (M-12 / INV-DST-20).
    fn index_in_list(addr: &Address, list: &Vec<Address>) -> Option<u32> {
        let mut i: u32 = 0;
        for item in list.iter() {
            if &item == addr {
                return Some(i);
            }
            i += 1;
        }
        None
    }
}

mod test;
