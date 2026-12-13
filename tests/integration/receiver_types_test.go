//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"math/big"
	"testing"
	"time"

	offrampbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/offramp"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/strkey"
)

// A valid muxed-account strkey: a real M… form the strkey decoder accepts —
// muxed addresses are not CCIP receivers and must fail closed.
const receiverTypesMuxed = "MA7QYNF7SOWQ3GLR2BGMZEHXAVIRZA4KVWLTJJFC7MGXUA74P7UJUAAAAAAAAAAAACJUQ"

// TestReceiverTypes exercises the destination receiver semantics end-to-end
// against the real OffRamp and burn-mint pool wasm: account (G…) and contract
// (C…) token receivers, the empty-token_receiver fallback to the message
// receiver, token-only delivery of a data payload to an account (EVM EOA
// parity), and the fail-closed cases (legacy raw-32 and muxed receivers, an
// undeployed contract token receiver). One
// fullStack + BnM lane is shared; every message is unique, so each subtest
// executes under its own message id.
func TestReceiverTypes(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	projectRoot, deployerKP, deployer, _, _, _ := GetIsolatedTestEnv(ctx, t)
	deployerAddr := deployerKP.Address()

	const localChain = uint64(11111)
	const salt = "receiver-types"

	stack := deployFullStack(ctx, t, projectRoot, deployer, deployerAddr, localChain, salt, true)
	lane := stack.deployBnmTokenPool(ctx, t, projectRoot, deployer, deployerAddr, salt, remoteSourceChain)

	// Deterministic, deliberately UNFUNDED wallet: BnM balances live in token
	// storage keyed by Address, so an account holder needs no ledger entry.
	walletSeed := sha256.Sum256([]byte("receiver-types-wallet"))
	wallet, err := keypair.FromRawSeed(walletSeed)
	if err != nil {
		t.Fatalf("wallet keypair: %v", err)
	}
	walletAddr := wallet.Address()

	// A C… strkey of a contract id that was never deployed.
	undeployedSeed := sha256.Sum256([]byte("receiver-types-undeployed"))
	undeployedC, err := strkey.Encode(strkey.VersionByteContract, undeployedSeed[:])
	if err != nil {
		t.Fatalf("undeployed strkey: %v", err)
	}

	const releaseAmount = int64(1_000_000) // 0.1 BnM at 7 decimals
	evmSender := bytes.Repeat([]byte{0xcd}, 20)
	var ccvZero [32]byte

	// run executes one inbound message with the given receiver/token-receiver
	// shape and returns its final execution state.
	run := func(sub string, seq uint64, receiver, tokenReceiver, data []byte, gas uint32) offrampbindings.MessageExecutionState {
		t.Helper()
		tokenXfer, err := EncodeCcipTokenTransferV1Inbound(releaseAmount, lane.RemotePool, lane.RemoteToken, lane.TokenID, string(tokenReceiver), nil)
		if err != nil {
			t.Fatalf("%s: EncodeCcipTokenTransferV1Inbound: %v", sub, err)
		}
		encoded, err := encodeCcipMessageV1(ccipV1Wire{
			SourceChainSelector: remoteSourceChain,
			DestChainSelector:   localChain,
			SequenceNumber:      seq,
			ExecutionGasLimit:   0,
			CcipReceiveGasLimit: gas,
			Finality:            0,
			CcvExecutorHash:     ccvZero,
			OnRampAddress:       stack.OnRampWire,
			OffRampAddress:      stack.OffRampWire,
			Sender:              evmSender,
			Receiver:            receiver,
			DestBlob:            nil,
			TokenTransfer:       tokenXfer,
			Data:                data,
		})
		if err != nil {
			t.Fatalf("%s: encodeCcipMessageV1: %v", sub, err)
		}
		msgID := keccak256MessageID(encoded)
		verifierBlob := stack.signVerifierBlob(t, msgID)

		if err := stack.OfframpClient.Execute(ctx, encoded, []string{stack.VvrID}, [][]byte{verifierBlob}, 0); err != nil {
			t.Fatalf("%s: OffRamp Execute: %v", sub, err)
		}
		state, err := stack.OfframpClient.GetExecutionState(ctx, msgID)
		if err != nil {
			t.Fatalf("%s: GetExecutionState: %v", sub, err)
		}
		return state
	}

	walletBalance := func() *big.Int {
		t.Helper()
		return bnmBalanceOrFatal(ctx, t, lane.TokenClient, walletAddr)
	}

	t.Run("account token receiver delivers", func(t *testing.T) {
		state := run("account token receiver", 1, stack.ReceiverRaw, []byte(walletAddr), nil, 0)
		if state != offrampbindings.MessageExecutionStateSuccess {
			t.Fatalf("state = %d, want Success: an account token receiver must receive", state)
		}
		if got := walletBalance(); got.Cmp(big.NewInt(releaseAmount)) != 0 {
			t.Fatalf("wallet balance = %s, want %d", got, releaseAmount)
		}
	})

	t.Run("empty token receiver falls back to account message receiver", func(t *testing.T) {
		before := walletBalance()
		state := run("fallback", 2, []byte(walletAddr), nil, nil, 0)
		if state != offrampbindings.MessageExecutionStateSuccess {
			t.Fatalf("state = %d, want Success: empty token_receiver must fall back to the message receiver", state)
		}
		if got := new(big.Int).Sub(walletBalance(), before); got.Cmp(big.NewInt(releaseAmount)) != 0 {
			t.Fatalf("wallet balance delta = %s, want %d", got, releaseAmount)
		}
	})

	t.Run("account receiver with data delivers token-only", func(t *testing.T) {
		before := walletBalance()
		state := run("account with data", 3, []byte(walletAddr), []byte(walletAddr), []byte("payload"), 0)
		if state != offrampbindings.MessageExecutionStateSuccess {
			t.Fatalf("state = %d, want Success: a payload to an account is token-only (EVM EOA parity)", state)
		}
		if got := new(big.Int).Sub(walletBalance(), before); got.Cmp(big.NewInt(releaseAmount)) != 0 {
			t.Fatalf("wallet balance delta = %s, want %d: the data is dropped, the tokens delivered", got, releaseAmount)
		}
	})

	t.Run("undeployed contract receiver with gas delivers token-only", func(t *testing.T) {
		before := walletBalance()
		state := run("undeployed message receiver", 7, []byte(undeployedC), []byte(walletAddr), nil, 200_000)
		if state != offrampbindings.MessageExecutionStateSuccess {
			t.Fatalf("state = %d, want Success: a no-data transfer to a contract with no code is token-only", state)
		}
		if got := new(big.Int).Sub(walletBalance(), before); got.Cmp(big.NewInt(releaseAmount)) != 0 {
			t.Fatalf("wallet balance delta = %s, want %d: the tokens must be delivered", got, releaseAmount)
		}
	})

	t.Run("contract without receiver interface with gas delivers token-only", func(t *testing.T) {
		before := walletBalance()
		state := run("non-receiver contract", 8, []byte(lane.TokenID), []byte(walletAddr), nil, 200_000)
		if state != offrampbindings.MessageExecutionStateSuccess {
			t.Fatalf("state = %d, want Success: a no-data transfer to a contract with no receiver interface is token-only", state)
		}
		if got := new(big.Int).Sub(walletBalance(), before); got.Cmp(big.NewInt(releaseAmount)) != 0 {
			t.Fatalf("wallet balance delta = %s, want %d: the tokens must be delivered", got, releaseAmount)
		}
	})

	t.Run("legacy raw 32-byte receiver fails", func(t *testing.T) {
		state := run("raw 32 receiver", 4, bytes.Repeat([]byte{0xAB}, 32), []byte(walletAddr), nil, 0)
		if state != offrampbindings.MessageExecutionStateFailure {
			t.Fatalf("state = %d, want Failure: raw 32-byte ids are not a wire form", state)
		}
	})

	t.Run("muxed receiver fails", func(t *testing.T) {
		state := run("muxed receiver", 5, []byte(receiverTypesMuxed), []byte(walletAddr), nil, 0)
		if state != offrampbindings.MessageExecutionStateFailure {
			t.Fatalf("state = %d, want Failure: muxed addresses are not CCIP receivers", state)
		}
	})

	t.Run("undeployed contract token receiver fails", func(t *testing.T) {
		before := walletBalance()
		state := run("undeployed token receiver", 6, stack.ReceiverRaw, []byte(undeployedC), nil, 0)
		if state != offrampbindings.MessageExecutionStateFailure {
			t.Fatalf("state = %d, want Failure: an undeployed contract cannot receive tokens", state)
		}
		// No tokens leaked anywhere reachable from this message.
		if got := new(big.Int).Sub(walletBalance(), before); got.Sign() != 0 {
			t.Fatalf("wallet balance moved by %s: nothing may be delivered on failure", got)
		}
		bal, err := lane.TokenClient.Balance(ctx, undeployedC)
		if err != nil {
			t.Fatalf("undeployed holder balance: %v", err)
		}
		if bal.Sign() != 0 {
			t.Fatalf("undeployed contract balance = %s, want 0", bal)
		}
	})
}
