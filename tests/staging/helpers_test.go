package staging_tests

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/rs/zerolog"
	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/stellar/go-stellar-sdk/clients/rpcclient"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-ccip/chains/evm/gobindings/generated/latest/offramp"
	evmonramp "github.com/smartcontractkit/chainlink-ccip/chains/evm/gobindings/generated/latest/onramp"
	evmrouter "github.com/smartcontractkit/chainlink-ccip/chains/evm/gobindings/generated/v1_2_0/router"
	erc20 "github.com/smartcontractkit/chainlink-ccip/chains/evm/gobindings/generated/v1_5_1/factory_burn_mint_erc20"
	evmtokenpool "github.com/smartcontractkit/chainlink-ccip/chains/evm/gobindings/generated/v2_0_0/token_pool"
	"github.com/smartcontractkit/chainlink-ccv/build/devenv/cciptestinterfaces"
	devenvevm "github.com/smartcontractkit/chainlink-ccv/build/devenv/evm"
	bnmtokenbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/bnm_token"
	burnmintpoolbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/burn_mint_pool"
	ccipreceiverbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/ccip_receiver"
	offrampbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/offramp"
	onrampbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/onramp"
	rampregistrybindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/ramp_registry"
	rmnproxybindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/rmn_proxy"
	routerbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/router"
	vvrbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/versioned_verifier_resolver"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	ccvcommon "github.com/smartcontractkit/chainlink-stellar/ccv/common"
	destinationreader "github.com/smartcontractkit/chainlink-stellar/ccv/destination_reader"
	stellardeployment "github.com/smartcontractkit/chainlink-stellar/deployment"
	ccvchain "github.com/smartcontractkit/chainlink-stellar/tests/ccv/chain"
	helpers "github.com/smartcontractkit/chainlink-stellar/tests/testutils"
)

const (
	stellarPollInterval = 3 * time.Second
	evmPollInterval     = 15 * time.Second

	// sentEventLookbackLedgers absorbs a ledger closing between the pre-send
	// GetLatestLedger read and inclusion of the send transaction.
	sentEventLookbackLedgers uint32 = 2
)

// redactURL strips credentials, query, and path from an RPC URL before
// logging — provider URLs (STAGING_EVM_RPC_URL etc.) embed API keys there,
// and `go test -v` output lands in CI logs. Never log a raw URL.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "<unparsed-url>"
	}
	return u.Scheme + "://" + u.Host
}

// stagingEnv bundles the clients shared by the staging tests.
type stagingEnv struct {
	cfg      *stagingConfig
	rpc      *rpcclient.Client
	deployer *stellardeployment.Deployer
	router   *routerbindings.RouterClient
	onRampID string
	l        *zerolog.Logger
}

func newStagingEnv(t *testing.T, ctx context.Context) *stagingEnv {
	t.Helper()
	cfg := loadStagingConfig(t)

	l := zerolog.New(zerolog.NewTestWriter(t)).With().Timestamp().Logger()
	if cfg.Ephemeral {
		fundEphemeralStellarSender(t, ctx, cfg, &l)
	}
	rpc, deployer := newStellarClients(t, cfg.StellarRPCURL, cfg.NetworkPassphrase, cfg.Sender)
	router := routerbindings.NewRouterClient(deployer, cfg.RouterID)

	tv, err := router.TypeAndVersion(ctx)
	require.NoError(t, err, "Router.type_and_version — is %s=%s a Router on this network?", envStellarRouter, cfg.RouterID)

	onRampID := cfg.OnRampID
	if onRampID == "" {
		onRampID, err = router.GetOnramp(ctx, cfg.DestChainSelector)
		require.NoError(t, err, "Router.get_onramp(%d)", cfg.DestChainSelector)
	}

	// NOTE: cfg.FeeTokenID is deliberately NOT in this list — the FEE token is
	// a classic-asset SAC, not a WASM contract instance, so ContractWasmHash
	// rejects it; its code entry is the protocol-pinned built-in, always live.
	contractIDs := []string{cfg.RouterID, onRampID}
	contractIDs = append(contractIDs, cfg.CCVs...)
	if cfg.Executor != "" {
		contractIDs = append(contractIDs, cfg.Executor)
	}

	// The send path cross-calls beyond the front doors: OnRamp → FeeQuoter
	// (pricing), RMN proxy (curse gate), TokenAdminRegistry (token path), and
	// each CCV resolves to its verifier implementation (VVR → CommitteeVerifier).
	// An archived WASM among those makes the RPC re-upload it into every
	// simulation footprint and ccip_send fails with Error(WasmVm, UnexpectedSize)
	// even though get_fee (pure simulation) succeeded (see README "Setup").
	// Read the wiring from the OnRamp itself and extend ALL of it.
	onRampClient := onrampbindings.NewOnRampClient(deployer, onRampID)
	staticCfg, err := onRampClient.GetStaticConfig(ctx)
	require.NoError(t, err, "OnRamp get_static_config")
	dynCfg, err := onRampClient.GetDynamicConfig(ctx)
	require.NoError(t, err, "OnRamp get_dynamic_config")
	contractIDs = append(contractIDs, staticCfg.RmnProxy, staticCfg.TokenAdminRegistry, dynCfg.FeeQuoter)
	// The RMN proxy delegates to the RMN remote — extend it too (same
	// archived-WASM failure class).
	rmnRemote, rmnErr := rmnproxybindings.NewRmnProxyClient(deployer, staticCfg.RmnProxy).GetRmn(ctx)
	require.NoError(t, rmnErr, "RMN proxy get_rmn")
	contractIDs = append(contractIDs, rmnRemote)
	for _, ccv := range cfg.CCVs {
		impl, implErr := vvrbindings.NewVersionedVerifierResolverClient(deployer, ccv).
			GetOutboundImplementation(ctx, cfg.DestChainSelector, []byte{})
		require.NoErrorf(t, implErr, "resolve CCV %s outbound impl for dest %d", ccv, cfg.DestChainSelector)
		contractIDs = append(contractIDs, impl)
	}
	extendContractTTLs(t, ctx, deployer, &l, contractIDs...)

	l.Info().
		Str("rpc", redactURL(cfg.StellarRPCURL)).
		Str("router", cfg.RouterID).
		Str("routerVersion", tv).
		Str("onRamp", onRampID).
		Str("sender", cfg.Sender.Address()).
		Str("feeToken", cfg.FeeTokenID).
		Strs("ccvs", cfg.CCVs).
		Uint64("destChainSelector", cfg.DestChainSelector).
		Str("evmReceiver", cfg.EVMReceiver.Hex()).
		Bool("routerLegacyFeeArg", cfg.RouterLegacyFeeArg).
		Bool("execCheck", cfg.ExecCheckEnabled()).
		Msg("Staging environment")

	// A contract receiver given no callback gas runs out of gas immediately and
	// the message fails on the destination with ReceiverError(0x).
	if cfg.ExecCheckEnabled() && cfg.EVMGasLimit == 0 {
		code, err := dialEVM(t, ctx, cfg.EVMRPCURL).CodeAt(ctx, cfg.EVMReceiver, nil)
		require.NoError(t, err, "receiver code at %s", cfg.EVMReceiver.Hex())
		if len(code) > 0 {
			t.Fatalf("%s=0 but receiver %s is a contract: ccipReceive would get no gas and fail with ReceiverError(0x); set %s (e.g. %d)",
				envEVMGasLimit, cfg.EVMReceiver.Hex(), envEVMGasLimit, defaultEVMGasLimit)
		}
	}

	return &stagingEnv{cfg: cfg, rpc: rpc, deployer: deployer, router: router, onRampID: onRampID, l: &l}
}

// buildMessage builds a data-only StellarToAnyMessage addressed to the configured
// EVM receiver, encoding GenericExtraArgsV3 the way the Stellar OnRamp parses it.
func (e *stagingEnv) buildMessage(t *testing.T, data []byte) routerbindings.StellarToAnyMessage {
	t.Helper()

	executor := e.cfg.Executor
	if executor == "" {
		var err error
		executor, err = ccvcommon.ExecutorSentinelStrkey(ccvcommon.UseDefaultExecutorAddressRaw)
		require.NoError(t, err)
	}

	ccvArgs := make([][]byte, len(e.cfg.CCVs))
	for i := range ccvArgs {
		ccvArgs[i] = []byte{}
	}

	extraArgs, err := ccvcommon.EncodeExtraArgsV3(onrampbindings.GenericExtraArgsV3{
		Ccvs:     e.cfg.CCVs,
		CcvArgs:  ccvArgs,
		Executor: executor,
		GasLimit: e.cfg.EVMGasLimit,
	})
	require.NoError(t, err, "encode GenericExtraArgsV3")

	return routerbindings.StellarToAnyMessage{
		Receiver:  e.cfg.EVMReceiver.Bytes(),
		Data:      data,
		FeeToken:  e.cfg.FeeTokenID,
		ExtraArgs: extraArgs,
	}
}

// sentMessage is the result of a confirmed Stellar-side send.
type sentMessage struct {
	MessageID [32]byte
	Fee       *big.Int
	Event     *ccvchain.CCIPMessageSentEvent
}

// sendAndConfirm quotes the fee, calls Router.ccip_send and waits for the
// matching CCIPMessageSent event on the OnRamp.
func (e *stagingEnv) sendAndConfirm(t *testing.T, ctx context.Context, msg routerbindings.StellarToAnyMessage) sentMessage {
	t.Helper()

	fee, err := e.router.GetFee(ctx, e.cfg.DestChainSelector, msg)
	require.NoError(t, err, "Router.get_fee")
	e.l.Info().Str("fee", fee.String()).Msg("Fee quote")

	latest, err := e.rpc.GetLatestLedger(ctx)
	require.NoError(t, err)
	startLedger := latest.Sequence
	if startLedger > sentEventLookbackLedgers {
		startLedger -= sentEventLookbackLedgers
	}

	messageID, err := e.ccipSend(ctx, e.cfg.DestChainSelector, msg, fee)
	require.NoError(t, err, "Router.ccip_send")
	e.l.Info().Str("messageID", hexID(messageID)).Msg("ccip_send included")

	event := e.waitForSentEvent(t, ctx, startLedger, messageID)
	e.l.Info().
		Str("messageID", hexID(messageID)).
		Uint64("seqNum", event.SequenceNumber).
		Uint32("ledger", event.Ledger).
		Str("txHash", event.TxHash).
		Int("receipts", len(event.Receipts)).
		Msg("CCIPMessageSent observed on OnRamp")

	return sentMessage{MessageID: messageID, Fee: fee, Event: event}
}

// ccipSend calls Router.ccip_send. Routers built before bbc2d2b4 take a trailing
// fee_token_amount argument that the generated binding no longer emits, so with
// STAGING_ROUTER_LEGACY_FEE_ARG set the call is built by hand and passes fee.
func (e *stagingEnv) ccipSend(ctx context.Context, destChainSelector uint64, msg routerbindings.StellarToAnyMessage, fee *big.Int) ([32]byte, error) {
	if !e.cfg.RouterLegacyFeeArg {
		return e.router.CcipSend(ctx, e.cfg.Sender.Address(), destChainSelector, msg)
	}

	msgVal, err := msg.ToScVal()
	if err != nil {
		return [32]byte{}, fmt.Errorf("encode message: %w", err)
	}
	result, err := e.deployer.InvokeContract(ctx, e.cfg.RouterID, "ccip_send", []xdr.ScVal{
		scval.AddressToScVal(e.cfg.Sender.Address()),
		scval.Uint64ToScVal(destChainSelector),
		msgVal,
		scval.I128ToScVal(fee),
	})
	if err != nil {
		return [32]byte{}, fmt.Errorf("failed to call ccip_send (legacy fee arg): %w", err)
	}
	if result == nil {
		return [32]byte{}, fmt.Errorf("no return value from ccip_send")
	}
	return scval.Bytes32FromScVal(*result)
}

func (e *stagingEnv) waitForSentEvent(t *testing.T, ctx context.Context, startLedger uint32, messageID [32]byte) *ccvchain.CCIPMessageSentEvent {
	t.Helper()

	ctx, cancel := context.WithTimeout(ctx, e.cfg.SentEventTimeout)
	defer cancel()
	ticker := time.NewTicker(stellarPollInterval)
	defer ticker.Stop()

	var (
		lastErr     error
		scanned     int // CCIPMessageSent events seen in the scanned windows
		parseErrors int
	)
	fromLedger := startLedger
	for {
		// Bounded, advancing window: an unpaginated query from a fixed
		// startLedger only ever returns the server's first page of matches, so
		// an event beyond it would never be seen (see waitForStellarExecution).
		// The window only advances once it has been read: a failed query is
		// retried from the same ledger, or its event would be skipped for good.
		// GetEventsInRange reads the inclusive window [fromLedger, latest], so the
		// next window starts at latest+1.
		latest, err := e.rpc.GetLatestLedger(ctx)
		if err != nil {
			lastErr = err
			e.l.Warn().Err(err).Msg("getLatestLedger failed; retrying")
		} else if uint32(latest.Sequence) >= fromLedger {
			toLedger := uint32(latest.Sequence)
			events, err := destinationreader.GetEventsInRange(ctx, e.rpc, e.onRampID, fromLedger, toLedger, []string{ccvchain.CCIPMessageSentEventTopic})
			if err != nil {
				lastErr = err
				e.l.Warn().Err(err).Uint32("fromLedger", fromLedger).Uint32("toLedger", toLedger).Msg("getEvents failed; retrying the same window")
			} else {
				for _, raw := range events {
					scanned++
					ev, err := ccvchain.ParseCCIPMessageSentEvent(raw)
					if err != nil {
						parseErrors++
						lastErr = err
						e.l.Warn().Err(err).Str("txHash", raw.TransactionHash).Msg("unparseable CCIPMessageSent event")
						continue
					}
					if ev.MessageId == messageID {
						return ev
					}
				}
				fromLedger = toLedger + 1
			}
		}
		select {
		case <-ctx.Done():
			require.FailNowf(t, "CCIPMessageSent not observed",
				"message %s not seen on OnRamp %s in ledgers [%d, %d) within %s: scanned %d CCIPMessageSent events (%d unparseable); last error: %v. "+
					"Look up the ccip_send transaction hash logged above (\"submitted stellar transaction\") in the explorer.",
				hexID(messageID), e.onRampID, startLedger, fromLedger, e.cfg.SentEventTimeout, scanned, parseErrors, lastErr)
		case <-ticker.C:
		}
	}
}

// feeTokenBalance returns the sender's fee token balance via the token's `balance` entrypoint.
func (e *stagingEnv) feeTokenBalance(t *testing.T, ctx context.Context) *big.Int {
	t.Helper()
	res, err := e.deployer.SimulateContract(ctx, e.cfg.FeeTokenID, "balance",
		[]xdr.ScVal{scval.AddressToScVal(e.cfg.Sender.Address())})
	require.NoError(t, err, "fee token balance")
	require.NotNil(t, res, "fee token balance returned no value")
	bal, err := scval.I128FromScVal(*res)
	require.NoError(t, err)
	return bal
}

// evmExecWatcher polls the destination OffRamp for ExecutionStateChanged events.
type evmExecWatcher struct {
	client    *ethclient.Client
	offRamp   *offramp.OffRamp
	fromBlock uint64
}

// newEVMExecWatcher must be created before sending so fromBlock predates execution.
func (e *stagingEnv) newEVMExecWatcher(t *testing.T, ctx context.Context) *evmExecWatcher {
	t.Helper()
	client := dialEVM(t, ctx, e.cfg.EVMRPCURL)

	off, err := offramp.NewOffRamp(e.cfg.EVMOffRamp, client)
	require.NoError(t, err)

	head, err := client.BlockNumber(ctx)
	require.NoError(t, err)
	from := uint64(0)
	if head > e.cfg.EVMLookbackBlocks {
		from = head - e.cfg.EVMLookbackBlocks
	}
	return &evmExecWatcher{client: client, offRamp: off, fromBlock: from}
}

// evmRetryTransport retries rate-limited (429) and overloaded (503) gateway
// responses with backoff. Free-tier Sepolia providers throttle sporadically,
// and a single throttled call — even a setup BlockNumber — would otherwise
// fail the test.
type evmRetryTransport struct{ base http.RoundTripper }

func (t *evmRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	backoff := time.Second
	for attempt := 0; ; attempt++ {
		resp, err := t.base.RoundTrip(req)
		if err != nil || (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) || attempt == 4 {
			return resp, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if req.GetBody == nil {
			return nil, fmt.Errorf("request body not replayable after status %s", resp.Status)
		}
		body, err := req.GetBody()
		if err != nil {
			return nil, fmt.Errorf("replay request body: %w", err)
		}
		req.Body = body
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}

// dialEVMRPC dials the EVM RPC with the retrying transport.
func dialEVMRPC(ctx context.Context, rpcURL string) (*ethclient.Client, error) {
	rpcClient, err := rpc.DialOptions(ctx, rpcURL,
		rpc.WithHTTPClient(&http.Client{Transport: &evmRetryTransport{base: http.DefaultTransport}}))
	if err != nil {
		return nil, err
	}
	return ethclient.NewClient(rpcClient), nil
}

// dialEVM connects to the destination RPC; the client is closed at test cleanup.
func dialEVM(t *testing.T, ctx context.Context, rpcURL string) *ethclient.Client {
	t.Helper()
	client, err := dialEVMRPC(ctx, rpcURL)
	require.NoError(t, err, "dial %s", envEVMRPCURL)
	t.Cleanup(client.Close)
	return client
}

// waitForExecution blocks until the message reaches a terminal state on the EVM OffRamp.
func (e *stagingEnv) waitForExecution(t *testing.T, ctx context.Context, w *evmExecWatcher, messageID [32]byte) *offramp.OffRampExecutionStateChanged {
	t.Helper()

	ctx, cancel := context.WithTimeout(ctx, e.cfg.EVMExecTimeout)
	defer cancel()
	ticker := time.NewTicker(evmPollInterval)
	defer ticker.Stop()

	e.l.Info().
		Str("messageID", hexID(messageID)).
		Str("offRamp", e.cfg.EVMOffRamp.Hex()).
		Uint64("fromBlock", w.fromBlock).
		Dur("timeout", e.cfg.EVMExecTimeout).
		Msg("Waiting for ExecutionStateChanged on destination")

	var lastErr error
	for {
		ev, err := w.find(ctx, e.cfg.SourceChainSelector, messageID)
		if err != nil {
			lastErr = err
		} else if ev != nil && isTerminal(ev.State) {
			return ev
		}
		select {
		case <-ctx.Done():
			require.FailNowf(t, "message not executed on destination",
				"message %s not executed on OffRamp %s within %s (last RPC error: %v)",
				hexID(messageID), e.cfg.EVMOffRamp.Hex(), e.cfg.EVMExecTimeout, lastErr)
		case <-ticker.C:
		}
	}
}

func (w *evmExecWatcher) find(ctx context.Context, sourceSelector uint64, messageID [32]byte) (*offramp.OffRampExecutionStateChanged, error) {
	it, err := w.offRamp.FilterExecutionStateChanged(
		&bind.FilterOpts{Context: ctx, Start: w.fromBlock},
		[]uint64{sourceSelector}, nil, [][32]byte{messageID},
	)
	if err != nil {
		return nil, fmt.Errorf("filter ExecutionStateChanged: %w", err)
	}
	defer it.Close()

	var last *offramp.OffRampExecutionStateChanged
	for it.Next() {
		last = it.Event
	}
	return last, it.Error()
}

func isTerminal(state uint8) bool {
	s := cciptestinterfaces.MessageExecutionState(state)
	return s == cciptestinterfaces.ExecutionStateSuccess || s == cciptestinterfaces.ExecutionStateFailure
}

func hexID(id [32]byte) string {
	return "0x" + hex.EncodeToString(id[:])
}

// extendContractTTLs extends the instance and WASM code entries of every given
// contract to at least half the network's maximum TTL, paid by the deployer. Without it, an
// expired (or about-to-expire) WASM code entry makes the RPC node upload a
// fresh copy into every simulation footprint as it replays the contract, and a
// send transaction assembled on top of that footprint blows the transaction
// resource/size limit. Simulations then fail opaquely inside the VM with
// Error(WasmVm, UnexpectedSize). Extending first restores archived entries
// (auto-restore) and keeps footprints compact.
//
// Each contract gets its own transaction(s), and only when its entries have
// less than half the maximum left, so a run against warm contracts sends
// nothing. A contract with no TTL maintenance since deploy (the first run
// against a fresh environment) needs its half-max distance split across
// cap-sized transactions — one jump for a large code entry prices above the
// uint32 fee cap — so the extension is chunked (same total fee; the fee is
// linear in ledger-distance). Duplicate contract ids are extended once.
func extendContractTTLs(t *testing.T, ctx context.Context, deployer *stellardeployment.Deployer, l *zerolog.Logger, contractIDs ...string) {
	t.Helper()

	maxTTL, err := deployer.MaxEntryTTL(ctx)
	require.NoError(t, err, "read the network maximum TTL")

	seen := make(map[string]bool, len(contractIDs))
	for _, id := range contractIDs {
		if seen[id] {
			continue
		}
		seen[id] = true

		wasmHash, err := deployer.ContractWasmHash(ctx, id)
		require.NoError(t, err, "fetch WASM hash of %s", id)
		instanceKey, err := stellardeployment.ContractInstanceLedgerKey(id)
		require.NoError(t, err)
		keys := []xdr.LedgerKey{instanceKey, stellardeployment.ContractCodeLedgerKey(wasmHash)}

		liveUntil, err := deployer.ExtendTTLToChunked(ctx, keys, maxTTL/2)
		require.NoError(t, err, "extend TTLs of %s to half the maximum", id)
		l.Info().
			Str("contract", id).
			Uints32("liveUntilLedger", liveUntil).
			Msg("Contract instance and WASM TTLs at least half the network maximum")
	}
}

// ============================================================
// EVM → Stellar
// ============================================================

// evmToStellarEnv bundles the clients shared by the EVM → Stellar staging tests.
type evmToStellarEnv struct {
	cfg *evmToStellarConfig
	l   *zerolog.Logger

	evm      *ethclient.Client
	chainID  *big.Int
	sender   common.Address
	router   *evmrouter.Router
	onRamp   *evmonramp.OnRamp
	onRampAt common.Address

	stellarRPC    *rpcclient.Client
	deployer      *stellardeployment.Deployer
	offRampID     string
	offRampRaw    []byte
	receiver      *ccipreceiverbindings.ExampleCcipReceiverClient
	receiverBytes []byte
}

func newEVMToStellarEnv(t *testing.T, ctx context.Context) *evmToStellarEnv {
	t.Helper()
	cfg := loadEVMToStellarConfig(t)
	l := zerolog.New(zerolog.NewTestWriter(t)).With().Timestamp().Logger()

	client, err := dialEVMRPC(ctx, cfg.EVMRPCURL)
	require.NoError(t, err, "dial %s", envEVMRPCURL)
	t.Cleanup(client.Close)
	chainID, err := client.ChainID(ctx)
	require.NoError(t, err)

	// Ephemeral mode: the config generated zero-privilege keys. The Stellar
	// account only simulates reads and pays TTL-extension transactions, so
	// Friendbot XLM suffices; the EVM sender needs ETH for ccipSend, dispensed
	// by the low-privilege Sepolia treasury (Sepolia has no CI-friendly faucet).
	if cfg.StellarEphemeral {
		if err := helpers.FundViaFriendbot(cfg.FriendbotURL, cfg.StellarAccount.Address()); err != nil {
			t.Fatalf("fund ephemeral Stellar account %s via Friendbot (%s): %v", cfg.StellarAccount.Address(), cfg.FriendbotURL, err)
		}
	}
	if cfg.EVMephemeral {
		// Return the sender's leftover ETH to the treasury after the test —
		// Sepolia ETH is scarce, so ephemeral keys must not abandon it.
		// Registered BEFORE funding: a post-broadcast abort (balance RPC
		// failure, 2m timeout) must still sweep a transfer that mines later.
		funding := &evmFundingState{}
		t.Cleanup(func() { sweepEphemeralETH(t, cfg, funding) })
		fundEphemeralEVMSender(t, ctx, cfg, client, chainID, funding)
	}

	router, err := evmrouter.NewRouter(cfg.EVMRouter, client)
	require.NoError(t, err)
	onRampAt, err := router.GetOnRamp(&bind.CallOpts{Context: ctx}, cfg.StellarChainSelector)
	require.NoError(t, err, "EVM Router.getOnRamp(%d)", cfg.StellarChainSelector)
	require.NotEqual(t, common.Address{}, onRampAt, "EVM Router %s has no OnRamp for Stellar chain %d", cfg.EVMRouter.Hex(), cfg.StellarChainSelector)
	onRamp, err := evmonramp.NewOnRamp(onRampAt, client)
	require.NoError(t, err)

	stellarRPC, deployer := newStellarClients(t, cfg.StellarRPCURL, cfg.NetworkPassphrase, cfg.StellarAccount)
	offRampID := cfg.OffRampID
	if offRampID == "" {
		entries, err := routerbindings.NewRouterClient(deployer, cfg.StellarRouterID).GetOfframps(ctx)
		require.NoError(t, err, "Stellar Router.get_offramps")
		for _, e := range entries {
			if e.SourceChainSelector == cfg.EVMChainSelector {
				offRampID = e.Offramp
				break
			}
		}
		require.NotEmpty(t, offRampID, "Stellar Router %s has no OffRamp for EVM chain %d", cfg.StellarRouterID, cfg.EVMChainSelector)
	}
	// Destination-side wire form, probed from the live lane: 56 = the ASCII
	// strkey (Option B contracts + lane config); 32 = the pre-upgrade raw id.
	// The fixtures adapt so the tests run against both environments.
	destCfg, err := onRamp.GetDestChainConfig(&bind.CallOpts{Context: ctx}, cfg.StellarChainSelector)
	require.NoError(t, err, "OnRamp getDestChainConfig(%d)", cfg.StellarChainSelector)
	var offRampRaw, receiverBytes []byte
	switch destCfg.AddressBytesLength {
	case 56:
		offRampRaw = []byte(offRampID)
		receiverBytes = []byte(cfg.ReceiverID)
	case 32:
		offRampRaw, err = strkey.Decode(strkey.VersionByteContract, offRampID)
		require.NoError(t, err)
		receiverBytes, err = strkey.Decode(strkey.VersionByteContract, cfg.ReceiverID)
		require.NoError(t, err)
	default:
		t.Fatalf("lane to Stellar has addressBytesLength %d: not configured, or neither the pre-upgrade (32) nor Option B (56) form",
			destCfg.AddressBytesLength)
	}

	// These tests submit only EVM transactions, but they simulate Stellar calls
	// (Router.get_offramps, receiver views) and the OffRamp/executor read the
	// receiver's WASM on execution — keep those entries live.
	extendContractTTLs(t, ctx, deployer, &l, cfg.StellarRouterID, offRampID, cfg.ReceiverID)

	// The example receiver rejects messages from source chains it hasn't enabled
	// (ccip_receive → InvalidChainForClient), which would surface as an execution
	// Failure long after the send. Check it up front.
	receiver := ccipreceiverbindings.NewExampleCcipReceiverClient(deployer, cfg.ReceiverID)
	recvRouter, err := receiver.GetRouter(ctx)
	require.NoError(t, err, "receiver %s get_router — is it an ExampleCcipReceiver?", cfg.ReceiverID)
	require.Equal(t, cfg.StellarRouterID, recvRouter, "receiver is bound to a different Stellar Router")
	remote, err := receiver.GetRemoteChainConfig(ctx, cfg.EVMChainSelector)
	require.NoError(t, err)
	if len(remote.ExtraArgs) == 0 {
		t.Fatalf("receiver %s has not enabled source chain %d, so ccip_receive would fail with InvalidChainForClient; as its owner run:\n"+
			"  stellar contract invoke --id %s --source-account <owner> --network testnet -- enable_remote_chain --caller <owner> --dest_chain_selector %d --extra_args 01 --allowed_finality_config 0",
			cfg.ReceiverID, cfg.EVMChainSelector, cfg.ReceiverID, cfg.EVMChainSelector)
	}

	env := &evmToStellarEnv{
		cfg: cfg, l: &l,
		evm: client, chainID: chainID, sender: crypto.PubkeyToAddress(cfg.EVMSender.PublicKey),
		router: router, onRamp: onRamp, onRampAt: onRampAt,
		stellarRPC: stellarRPC, deployer: deployer, offRampID: offRampID, offRampRaw: offRampRaw,
		receiver: receiver, receiverBytes: receiverBytes,
	}
	l.Info().
		Str("evmRPC", redactURL(cfg.EVMRPCURL)).
		Str("evmRouter", cfg.EVMRouter.Hex()).
		Str("evmOnRamp", onRampAt.Hex()).
		Str("evmSender", env.sender.Hex()).
		Str("feeToken", env.feeTokenLabel()).
		Str("stellarOffRamp", offRampID).
		Str("stellarReceiver", cfg.ReceiverID).
		Uint64("stellarChainSelector", cfg.StellarChainSelector).
		Uint32("gasLimit", cfg.StellarGasLimit).
		Msg("EVM → Stellar staging environment")
	return env
}

// promptTxPricing returns EIP-1559 tip/feeCap values that guarantee prompt
// inclusion. Sepolia's base fee is currently ~tens of wei, so a LEGACY tx at
// SuggestGasPrice (≈18 wei) sits only ~1 wei above it and strands in the
// mempool whenever the base fee ticks up — observed live: the treasury
// transfers mined ~30 minutes after submission, long after the tests' 2-minute
// budgets. A 1-gwei tip dominates Sepolia's tip market and costs a 21k-gas
// transfer ≈0.000021 ETH; feeCap = 2×baseFee+tip keeps the tx valid even if
// the base fee doubles while it waits.
type promptPricing struct{ tip, feeCap *big.Int }

func promptTxPricing(t *testing.T, ctx context.Context, client *ethclient.Client) (promptPricing, error) {
	t.Helper()
	head, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		return promptPricing{}, fmt.Errorf("latest header: %w", err)
	}
	if head.BaseFee == nil {
		return promptPricing{}, fmt.Errorf("chain has no EIP-1559 base fee (head %s)", head.Number)
	}
	tip := big.NewInt(1_000_000_000) // 1 gwei
	feeCap := new(big.Int).Mul(head.BaseFee, big.NewInt(2))
	feeCap = feeCap.Add(feeCap, tip)
	return promptPricing{tip: tip, feeCap: feeCap}, nil
}

// promptTransferGas estimates the gas limit for a plain ETH transfer. Never
// hardcode 21k: a transfer to a fresh (non-existent) account costs far more
// (observed ~207k on 2026 Sepolia), and an intrinsically-invalid tx burns all
// its gas without moving value (the Nov 23 "not visible after 2m" failures).
func promptTransferGas(ctx context.Context, client *ethclient.Client,
	from, to common.Address, value *big.Int) (uint64, error) {
	gas, err := client.EstimateGas(ctx, ethereum.CallMsg{From: from, To: &to, Value: value})
	if err != nil {
		return 0, fmt.Errorf("estimate transfer gas: %w", err)
	}
	if gas < 21_000 {
		gas = 21_000 // some nodes estimate below the 21k pool admission floor
	}
	return gas * 13 / 10, nil // 30% headroom for state drift before inclusion
}

// promptTransferTxData assembles a prompt-inclusion transfer with an
// estimated gas limit.
func promptTransferTxData(t *testing.T, ctx context.Context, client *ethclient.Client,
	from, to common.Address, value *big.Int, nonce uint64) types.TxData {
	t.Helper()
	pricing, err := promptTxPricing(t, ctx, client)
	require.NoError(t, err)
	gas, err := promptTransferGas(ctx, client, from, to, value)
	require.NoError(t, err)
	return &types.DynamicFeeTx{
		Nonce:     nonce,
		To:        &to,
		Value:     value,
		Gas:       gas,
		GasTipCap: pricing.tip,
		GasFeeCap: pricing.feeCap,
	}
}

// evmFundingState carries the funding transfer out of fundEphemeralEVMSender
// so the sweep can recover funds from a transfer that is still in flight
// when funding aborts after broadcasting.
type evmFundingState struct {
	txHash common.Hash
}

// fundEphemeralEVMSender sends cfg.EVMFundETH wei from the low-privilege
// Sepolia treasury (a plain holder of testnet ETH — Sepolia has no
// CI-friendly faucet) to the config-generated EVM sender, then waits for the
// funds to appear so the sender's first ccipSend cannot race the transfer.
func fundEphemeralEVMSender(t *testing.T, ctx context.Context, cfg *evmToStellarConfig, client *ethclient.Client, chainID *big.Int, funding *evmFundingState) {
	t.Helper()
	from := crypto.PubkeyToAddress(cfg.EVMTreasury.PublicKey)
	to := crypto.PubkeyToAddress(cfg.EVMSender.PublicKey)

	bal, err := client.BalanceAt(ctx, from, nil)
	require.NoError(t, err, "treasury ETH balance")
	if bal.Cmp(cfg.EVMFundETH) < 0 {
		t.Fatalf("Sepolia treasury %s holds %s wei < %s wei to fund the ephemeral sender — top it up",
			from.Hex(), bal.String(), cfg.EVMFundETH.String())
	}

	nonce, err := client.PendingNonceAt(ctx, from)
	require.NoError(t, err, "treasury nonce")
	signed, err := types.SignNewTx(cfg.EVMTreasury, types.LatestSignerForChainID(chainID),
		promptTransferTxData(t, ctx, client, from, to, cfg.EVMFundETH, nonce))
	require.NoError(t, err, "sign treasury ETH transfer")
	err = client.SendTransaction(ctx, signed)
	require.NoError(t, err, "send treasury ETH transfer")
	funding.txHash = signed.Hash()

	// A failed balance read must not abort the test here — the sweep is
	// already registered and recovers the broadcast transfer either way.
	deadline := time.Now().Add(2 * time.Minute)
	for {
		got, err := client.BalanceAt(ctx, to, nil)
		switch {
		case err != nil:
			t.Logf("ephemeral sender ETH balance read: %v (retrying)", err)
		case got.Cmp(cfg.EVMFundETH) >= 0:
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("treasury transfer %s not visible for %s after 2m", signed.Hash().Hex(), to.Hex())
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Second):
		}
	}
}

// sweepDustWei is the 0.001 ETH below which sweeping costs more gas than it
// returns.
const sweepDustWei int64 = 1_000_000_000_000_000

// sweepEphemeralETH returns the ephemeral EVM sender's leftover ETH to the
// treasury once its test finishes (registered via t.Cleanup BEFORE funding,
// so a post-broadcast funding abort still sweeps). Best-effort by design: it
// runs on a fresh context (the test's own ctx is cancelled by the time
// cleanups run) and only logs on failure — it must never flip a finished
// green test red. Skips when the net amount is dust (< 0.001 ETH), where the
// sweep's own gas would eat most of it.
func sweepEphemeralETH(t *testing.T, cfg *evmToStellarConfig, funding *evmFundingState) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	client, err := dialEVMRPC(ctx, cfg.EVMRPCURL)
	if err != nil {
		t.Logf("sweep: dial %s: %v (leftover ETH stays on the ephemeral sender)", redactURL(cfg.EVMRPCURL), err)
		return
	}
	defer client.Close()

	from := crypto.PubkeyToAddress(cfg.EVMSender.PublicKey)
	to := crypto.PubkeyToAddress(cfg.EVMTreasury.PublicKey)

	// A funding transfer still in flight when the test aborted may mine only
	// now — wait for it to appear before the dust check abandons the key.
	if funding != nil && funding.txHash != (common.Hash{}) {
		for {
			got, err := client.BalanceAt(ctx, from, nil)
			if err == nil && got.Cmp(big.NewInt(sweepDustWei)) >= 0 {
				break
			}
			select {
			case <-ctx.Done():
				t.Logf("sweep: funding tx %s not landed within the sweep budget — the funded %s wei may remain on the ephemeral sender",
					funding.txHash.Hex(), cfg.EVMFundETH.String())
				return
			case <-time.After(5 * time.Second):
			}
		}
	}

	pricing, err := promptTxPricing(t, ctx, client)
	if err != nil {
		t.Logf("sweep: %v", err)
		return
	}
	// Estimate with value 0 — the treasury always exists, so plain-transfer
	// gas does not depend on the swept amount.
	gas, err := promptTransferGas(ctx, client, from, to, big.NewInt(0))
	if err != nil {
		t.Logf("sweep: %v", err)
		return
	}
	chainID, err := client.ChainID(ctx)
	if err != nil {
		t.Logf("sweep: chain id: %v", err)
		return
	}

	// The gateway's replicas can serve stale latest-state (observed: a
	// pre-send balance), so a computed net can over-withdraw and the node
	// rejects the tx. Retry with fresh reads — the node's admission check is
	// authoritative.
	var signed *types.Transaction
	var net *big.Int
	sentSweep := false
	for range 3 {
		balance, err := client.BalanceAt(ctx, from, nil)
		if err != nil {
			t.Logf("sweep: ephemeral sender balance: %v", err)
			return
		}
		// Reserve the worst-case fee (gas × feeCap) plus margin; the real fee is
		// gas×(baseFee+tip) at inclusion, the difference stays behind as dust on
		// the ephemeral key.
		fee := new(big.Int).Add(pricing.feeCap, pricing.tip)
		fee.Mul(fee, new(big.Int).SetUint64(gas))
		net = new(big.Int).Sub(balance, fee)
		if net.Sign() <= 0 || net.Cmp(big.NewInt(sweepDustWei)) < 0 { // < 0.001 ETH
			t.Logf("sweep: ephemeral sender holds %s wei, below the 0.001 ETH threshold — skipping sweep", balance.String())
			return
		}
		nonce, err := client.PendingNonceAt(ctx, from)
		if err != nil {
			t.Logf("sweep: ephemeral sender nonce: %v", err)
			return
		}
		signed, err = types.SignNewTx(cfg.EVMSender, types.LatestSignerForChainID(chainID), &types.DynamicFeeTx{
			Nonce:     nonce,
			To:        &to,
			Value:     net,
			Gas:       gas,
			GasTipCap: pricing.tip,
			GasFeeCap: pricing.feeCap,
		})
		if err != nil {
			t.Logf("sweep: sign: %v", err)
			return
		}
		if err := client.SendTransaction(ctx, signed); err != nil {
			if strings.Contains(err.Error(), "insufficient funds") || strings.Contains(err.Error(), "nonce too low") {
				t.Logf("sweep: send rejected, likely stale gateway state (%v) — retrying with fresh reads", err)
				time.Sleep(2 * time.Second)
				continue
			}
			t.Logf("sweep: send: %v (leftover %s wei stays on the ephemeral sender)", err, net.String())
			return
		}
		sentSweep = true
		break
	}
	if !sentSweep {
		t.Logf("sweep: send repeatedly rejected on stale gateway state — leftover %s wei stays on the ephemeral sender", net.String())
		return
	}

	// Wait for inclusion within the sweep budget; a slow tx still mines later.
	for {
		bal, err := client.BalanceAt(ctx, from, nil)
		if err == nil && bal.Cmp(net) < 0 {
			t.Logf("sweep: returned %s wei to treasury %s (tx %s)", net.String(), to.Hex(), signed.Hash().Hex())
			return
		}
		select {
		case <-ctx.Done():
			t.Logf("sweep: tx %s not confirmed within 2m — it may still mine; else %s wei remains on the ephemeral sender",
				signed.Hash().Hex(), net.String())
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func (e *evmToStellarEnv) nativeFee() bool { return e.cfg.EVMFeeToken == (common.Address{}) }

func (e *evmToStellarEnv) feeTokenLabel() string {
	if e.nativeFee() {
		return "native"
	}
	return e.cfg.EVMFeeToken.Hex()
}

// buildMessage builds a data-only EVM2AnyMessage to the configured Stellar
// receiver. The extra args name no CCVs or executor, so the EVM OnRamp applies
// the lane defaults: GenericExtraArgsV3 on EVM can only carry 20-byte overrides,
// while Stellar CCV/executor addresses are 32 bytes.
func (e *evmToStellarEnv) buildMessage(t *testing.T, data []byte) evmrouter.ClientEVM2AnyMessage {
	t.Helper()
	// STAGING_EVM_FINALITY: 0 = full finality (default); 65536 (0x00010000) =
	// FinalityWaitForSafe — the verifiers sign at the Ethereum safe head
	// (~1-2 min) instead of waiting two Sepolia epochs (~13 min). The request
	// must be admitted along the whole finality opt-in matrix: the EVM-side
	// CV and executor allowed-finality configs, and (for data messages) the
	// Stellar receiver's enable_remote_chain allowed_finality_config — see
	// README "Fast transfer finality".
	extraArgs, err := devenvevm.NewV3ExtraArgs(protocol.Finality(e.cfg.EVMFinality), e.cfg.StellarGasLimit, "", nil, nil, nil, nil)
	require.NoError(t, err, "encode GenericExtraArgsV3")
	return evmrouter.ClientEVM2AnyMessage{
		Receiver:  e.receiverBytes,
		Data:      data,
		FeeToken:  e.cfg.EVMFeeToken,
		ExtraArgs: extraArgs,
	}
}

// evmSentMessage is the result of a confirmed EVM-side send.
type evmSentMessage struct {
	MessageID     [32]byte
	MessageNumber uint64
	Fee           *big.Int
	Event         *evmonramp.OnRampCCIPMessageSent
	Receipt       *types.Receipt
}

// sendAndConfirm quotes the fee, pays it (msg.value for native, an ERC-20
// approval otherwise), approves the Router for any transferred tokens, calls
// Router.ccipSend and parses the OnRamp's CCIPMessageSent from the receipt.
func (e *evmToStellarEnv) sendAndConfirm(t *testing.T, ctx context.Context, msg evmrouter.ClientEVM2AnyMessage) evmSentMessage {
	t.Helper()

	fee, err := e.router.GetFee(&bind.CallOpts{Context: ctx}, e.cfg.StellarChainSelector, msg)
	require.NoError(t, err, "EVM Router.getFee")
	e.l.Info().Str("fee", fee.String()).Str("feeToken", e.feeTokenLabel()).Msg("Fee quote")

	// approve sets (not adds to) the allowance, so a token that is both
	// transferred and the fee token gets one approval for the sum.
	allowances := make(map[common.Address]*big.Int)
	addAllowance := func(token common.Address, amount *big.Int) {
		if allowances[token] == nil {
			allowances[token] = new(big.Int)
		}
		allowances[token].Add(allowances[token], amount)
	}
	for _, ta := range msg.TokenAmounts {
		addAllowance(ta.Token, ta.Amount)
	}
	if !e.nativeFee() {
		addAllowance(e.cfg.EVMFeeToken, fee)
	}
	for addr, amount := range allowances {
		token, err := erc20.NewFactoryBurnMintERC20(addr, e.evm)
		require.NoError(t, err)
		tx, err := token.Approve(e.transactOpts(t, ctx), e.cfg.EVMRouter, amount)
		require.NoError(t, err, "approve %s", addr.Hex())
		e.waitMined(t, ctx, tx, "approve")
	}

	opts := e.transactOpts(t, ctx)
	if e.nativeFee() {
		opts.Value = fee
	}
	// The public Sepolia gateway's replicas serve inconsistent latest-state
	// (see balances): a ccipSend estimated against a replica that has not
	// replayed the approve block yet fails with "ERC20: insufficient
	// allowance" although the approve is mined (observed: estimation ran the
	// same second as the approve receipt). Nothing is broadcast on an
	// estimation failure, so retrying is nonce-safe.
	var tx *types.Transaction
	for attempt := 0; ; attempt++ {
		tx, err = e.router.CcipSend(opts, e.cfg.StellarChainSelector, msg)
		if err == nil {
			break
		}
		if attempt < 4 && strings.Contains(err.Error(), "insufficient allowance") {
			e.l.Warn().Err(err).Int("attempt", attempt+1).Msg("ccipSend estimation saw a stale allowance; retrying")
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(3 * time.Second):
			}
			continue
		}
		require.NoError(t, err, "EVM Router.ccipSend")
	}
	receipt := e.waitMined(t, ctx, tx, "ccipSend")

	var event *evmonramp.OnRampCCIPMessageSent
	for _, lg := range receipt.Logs {
		if lg.Address != e.onRampAt {
			continue
		}
		if ev, err := e.onRamp.ParseCCIPMessageSent(*lg); err == nil {
			event = ev
			break
		}
	}
	require.NotNil(t, event, "no CCIPMessageSent from OnRamp %s in tx %s", e.onRampAt.Hex(), tx.Hash().Hex())
	require.GreaterOrEqual(t, len(event.EncodedMessage), 25, "encoded message too short")
	messageNumber := binary.BigEndian.Uint64(event.EncodedMessage[17:25])

	e.l.Info().
		Str("messageID", hexID(event.MessageId)).
		Uint64("messageNumber", messageNumber).
		Str("txHash", tx.Hash().Hex()).
		Uint64("block", receipt.BlockNumber.Uint64()).
		Int("receipts", len(event.Receipts)).
		Msg("CCIPMessageSent observed on EVM OnRamp")

	return evmSentMessage{MessageID: event.MessageId, MessageNumber: messageNumber, Fee: fee, Event: event, Receipt: receipt}
}

func (e *evmToStellarEnv) transactOpts(t *testing.T, ctx context.Context) *bind.TransactOpts {
	t.Helper()
	opts, err := bind.NewKeyedTransactorWithChainID(e.cfg.EVMSender, e.chainID)
	require.NoError(t, err)
	opts.Context = ctx
	return opts
}

func (e *evmToStellarEnv) waitMined(t *testing.T, ctx context.Context, tx *types.Transaction, what string) *types.Receipt {
	t.Helper()
	e.l.Info().Str("tx", what).Str("txHash", tx.Hash().Hex()).Msg("EVM transaction submitted")
	ctx, cancel := context.WithTimeout(ctx, e.cfg.EVMSentTimeout)
	defer cancel()
	receipt, err := bind.WaitMined(ctx, e.evm, tx)
	require.NoError(t, err, "%s tx %s not mined within %s", what, tx.Hash().Hex(), e.cfg.EVMSentTimeout)
	require.Equal(t, types.ReceiptStatusSuccessful, receipt.Status, "%s tx %s reverted", what, tx.Hash().Hex())
	return receipt
}

// latestStellarLedger is the start ledger for an execution-event scan; read it
// before sending so the scan cannot miss a fast execution.
func (e *evmToStellarEnv) latestStellarLedger(t *testing.T, ctx context.Context) uint32 {
	t.Helper()
	latest, err := e.stellarRPC.GetLatestLedger(ctx)
	require.NoError(t, err)
	return latest.Sequence
}

// waitForStellarExecution polls the Stellar OffRamp for a terminal
// ExecutionStateChanged (Success or Failure) for messageID.
func (e *evmToStellarEnv) waitForStellarExecution(t *testing.T, ctx context.Context, startLedger uint32, messageID [32]byte) *destinationreader.ExecutionStateChangedEvent {
	t.Helper()

	ctx, cancel := context.WithTimeout(ctx, e.cfg.ExecTimeout)
	defer cancel()
	ticker := time.NewTicker(stellarPollInterval)
	defer ticker.Stop()

	e.l.Info().
		Str("messageID", hexID(messageID)).
		Str("offRamp", e.offRampID).
		Uint32("fromLedger", startLedger).
		Dur("timeout", e.cfg.ExecTimeout).
		Msg("Waiting for ExecutionStateChanged on Stellar")

	var lastErr error
	fromLedger := startLedger
	for {
		// Scan a bounded [fromLedger, latest] window that advances every poll.
		// An unbounded unpaginated query (fixed startLedger, no end) always
		// returns the server's first page of matching events; on this shared
		// OffRamp other lanes' executions fill that page and an event beyond it
		// would never be reached — the wait hangs even though the state
		// transition already landed on chain.
		latest, err := e.stellarRPC.GetLatestLedger(ctx)
		if err != nil {
			lastErr = err
		} else if uint32(latest.Sequence) >= fromLedger {
			// Advance only past a window that was read, and resume after its
			// (inclusive) end ledger; see waitForSentEvent.
			events, err := destinationreader.GetEventsInRange(ctx, e.stellarRPC, e.offRampID, fromLedger, uint32(latest.Sequence), []string{destinationreader.ExecutionStateChangedEventTopic})
			if err != nil {
				lastErr = err
				e.l.Warn().Err(err).Uint32("fromLedger", fromLedger).Msg("getEvents failed; retrying the same window")
			} else {
				for _, raw := range events {
					ev, err := destinationreader.ParseExecutionStateChangedEvent(raw)
					if err != nil || ev.MessageId != messageID {
						continue
					}
					if ev.State == offrampbindings.MessageExecutionStateSuccess || ev.State == offrampbindings.MessageExecutionStateFailure {
						return ev
					}
				}
				fromLedger = uint32(latest.Sequence) + 1
			}
		}
		select {
		case <-ctx.Done():
			require.FailNowf(t, "message not executed on Stellar",
				"message %s not executed on OffRamp %s within %s (last RPC error: %v)",
				hexID(messageID), e.offRampID, e.cfg.ExecTimeout, lastErr)
		case <-ticker.C:
		}
	}
}

// messageV1Addresses returns the onRamp and offRamp fields of a MessageV1
// encoding (see MessageV1Codec._decodeMessageV1: 69-byte header, then 1-byte
// length-prefixed onRamp and offRamp).
func messageV1Addresses(enc []byte) (onRamp, offRamp []byte, err error) {
	const header = 69
	if len(enc) <= header {
		return nil, nil, fmt.Errorf("encoded message too short: %d bytes", len(enc))
	}
	o := header
	field := func() ([]byte, error) {
		if o >= len(enc) {
			return nil, fmt.Errorf("truncated at offset %d", o)
		}
		n := int(enc[o])
		if o+1+n > len(enc) {
			return nil, fmt.Errorf("field at offset %d overruns message", o)
		}
		b := enc[o+1 : o+1+n]
		o += 1 + n
		return b, nil
	}
	if onRamp, err = field(); err != nil {
		return nil, nil, err
	}
	if offRamp, err = field(); err != nil {
		return nil, nil, err
	}
	return onRamp, offRamp, nil
}

// revertSelector returns the 4-byte selector of a custom Solidity error.
func revertSelector(signature string) string {
	return hex.EncodeToString(crypto.Keccak256([]byte(signature))[:4])
}

// revertData extracts the hex revert data from an eth_call / gas-estimation error.
func revertData(err error) string {
	var de rpc.DataError
	if errors.As(err, &de) {
		if s, ok := de.ErrorData().(string); ok {
			return strings.TrimPrefix(s, "0x")
		}
	}
	return ""
}

// ============================================================
// Token transfers
// ============================================================

// dripABI is the permissionless faucet of BurnMintERC20WithDrip, which the
// chainlink-ccip gobindings do not cover.
const dripABI = `[{"type":"function","name":"drip","inputs":[{"name":"to","type":"address"}],"outputs":[],"stateMutability":"nonpayable"}]`

// maxDrips bounds faucet top-ups so a misconfigured amount fails fast instead
// of looping. One drip is 0.1 BnM on Stellar and 1 token on EVM.
const maxDrips = 10

// checkStellarTokenPool checks the Stellar pool serves the configured token and
// is linked to the EVM token and pool for remoteSelector, that its ramp registry
// accepts the given OnRamp and/or OffRamp (skipped when empty), and returns the
// token's decimals. EVM addresses may be stored raw (20 bytes) or ABI-padded
// (32 bytes); the last 20 bytes are compared.
func checkStellarTokenPool(t *testing.T, ctx context.Context, deployer *stellardeployment.Deployer, tt *tokenTransferConfig, remoteSelector uint64, onRamp, offRamp string) uint32 {
	t.Helper()
	pool := burnmintpoolbindings.NewBurnMintPoolClient(deployer, tt.StellarPool)

	token, err := pool.GetToken(ctx)
	require.NoError(t, err, "Stellar pool %s get_token — is %s a token pool?", tt.StellarPool, envStellarTokenPool)
	require.Equal(t, tt.StellarToken, token, "Stellar pool %s serves a different token", tt.StellarPool)

	supported, err := pool.IsSupportedChain(ctx, remoteSelector)
	require.NoError(t, err)
	require.True(t, supported, "Stellar pool %s does not support chain %d", tt.StellarPool, remoteSelector)

	remoteToken, err := pool.GetRemoteToken(ctx, remoteSelector)
	require.NoError(t, err, "Stellar pool get_remote_token(%d)", remoteSelector)
	require.Equalf(t, tt.EVMToken, common.BytesToAddress(remoteToken),
		"Stellar pool's remote token 0x%x != %s", remoteToken, tt.EVMToken.Hex())

	remotePools, err := pool.GetRemotePools(ctx, remoteSelector)
	require.NoError(t, err, "Stellar pool get_remote_pools(%d)", remoteSelector)
	require.Truef(t, slices.ContainsFunc(remotePools, func(p []byte) bool { return common.BytesToAddress(p) == tt.EVMPool }),
		"Stellar pool's remote pools %x do not include %s", remotePools, tt.EVMPool.Hex())

	// The pool authorizes its caller against its own ramp registry, not the
	// Router: lock_or_burn needs the registry's OnRamp for remoteSelector to be
	// the lane's, release_or_mint needs the lane's OffRamp registered. A miss
	// surfaces as Error(Contract, #63) / CallerNotAuthorized deep in ccip_send.
	registryID, err := pool.GetRampRegistry(ctx)
	require.NoError(t, err, "Stellar pool get_ramp_registry")
	require.NotNil(t, registryID, "Stellar pool %s has no ramp registry", tt.StellarPool)
	registry := rampregistrybindings.NewRampRegistryClient(deployer, *registryID)
	if onRamp != "" {
		got, err := registry.GetOnramp(ctx, remoteSelector)
		require.NoErrorf(t, err, "Stellar pool's ramp registry %s has no OnRamp for chain %d; its owner must apply_onramp_updates with %s",
			*registryID, remoteSelector, onRamp)
		require.Equalf(t, onRamp, got, "Stellar pool's ramp registry %s maps chain %d to a different OnRamp", *registryID, remoteSelector)
	}
	if offRamp != "" {
		ok, err := registry.IsOfframp(ctx, remoteSelector, offRamp)
		require.NoError(t, err, "ramp registry is_offramp")
		require.Truef(t, ok, "Stellar pool's ramp registry %s does not register OffRamp %s for chain %d; its owner must apply_offramp_updates",
			*registryID, offRamp, remoteSelector)
	}

	decimals, err := pool.GetTokenDecimals(ctx)
	require.NoError(t, err)
	return decimals
}

// checkEVMTokenPool checks the EVM pool serves the configured token and is
// linked to the Stellar token and pool (raw 32-byte contract ids) for
// remoteSelector, and returns the token's decimals.
func checkEVMTokenPool(t *testing.T, ctx context.Context, backend bind.ContractBackend, tt *tokenTransferConfig, remoteSelector uint64) uint8 {
	t.Helper()
	pool, err := evmtokenpool.NewTokenPool(tt.EVMPool, backend)
	require.NoError(t, err)
	opts := &bind.CallOpts{Context: ctx}

	token, err := pool.GetToken(opts)
	require.NoError(t, err, "EVM pool %s getToken — is %s a token pool?", tt.EVMPool.Hex(), envEVMTokenPool)
	require.Equal(t, tt.EVMToken, token, "EVM pool %s serves a different token", tt.EVMPool.Hex())

	supported, err := pool.IsSupportedChain(opts, remoteSelector)
	require.NoError(t, err)
	require.True(t, supported, "EVM pool %s does not support chain %d", tt.EVMPool.Hex(), remoteSelector)

	// The remote-token slot carries the destination-side strkey under the
	// current tooling; a pool configured before that change still holds the
	// raw 32-byte id. Accept either across the migration window.
	remoteToken, err := pool.GetRemoteToken(opts, remoteSelector)
	require.NoError(t, err, "EVM pool getRemoteToken(%d)", remoteSelector)
	strkeyToken := []byte(tt.StellarToken)
	rawToken, err := strkey.Decode(strkey.VersionByteContract, tt.StellarToken)
	require.NoError(t, err)
	require.Truef(t, bytes.Equal(strkeyToken, remoteToken) || bytes.Equal(rawToken, remoteToken),
		"EVM pool's remote token 0x%x is neither the strkey %s nor its raw id", remoteToken, tt.StellarToken)

	stellarPool, err := strkey.Decode(strkey.VersionByteContract, tt.StellarPool)
	require.NoError(t, err)
	isRemote, err := pool.IsRemotePool(opts, remoteSelector, stellarPool)
	require.NoError(t, err, "EVM pool isRemotePool(%d)", remoteSelector)
	require.True(t, isRemote, "EVM pool %s does not list %s as a remote pool", tt.EVMPool.Hex(), tt.StellarPool)

	decimals, err := pool.GetTokenDecimals(opts)
	require.NoError(t, err)
	return decimals
}

// scaleAmount converts a Stellar-token amount to EVM-token units. The pools
// convert with integer division, so only up-scaling (EVM decimals >= Stellar
// decimals) round-trips exactly.
func scaleAmount(t *testing.T, stellarAmount *big.Int, stellarDecimals uint32, evmDecimals uint8) *big.Int {
	t.Helper()
	require.GreaterOrEqual(t, uint32(evmDecimals), stellarDecimals,
		"EVM token has fewer decimals (%d) than the Stellar token (%d)", evmDecimals, stellarDecimals)
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(uint32(evmDecimals)-stellarDecimals)), nil)
	return new(big.Int).Mul(stellarAmount, scale)
}

// ensureStellarTokenBalance tops the account up from the BnM token's
// permissionless drip until it holds at least need.
func ensureStellarTokenBalance(t *testing.T, ctx context.Context, token *bnmtokenbindings.BnmTokenClient, account string, need *big.Int, l *zerolog.Logger) {
	t.Helper()
	for range maxDrips {
		bal, err := token.Balance(ctx, account)
		require.NoError(t, err, "Stellar token balance")
		if bal.Cmp(need) >= 0 {
			return
		}
		l.Info().Str("balance", bal.String()).Str("need", need.String()).Msg("Dripping Stellar BnM token to sender")
		require.NoError(t, token.Drip(ctx, account), "Stellar token drip")
	}
	bal, err := token.Balance(ctx, account)
	require.NoError(t, err)
	require.GreaterOrEqualf(t, bal.Cmp(need), 0, "Stellar sender holds %s < %s after %d drips; lower %s",
		bal, need, maxDrips, envTokenTransferAmount)
}

// ensureEVMTokenBalance tops the sender up from the token's permissionless
// drip until it holds at least need, failing with funding instructions when the
// token has no working drip.
func (e *evmToStellarEnv) ensureEVMTokenBalance(t *testing.T, ctx context.Context, tokenAddr common.Address, need *big.Int) {
	t.Helper()
	token, err := erc20.NewFactoryBurnMintERC20(tokenAddr, e.evm)
	require.NoError(t, err)
	parsed, err := abi.JSON(strings.NewReader(dripABI))
	require.NoError(t, err)
	faucet := bind.NewBoundContract(tokenAddr, parsed, e.evm, e.evm, e.evm)

	for range maxDrips {
		bal, err := token.BalanceOf(&bind.CallOpts{Context: ctx}, e.sender)
		require.NoError(t, err, "EVM token balance")
		if bal.Cmp(need) >= 0 {
			return
		}
		// Dry-run first: a token deployed without the faucet (or a plain
		// BurnMintERC20) reverts here, and the sender must be funded out of band.
		if err := faucet.Call(&bind.CallOpts{Context: ctx, From: e.sender}, nil, "drip", e.sender); err != nil {
			// Ephemeral senders cannot be pre-funded out of band (the EVM
			// treasury only holds ETH), but the lane itself can fund them:
			// drip the token on Stellar and send it over to this sender.
			if e.cfg.EVMephemeral {
				e.bootstrapEVMTokenViaLane(t, ctx, tokenAddr, need)
				return
			}
			require.FailNowf(t, "EVM sender cannot be funded from drip",
				"sender %s holds %s < %s of %s and drip(address) reverts (%v). The token may not implement drip; "+
					"fund the sender out of band, e.g. have an account with MINTER_ROLE mint to it, or run "+
					"TestStagingStellarToEVMTokenTransfer with %s set to the sender.",
				e.sender.Hex(), bal, need, tokenAddr.Hex(), err, envEVMReceiver)
		}
		e.l.Info().Str("balance", bal.String()).Str("need", need.String()).Msg("Dripping EVM token to sender")
		tx, err := faucet.Transact(e.transactOpts(t, ctx), "drip", e.sender)
		require.NoError(t, err, "EVM token drip")
		e.waitMined(t, ctx, tx, "drip")
	}
	bal, err := token.BalanceOf(&bind.CallOpts{Context: ctx}, e.sender)
	require.NoError(t, err)
	require.GreaterOrEqualf(t, bal.Cmp(need), 0, "EVM sender holds %s < %s after %d drips; lower %s",
		bal, need, maxDrips, envTokenTransferAmount)
}

// bootstrapEVMTokenViaLane funds the ephemeral EVM sender with the transfer
// token when it has no working drip: it builds a fresh ephemeral Stellar→EVM
// environment (Friendbot XLM + deterministic-issuer FEE tokens, OnRamp wiring
// checks, send-path TTL extensions), drips the token to that sender, and sends
// it over the lane addressed to the EVM→Stellar test's ephemeral EVM sender.
// The round trip doubles as coverage for the Stellar→EVM token leg.
func (e *evmToStellarEnv) bootstrapEVMTokenViaLane(t *testing.T, ctx context.Context, tokenAddr common.Address, need *big.Int) {
	t.Helper()

	tt := loadTokenTransferConfig(t)
	require.Equal(t, tt.EVMToken, tokenAddr,
		"lane bootstrap token mismatch: the transfer config's EVM token is not the one under test")

	// Fresh ephemeral Stellar sender with XLM + fee tokens, and the send path
	// (OnRamp static/dynamic wiring, CCV impls, RMN remote) TTL-extended.
	sEnv := newStagingEnv(t, ctx)

	// The send invokes the token and pool; keep their entries live like the
	// lane's (the Stellar→EVM token test extends the same pair).
	extendContractTTLs(t, ctx, sEnv.deployer, sEnv.l, tt.StellarToken, tt.StellarPool)

	// Stellar-side amount whose pool up-scale covers need on EVM.
	stellarPool := burnmintpoolbindings.NewBurnMintPoolClient(sEnv.deployer, tt.StellarPool)
	stellarDecimals, err := stellarPool.GetTokenDecimals(ctx)
	require.NoError(t, err, "Stellar pool get_token_decimals")
	evmPool, err := evmtokenpool.NewTokenPool(tt.EVMPool, e.evm)
	require.NoError(t, err)
	evmDecimals, err := evmPool.GetTokenDecimals(&bind.CallOpts{Context: ctx})
	require.NoError(t, err, "EVM pool getTokenDecimals")
	require.GreaterOrEqual(t, uint32(evmDecimals), stellarDecimals,
		"pool conversion rounds down: the bootstrap cannot cover the EVM-side need exactly")
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(uint32(evmDecimals)-stellarDecimals)), nil)
	stellarNeed, rem := new(big.Int).QuoRem(need, scale, new(big.Int))
	if rem.Sign() > 0 {
		stellarNeed.Add(stellarNeed, big.NewInt(1))
	}

	sender := sEnv.cfg.Sender.Address()
	stellarToken := bnmtokenbindings.NewBnmTokenClient(sEnv.deployer, tt.StellarToken)
	ensureStellarTokenBalance(t, ctx, stellarToken, sender, stellarNeed, sEnv.l)

	data := []byte(fmt.Sprintf("staging lane bootstrap evm token %s", time.Now().UTC().Format(time.RFC3339Nano)))
	msg := sEnv.buildMessage(t, data)
	// Redirect to the EVM→Stellar test's ephemeral EVM sender (buildMessage
	// addresses the shared EVM receiver) and carry the bootstrapped tokens.
	msg.Receiver = e.sender.Bytes()
	msg.TokenAmounts = []routerbindings.TokenAmount{{Token: tt.StellarToken, Amount: stellarNeed}}
	sent := sEnv.sendAndConfirm(t, ctx, msg)
	e.l.Info().Str("messageID", hexID(sent.MessageID)).
		Str("stellarAmount", stellarNeed.String()).
		Str("evmReceiver", e.sender.Hex()).
		Msg("Lane bootstrap sent Stellar→EVM to fund the ephemeral EVM sender")

	if sEnv.cfg.ExecCheckEnabled() {
		w := sEnv.newEVMExecWatcher(t, ctx)
		exec := sEnv.waitForExecution(t, ctx, w, sent.MessageID)
		require.Equalf(t, cciptestinterfaces.ExecutionStateSuccess, cciptestinterfaces.MessageExecutionState(exec.State),
			"lane bootstrap message executed with state %d, return data 0x%x", exec.State, exec.ReturnData)
	}

	// The definitive check is the balance, not the event: wait until the minted
	// tokens are visible at the ephemeral EVM sender.
	token, err := erc20.NewFactoryBurnMintERC20(tokenAddr, e.evm)
	require.NoError(t, err)
	deadline := time.Now().Add(sEnv.cfg.EVMExecTimeout)
	for {
		bal, err := token.BalanceOf(&bind.CallOpts{Context: ctx}, e.sender)
		require.NoError(t, err, "EVM token balance")
		if bal.Cmp(need) >= 0 {
			e.l.Info().Str("sender", e.sender.Hex()).Str("balance", bal.String()).
				Msg("Lane bootstrap funded the ephemeral EVM sender")
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("lane bootstrap: ephemeral EVM sender %s holds %s < %s of %s after message %s; "+
				"check the destination pool's remote-token config",
				e.sender.Hex(), bal.String(), need.String(), tokenAddr.Hex(), hexID(sent.MessageID))
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(evmPollInterval):
		}
	}
}
