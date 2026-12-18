package e2e_tests

import (
	"context"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"fmt"
	"github.com/rs/zerolog"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/stretchr/testify/require"

	chainsel "github.com/smartcontractkit/chain-selectors"
	"github.com/smartcontractkit/chainlink-ccv/bootstrap"
	ccv "github.com/smartcontractkit/chainlink-ccv/build/devenv"
	"github.com/smartcontractkit/chainlink-ccv/build/devenv/cciptestinterfaces"
	"github.com/smartcontractkit/chainlink-ccv/pkg/chainaccess"
	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/smartcontractkit/chainlink-common/keystore"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	commontypes "github.com/smartcontractkit/chainlink-common/pkg/types"
	"github.com/smartcontractkit/chainlink-testing-framework/framework/components/blockchain"
	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"

	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/smartcontractkit/chainlink-stellar/ccv/accessors"
	"github.com/smartcontractkit/chainlink-stellar/ccv/common/events_fetcher"
	ccvdst "github.com/smartcontractkit/chainlink-stellar/ccv/destination_reader"
	stellarccip "github.com/smartcontractkit/chainlink-stellar/deployment/ccip"
	ccvchain "github.com/smartcontractkit/chainlink-stellar/tests/ccv/chain"
	helpers "github.com/smartcontractkit/chainlink-stellar/tests/testutils"
)

// Pricer e2e knobs: the [pricer] TOML values must match what the fallback
// recomputation in the engagement assertion uses.
const (
	e2eResourceFeeStroops = uint64(100000)
	e2eSafetyFactor       = uint64(110)
	e2eGasUnitsPerTx      = uint64(550000)
	e2eKeystorePassword   = "test-keystore-password"
	e2eUpdateTimeout      = 2 * time.Minute
	e2eExecTimeout        = 7 * time.Minute
	e2eSentTimeout        = 30 * time.Second
	e2eExecMessages       = 5 // enough exec txs for the measured source to engage
)

// TestStellarPricerWriterE2E drives the full keyed pricer cycle on localnet:
// a funded pricer key is authorized on the deployed FeeQuoter, UpdatePrices
// lands through the real TXM, and the measured gas source engages once the
// lane has execution traffic. The logged FeeCharged values are the
// DefaultResourceFeeStroops calibration data.
//
// Start the devenv from the chainlink-stellar root:
//
//	CTF_CONFIGS=tests/env/env-stellar-evm.toml go run ./tests/testutils/cmd/devenv
//
// Once the devenv is running, run the test:
//
//	go test -v -timeout 15m ./tests/e2e/... -run TestStellarPricerWriterE2E
func TestStellarPricerWriterE2E(t *testing.T) {
	configOutputPath := "../env/env-stellar-evm-out.toml"

	stellarChainID := chainsel.STELLAR_LOCALNET.ChainID
	stellarSelector := chainsel.STELLAR_LOCALNET.Selector

	ctx := ccv.Plog.WithContext(t.Context())
	l := zerolog.Ctx(ctx)

	env := helpers.NewE2ETestEnv(t, ctx, l, configOutputPath, stellarChainID, stellarSelector)
	evmDetails := env.DestChainDetails
	stellarDetails := env.SourceChainDetails

	evmChain := env.Chains[evmDetails.ChainSelector]
	require.NotNil(t, evmChain, "EVM chain not found in chains map")

	stellarChain := env.Chains[stellarDetails.ChainSelector]
	require.NotNil(t, stellarChain, "Stellar chain not found in chains map")

	stellarCcvChain, ok := stellarChain.(*ccvchain.Chain)
	require.True(t, ok, "Stellar chain must be *ccvchain.Chain")

	// The pricer's Soroban RPC URL, from the devenv's stellar blockchain output.
	in, err := ccv.LoadOutput[ccv.Cfg](configOutputPath)
	require.NoError(t, err)
	var stellarBC *blockchain.Input
	for _, bc := range in.Blockchains {
		if bc.Type == blockchain.TypeStellar {
			stellarBC = bc
			break
		}
	}
	require.NotNil(t, stellarBC, "no stellar blockchain in devenv output")
	rpcURL := stellarBC.Out.Nodes[0].ExternalHTTPUrl

	selStr := strconv.FormatUint(stellarSelector, 10)
	fqStrkey, err := stellarccip.GetFeeQuoterStrkey(env.DataStore, stellarSelector)
	require.NoError(t, err)
	offRampStrkey, err := stellarccip.GetOffRampStrkey(env.DataStore, stellarSelector)
	require.NoError(t, err)

	// A fresh pricer key, funded and authorized on the deployed FeeQuoter.
	ks, pricerAddr := newE2EPricerKeystore(t, ctx)
	require.NoError(t, helpers.FundViaFriendbot(env.FriendbotURL, pricerAddr), "fund the pricer key")

	fqClient := stellarCcvChain.FeeQuoterClient()
	owner, err := fqClient.Owner(ctx)
	require.NoError(t, err)
	require.NotNil(t, owner, "FeeQuoter owner unset")
	require.NoError(t, fqClient.ApplyAuthorizedCallerUpdates(ctx, *owner, []string{pricerAddr}, nil), "authorize the pricer key")

	// The accessor through the real factory: family TOML + fee_quoter_addresses.
	toml := `
[reader_configs.` + selStr + `]
network_passphrase = "` + env.NetworkPassphrase + `"
soroban_rpc_url = "` + rpcURL + `"

[pricer]
resource_fee_stroops = ` + strconv.FormatUint(e2eResourceFeeStroops, 10) + `
off_ramp_contract_id = "` + offRampStrkey + `"
`
	tomlPath := filepath.Join(t.TempDir(), "stellar.toml")
	require.NoError(t, os.WriteFile(tomlPath, []byte(toml), 0o600))
	t.Setenv(accessors.StellarConfigPathEnv, tomlPath)

	factory, err := accessors.CreateStellarAccessorFactory(logger.Test(t), chainaccess.GenericConfig{
		FeeQuoterAddresses: map[string]string{selStr: fqStrkey},
		ChainConfiguration: map[string]chainaccess.DestinationChainConfig{
			selStr: {TransmitterKeyName: "pricer/stellar_key"},
		},
	})
	require.NoError(t, err)

	acc, err := factory.GetAccessor(ctx, protocol.ChainSelector(stellarSelector))
	require.NoError(t, err)
	setter, ok := acc.(bootstrap.KeystoreSetter)
	require.True(t, ok, "accessor must accept a keystore")
	require.NoError(t, setter.SetKeystore(ctx, ks))
	t.Cleanup(func() { require.NoError(t, acc.Close()) })
	degraded, ok := acc.(interface{ Degraded() error })
	require.True(t, ok, "accessor must report health")
	require.NoError(t, degraded.Degraded(), "wiring must be healthy")

	t.Run("fq_state_sees_the_pricer_as_authorized", func(t *testing.T) {
		fqReader, err := acc.FeeQuoterReader()
		require.NoError(t, err)
		state, err := fqReader.GetFQState(t.Context())
		require.NoError(t, err)
		require.True(t, state.ServiceIsAuthorized, "the authorized pricer key must be recognized")
		require.NotEmpty(t, state.FeeTokens)
		require.NotEmpty(t, state.DestinationChains)
		for _, tok := range state.FeeTokens {
			require.NotEmpty(t, tok.Symbol, "SEP-41 symbol of %x", tok.Address)
			require.NotZero(t, tok.Decimals, "SEP-41 decimals of %x", tok.Address)
		}
	})

	t.Run("update_prices_lands_onchain", func(t *testing.T) {
		cctx := t.Context()
		fqReader, err := acc.FeeQuoterReader()
		require.NoError(t, err)
		state, err := fqReader.GetFQState(cctx)
		require.NoError(t, err)

		token := state.FeeTokens[0]
		dest := state.DestinationChains[0]
		tokenStrkey, err := scval.BytesToContractStrkey(token.Address)
		require.NoError(t, err)

		// +$1 per whole token, +$0.001 per gas unit: visible, u128-safe deltas.
		newTokenPrice := new(big.Int).Add(state.FeeTokenPrices[token.Address.String()].Price.ToInt(), big.NewInt(1e18))
		oldGas, err := fqClient.GetDestChainGasPrice(cctx, uint64(dest))
		require.NoError(t, err)
		newGas := new(big.Int).Add(scval.U128ToBigInt(oldGas.Value), big.NewInt(1e15))

		writer, err := acc.FeeQuoterWriter()
		require.NoError(t, err)
		txID, err := writer.UpdatePrices(cctx,
			[]protocol.FeeTokenPriceUpdate{{Address: token.Address, Price: (*protocol.USDPerWholeToken)(newTokenPrice)}},
			[]protocol.GasTokenPriceUpdate{{ChainSelector: dest, USDGasPrice: protocol.USDGasPrice{
				ExecutionFee: (*protocol.USDPerGasUnit)(newGas),
			}}})
		require.NoError(t, err)
		require.NotEmpty(t, txID)

		deadline := time.Now().Add(e2eUpdateTimeout)
		var status commontypes.TransactionStatus
		for {
			status, err = writer.GetTransactionStatus(cctx, txID)
			require.NoError(t, err)
			if status == commontypes.Finalized || status == commontypes.Failed || status == commontypes.Fatal || time.Now().After(deadline) {
				break
			}
			time.Sleep(2 * time.Second)
		}
		require.Equal(t, commontypes.Finalized, status, "update_prices must finalize on localnet")

		// On-chain state must now carry exactly the submitted values.
		gotToken, err := fqClient.GetTokenPrices(cctx, []string{tokenStrkey})
		require.NoError(t, err)
		require.Len(t, gotToken, 1)
		wantOnChain := new(big.Int).Div(
			new(big.Int).Mul(newTokenPrice, pow10(18)), pow10(int(token.Decimals)))
		require.Zero(t, scval.U128ToBigInt(gotToken[0].Value).Cmp(wantOnChain), "on-chain token price")
		require.NotZero(t, gotToken[0].Timestamp, "timestamp advanced")

		gotGas, err := fqClient.GetDestChainGasPrice(cctx, uint64(dest))
		require.NoError(t, err)
		require.Zero(t, scval.U128ToBigInt(gotGas.Value).Cmp(newGas), "on-chain gas price")
	})

	t.Run("measured_gas_source_and_fee_calibration", func(t *testing.T) {
		cctx := t.Context()

		// The value the fallback branch would produce without exec traffic.
		stats, err := env.RPCClient.GetFeeStats(cctx)
		require.NoError(t, err)
		num := new(big.Int).Mul(
			new(big.Int).SetUint64(stats.SorobanInclusionFee.P90+e2eResourceFeeStroops),
			big.NewInt(int64(e2eSafetyFactor)))
		num.Mul(num, pow10(29))
		den := new(big.Int).Mul(new(big.Int).SetUint64(e2eGasUnitsPerTx), big.NewInt(100))
		fallback, r := new(big.Int).QuoRem(num, den, new(big.Int))
		if r.Sign() > 0 {
			fallback.Add(fallback, big.NewInt(1))
		}

		// Generate execution traffic: e2eExecMessages data-only messages,
		// executed on Stellar by the devenv's executor.
		receiver, err := stellarChain.GetEOAReceiverAddress()
		require.NoError(t, err)
		for i := range e2eExecMessages {
			seqNo, err := evmChain.GetExpectedNextSequenceNumber(cctx, stellarSelector)
			require.NoError(t, err)
			_, err = evmChain.SendMessage(cctx, stellarSelector,
				cciptestinterfaces.MessageFields{Receiver: receiver, Data: []byte("pricer e2e calibration")},
				cciptestinterfaces.MessageOptions{ExecutionGasLimit: 200000},
				messageV3Version)
			require.NoError(t, err)
			_, err = evmChain.ConfirmSendOnSource(cctx, stellarSelector, cciptestinterfaces.MessageEventKey{SeqNum: seqNo}, e2eSentTimeout)
			require.NoError(t, err)
			execEvent, err := stellarChain.ConfirmExecOnDest(cctx, evmDetails.ChainSelector, cciptestinterfaces.MessageEventKey{SeqNum: seqNo}, e2eExecTimeout)
			require.NoError(t, err)

			// The calibration datum: the real stroops the executor paid. The
			// stellar exec envelope carries no tx id, so read it off the
			// OffRamp execution event (the same fetch the gas reader uses).
			execTxHash, err := execTxHashFor(cctx, t, env, offRampStrkey, execEvent.Event.MessageID[:])
			require.NoError(t, err)
			tx, err := env.RPCClient.GetTransaction(cctx, protocolrpc.GetTransactionRequest{Hash: execTxHash})
			require.NoError(t, err)
			var txResult xdr.TransactionResult
			require.NoError(t, xdr.SafeUnmarshalBase64(tx.TransactionDetails.ResultXDR, &txResult))
			l.Info().Int64("feeChargedStroops", int64(txResult.FeeCharged)).Int("message", i+1).Msg("exec tx fee measured")
		}

		// With enough exec txs in the window, the measured source must engage.
		gasReader, err := acc.GasPriceReader()
		require.NoError(t, err)
		got, err := gasReader.GetGasPrice(cctx)
		require.NoError(t, err)
		require.NotNil(t, got.ExecutionFee)
		require.Positive(t, got.ExecutionFee.ToInt().Sign())
		require.NotEqual(t, fallback, got.ExecutionFee.ToInt(), "the measured source must beat the fallback")
		l.Info().Str("measuredGasPrice", got.ExecutionFee.ToInt().String()).Msg("measured native gas price engaged")
	})
}

func newE2EPricerKeystore(t *testing.T, ctx context.Context) (keystore.Keystore, string) {
	t.Helper()
	ks, err := keystore.LoadKeystore(ctx, keystore.NewMemoryStorage(), e2eKeystorePassword, keystore.WithScryptParams(keystore.FastScryptParams))
	require.NoError(t, err)
	resp, err := ks.CreateKeys(ctx, keystore.CreateKeysRequest{
		Keys: []keystore.CreateKeyRequest{{KeyName: "pricer/stellar_key", KeyType: keystore.Ed25519}},
	})
	require.NoError(t, err)
	require.Len(t, resp.Keys, 1)
	addr, err := strkey.Encode(strkey.VersionByteAccountID, resp.Keys[0].KeyInfo.PublicKey)
	require.NoError(t, err)
	t.Logf("pricer key: %s", addr)
	return ks, addr
}

func pow10(n int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}

// execTxHashFor finds the execution event's transaction hash for one message.
// The stellar exec envelope drops the tx id, so this re-reads the OffRamp
// events and matches by message id.
func execTxHashFor(ctx context.Context, t *testing.T, env *helpers.E2ETestEnv, offRampStrkey string, messageID []byte) (string, error) {
	t.Helper()
	latest, err := env.RPCClient.GetLatestLedger(ctx)
	require.NoError(t, err)
	from := uint32(1)
	if latest.Sequence > 30 {
		from = latest.Sequence - 29
	}
	filter, err := eventsfetcher.ContractTopicFilter(offRampStrkey, ccvdst.ExecutionStateChangedEventTopic)
	require.NoError(t, err)
	res, err := eventsfetcher.FetchRange(ctx, env.RPCClient, []protocolrpc.EventFilter{filter}, from, latest.Sequence, eventsfetcher.Options{})
	require.NoError(t, err)
	var want [32]byte
	copy(want[:], messageID)
	for _, e := range res.Events {
		parsed, err := ccvdst.ParseExecutionStateChangedEvent(e)
		if err != nil {
			continue
		}
		if parsed.MessageId == want {
			return parsed.TxHash, nil
		}
	}
	return "", fmt.Errorf("no execution event for message %x in ledgers [%d, %d]", want, from, latest.Sequence)
}
