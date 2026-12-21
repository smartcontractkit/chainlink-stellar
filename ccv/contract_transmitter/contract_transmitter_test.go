package contracttransmitter

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"os"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-ccv/executor"
	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/smartcontractkit/chainlink-stellar/bindings"
	offrampbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/offramp"
	tarbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/token_admin_registry"
	vvrbindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/versioned_verifier_resolver"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/smartcontractkit/chainlink-stellar/deployment"
	"github.com/smartcontractkit/chainlink-stellar/relayer/mocks"
)

func testLogger() *zerolog.Logger {
	lggr := zerolog.New(os.Stdout).With().Timestamp().Logger().Level(zerolog.DebugLevel)
	return &lggr
}

func testAddress(index byte) []byte {
	addr := make([]byte, 32)
	addr[0] = index
	return addr
}

// Matches deployment/ccip/stellarutil.DefaultCommitteeVerifierVersionTag
// without pulling the deployment utility package into this unit test.
var testCommitteeVerifierVersionTag = [4]byte{0xe9, 0xa0, 0x5a, 0x20}

func mustCreateMessage(t *testing.T, sourceChain, destChain uint64, seqNum uint64, gasLimit uint32) protocol.Message {
	t.Helper()
	msg, err := protocol.NewMessage(
		protocol.ChainSelector(sourceChain),
		protocol.ChainSelector(destChain),
		protocol.SequenceNumber(seqNum),
		testAddress(0x01), // onRampAddress
		testAddress(0x02), // offRampAddress
		1,                 // finality
		gasLimit,
		gasLimit,           // ccipReceiveGasLimit
		protocol.Bytes32{}, // ccvAndExecutorHash
		testAddress(0x03),  // sender
		testAddress(0x04),  // receiver
		[]byte{},           // destBlob
		[]byte("test"),     // data
		nil,                // tokenTransfer
	)
	require.NoError(t, err)
	return *msg
}

// ---------------------------------------------------------------------------
// ConvertAndWriteMessageToChain tests
// ---------------------------------------------------------------------------

func TestConvertAndWriteMessageToChain(t *testing.T) {
	lggr := testLogger()
	offRampID := "COFFRAMP"

	ccv1 := testAddress(0xAA)
	ccv2 := testAddress(0xBB)

	t.Run("successful transmission", func(t *testing.T) {
		mockInvoker := mocks.NewMockInvoker(t)
		defaultConfigReads(t, mockInvoker)

		var capturedContractID, capturedFuncName string
		var capturedArgs []xdr.ScVal

		mockInvoker.On("InvokeContract", mock.Anything, mock.AnythingOfType("string"), mock.AnythingOfType("string"), mock.Anything).
			Run(func(args mock.Arguments) {
				capturedContractID = args.Get(1).(string)
				capturedFuncName = args.Get(2).(string)
				capturedArgs = args.Get(3).([]xdr.ScVal)
			}).
			Return((*xdr.ScVal)(nil), nil).
			Once()

		ct, err := NewContractTransmitterWithClient(mockInvoker, offRampID, "statechanged", "RMNREMOTE", lggr)
		require.NoError(t, err)

		msg := mustCreateMessage(t, 1, 2, 100, 500000)
		report := protocol.AbstractAggregatedReport{
			CCVS:    []protocol.UnknownAddress{ccv1, ccv2},
			CCVData: [][]byte{{0x01, 0x02}, {0x03, 0x04}},
			Message: msg,
		}

		err = ct.ConvertAndWriteMessageToChain(context.Background(), report)
		require.NoError(t, err)

		assert.Equal(t, offRampID, capturedContractID)
		assert.Equal(t, "execute", capturedFuncName)
		require.Len(t, capturedArgs, 4, "execute expects 4 args: encoded_message, ccvs, verifier_results, gas_limit_override")

		// arg[0]: encoded_message (Bytes)
		encodedMsg, ok := capturedArgs[0].GetBytes()
		assert.True(t, ok, "first arg should be bytes")
		expectedEncodedMsg, _ := msg.Encode()
		assert.Equal(t, xdr.ScBytes(expectedEncodedMsg), encodedMsg)

		// arg[1]: ccvs (Vec<Address>)
		ccvsVec, ok := capturedArgs[1].GetVec()
		require.True(t, ok, "second arg should be a vec")
		require.NotNil(t, ccvsVec)
		assert.Len(t, *ccvsVec, 2)

		// arg[2]: verifier_results (Vec<Bytes>)
		resultsVec, ok := capturedArgs[2].GetVec()
		require.True(t, ok, "third arg should be a vec")
		require.NotNil(t, resultsVec)
		assert.Len(t, *resultsVec, 2)

		// arg[3]: gas_limit_override (u32)
		gasOverride, ok := capturedArgs[3].GetU32()
		assert.True(t, ok, "fourth arg should be u32")
		assert.Equal(t, xdr.Uint32(DefaultGasLimitOverride), gasOverride)
	})

	t.Run("empty CCVs and CCVData", func(t *testing.T) {
		mockInvoker := mocks.NewMockInvoker(t)
		defaultConfigReads(t, mockInvoker)

		var capturedArgs []xdr.ScVal
		mockInvoker.On("InvokeContract", mock.Anything, mock.AnythingOfType("string"), mock.AnythingOfType("string"), mock.Anything).
			Run(func(args mock.Arguments) {
				capturedArgs = args.Get(3).([]xdr.ScVal)
			}).
			Return((*xdr.ScVal)(nil), nil).
			Once()

		ct, err := NewContractTransmitterWithClient(mockInvoker, offRampID, "statechanged", "RMNREMOTE", lggr)
		require.NoError(t, err)

		report := protocol.AbstractAggregatedReport{
			CCVS:    []protocol.UnknownAddress{},
			CCVData: [][]byte{},
			Message: mustCreateMessage(t, 1, 2, 101, 300000),
		}

		err = ct.ConvertAndWriteMessageToChain(context.Background(), report)
		require.NoError(t, err)

		// ccvs vec should be empty
		ccvsVec, ok := capturedArgs[1].GetVec()
		require.True(t, ok)
		assert.Len(t, *ccvsVec, 0)

		// verifier_results vec should be empty
		resultsVec, ok := capturedArgs[2].GetVec()
		require.True(t, ok)
		assert.Len(t, *resultsVec, 0)
	})

	t.Run("message encoding error returns ErrMessageEncoding", func(t *testing.T) {
		mockInvoker := mocks.NewMockInvoker(t)
		defaultConfigReads(t, mockInvoker)

		ct, err := NewContractTransmitterWithClient(mockInvoker, offRampID, "statechanged", "RMNREMOTE", lggr)
		require.NoError(t, err)

		report := protocol.AbstractAggregatedReport{
			Message: protocol.Message{
				SenderLength: 99, // mismatch triggers validation error
				Sender:       []byte{0x01},
			},
		}

		err = ct.ConvertAndWriteMessageToChain(context.Background(), report)
		require.Error(t, err)
		assert.True(t, errors.Is(err, executor.ErrMessageEncoding),
			"should wrap executor.ErrMessageEncoding so the executor skips retries")
	})

	t.Run("invoker error is propagated", func(t *testing.T) {
		mockInvoker := mocks.NewMockInvoker(t)
		defaultConfigReads(t, mockInvoker)

		invokeErr := errors.New("soroban rpc unavailable")
		mockInvoker.On("InvokeContract", mock.Anything, mock.AnythingOfType("string"), mock.AnythingOfType("string"), mock.Anything).
			Return((*xdr.ScVal)(nil), invokeErr).
			Once()

		ct, err := NewContractTransmitterWithClient(mockInvoker, offRampID, "statechanged", "RMNREMOTE", lggr)
		require.NoError(t, err)

		report := protocol.AbstractAggregatedReport{
			CCVS:    []protocol.UnknownAddress{ccv1},
			CCVData: [][]byte{{0x01}},
			Message: mustCreateMessage(t, 1, 2, 103, 300000),
		}

		err = ct.ConvertAndWriteMessageToChain(context.Background(), report)
		require.Error(t, err)
		assert.ErrorIs(t, err, invokeErr)
		assert.Contains(t, err.Error(), "failed to call execute")
	})

	for name, paidErr := range map[string]error{
		"included-and-failed execution":    deployment.ErrTransactionFailed,
		"execution with unreadable result": deployment.ErrTransactionResultUnreadable,
	} {
		t.Run(name+" retries, then turns terminal", func(t *testing.T) {
			mockInvoker := mocks.NewMockInvoker(t)
			defaultConfigReads(t, mockInvoker)
			mockInvoker.On("InvokeContract", mock.Anything, mock.AnythingOfType("string"), mock.AnythingOfType("string"), mock.Anything).
				Return((*xdr.ScVal)(nil), paidErr).
				Times(3)

			ct, err := NewContractTransmitterWithClient(mockInvoker, offRampID, "statechanged", "RMNREMOTE", lggr)
			require.NoError(t, err)

			report := protocol.AbstractAggregatedReport{
				CCVS:    []protocol.UnknownAddress{ccv1},
				CCVData: [][]byte{{0x01}},
				Message: mustCreateMessage(t, 1, 2, 105, 300000),
			}

			// A transient failure must reach the executor as a retryable error.
			for range includedFailureLimit - 1 {
				err = ct.ConvertAndWriteMessageToChain(context.Background(), report)
				require.Error(t, err)
				assert.ErrorIs(t, err, paidErr)
				assert.NotErrorIs(t, err, executor.ErrMessageRejectedByTransmitter)
			}

			err = ct.ConvertAndWriteMessageToChain(context.Background(), report)
			require.Error(t, err)
			assert.ErrorIs(t, err, executor.ErrMessageRejectedByTransmitter)
			assert.ErrorIs(t, err, paidErr)
		})
	}

	t.Run("a success resets the included-failure count", func(t *testing.T) {
		mockInvoker := mocks.NewMockInvoker(t)
		defaultConfigReads(t, mockInvoker)
		mockInvoker.On("InvokeContract", mock.Anything, mock.AnythingOfType("string"), mock.AnythingOfType("string"), mock.Anything).
			Return((*xdr.ScVal)(nil), deployment.ErrTransactionFailed).
			Times(2)
		mockInvoker.On("InvokeContract", mock.Anything, mock.AnythingOfType("string"), mock.AnythingOfType("string"), mock.Anything).
			Return((*xdr.ScVal)(nil), nil).
			Once()
		mockInvoker.On("InvokeContract", mock.Anything, mock.AnythingOfType("string"), mock.AnythingOfType("string"), mock.Anything).
			Return((*xdr.ScVal)(nil), deployment.ErrTransactionFailed).
			Times(2)

		ct, err := NewContractTransmitterWithClient(mockInvoker, offRampID, "statechanged", "RMNREMOTE", lggr)
		require.NoError(t, err)

		report := protocol.AbstractAggregatedReport{
			CCVS:    []protocol.UnknownAddress{ccv1},
			CCVData: [][]byte{{0x01}},
			Message: mustCreateMessage(t, 1, 2, 106, 300000),
		}

		for range 2 {
			require.ErrorIs(t, ct.ConvertAndWriteMessageToChain(context.Background(), report), deployment.ErrTransactionFailed)
		}
		require.NoError(t, ct.ConvertAndWriteMessageToChain(context.Background(), report))

		for range 2 {
			err = ct.ConvertAndWriteMessageToChain(context.Background(), report)
			require.Error(t, err)
			assert.NotErrorIs(t, err, executor.ErrMessageRejectedByTransmitter)
		}
	})

	t.Run("invoker receives the correct contract ID", func(t *testing.T) {
		mockInvoker := mocks.NewMockInvoker(t)
		defaultConfigReads(t, mockInvoker)

		customOffRampID := "CDXHXQJHQVFBPHKBYB73MA5KZAWWHBXWZRKQJDTY4ZYR3GYQHXADOKEP"
		var capturedID string
		mockInvoker.On("InvokeContract", mock.Anything, mock.AnythingOfType("string"), mock.AnythingOfType("string"), mock.Anything).
			Run(func(args mock.Arguments) {
				capturedID = args.Get(1).(string)
			}).
			Return((*xdr.ScVal)(nil), nil).
			Once()

		ct, err := NewContractTransmitterWithClient(mockInvoker, customOffRampID, "statechanged", "RMNREMOTE", lggr)
		require.NoError(t, err)

		report := protocol.AbstractAggregatedReport{
			CCVS:    []protocol.UnknownAddress{},
			CCVData: [][]byte{},
			Message: mustCreateMessage(t, 1, 2, 104, 300000),
		}

		err = ct.ConvertAndWriteMessageToChain(context.Background(), report)
		require.NoError(t, err)
		assert.Equal(t, customOffRampID, capturedID)
	})
}

// ---------------------------------------------------------------------------
// ConvertVerifierBlobToEIP2098 tests
// ---------------------------------------------------------------------------

// buildV27Blob constructs a verifier result blob in the CCV aggregator's format:
// [4B version_tag][2B BE sig_payload_len][N × 64B R||S]
func buildV27Blob(versionTag [4]byte, sigs [][64]byte) []byte {
	sigPayloadLen := len(sigs) * 64
	blob := make([]byte, 6+sigPayloadLen)
	copy(blob[:4], versionTag[:])
	binary.BigEndian.PutUint16(blob[4:6], uint16(sigPayloadLen))
	for i, sig := range sigs {
		copy(blob[6+i*64:6+(i+1)*64], sig[:])
	}
	return blob
}

func TestConvertVerifierBlobToEIP2098(t *testing.T) {
	versionTag := testCommitteeVerifierVersionTag

	t.Run("recovery_id=0: low-S signature unchanged", func(t *testing.T) {
		// Construct a synthetic v=27-normalized R||S where S <= n/2 (recovery_id=0)
		var r32 [32]byte
		r32[31] = 0x01

		// Pick S = 42, which is trivially <= n/2
		sOriginal := new(big.Int).SetInt64(42)
		require.True(t, sOriginal.Cmp(secp256k1HalfN) <= 0, "test precondition: S must be <= n/2")

		var s32 [32]byte
		sBytes := sOriginal.Bytes()
		copy(s32[32-len(sBytes):], sBytes)

		var sig [64]byte
		copy(sig[:32], r32[:])
		copy(sig[32:], s32[:])

		blob := buildV27Blob(versionTag, [][64]byte{sig})
		result, err := ConvertVerifierBlobToEIP2098(blob)
		require.NoError(t, err)

		// For low-S, the output should be identical to input (high bit clear)
		assert.Equal(t, blob, result)
		assert.Equal(t, byte(0), result[6+32]&0x80, "high bit of S should be 0 for recovery_id=0")
	})

	t.Run("recovery_id=1: high-S is un-flipped and bit 255 set", func(t *testing.T) {
		// Create a synthetic v=27-normalized signature where S > n/2,
		// meaning original v was 28 (recovery_id=1)
		var r32 [32]byte
		r32[31] = 0x42

		// Choose S_original < n/2, then S_v27_norm = n - S_original (which will be > n/2)
		sOriginal := new(big.Int).SetInt64(12345678)
		sNormalized := new(big.Int).Sub(secp256k1N, sOriginal)
		require.True(t, sNormalized.Cmp(secp256k1HalfN) > 0, "test precondition: S_norm must be > n/2")

		var s32 [32]byte
		sBytes := sNormalized.Bytes()
		copy(s32[32-len(sBytes):], sBytes)

		var sig [64]byte
		copy(sig[:32], r32[:])
		copy(sig[32:], s32[:])

		blob := buildV27Blob(versionTag, [][64]byte{sig})
		result, err := ConvertVerifierBlobToEIP2098(blob)
		require.NoError(t, err)

		// Extract the converted S
		resultS := result[6+32 : 6+64]
		assert.Equal(t, byte(0x80), resultS[0]&0x80, "high bit must be set for recovery_id=1")

		// Clear the high bit and check S equals the original
		resultSClean := make([]byte, 32)
		copy(resultSClean, resultS)
		resultSClean[0] &= 0x7F
		sRecovered := new(big.Int).SetBytes(resultSClean)
		assert.Equal(t, sOriginal, sRecovered, "S must equal the original pre-flip value")
	})

	t.Run("multiple signatures in one blob", func(t *testing.T) {
		sOriginal := new(big.Int).SetInt64(99999)
		sNorm := new(big.Int).Sub(secp256k1N, sOriginal) // high-S
		var sig1, sig2 [64]byte
		sig1[31] = 0x01
		sNormBytes := sNorm.Bytes()
		copy(sig1[64-len(sNormBytes):], sNormBytes)

		// sig2: low-S (recovery_id=0)
		sig2[31] = 0x02
		sig2[63] = 0x07

		blob := buildV27Blob(versionTag, [][64]byte{sig1, sig2})
		result, err := ConvertVerifierBlobToEIP2098(blob)
		require.NoError(t, err)

		// sig1: high bit should be set
		assert.Equal(t, byte(0x80), result[6+32]&0x80)
		// sig2: should be unchanged
		assert.Equal(t, byte(0x00), result[6+64+32]&0x80)
		assert.Equal(t, byte(0x07), result[6+64+63])
	})

	t.Run("empty blob is passed through", func(t *testing.T) {
		vt := testCommitteeVerifierVersionTag
		blob := append(append([]byte(nil), vt[:]...), 0x00, 0x00)
		result, err := ConvertVerifierBlobToEIP2098(blob)
		require.NoError(t, err)
		assert.Equal(t, blob, result)
	})

	t.Run("short blob is passed through", func(t *testing.T) {
		blob := []byte{0x01, 0x02}
		result, err := ConvertVerifierBlobToEIP2098(blob)
		require.NoError(t, err)
		assert.Equal(t, blob, result)
	})

	t.Run("malformed signature length returns error", func(t *testing.T) {
		// sig_len = 63 (not a multiple of 64)
		blob := make([]byte, 6+63)
		copy(blob[:4], versionTag[:])
		binary.BigEndian.PutUint16(blob[4:6], 63)
		_, err := ConvertVerifierBlobToEIP2098(blob)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a multiple of")
	})
}

// ---------------------------------------------------------------------------
// Restore policy
// ---------------------------------------------------------------------------

// Valid contract strkeys for the trusted-set tests.
const (
	testOffRamp  = "CAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAABSC4"
	testReceiver = "CADQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAO6C"
)

var testRMNRemote = strkey.MustEncode(strkey.VersionByteContract, append([]byte{0x20}, make([]byte, 31)...))

// expectConfigReads mocks the OffRamp config reads the transmitter performs to
// resolve its trusted restore set. Optional so paths that never reach execute
// do not fail on unmet expectations.
func expectConfigReads(t *testing.T, m *mocks.MockInvoker, static offrampbindings.StaticConfig, lane offrampbindings.SourceChainConfig) {
	t.Helper()
	staticVal, err := static.ToScVal()
	require.NoError(t, err)
	laneVal, err := lane.ToScVal()
	require.NoError(t, err)
	m.On("SimulateContract", mock.Anything, mock.Anything, "get_static_config", mock.Anything).Return(&staticVal, nil).Maybe()
	m.On("SimulateContract", mock.Anything, mock.Anything, "get_source_chain_config", mock.Anything).Return(&laneVal, nil).Maybe()
}

func expectInboundImplementations(t *testing.T, m *mocks.MockInvoker, resolver string, implementations ...vvrbindings.InboundImplementationArgs) {
	t.Helper()
	val := scval.StructSliceToScVal(implementations)
	m.On("SimulateContract", mock.Anything, resolver, "get_all_inbound_implementations", mock.Anything).Return(&val, nil).Maybe()
}

func defaultConfigReads(t *testing.T, m *mocks.MockInvoker) {
	t.Helper()
	tar := contractStrkey(t, 0x11)
	expectConfigReads(t, m, offrampbindings.StaticConfig{RmnProxy: contractStrkey(t, 0x10), TokenAdminRegistry: tar},
		offrampbindings.SourceChainConfig{Router: contractStrkey(t, 0x12)})
	expectEmptyTokenPoolRegistry(t, m, tar)
}

func expectRegistryOwner(m *mocks.MockInvoker, registry, owner string) *mock.Call {
	value := scval.OptionalAddressToScVal(&owner)
	return m.On("SimulateContract", mock.Anything, registry, "owner", mock.Anything).Return(&value, nil)
}

func expectRegistryPage(m *mocks.MockInvoker, registry string, startIndex uint32, tokens []string) *mock.Call {
	value := scval.AddressSliceToScVal(tokens)
	args := mock.MatchedBy(func(args []xdr.ScVal) bool {
		if len(args) != 2 {
			return false
		}
		start, err := scval.Uint32FromScVal(args[0])
		if err != nil || start != startIndex {
			return false
		}
		maxCount, err := scval.Uint32FromScVal(args[1])
		return err == nil && maxCount == tokenPoolPageSize
	})
	return m.On("SimulateContract", mock.Anything, registry, "get_all_configured_tokens", args).Return(&value, nil)
}

func expectRegistryTokenConfig(t *testing.T, m *mocks.MockInvoker, registry, token string, cfg tarbindings.TokenConfig) *mock.Call {
	t.Helper()
	value, err := cfg.ToScVal()
	require.NoError(t, err)
	arg := mock.MatchedBy(func(args []xdr.ScVal) bool {
		if len(args) != 1 {
			return false
		}
		got, err := scval.AddressFromScVal(args[0])
		return err == nil && got == token
	})
	return m.On("SimulateContract", mock.Anything, registry, "get_token_config", arg).Return(&value, nil)
}

func expectEmptyTokenPoolRegistry(t *testing.T, m *mocks.MockInvoker, registry string) {
	t.Helper()
	expectRegistryOwner(m, registry, contractStrkey(t, 0x21)).Maybe()
	expectRegistryPage(m, registry, 0, nil).Maybe()
}

func contractStrkey(t *testing.T, b byte) string {
	t.Helper()
	raw := make([]byte, 32)
	raw[0] = b
	s, err := strkey.Encode(strkey.VersionByteContract, raw)
	require.NoError(t, err)
	return s
}

func mustCreateMessageWithReceiver(t *testing.T, receiver []byte) protocol.Message {
	t.Helper()
	msg, err := protocol.NewMessage(1, 2, 100, testAddress(0x01), testAddress(0x02), 1, 300000, 300000,
		protocol.Bytes32{}, testAddress(0x03), receiver, []byte{}, []byte("x"), nil)
	require.NoError(t, err)
	return *msg
}

func TestConvertAndWriteMessageToChain_RestorePolicy(t *testing.T) {
	lggr := testLogger()
	report := func(t *testing.T) protocol.AbstractAggregatedReport {
		return protocol.AbstractAggregatedReport{Message: mustCreateMessageWithReceiver(t, []byte(testReceiver))}
	}

	t.Run("trusted set includes only CLL-administered registry pools, never the receiver or report CCVs", func(t *testing.T) {
		m := mocks.NewMockInvoker(t)
		rmnProxy, tar, router := contractStrkey(t, 0x10), contractStrkey(t, 0x11), contractStrkey(t, 0x12)
		defCCV, laneCCV, extra := contractStrkey(t, 0x13), contractStrkey(t, 0x14), contractStrkey(t, 0x15)
		defVerifier, laneVerifier := contractStrkey(t, 0x16), contractStrkey(t, 0x17)
		pool, secondPool := contractStrkey(t, 0x18), contractStrkey(t, 0x19)
		externalPool, pendingPool := contractStrkey(t, 0x1A), contractStrkey(t, 0x1B)
		cllAdmin, externalAdmin := contractStrkey(t, 0x21), contractStrkey(t, 0x22)
		expectConfigReads(t, m,
			offrampbindings.StaticConfig{RmnProxy: rmnProxy, TokenAdminRegistry: tar},
			offrampbindings.SourceChainConfig{Router: router, DefaultCcvs: []string{defCCV}, LaneMandatedCcvs: []string{laneCCV}})
		expectInboundImplementations(t, m, defCCV, vvrbindings.InboundImplementationArgs{Verifier: defVerifier})
		expectInboundImplementations(t, m, laneCCV, vvrbindings.InboundImplementationArgs{Verifier: laneVerifier})

		tokens := []string{
			contractStrkey(t, 0x30), contractStrkey(t, 0x31), contractStrkey(t, 0x32),
			contractStrkey(t, 0x33), contractStrkey(t, 0x34), contractStrkey(t, 0x35),
		}
		configs := []tarbindings.TokenConfig{
			{Administrator: &cllAdmin, TokenPool: &pool},
			{Administrator: &cllAdmin, TokenPool: &secondPool},
			// Two tokens may refer to the same CLL pool; the trust set deduplicates it.
			{Administrator: &cllAdmin, TokenPool: &pool},
			{Administrator: &externalAdmin, TokenPool: &externalPool},
			{PendingAdministrator: &cllAdmin, TokenPool: &pendingPool},
			{Administrator: &cllAdmin},
		}
		expectRegistryOwner(m, tar, cllAdmin).Once()
		expectRegistryPage(m, tar, 0, tokens).Once()
		for i, token := range tokens {
			expectRegistryTokenConfig(t, m, tar, token, configs[i]).Once()
		}

		var policy deployment.RestorePolicy
		var found bool
		m.On("InvokeContract", mock.Anything, testOffRamp, "execute", mock.Anything).
			Run(func(args mock.Arguments) {
				policy, found = deployment.RestorePolicyFromContext(args.Get(0).(context.Context))
			}).
			Return((*xdr.ScVal)(nil), nil).Once()

		ct, err := NewContractTransmitterWithClient(m, testOffRamp, "statechanged", testRMNRemote, lggr,
			WithTrustedRestoreContracts([]string{extra}))
		require.NoError(t, err)
		r := report(t)
		r.CCVS = []protocol.UnknownAddress{testAddress(0xAA)}
		r.CCVData = [][]byte{{0x01}}
		require.NoError(t, ct.ConvertAndWriteMessageToChain(context.Background(), r))

		require.True(t, found)
		assert.ElementsMatch(t, []string{
			testOffRamp, testRMNRemote, rmnProxy, tar, router,
			defCCV, defVerifier, laneCCV, laneVerifier, pool, secondPool, extra,
		}, policy.TrustedContracts)
		assert.NotContains(t, policy.TrustedContracts, externalPool)
		assert.NotContains(t, policy.TrustedContracts, pendingPool)
		assert.NotContains(t, policy.TrustedContracts, testReceiver)
		assert.Zero(t, policy.MaxUntrustedResourceFee)
	})

	t.Run("config, resolver and registry reads are cached", func(t *testing.T) {
		m := mocks.NewMockInvoker(t)
		tar := contractStrkey(t, 0x11)
		staticVal, err := offrampbindings.StaticConfig{RmnProxy: contractStrkey(t, 0x10), TokenAdminRegistry: tar}.ToScVal()
		require.NoError(t, err)
		resolver := contractStrkey(t, 0x13)
		laneVal, err := offrampbindings.SourceChainConfig{Router: contractStrkey(t, 0x12), DefaultCcvs: []string{resolver}}.ToScVal()
		require.NoError(t, err)
		implementationsVal := scval.StructSliceToScVal([]vvrbindings.InboundImplementationArgs{{Verifier: contractStrkey(t, 0x16)}})
		m.On("SimulateContract", mock.Anything, mock.Anything, "get_static_config", mock.Anything).Return(&staticVal, nil).Once()
		m.On("SimulateContract", mock.Anything, mock.Anything, "get_source_chain_config", mock.Anything).Return(&laneVal, nil).Twice()
		m.On("SimulateContract", mock.Anything, resolver, "get_all_inbound_implementations", mock.Anything).Return(&implementationsVal, nil).Twice()
		expectRegistryOwner(m, tar, contractStrkey(t, 0x21)).Twice()
		expectRegistryPage(m, tar, 0, nil).Twice()
		m.On("InvokeContract", mock.Anything, mock.Anything, "execute", mock.Anything).Return((*xdr.ScVal)(nil), nil).Times(3)

		ct, err := NewContractTransmitterWithClient(m, testOffRamp, "statechanged", testRMNRemote, lggr)
		require.NoError(t, err)
		now := time.Now()
		ct.trust.now = func() time.Time { return now }

		require.NoError(t, ct.ConvertAndWriteMessageToChain(context.Background(), report(t)))
		require.NoError(t, ct.ConvertAndWriteMessageToChain(context.Background(), report(t)))
		now = now.Add(sourceChainTrustTTL) // lane and registry snapshots expire; static config never does
		require.NoError(t, ct.ConvertAndWriteMessageToChain(context.Background(), report(t)))
	})

	t.Run("config read failure is retryable and skips execute", func(t *testing.T) {
		m := mocks.NewMockInvoker(t)
		m.On("SimulateContract", mock.Anything, mock.Anything, "get_static_config", mock.Anything).
			Return((*xdr.ScVal)(nil), errors.New("rpc down")).Once()

		ct, err := NewContractTransmitterWithClient(m, testOffRamp, "statechanged", testRMNRemote, lggr)
		require.NoError(t, err)
		err = ct.ConvertAndWriteMessageToChain(context.Background(), report(t))
		require.Error(t, err)
		assert.NotErrorIs(t, err, executor.ErrMessageRejectedByTransmitter)
	})

	t.Run("resolver read failure is retryable and skips execute", func(t *testing.T) {
		m := mocks.NewMockInvoker(t)
		resolver := contractStrkey(t, 0x13)
		expectConfigReads(t, m,
			offrampbindings.StaticConfig{RmnProxy: contractStrkey(t, 0x10), TokenAdminRegistry: contractStrkey(t, 0x11)},
			offrampbindings.SourceChainConfig{Router: contractStrkey(t, 0x12), DefaultCcvs: []string{resolver}})
		m.On("SimulateContract", mock.Anything, resolver, "get_all_inbound_implementations", mock.Anything).
			Return((*xdr.ScVal)(nil), errors.New("rpc down")).Once()

		ct, err := NewContractTransmitterWithClient(m, testOffRamp, "statechanged", testRMNRemote, lggr)
		require.NoError(t, err)
		err = ct.ConvertAndWriteMessageToChain(context.Background(), report(t))
		require.ErrorContains(t, err, "read inbound implementations from CCV resolver")
		assert.NotErrorIs(t, err, executor.ErrMessageRejectedByTransmitter)
	})

	t.Run("invalid trusted contract option", func(t *testing.T) {
		_, err := NewContractTransmitterWithClient(mocks.NewMockInvoker(t), testOffRamp, "statechanged", testRMNRemote, lggr,
			WithTrustedRestoreContracts([]string{"GAAZI4TCR3TY5OJHCTJC2A4QSY6CJWJH5IAJTGKIN2ER7LBNVKOCCWN7"}))
		require.ErrorContains(t, err, "not a contract strkey")
	})

	t.Run("registry read failure is retryable and skips execute", func(t *testing.T) {
		m := mocks.NewMockInvoker(t)
		tar := contractStrkey(t, 0x11)
		expectConfigReads(t, m,
			offrampbindings.StaticConfig{RmnProxy: contractStrkey(t, 0x10), TokenAdminRegistry: tar},
			offrampbindings.SourceChainConfig{Router: contractStrkey(t, 0x12)})
		m.On("SimulateContract", mock.Anything, tar, "owner", mock.Anything).
			Return((*xdr.ScVal)(nil), errors.New("rpc down")).Once()

		ct, err := NewContractTransmitterWithClient(m, testOffRamp, "statechanged", testRMNRemote, lggr)
		require.NoError(t, err)
		err = ct.ConvertAndWriteMessageToChain(context.Background(), report(t))
		require.ErrorContains(t, err, "read token admin registry")
		assert.NotErrorIs(t, err, executor.ErrMessageRejectedByTransmitter)
	})

	rejections := map[string]struct {
		err  error
		also error
	}{
		"untrusted restore": {
			err:  &deployment.UntrustedRestoreError{Owners: []string{testReceiver}, Entries: 1},
			also: bindings.ErrExternalArchivedBlocked,
		},
		"resource fee cap": {
			err:  fmt.Errorf("failed to assemble transaction: %w", &deployment.ResourceFeeCapExceededError{Fee: 3_000_000_000, Cap: DefaultMaxResourceFee}),
			also: deployment.ErrResourceFeeCapExceeded,
		},
	}
	for name, tc := range rejections {
		t.Run(name+" is rejected by the transmitter", func(t *testing.T) {
			m := mocks.NewMockInvoker(t)
			defaultConfigReads(t, m)
			m.On("InvokeContract", mock.Anything, mock.Anything, "execute", mock.Anything).Return((*xdr.ScVal)(nil), tc.err).Once()

			ct, err := NewContractTransmitterWithClient(m, testOffRamp, "statechanged", testRMNRemote, lggr)
			require.NoError(t, err)
			err = ct.ConvertAndWriteMessageToChain(context.Background(), report(t))
			assert.ErrorIs(t, err, executor.ErrMessageRejectedByTransmitter)
			assert.ErrorIs(t, err, tc.also)
		})
	}

	t.Run("other execute failures stay retryable", func(t *testing.T) {
		m := mocks.NewMockInvoker(t)
		defaultConfigReads(t, m)
		m.On("InvokeContract", mock.Anything, mock.Anything, "execute", mock.Anything).Return((*xdr.ScVal)(nil), errors.New("rpc down")).Once()

		ct, err := NewContractTransmitterWithClient(m, testOffRamp, "statechanged", testRMNRemote, lggr)
		require.NoError(t, err)
		err = ct.ConvertAndWriteMessageToChain(context.Background(), report(t))
		require.Error(t, err)
		assert.NotErrorIs(t, err, executor.ErrMessageRejectedByTransmitter)
	})
}
