package deployment

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"math/big"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/creachadair/jrpc2"
	cldfstellar "github.com/smartcontractkit/chainlink-deployments-framework/chain/stellar"
	cldflogger "github.com/smartcontractkit/chainlink-deployments-framework/pkg/logger"
	"github.com/smartcontractkit/chainlink-stellar/bindings"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	"github.com/stellar/go-stellar-sdk/clients/rpcclient"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/network"
	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// stellarHashTransactionInEnvelope is a thin alias for
// network.HashTransactionInEnvelope so the indirection is explicit at the call
// site and tests can mock it without importing go-stellar-sdk/network directly.
func stellarHashTransactionInEnvelope(env xdr.TransactionEnvelope, passphrase string) ([32]byte, error) {
	return network.HashTransactionInEnvelope(env, passphrase)
}

// Compile-time check that Deployer satisfies the common bindings.Invoker interface.
var _ bindings.Invoker = (*Deployer)(nil)

const (
	// defaultTxnTimeBound is the default validity window used when no
	// WithTxnTimeBound option is provided.
	defaultTxnTimeBound = 120 * time.Second

	// minFeeBuffer is the minimum extra stroops added on top of MinResourceFee,
	// used as a floor when the percentage bump (feeBumpFactor) would yield less.
	minFeeBuffer               = int64(10_000)
	defaultMaxDiagnosticEvents = 3
)

// limitDiagnosticEvents keeps only the most recent events for error messages.
// Diagnostic events can contain contract logs, so rendering an unbounded list
// can make an otherwise useful error too large to log or transport.
func limitDiagnosticEvents(events []string) []string {
	if len(events) > defaultMaxDiagnosticEvents {
		return events[len(events)-defaultMaxDiagnosticEvents:]
	}
	return events
}

// stellarRPCClient abstracts the Soroban RPC methods used by Deployer,
// allowing tests to inject a mock without hitting a real network.
type stellarRPCClient interface {
	SimulateTransaction(ctx context.Context, req protocolrpc.SimulateTransactionRequest) (protocolrpc.SimulateTransactionResponse, error)
	SendTransaction(ctx context.Context, req protocolrpc.SendTransactionRequest) (protocolrpc.SendTransactionResponse, error)
	GetTransaction(ctx context.Context, req protocolrpc.GetTransactionRequest) (protocolrpc.GetTransactionResponse, error)
	GetLedgerEntries(ctx context.Context, req protocolrpc.GetLedgerEntriesRequest) (protocolrpc.GetLedgerEntriesResponse, error)
	GetEvents(ctx context.Context, req protocolrpc.GetEventsRequest) (protocolrpc.GetEventsResponse, error)
	GetLatestLedger(ctx context.Context) (protocolrpc.GetLatestLedgerResponse, error)
}

// TxSigner abstracts transaction signing so the Deployer can use either an
// in-process *keypair.Full (tests) or a keystore-backed signer (production).
// Implementations MUST NOT mutate the input transaction; sign a clone.
type TxSigner interface {
	// Address returns the Stellar account strkey (G...) of the signer.
	Address() string
	// SignTransaction signs the given transaction for the given network passphrase
	// and returns a new transaction with the signature appended.
	//
	// ctx bounds the signing operation: implementations backed by a remote or
	// otherwise potentially slow signer (e.g. a keystore) MUST honour ctx
	// cancellation and deadlines so a stalled signer cannot block submission
	// past the caller's lifetime.
	SignTransaction(ctx context.Context, networkPassphrase string, tx *txnbuild.Transaction) (*txnbuild.Transaction, error)
}

// keypairSigner adapts a *keypair.Full to the TxSigner interface for callers
// that already hold a raw seed (tests, dev tooling, friendbot-funded accounts).
type keypairSigner struct {
	kp *keypair.Full
}

// NewKeypairSigner returns a TxSigner backed by the given Stellar keypair.
// The keypair MUST be non-nil; the caller is responsible for safe handling
// of the underlying private seed.
func NewKeypairSigner(kp *keypair.Full) TxSigner {
	return &keypairSigner{kp: kp}
}

func (s *keypairSigner) Address() string { return s.kp.Address() }

func (s *keypairSigner) SignTransaction(ctx context.Context, networkPassphrase string, tx *txnbuild.Transaction) (*txnbuild.Transaction, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return tx.Sign(networkPassphrase, s.kp)
}

// stellarSDKSigner is a minimal interface satisfied by both *keypair.Full and
// the chainlink-deployments-framework stellar.StellarSigner. It lets the
// SDKSigner adapter accept either without taking a hard dependency on CLDF.
type stellarSDKSigner interface {
	Address() string
	SignDecorated(input []byte) (xdr.DecoratedSignature, error)
}

// sdkTxSigner adapts an SDK-shaped Stellar signer (CLDF StellarSigner or
// *keypair.Full) to TxSigner, for changesets already holding a chain Signer.
type sdkTxSigner struct {
	sdk stellarSDKSigner
}

// NewSDKSigner wraps a Stellar SDK-shaped signer (any value providing
// Address() and SignDecorated()) as a deployment.TxSigner. Returns nil if
// sdk is nil so callers can fall back to a different signer source.
func NewSDKSigner(sdk stellarSDKSigner) TxSigner {
	if sdk == nil {
		return nil
	}
	return &sdkTxSigner{sdk: sdk}
}

func (s *sdkTxSigner) Address() string { return s.sdk.Address() }

// SignTransaction hashes the envelope, obtains a decorated signature from the
// underlying signer, and appends it to a clone of tx — mirroring
// (*txnbuild.Transaction).Sign without requiring a *keypair.Full.
//
// The SDK-shaped SignDecorated has no context parameter, so ctx is only
// checked before signing; this adapter is used by deployment tooling, not the
// long-running CCV services.
func (s *sdkTxSigner) SignTransaction(ctx context.Context, networkPassphrase string, tx *txnbuild.Transaction) (*txnbuild.Transaction, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	envelope := tx.ToXDR()
	h, err := stellarHashTransactionInEnvelope(envelope, networkPassphrase)
	if err != nil {
		return nil, fmt.Errorf("hash transaction envelope: %w", err)
	}
	dec, err := s.sdk.SignDecorated(h[:])
	if err != nil {
		return nil, fmt.Errorf("sign decorated: %w", err)
	}
	return tx.AddSignatureDecorated(dec)
}

// DeployerOption configures optional Deployer behaviour.
type DeployerOption func(*Deployer)

// WithAutoRestore controls whether the Deployer automatically submits a
// RestoreFootprint transaction when simulation indicates that persistent
// ledger entries have expired. Enabled by default.
func WithAutoRestore(enabled bool) DeployerOption {
	return func(d *Deployer) { d.autoRestore = enabled }
}

// WithFeeBumpFactor sets the multiplier applied to the simulation's
// MinResourceFee (1.25 = 25% headroom; a minFeeBuffer floor always applies).
// Non-finite or <1.0 values clamp to 1.0 (no bump).
func WithFeeBumpFactor(factor float64) DeployerOption {
	return func(d *Deployer) {
		if math.IsNaN(factor) || math.IsInf(factor, 0) || factor < 1.0 {
			factor = 1.0
		}
		d.feeBumpFactor = factor
	}
}

// WithTxnTimeBound sets the validity window for every submitted transaction,
// used as both MaxTime and the confirmation poll timeout so they stay in
// sync. Non-positive values keep the default (120s).
func WithTxnTimeBound(d time.Duration) DeployerOption {
	return func(dep *Deployer) {
		if d > 0 {
			dep.txnTimeBound = d
		}
	}
}

// WithLogger sets an optional logger that records every submitted transaction
// hash with the operation's context, so pipeline and test logs show what was
// actually sent on chain.
func WithLogger(l cldflogger.Logger) DeployerOption {
	return func(dep *Deployer) { dep.logger = l }
}

// WithMaxResourceFee caps the Soroban resource fee a transaction may declare.
// Zero disables the cap.
func WithMaxResourceFee(maxFee int64) DeployerOption {
	return func(dep *Deployer) { dep.maxResourceFee = maxFee }
}

// Deployer handles Soroban contract deployment and initialization.
type Deployer struct {
	rpcClient         stellarRPCClient
	networkPassphrase string
	signer            TxSigner
	// submitMu serializes every transaction's full lifecycle — sequence fetch
	// through on-ledger confirmation — so concurrent callers sharing the
	// signing account can never build envelopes with the same sequence.
	// The sequence only advances on ledger inclusion, so the lock must be
	// held until the transaction reaches a terminal state (confirmed,
	// terminally failed, or timed out past MaxTime, after which the sequence
	// is provably unconsumed). Read-only paths (simulations, ledger reads)
	// do not take it.
	submitMu sync.Mutex
	// autoRestore controls automatic RestoreFootprint handling for expired
	// persistent ledger entries. True by default.
	autoRestore bool
	// feeBumpFactor multiplies the simulation's MinResourceFee to derive the
	// submitted fee (1.25 = 25% above minimum). Defaults to 1.25.
	feeBumpFactor float64
	// logger, when set, records every submitted transaction hash with the
	// operation's context (see logSubmittedTx). Optional: nil stays silent.
	logger cldflogger.Logger
	// txnTimeBound is the validity window for every submitted transaction:
	// waitForTransaction polls for exactly this duration, so the poll
	// deadline and MaxTime stay in sync. Defaults to defaultTxnTimeBound.
	txnTimeBound time.Duration
	// maxResourceFee caps the Soroban resource fee per transaction; 0 disables it.
	maxResourceFee int64
}

// NewDeployer creates a Deployer from a *keypair.Full, suiting the call sites
// that hold a raw seed. For keystore-backed signing (raw key bytes never
// exposed) use NewDeployerWithSigner. Options customise behaviour.
func NewDeployer(rpcClient *rpcclient.Client, networkPassphrase string, signer *keypair.Full, opts ...DeployerOption) *Deployer {
	return NewDeployerWithSigner(rpcClient, networkPassphrase, NewKeypairSigner(signer), opts...)
}

// NewDeployerWithSigner is like NewDeployer but accepts an arbitrary TxSigner
// (e.g. a ccv keystore-managed key) so raw key bytes are never exposed.
func NewDeployerWithSigner(rpcClient *rpcclient.Client, networkPassphrase string, signer TxSigner, opts ...DeployerOption) *Deployer {
	d := &Deployer{
		rpcClient:         rpcClient,
		networkPassphrase: networkPassphrase,
		signer:            signer,
		autoRestore:       true,
		feeBumpFactor:     1.25,
		txnTimeBound:      defaultTxnTimeBound,
	}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

// NewDeployerFromChain creates a Deployer directly from a CLDF Stellar chain.
// It uses [NewKeypairSigner] when the chain signer exposes a KeypairFull, and
// otherwise [NewSDKSigner] so keystore-backed signers need no raw key material.
func NewDeployerFromChain(ch cldfstellar.Chain, opts ...DeployerOption) (*Deployer, error) {
	if ch.Signer == nil {
		return nil, fmt.Errorf("stellar chain Signer is nil")
	}
	if kp := ch.Signer.KeypairFull(); kp != nil {
		return NewDeployer(ch.Client, ch.NetworkPassphrase, kp, opts...), nil
	}
	return NewDeployerWithSigner(ch.Client, ch.NetworkPassphrase, NewSDKSigner(ch.Signer), opts...), nil
}

// DeployContract deploys a Soroban contract from a WASM file and returns the
// contract ID (upload the code, then create the instance).
func (d *Deployer) DeployContract(ctx context.Context, wasmPath string, salt [32]byte) (string, error) {
	return d.DeployContractWithArgs(ctx, wasmPath, salt, nil)
}

// DeployContractWithArgs deploys a Soroban contract whose __constructor takes arguments.
func (d *Deployer) DeployContractWithArgs(ctx context.Context, wasmPath string, salt [32]byte, ctorArgs []xdr.ScVal) (string, error) {
	wasmBytes, err := os.ReadFile(wasmPath)
	if err != nil {
		return "", fmt.Errorf("failed to read WASM file: %w", err)
	}
	return d.DeployContractBytesWithArgs(ctx, wasmBytes, salt, ctorArgs)
}

// DeployContractBytes uploads WASM bytes held in memory (e.g. go:embed) and
// instantiates a contract, returning the contract ID. DeployContract is the
// file-path wrapper.
func (d *Deployer) DeployContractBytes(ctx context.Context, wasmBytes []byte, salt [32]byte) (string, error) {
	return d.DeployContractBytesWithArgs(ctx, wasmBytes, salt, nil)
}

// DeployContractBytesWithArgs uploads the given WASM bytes and instantiates a
// contract, passing ctorArgs to its __constructor when non-empty.
func (d *Deployer) DeployContractBytesWithArgs(ctx context.Context, wasmBytes []byte, salt [32]byte, ctorArgs []xdr.ScVal) (string, error) {
	wasmHash, err := d.uploadWASM(ctx, wasmBytes)
	if err != nil {
		return "", fmt.Errorf("failed to upload WASM: %w", err)
	}

	contractID, err := d.createContractInstance(ctx, wasmHash, salt, ctorArgs)
	if err != nil {
		return "", fmt.Errorf("failed to create contract instance: %w", err)
	}

	return contractID, nil
}

// UploadContractWASM uploads a WASM file and returns its code hash.
func (d *Deployer) UploadContractWASM(ctx context.Context, wasmPath string) (xdr.Hash, error) {
	wasmBytes, err := os.ReadFile(wasmPath)
	if err != nil {
		return xdr.Hash{}, fmt.Errorf("failed to read WASM file: %w", err)
	}
	return d.UploadContractWASMBytes(ctx, wasmBytes)
}

// UploadContractWASMBytes uploads WASM bytes and returns the code hash an
// upgrade points an existing instance at, without instantiating.
// UploadContractWASM is the file-path wrapper.
func (d *Deployer) UploadContractWASMBytes(ctx context.Context, wasmBytes []byte) (xdr.Hash, error) {
	return d.uploadWASM(ctx, wasmBytes)
}

// uploadWASM uploads WASM code to the network and returns the code hash.
func (d *Deployer) uploadWASM(ctx context.Context, wasmBytes []byte) (xdr.Hash, error) {
	d.submitMu.Lock()
	defer d.submitMu.Unlock()

	// Get source account
	sourceAccount, err := d.getSourceAccount(ctx)
	if err != nil {
		return xdr.Hash{}, fmt.Errorf("failed to get source account: %w", err)
	}

	// Build upload WASM operation
	uploadOp := &txnbuild.InvokeHostFunction{
		HostFunction: xdr.HostFunction{
			Type: xdr.HostFunctionTypeHostFunctionTypeUploadContractWasm,
			Wasm: &wasmBytes,
		},
		SourceAccount: d.signer.Address(),
	}

	// Build and submit transaction
	resultMeta, txHash, err := d.buildAndSubmitTransaction(ctx, sourceAccount, uploadOp)
	if err != nil {
		return xdr.Hash{}, err
	}
	d.logSubmittedTx(txHash, "op", "upload contract wasm")

	// Extract WASM hash from result
	wasmHash, err := extractWASMHash(resultMeta)
	if err != nil {
		return xdr.Hash{}, fmt.Errorf("failed to extract WASM hash: %w", err)
	}

	// An honest upload returns sha256(wasmBytes) (beaa0b24); a mismatch means
	// the RPC response is untrustworthy — abort before the hash is signed
	// into a create or upgrade.
	local := xdr.Hash(sha256.Sum256(wasmBytes))
	if wasmHash != local {
		return xdr.Hash{}, fmt.Errorf(
			"rpc-reported wasm hash %x does not match local sha256 %x: rpc response cannot be trusted",
			wasmHash, local)
	}

	return wasmHash, nil
}

// buildCreateContractHostFunction builds the CreateContract host function for a
// deployer-address preimage: CreateContractV2 with ctorArgs, legacy V1 without.
func buildCreateContractHostFunction(pubKey256 xdr.Uint256, wasmHash xdr.Hash, salt [32]byte, ctorArgs []xdr.ScVal) xdr.HostFunction {
	preimage := xdr.ContractIdPreimage{
		Type: xdr.ContractIdPreimageTypeContractIdPreimageFromAddress,
		FromAddress: &xdr.ContractIdPreimageFromAddress{
			Address: xdr.ScAddress{
				Type: xdr.ScAddressTypeScAddressTypeAccount,
				AccountId: &xdr.AccountId{
					Type:    xdr.PublicKeyTypePublicKeyTypeEd25519,
					Ed25519: &pubKey256,
				},
			},
			Salt: xdr.Uint256(salt),
		},
	}
	executable := xdr.ContractExecutable{
		Type:     xdr.ContractExecutableTypeContractExecutableWasm,
		WasmHash: &wasmHash,
	}
	if len(ctorArgs) == 0 {
		return xdr.HostFunction{
			Type:           xdr.HostFunctionTypeHostFunctionTypeCreateContract,
			CreateContract: &xdr.CreateContractArgs{ContractIdPreimage: preimage, Executable: executable},
		}
	}
	return xdr.HostFunction{
		Type: xdr.HostFunctionTypeHostFunctionTypeCreateContractV2,
		CreateContractV2: &xdr.CreateContractArgsV2{
			ContractIdPreimage: preimage,
			Executable:         executable,
			ConstructorArgs:    ctorArgs,
		},
	}
}

// createContractInstance creates a new contract instance from uploaded WASM code.
func (d *Deployer) createContractInstance(ctx context.Context, wasmHash xdr.Hash, salt [32]byte, ctorArgs []xdr.ScVal) (string, error) {
	d.submitMu.Lock()
	defer d.submitMu.Unlock()

	// Get source account
	sourceAccount, err := d.getSourceAccount(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get source account: %w", err)
	}

	// Get deployer's public key bytes
	pubKeyBytes, err := strkey.Decode(strkey.VersionByteAccountID, d.signer.Address())
	if err != nil {
		return "", fmt.Errorf("failed to decode public key: %w", err)
	}
	var pubKey256 xdr.Uint256
	copy(pubKey256[:], pubKeyBytes)

	// Build create contract operation
	createOp := &txnbuild.InvokeHostFunction{
		HostFunction:  buildCreateContractHostFunction(pubKey256, wasmHash, salt, ctorArgs),
		SourceAccount: d.signer.Address(),
	}

	// Build and submit transaction
	resultMeta, txHash, err := d.buildAndSubmitTransaction(ctx, sourceAccount, createOp)
	if err != nil {
		return "", err
	}
	d.logSubmittedTx(txHash, "op", "create contract instance")

	// Extract contract ID from result
	contractID, err := extractContractID(resultMeta)
	if err != nil {
		return "", fmt.Errorf("failed to extract contract ID: %w", err)
	}

	// The ID is deterministic from the preimage signed above (beaa0b24); a
	// mismatch means the RPC response is untrustworthy.
	predicted, err := ComputeContractID(d.networkPassphrase, d.signer.Address(), salt)
	if err != nil {
		return "", fmt.Errorf("failed to predict contract ID: %w", err)
	}
	if contractID != predicted {
		return "", fmt.Errorf(
			"rpc-reported contract ID %s does not match the locally predicted %s: rpc response cannot be trusted",
			contractID, predicted)
	}

	return contractID, nil
}

// InvokeContract invokes a contract function and returns the result.
func (d *Deployer) InvokeContract(ctx context.Context, contractID string, functionName string, args []xdr.ScVal) (*xdr.ScVal, error) {
	d.submitMu.Lock()
	defer d.submitMu.Unlock()

	// Get source account
	sourceAccount, err := d.getSourceAccount(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get source account: %w", err)
	}

	// Decode contract ID to get raw bytes
	contractBytes, err := strkey.Decode(strkey.VersionByteContract, contractID)
	if err != nil {
		return nil, fmt.Errorf("failed to decode contract ID: %w", err)
	}

	// Build contract address using XDR marshaling for proper type handling
	contractAddr := scval.BuildContractScAddress(contractBytes)
	if contractAddr == nil {
		return nil, fmt.Errorf("failed to build contract address")
	}

	// Build invoke operation
	invokeOp := &txnbuild.InvokeHostFunction{
		HostFunction: xdr.HostFunction{
			Type: xdr.HostFunctionTypeHostFunctionTypeInvokeContract,
			InvokeContract: &xdr.InvokeContractArgs{
				ContractAddress: *contractAddr,
				FunctionName:    xdr.ScSymbol(functionName),
				Args:            args,
			},
		},
		SourceAccount: d.signer.Address(),
	}

	// Build and submit transaction
	resultMeta, txHash, err := d.buildAndSubmitTransaction(ctx, sourceAccount, invokeOp)
	if err != nil {
		return nil, err
	}
	d.logSubmittedTx(txHash, "contract", contractID, "fn", functionName)

	// Extract return value from result
	returnVal, err := extractReturnValue(resultMeta)
	if err != nil {
		return nil, fmt.Errorf("failed to extract return value: %w", err)
	}

	return returnVal, nil
}

// SimulateContract simulates a contract invocation without submitting.
func (d *Deployer) SimulateContract(ctx context.Context, contractID string, functionName string, args []xdr.ScVal) (*xdr.ScVal, error) {
	// Decode contract ID to get raw bytes
	contractBytes, err := strkey.Decode(strkey.VersionByteContract, contractID)
	if err != nil {
		return nil, fmt.Errorf("failed to decode contract ID: %w", err)
	}

	// Build contract address using XDR marshaling for proper type handling
	contractAddr := scval.BuildContractScAddress(contractBytes)
	if contractAddr == nil {
		return nil, fmt.Errorf("failed to build contract address")
	}

	// Build invoke host function
	hostFn := xdr.HostFunction{
		Type: xdr.HostFunctionTypeHostFunctionTypeInvokeContract,
		InvokeContract: &xdr.InvokeContractArgs{
			ContractAddress: *contractAddr,
			FunctionName:    xdr.ScSymbol(functionName),
			Args:            args,
		},
	}

	// Get source account
	sourceAccount, err := d.getSourceAccount(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get source account: %w", err)
	}

	// Build a transaction for simulation
	tx, err := txnbuild.NewTransaction(
		txnbuild.TransactionParams{
			SourceAccount:        sourceAccount,
			IncrementSequenceNum: true,
			Operations: []txnbuild.Operation{
				&txnbuild.InvokeHostFunction{
					HostFunction:  hostFn,
					SourceAccount: d.signer.Address(),
				},
			},
			BaseFee:       txnbuild.MinBaseFee,
			Preconditions: txnbuild.Preconditions{TimeBounds: txnbuild.NewTimebounds(0, time.Now().Add(d.txnTimeBound).Unix())},
		},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to build transaction: %w", err)
	}

	// Get transaction envelope XDR
	txXDR, err := tx.Base64()
	if err != nil {
		return nil, fmt.Errorf("failed to get transaction XDR: %w", err)
	}

	// Simulate the transaction
	simResult, err := d.rpcClient.SimulateTransaction(ctx, protocolrpc.SimulateTransactionRequest{
		Transaction: txXDR,
	})
	if err != nil {
		return nil, fmt.Errorf("simulation failed: %w", err)
	}

	if simResult.Error != "" {
		return nil, fmt.Errorf("simulation error: %s (events: %v)", simResult.Error, limitDiagnosticEvents(simResult.EventsXDR))
	}

	// If the simulation indicates expired persistent ledger entries, restore
	// them first, then re-simulate so the read returns fresh data. The restore
	// is a write, so it takes the same submission lock as every other write.
	// A read-only simulation pays nothing for entries the invocation would
	// restore itself; only a RestorePreamble costs the signer, so only it is
	// screened.
	if policy, ok := RestorePolicyFromContext(ctx); d.autoRestore && ok && simResult.RestorePreamble != nil {
		keys, err := archivedKeys(protocolrpc.SimulateTransactionResponse{RestorePreamble: simResult.RestorePreamble})
		if err != nil {
			return nil, fmt.Errorf("restore policy: %w", err)
		}
		if err := d.screenArchivedKeys(ctx, policy, keys); err != nil {
			return nil, err
		}
	}
	if d.autoRestore && simResult.RestorePreamble != nil {
		d.submitMu.Lock()
		defer d.submitMu.Unlock()
		if err := d.restoreFootprint(ctx, *simResult.RestorePreamble); err != nil {
			return nil, fmt.Errorf("failed to restore expired ledger entries: %w", err)
		}

		sourceAccount, err = d.getSourceAccount(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get source account after restore: %w", err)
		}

		tx, err = txnbuild.NewTransaction(
			txnbuild.TransactionParams{
				SourceAccount:        sourceAccount,
				IncrementSequenceNum: true,
				Operations: []txnbuild.Operation{
					&txnbuild.InvokeHostFunction{
						HostFunction:  hostFn,
						SourceAccount: d.signer.Address(),
					},
				},
				BaseFee:       txnbuild.MinBaseFee,
				Preconditions: txnbuild.Preconditions{TimeBounds: txnbuild.NewTimebounds(0, time.Now().Add(d.txnTimeBound).Unix())},
			},
		)
		if err != nil {
			return nil, fmt.Errorf("failed to rebuild transaction after restore: %w", err)
		}

		txXDR, err = tx.Base64()
		if err != nil {
			return nil, fmt.Errorf("failed to get transaction XDR after restore: %w", err)
		}

		simResult, err = d.rpcClient.SimulateTransaction(ctx, protocolrpc.SimulateTransactionRequest{
			Transaction: txXDR,
		})
		if err != nil {
			return nil, fmt.Errorf("simulation failed after restore: %w", err)
		}

		if simResult.Error != "" {
			return nil, fmt.Errorf("simulation error after restore: %s (events: %v)", simResult.Error, limitDiagnosticEvents(simResult.EventsXDR))
		}
		if simResult.RestorePreamble != nil {
			return nil, fmt.Errorf("simulation after restore still requires another restore: unexpected second RestorePreamble")
		}
	}

	// Extract result from simulation
	if len(simResult.Results) == 0 {
		return nil, nil // No return value
	}

	// The result is returned as a base64-encoded XDR ScVal
	// Try different field names based on SDK version
	result := simResult.Results[0]

	// Access via reflection or try common field patterns
	// The SDK may have the result in different field names
	var resultXDR string

	// Try to extract from the result - SDK versions may vary
	// Use the struct's string representation as fallback
	if xdr, ok := getResultXDR(result); ok {
		resultXDR = xdr
	} else {
		return nil, nil
	}

	if resultXDR == "" {
		return nil, nil
	}

	var scVal xdr.ScVal
	if err := xdr.SafeUnmarshalBase64(resultXDR, &scVal); err != nil {
		return nil, fmt.Errorf("failed to decode result: %w", err)
	}

	return &scVal, nil
}

// getSourceAccount fetches the current account sequence from the network and
// returns it without storing any shared state, so unlocked read-only callers
// (simulations) cannot race a locked writer. Write paths must still hold
// submitMu: a stale sequence is only safe when no sibling transaction is
// between its own fetch and confirmation.
func (d *Deployer) getSourceAccount(ctx context.Context) (*txnbuild.SimpleAccount, error) {
	accountKey := xdr.LedgerKey{
		Type: xdr.LedgerEntryTypeAccount,
		Account: &xdr.LedgerKeyAccount{
			AccountId: xdr.MustAddress(d.signer.Address()),
		},
	}

	keyXDR, err := accountKey.MarshalBinaryBase64()
	if err != nil {
		return nil, fmt.Errorf("failed to marshal account key: %w", err)
	}

	// The captive-core backend can transiently return HTTP non-200 (e.g. 404
	// mid-test, "[-32603] could not query captive core"); retry with backoff
	// so a momentary hiccup does not fail a healthy run.
	var resp protocolrpc.GetLedgerEntriesResponse
	const maxAttempts = 5
	backoff := 2 * time.Second
	var lastErr error
	for range maxAttempts {
		resp, err = d.rpcClient.GetLedgerEntries(ctx, protocolrpc.GetLedgerEntriesRequest{
			Keys: []string{keyXDR},
		})
		if err == nil {
			break
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
		time.Sleep(backoff)
		backoff *= 2
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get ledger entries after %d attempts: %w", maxAttempts, lastErr)
	}

	var seq int64
	if len(resp.Entries) > 0 {
		if entryXDR, ok := getLedgerEntryXDR(resp.Entries[0]); ok && entryXDR != "" {
			var entry xdr.LedgerEntryData
			if err := xdr.SafeUnmarshalBase64(entryXDR, &entry); err != nil {
				return nil, fmt.Errorf("failed to unmarshal account entry: %w", err)
			}
			seq = int64(entry.MustAccount().SeqNum)
		}
	}

	return &txnbuild.SimpleAccount{
		AccountID: d.signer.Address(),
		Sequence:  seq,
	}, nil
}

// buildAndSubmitTransaction builds, signs, and submits a transaction, retrying
// recoverable drift (see the typed errors below) from a fresh simulation.
// submitMaxAttempts bounds the retry rounds.
const submitMaxAttempts = 3

// buildAndSubmitTransaction builds, signs, and submits a transaction, retrying
// recoverable drift (see the typed errors below) from a fresh simulation.
// submitMaxAttempts bounds the retry rounds. Returns the confirmed meta with
// the submitted transaction's hash.
func (d *Deployer) buildAndSubmitTransaction(ctx context.Context, sourceAccount *txnbuild.SimpleAccount, op txnbuild.Operation) (_ *xdr.TransactionMeta, _ string, retErr error) {
	prevBudgetExceeded := false
	// A later free failure must not hide an earlier paid one from the
	// caller's per-message failure count, whichever exit returns it.
	var paidFailure error
	defer func() {
		if retErr != nil && paidFailure != nil && !errors.Is(retErr, ErrTransactionFailed) {
			retErr = errors.Join(paidFailure, retErr)
		}
	}()
	for attempt := 1; ; attempt++ {
		meta, txHash, err := d.buildSimulateAndSubmitOnce(ctx, sourceAccount, op, attempt, prevBudgetExceeded)
		if err == nil {
			return meta, txHash, nil
		}
		if paidFailure == nil && errors.Is(err, ErrTransactionFailed) {
			paidFailure = err
		}
		var rle *resourceLimitExceededError
		var ifr *insufficientFeeRejectedError
		var bse *badSeqRejectedError
		var soe *serverOverloadedError
		var tto *transactionTimedOutError
		if (!errors.As(err, &rle) && !errors.As(err, &ifr) && !errors.As(err, &bse) && !errors.As(err, &soe) && !errors.As(err, &tto)) || attempt == submitMaxAttempts {
			return nil, "", err
		}
		// Resource inflation answers a budget-exceeded failure, and the flag is
		// sticky: an intervening overload/fee rejection never executed, so the
		// known shortfall persists. Otherwise the fresh re-sim is accurate.
		if rle != nil {
			prevBudgetExceeded = true
		}
		if soe != nil {
			// Nothing about the ledger changed — only back off far enough to
			// let the node drain its submission queue.
			select {
			case <-ctx.Done():
				return nil, "", ctx.Err()
			case <-time.After(time.Duration(attempt) * serverOverloadedBackoff):
			}
		}
		sourceAccount, err = d.getSourceAccount(ctx)
		if err != nil {
			return nil, "", fmt.Errorf("failed to get source account for retry: %w", err)
		}
	}
}

// buildSimulateAndSubmitOnce performs a single build -> simulate -> (restore)
// -> assemble -> submit round of buildAndSubmitTransaction, returning the
// confirmed meta with the submitted transaction's hash.
func (d *Deployer) buildSimulateAndSubmitOnce(ctx context.Context, sourceAccount *txnbuild.SimpleAccount, op txnbuild.Operation, attempt int, prevBudgetExceeded bool) (*xdr.TransactionMeta, string, error) {
	// Establish a single deadline shared by the transaction's time-bound and the
	// confirmation poll, so they are always in sync. After a successful auto-restore
	// path, the deadline is refreshed (restore can consume most of the initial window).
	txnDeadline := time.Now().Add(d.txnTimeBound)

	// A fresh round must start from the bare op: a previous attempt may
	// have attached stale ext/auth, and the first simulation must see the
	// invocation without them to derive the pre-auth budget.
	if ihf, ok := op.(*txnbuild.InvokeHostFunction); ok {
		ihf.Ext = xdr.TransactionExt{}
		ihf.Auth = nil
	}

	tx, err := txnbuild.NewTransaction(
		txnbuild.TransactionParams{
			SourceAccount:        sourceAccount,
			IncrementSequenceNum: true,
			Operations:           []txnbuild.Operation{op},
			BaseFee:              txnbuild.MinBaseFee,
			Preconditions:        txnbuild.Preconditions{TimeBounds: txnbuild.NewTimebounds(0, txnDeadline.Unix())},
		},
	)
	if err != nil {
		return nil, "", fmt.Errorf("failed to build transaction: %w", err)
	}

	txXDR, err := tx.Base64()
	if err != nil {
		return nil, "", fmt.Errorf("failed to get transaction XDR: %w", err)
	}

	simResult, err := d.rpcClient.SimulateTransaction(ctx, protocolrpc.SimulateTransactionRequest{
		Transaction: txXDR,
	})
	if err != nil {
		return nil, "", fmt.Errorf("simulation failed: %w", err)
	}

	if simResult.Error != "" {
		return nil, "", fmt.Errorf("simulation error: %s (events: %v)", simResult.Error, limitDiagnosticEvents(simResult.EventsXDR))
	}

	// Restoration is paid by the signer whoever owns the entries. Under a
	// RestorePolicy every archived entry — a RestorePreamble or entries the
	// invocation would restore itself — is screened, and the permitted ones
	// are restored up front so the invocation carries no restoration cost.
	// Without a policy only a RestorePreamble is acted on.
	var restore *protocolrpc.RestorePreamble
	policy, hasPolicy := RestorePolicyFromContext(ctx)
	if hasPolicy {
		keys, err := archivedKeys(simResult)
		if err != nil {
			return nil, "", fmt.Errorf("restore policy: %w", err)
		}
		if len(keys) > 0 {
			if err := d.screenArchivedKeys(ctx, policy, keys); err != nil {
				return nil, "", err
			}
			if d.autoRestore {
				preamble, err := d.simulateRestore(ctx, keys)
				if err != nil {
					return nil, "", fmt.Errorf("failed to restore expired ledger entries: %w", err)
				}
				restore = &preamble
			}
		}
	} else if d.autoRestore && simResult.RestorePreamble != nil {
		restore = simResult.RestorePreamble
	}

	// Restore first, then rebuild and re-simulate the original transaction.
	if restore != nil {
		if err := d.restoreFootprint(ctx, *restore); err != nil {
			return nil, "", fmt.Errorf("failed to restore expired ledger entries: %w", err)
		}

		sourceAccount, err = d.getSourceAccount(ctx)
		if err != nil {
			return nil, "", fmt.Errorf("failed to get source account after restore: %w", err)
		}

		// Restore + re-fetch can use most of the window started at function entry. Refresh so
		// invoke timebounds, assembleTransaction, and waitForTransaction stay aligned and valid.
		txnDeadline = time.Now().Add(d.txnTimeBound)

		tx, err = txnbuild.NewTransaction(
			txnbuild.TransactionParams{
				SourceAccount:        sourceAccount,
				IncrementSequenceNum: true,
				Operations:           []txnbuild.Operation{op},
				BaseFee:              txnbuild.MinBaseFee,
				Preconditions:        txnbuild.Preconditions{TimeBounds: txnbuild.NewTimebounds(0, txnDeadline.Unix())},
			},
		)
		if err != nil {
			return nil, "", fmt.Errorf("failed to rebuild transaction after restore: %w", err)
		}

		txXDR, err = tx.Base64()
		if err != nil {
			return nil, "", fmt.Errorf("failed to get transaction XDR after restore: %w", err)
		}

		simResult, err = d.rpcClient.SimulateTransaction(ctx, protocolrpc.SimulateTransactionRequest{
			Transaction: txXDR,
		})
		if err != nil {
			return nil, "", fmt.Errorf("simulation failed after restore: %w", err)
		}

		if simResult.Error != "" {
			return nil, "", fmt.Errorf("simulation error after restore: %s (events: %v)", simResult.Error, limitDiagnosticEvents(simResult.EventsXDR))
		}
		if simResult.RestorePreamble != nil {
			// The RPC should capture all archived entries in one
			// RestorePreamble; a second one means an RPC inconsistency — fail
			// so the caller retries from a clean state.
			return nil, "", fmt.Errorf("simulation after restore still requires another restore: unexpected second RestorePreamble")
		}
		if hasPolicy {
			keys, err := archivedKeys(simResult)
			if err != nil {
				return nil, "", fmt.Errorf("restore policy: %w", err)
			}
			if len(keys) > 0 {
				return nil, "", fmt.Errorf("simulation after restore still reports %d archived entries", len(keys))
			}
		}
	}

	assembledTx, err := d.assembleTransaction(ctx, tx, simResult, txnDeadline, attempt, prevBudgetExceeded)
	if err != nil {
		return nil, "", fmt.Errorf("failed to assemble transaction: %w", err)
	}

	meta, txHash, err := d.signSubmitAndWait(ctx, assembledTx, txnDeadline, "")
	if err != nil {
		return nil, "", err
	}
	return meta, txHash, nil
}

// signSubmitAndWait signs tx, submits it, and waits for confirmation until
// deadline, which must match the transaction's MaxTime. label prefixes the
// word "transaction" in errors (e.g. "restore "). The submitted transaction's
// hash is returned alongside the confirmed meta.
func (d *Deployer) signSubmitAndWait(ctx context.Context, tx *txnbuild.Transaction, deadline time.Time, label string) (*xdr.TransactionMeta, string, error) {
	signedTx, err := d.signer.SignTransaction(ctx, d.networkPassphrase, tx)
	if err != nil {
		return nil, "", fmt.Errorf("failed to sign %stransaction: %w", label, err)
	}

	signedXDR, err := signedTx.Base64()
	if err != nil {
		return nil, "", fmt.Errorf("failed to get signed %stransaction XDR: %w", label, err)
	}

	submitResult, err := d.rpcClient.SendTransaction(ctx, protocolrpc.SendTransactionRequest{
		Transaction: signedXDR,
	})
	if err != nil {
		return nil, "", fmt.Errorf("failed to submit %stransaction: %w", label, err)
	}

	switch submitResult.Status {
	case "PENDING", "DUPLICATE":
		// Transaction was accepted, continue to wait for confirmation
	case "TRY_AGAIN_LATER":
		return nil, "", &serverOverloadedError{label: label}
	case "ERROR":
		if submitResult.ErrorResultXDR != "" {
			// txInsufficientFee: the ledger shifted between our simulation and
			// inclusion (e.g. a sibling upload of identical WASM bytes).
			// Retryable — never executed.
			if isTxInsufficientFee(submitResult.ErrorResultXDR) {
				return nil, "", &insufficientFeeRejectedError{
					label:     label,
					resultXDR: submitResult.ErrorResultXDR,
				}
			}
			// txBadSeq: the sequence moved between our fetch and submission.
			// In-process siblings are serialized by submitMu, so this means an
			// out-of-process writer (another replica, a manual ops tx) consumed
			// a sequence from the same account. Retryable — never executed, so
			// re-fetching the on-chain sequence and resubmitting is safe.
			if isTxBadSeq(submitResult.ErrorResultXDR) {
				return nil, "", &badSeqRejectedError{
					label:       label,
					resultXDR:   submitResult.ErrorResultXDR,
					diagnostics: submitResult.DiagnosticEventsXDR,
				}
			}
			return nil, "", fmt.Errorf("%stransaction rejected: %v (diagnostics: %v)", label, submitResult.ErrorResultXDR, limitDiagnosticEvents(submitResult.DiagnosticEventsXDR))
		}
		return nil, "", fmt.Errorf("%stransaction rejected with status ERROR", label)
	default:
		return nil, "", fmt.Errorf("unexpected %stransaction status: %s", label, submitResult.Status)
	}

	meta, err := d.waitForTransaction(ctx, submitResult.Hash, deadline)
	if err != nil {
		return nil, "", err
	}
	return meta, submitResult.Hash, nil
}

// logSubmittedTx records a confirmed transaction's hash with the operation's
// context. Silent when no logger is set (unit tests, silent callers).
func (d *Deployer) logSubmittedTx(hash string, keysAndValues ...any) {
	if d.logger == nil || hash == "" {
		return
	}
	d.logger.Infow("submitted stellar transaction", append([]any{"hash", hash}, keysAndValues...)...)
}

// waitForTransaction polls until the transaction is confirmed or the deadline expires.
// The deadline must match the transaction's MaxTime so we stop polling exactly when
// the network will no longer accept the transaction.
func (d *Deployer) waitForTransaction(ctx context.Context, hash string, deadline time.Time) (*xdr.TransactionMeta, error) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil, fmt.Errorf("transaction deadline already elapsed (hash: %s)", hash)
	}
	timeoutCh := time.After(remaining)
	var lastPollErr error
	var lastPollNotFound bool

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeoutCh:
			if lastPollNotFound {
				return nil, &transactionTimedOutError{hash: hash}
			}
			if lastPollErr != nil {
				// A failed final poll cannot prove that the transaction was not
				// included. Do not let buildAndSubmitTransaction resubmit it.
				return nil, &transactionConfirmationError{
					hash: hash,
					err:  fmt.Errorf("last confirmation poll failed: %w", lastPollErr),
				}
			}
			return nil, &transactionConfirmationError{
				hash: hash,
				err:  errors.New("no transaction status was observed before the deadline"),
			}
		case <-ticker.C:
			result, err := d.rpcClient.GetTransaction(ctx, protocolrpc.GetTransactionRequest{
				Hash: hash,
				// explicitly avoid JSON conversion to get avoid errors related to client failure
				// if response > 32mb
				Format: protocolrpc.FormatBase64,
			})
			if err != nil {
				if isNonRetryableTransactionQueryError(err) {
					return nil, &transactionConfirmationError{
						hash: hash,
						err:  fmt.Errorf("%w: %w", ErrTransactionResultUnreadable, err),
					}
				}
				lastPollErr = err
				lastPollNotFound = false
				continue // transient RPC error, retry
			}
			lastPollErr = nil
			lastPollNotFound = result.Status == protocolrpc.TransactionStatusNotFound

			switch result.Status {
			case protocolrpc.TransactionStatusSuccess:
				if result.ResultMetaXDR == "" {
					return nil, fmt.Errorf("no result meta XDR")
				}
				var meta xdr.TransactionMeta
				if err := xdr.SafeUnmarshalBase64(result.ResultMetaXDR, &meta); err != nil {
					return nil, fmt.Errorf("failed to decode result meta: %w", err)
				}
				return &meta, nil
			case protocolrpc.TransactionStatusFailed:
				if isInvokeHostFunctionResourceLimitExceeded(result.ResultXDR) {
					return nil, &resourceLimitExceededError{hash: hash, resultXDR: result.ResultXDR, diagnostics: result.DiagnosticEventsXDR}
				}
				return nil, fmt.Errorf("%w (hash: %s, resultXDR: %q, diagnostics: %v)",
					ErrTransactionFailed, hash, result.ResultXDR, limitDiagnosticEvents(result.DiagnosticEventsXDR))
			case protocolrpc.TransactionStatusNotFound:
				continue // still pending
			default:
				return nil, &transactionConfirmationError{
					hash: hash,
					err:  fmt.Errorf("unexpected transaction status %q", result.Status),
				}
			}
		}
	}
}

// isNonRetryableTransactionQueryError reports whether retrying the same hash
// query cannot reasonably fix the failure. In particular, a transaction may be
// included successfully even when its metadata is too large for the RPC node
// or an intermediate proxy to return.
func isNonRetryableTransactionQueryError(err error) bool {
	if err == nil {
		return false
	}

	var rpcErr *jrpc2.Error
	if errors.As(err, &rpcErr) {
		switch rpcErr.Code {
		case jrpc2.ParseError, jrpc2.InvalidRequest, jrpc2.MethodNotFound, jrpc2.InvalidParams:
			return true
		}
	}

	message := strings.ToLower(err.Error())
	for _, marker := range []string{
		"xdr_to_json() failed",
		"length limit exceeded",
		"depth limit exceeded",
		"json output exceeds",
		"maximum response size",
		"response size limit",
		"response body too large",
		"response too large",
		"payload too large",
		"request entity too large",
		"status 413",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return strings.Contains(message, "response") &&
		strings.Contains(message, "size") &&
		strings.Contains(message, "exceeds")
}

// transactionConfirmationError marks an accepted transaction whose ledger
// status could not be determined. It is deliberately not one of the retryable
// errors in buildAndSubmitTransaction: the original transaction may have
// succeeded, so submitting another operation could execute it twice.
type transactionConfirmationError struct {
	hash string
	err  error
}

func (e *transactionConfirmationError) Error() string {
	return fmt.Sprintf("transaction confirmation unavailable (hash: %s): %v", e.hash, e.err)
}

func (e *transactionConfirmationError) Unwrap() error {
	return e.err
}

// ErrTransactionFailed marks a transaction the network included but whose
// execution failed. Retrying it only pays another fee for the same failure.
var ErrTransactionFailed = errors.New("transaction failed")

// ErrTransactionResultUnreadable marks an accepted transaction whose result the
// RPC can never return. It may have paid a fee, so callers bounding spend count it.
var ErrTransactionResultUnreadable = errors.New("transaction result unreadable")

// resourceLimitExceededError marks a transaction included but rejected at
// execution for exceeding its declared (simulation-derived) resource budget.
// Retried here from a fresh simulation; if it survives, it is terminal.
type resourceLimitExceededError struct {
	hash        string
	resultXDR   string
	diagnostics []string
}

func (e *resourceLimitExceededError) Error() string {
	return fmt.Sprintf("transaction failed (hash: %s, resultXDR: %q, diagnostics: %v)",
		e.hash, e.resultXDR, limitDiagnosticEvents(e.diagnostics))
}

// Unwrap exposes the shared cause so callers can match ErrTransactionFailed
// without knowing the resource-limit shape.
func (e *resourceLimitExceededError) Unwrap() error { return ErrTransactionFailed }

// insufficientFeeRejectedError marks a transaction rejected at inclusion with
// txInsufficientFee: the ledger shifted between our simulation and inclusion
// (e.g. a sibling upload landed first). Never executed, hence retryable.
type insufficientFeeRejectedError struct {
	label     string
	resultXDR string
}

func (e *insufficientFeeRejectedError) Error() string {
	return fmt.Sprintf("%stransaction rejected (txInsufficientFee): %v", e.label, e.resultXDR)
}

// badSeqRejectedError marks a transaction rejected at inclusion with
// txBadSeq: the signing account's on-chain sequence moved between our fetch
// and submission (an out-of-process writer; in-process writes are serialized
// by submitMu). Never executed, hence retryable after a fresh sequence read.
type badSeqRejectedError struct {
	label       string
	resultXDR   string
	diagnostics []string
}

func (e *badSeqRejectedError) Error() string {
	return fmt.Sprintf("%stransaction rejected (txBadSeq): %v (diagnostics: %v)", e.label, e.resultXDR, limitDiagnosticEvents(e.diagnostics))
}

// serverOverloadedError marks a transaction the node refused outright with
// TRY_AGAIN_LATER (full queue): never executed, no sequence consumed — safe
// to resubmit after a short backoff.
type serverOverloadedError struct {
	label string
}

func (e *serverOverloadedError) Error() string {
	return fmt.Sprintf("%stransaction submission failed: server overloaded, try again later", e.label)
}

// transactionTimedOutError marks a transaction accepted but never included
// before its MaxTime: past the deadline it can never land and the on-ledger
// sequence is unchanged, so a rebuilt transaction retries safely.
type transactionTimedOutError struct {
	hash string
}

func (e *transactionTimedOutError) Error() string {
	return fmt.Sprintf("transaction timed out (hash: %s)", e.hash)
}

// serverOverloadedBackoff is the per-attempt wait before resubmitting a
// transaction the node refused with TRY_AGAIN_LATER, scaled by the attempt
// number so repeated refusals back off progressively.
var serverOverloadedBackoff = time.Second

// isTxInsufficientFee reports whether resultXDR is a transaction result the
// network rejected with txInsufficientFee.
func isTxInsufficientFee(resultXDR string) bool {
	if resultXDR == "" {
		return false
	}
	var result xdr.TransactionResult
	if err := xdr.SafeUnmarshalBase64(resultXDR, &result); err != nil {
		return false
	}
	return result.Result.Code == xdr.TransactionResultCodeTxInsufficientFee
}

// isTxBadSeq reports whether resultXDR is a transaction result the network
// rejected with txBadSeq.
func isTxBadSeq(resultXDR string) bool {
	if resultXDR == "" {
		return false
	}
	var result xdr.TransactionResult
	if err := xdr.SafeUnmarshalBase64(resultXDR, &result); err != nil {
		return false
	}
	return result.Result.Code == xdr.TransactionResultCodeTxBadSeq
}

// isInvokeHostFunctionResourceLimitExceeded reports whether resultXDR is a
// failed transaction whose only operation is an invoke-host-function op that
// exceeded its declared resource budget at execution.
func isInvokeHostFunctionResourceLimitExceeded(resultXDR string) bool {
	if resultXDR == "" {
		return false
	}
	var result xdr.TransactionResult
	if err := xdr.SafeUnmarshalBase64(resultXDR, &result); err != nil {
		return false
	}
	if result.Result.Code != xdr.TransactionResultCodeTxFailed ||
		result.Result.Results == nil || len(*result.Result.Results) != 1 {
		return false
	}
	opRes := (*result.Result.Results)[0]
	if opRes.Code != xdr.OperationResultCodeOpInner || opRes.Tr == nil {
		return false
	}
	if opRes.Tr.Type != xdr.OperationTypeInvokeHostFunction || opRes.Tr.InvokeHostFunctionResult == nil {
		return false
	}
	return opRes.Tr.InvokeHostFunctionResult.Code == xdr.InvokeHostFunctionResultCodeInvokeHostFunctionResourceLimitExceeded
}

// feeBumpExtra returns stroops to add on top of minFee for a fee bump factor (>= 1).
func feeBumpExtra(minFee int64, factor float64) int64 {
	if minFee <= 0 {
		return 0
	}
	x := float64(minFee) * (factor - 1.0)
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return 0
	}
	return int64(math.Ceil(x))
}

// restoreFootprint submits a RestoreFootprint transaction from the
// simulation's preamble, which lists the footprint's expired (archived)
// persistent entries. The restore must land before the original tx retries.
func (d *Deployer) restoreFootprint(ctx context.Context, preamble protocolrpc.RestorePreamble) error {
	restoreDeadline := time.Now().Add(d.txnTimeBound)

	sourceAccount, err := d.getSourceAccount(ctx)
	if err != nil {
		return fmt.Errorf("failed to get source account for restore: %w", err)
	}

	var sorobanData xdr.SorobanTransactionData
	if err := xdr.SafeUnmarshalBase64(preamble.TransactionDataXDR, &sorobanData); err != nil {
		return fmt.Errorf("failed to decode restore preamble soroban data: %w", err)
	}

	// Same rule as assembleTransaction: the resource fee (with its bump) is paid
	// once, via SorobanData.ResourceFee; BaseFee stays at the inclusion minimum.
	// Putting MinResourceFee+bump in BaseFee as well double-counts it.
	sorobanData.ResourceFee += xdr.Int64(d.resourceFeeBump(preamble.MinResourceFee))
	if err := d.checkResourceFee(sorobanData.ResourceFee); err != nil {
		return fmt.Errorf("restore footprint: %w", err)
	}

	restoreOp := &txnbuild.RestoreFootprint{
		SourceAccount: d.signer.Address(),
		Ext: xdr.TransactionExt{
			V:           1,
			SorobanData: &sorobanData,
		},
	}

	tx, err := txnbuild.NewTransaction(
		txnbuild.TransactionParams{
			SourceAccount:        sourceAccount,
			IncrementSequenceNum: true,
			Operations:           []txnbuild.Operation{restoreOp},
			BaseFee:              txnbuild.MinBaseFee,
			Preconditions:        txnbuild.Preconditions{TimeBounds: txnbuild.NewTimebounds(0, restoreDeadline.Unix())},
		},
	)
	if err != nil {
		return fmt.Errorf("failed to build restore transaction: %w", err)
	}

	_, txHash, err := d.signSubmitAndWait(ctx, tx, restoreDeadline, "restore ")
	if err != nil {
		return fmt.Errorf("restore transaction failed: %w", err)
	}
	d.logSubmittedTx(txHash, "op", "restore footprint")
	return nil
}

// resourceFeeBump returns the stroops added on top of a simulated resource fee:
// the feeBumpFactor percentage, floored at minFeeBuffer.
func (d *Deployer) resourceFeeBump(minResourceFee int64) int64 {
	bump := feeBumpExtra(minResourceFee, d.feeBumpFactor)
	if bump < minFeeBuffer {
		bump = minFeeBuffer
	}
	return bump
}

// ErrResourceFeeCapExceeded marks a transaction refused before signing
// because its declared resource fee is above the WithMaxResourceFee cap.
// Nothing was submitted; *ResourceFeeCapExceededError carries the details.
var ErrResourceFeeCapExceeded = errors.New("resource fee cap exceeded")

// ResourceFeeCapExceededError is returned when a transaction's final declared
// resource fee (including bumps and retry scaling) is above the configured
// cap. It matches ErrResourceFeeCapExceeded via errors.Is.
type ResourceFeeCapExceededError struct {
	// Fee is the resource fee the transaction would have declared, in stroops.
	Fee int64
	// Cap is the configured maximum, in stroops.
	Cap int64
}

func (e *ResourceFeeCapExceededError) Error() string {
	return fmt.Sprintf("resource fee %d stroops exceeds configured cap %d stroops", e.Fee, e.Cap)
}

func (e *ResourceFeeCapExceededError) Unwrap() error { return ErrResourceFeeCapExceeded }

// checkResourceFee enforces the WithMaxResourceFee cap on the final declared
// resource fee, before the transaction is signed.
func (d *Deployer) checkResourceFee(fee xdr.Int64) error {
	if d.maxResourceFee > 0 && int64(fee) > d.maxResourceFee {
		return &ResourceFeeCapExceededError{Fee: int64(fee), Cap: d.maxResourceFee}
	}
	return nil
}

// assembleTransaction injects simulation results (Soroban data, auth, fee) into the
// transaction and rebuilds it with the correct fee and the provided deadline as MaxTime.
func (d *Deployer) assembleTransaction(ctx context.Context, tx *txnbuild.Transaction, sim protocolrpc.SimulateTransactionResponse, deadline time.Time, attempt int, prevBudgetExceeded bool) (*txnbuild.Transaction, error) {
	ops := tx.Operations()
	if len(ops) == 0 {
		return tx, nil
	}

	var bump int64
	if sim.MinResourceFee > 0 {
		bump = d.resourceFeeBump(sim.MinResourceFee)
	}

	if sim.TransactionDataXDR != "" {
		var sorobanData xdr.SorobanTransactionData
		if err := xdr.SafeUnmarshalBase64(sim.TransactionDataXDR, &sorobanData); err != nil {
			return nil, fmt.Errorf("failed to decode soroban data: %w", err)
		}

		if ihf, ok := ops[0].(*txnbuild.InvokeHostFunction); ok {
			sorobanData.ResourceFee += xdr.Int64(bump)
			hasAuth := len(sim.Results) > 0 && sim.Results[0].AuthXDR != nil && len(*sim.Results[0].AuthXDR) > 0
			// Margin for what simulation never meters on auth-carrying
			// invocations: signature verification and auth-tree args
			// re-processing. Auth-less invocations simulate accurately.
			if hasAuth {
				sorobanData.Resources.Instructions += sorobanData.Resources.Instructions/50 + xdr.Uint32(100_000)
			}
			// A budget-exceeded failure means the (auth-blind) simulation
			// under-counted, so inflate the declaration per attempt. Other
			// retry causes re-simulate accurately and keep that budget.
			if attempt > 1 && prevBudgetExceeded {
				factor := uint64(1) << (attempt - 1)
				clamp := func(v uint64) xdr.Uint32 {
					if v > uint64(^xdr.Uint32(0)) {
						return ^xdr.Uint32(0)
					}
					return xdr.Uint32(v)
				}
				res := sorobanData.Resources
				res.Instructions = clamp(uint64(res.Instructions) * factor)
				res.DiskReadBytes = clamp(uint64(res.DiskReadBytes) * factor)
				res.WriteBytes = clamp(uint64(res.WriteBytes) * factor)
				sorobanData.Resources = res
				if fee := int64(sorobanData.ResourceFee) * int64(factor); fee > 0 {
					sorobanData.ResourceFee = xdr.Int64(fee)
				}
				// Clamp to the network's per-tx caps: overshooting one rejects
				// the tx at submission ("resources exceed network config
				// limit") — strictly worse than under-declaring.
				caps := d.networkResourceCaps(ctx)
				sorobanData.Resources.Instructions = clampToCap(sorobanData.Resources.Instructions, caps.instructions)
				sorobanData.Resources.DiskReadBytes = clampToCap(sorobanData.Resources.DiskReadBytes, caps.diskReadBytes)
				sorobanData.Resources.WriteBytes = clampToCap(sorobanData.Resources.WriteBytes, caps.writeBytes)
				// The final attempt declares the full instruction cap — the
				// graduated factors under-declare at small payloads — with the
				// fee scaled by the same ratio (inclusion rejects otherwise).
				if attempt == submitMaxAttempts && caps.instructions > 0 &&
					sorobanData.Resources.Instructions > 0 &&
					sorobanData.Resources.Instructions < caps.instructions {
					fee := int64(sorobanData.ResourceFee) * int64(caps.instructions) /
						int64(sorobanData.Resources.Instructions)
					if fee > int64(sorobanData.ResourceFee) {
						sorobanData.ResourceFee = xdr.Int64(fee)
					}
					sorobanData.Resources.Instructions = caps.instructions
				}
			}
			if err := d.checkResourceFee(sorobanData.ResourceFee); err != nil {
				return nil, err
			}
			ihf.Ext = xdr.TransactionExt{
				V:           1,
				SorobanData: &sorobanData,
			}

			if hasAuth {
				auth := make([]xdr.SorobanAuthorizationEntry, len(*sim.Results[0].AuthXDR))
				for i, authXDR := range *sim.Results[0].AuthXDR {
					if err := xdr.SafeUnmarshalBase64(authXDR, &auth[i]); err != nil {
						return nil, fmt.Errorf("failed to decode auth: %w", err)
					}
				}
				ihf.Auth = auth
			}
		}
	}

	if sim.MinResourceFee > 0 {
		sourceAccount, err := d.getSourceAccount(ctx)
		if err != nil {
			return nil, err
		}

		// BaseFee is the per-op inclusion fee only; the resource fee rides in
		// SorobanData.ResourceFee (bumped above). Passing it here too
		// double-counts it and can overflow the uint32 max fee.
		return txnbuild.NewTransaction(
			txnbuild.TransactionParams{
				SourceAccount:        sourceAccount,
				IncrementSequenceNum: true,
				Operations:           ops,
				BaseFee:              txnbuild.MinBaseFee,
				Preconditions:        txnbuild.Preconditions{TimeBounds: txnbuild.NewTimebounds(0, deadline.Unix())},
			},
		)
	}

	return tx, nil
}

// networkResourceCaps are the per-transaction resource caps the network
// config validates declared Soroban resources against. A zero field means
// the cap is unknown and disables clamping for that resource.
type networkResourceCaps struct {
	instructions  xdr.Uint32
	diskReadBytes xdr.Uint32
	writeBytes    xdr.Uint32
}

// networkResourceCaps reads the per-tx instruction and disk caps from the
// network-config ledger entries, best-effort: any failure leaves caps zero,
// disabling the clamp in assembleTransaction rather than failing the send.
func (d *Deployer) networkResourceCaps(ctx context.Context) networkResourceCaps {
	var caps networkResourceCaps
	if data, err := d.fetchLedgerEntry(ctx, configSettingLedgerKey(xdr.ConfigSettingIdConfigSettingContractComputeV0)); err == nil {
		if entry, ok := data.GetConfigSetting(); ok && entry.ContractCompute != nil {
			caps.instructions = clampInt64ToUint32(entry.ContractCompute.TxMaxInstructions)
		}
	}
	if data, err := d.fetchLedgerEntry(ctx, configSettingLedgerKey(xdr.ConfigSettingIdConfigSettingContractLedgerCostV0)); err == nil {
		if entry, ok := data.GetConfigSetting(); ok && entry.ContractLedgerCost != nil {
			caps.diskReadBytes = entry.ContractLedgerCost.TxMaxDiskReadBytes
			caps.writeBytes = entry.ContractLedgerCost.TxMaxWriteBytes
		}
	}
	return caps
}

// configSettingLedgerKey builds the ledger key for a Soroban network-config
// setting entry (readable like any other ledger entry).
func configSettingLedgerKey(id xdr.ConfigSettingId) xdr.LedgerKey {
	return xdr.LedgerKey{
		Type:          xdr.LedgerEntryTypeConfigSetting,
		ConfigSetting: &xdr.LedgerKeyConfigSetting{ConfigSettingId: id},
	}
}

// clampToCap bounds a declared resource to a network cap; a zero cap is
// unknown and disables the clamp.
func clampToCap(v, cap xdr.Uint32) xdr.Uint32 {
	if cap == 0 || v <= cap {
		return v
	}
	return cap
}

// clampInt64ToUint32 maps an Int64 network-config cap onto the Uint32
// resource field it clamps; non-positive becomes zero (unknown, clamp off).
func clampInt64ToUint32(v xdr.Int64) xdr.Uint32 {
	if v <= 0 {
		return 0
	}
	if v > xdr.Int64(^uint32(0)) {
		return ^xdr.Uint32(0)
	}
	return xdr.Uint32(v)
}

// extractWASMHash extracts the WASM hash from a transaction result.
func extractWASMHash(meta *xdr.TransactionMeta) (xdr.Hash, error) {
	if meta == nil {
		return xdr.Hash{}, fmt.Errorf("nil transaction meta")
	}

	var returnVal *xdr.ScVal

	// Versions below refer to protocol versions (20 and 21+)
	switch meta.V {
	case 4:
		v := meta.MustV4()
		if v.SorobanMeta == nil {
			return xdr.Hash{}, fmt.Errorf("no soroban meta")
		}
		returnVal = v.SorobanMeta.ReturnValue
	case 3:
		v := meta.MustV3()
		if v.SorobanMeta == nil {
			return xdr.Hash{}, fmt.Errorf("no soroban meta")
		}
		returnVal = &v.SorobanMeta.ReturnValue
	default:
		return xdr.Hash{}, fmt.Errorf("unsupported version: %d", meta.V)
	}

	bytes, ok := returnVal.GetBytes()
	if !ok {
		return xdr.Hash{}, fmt.Errorf("return value is not bytes")
	}

	var hash xdr.Hash
	if len(bytes) != len(hash) {
		return xdr.Hash{}, fmt.Errorf("wasm hash must be %d bytes, got %d", len(hash), len(bytes))
	}
	copy(hash[:], bytes)
	return hash, nil
}

// extractContractID extracts the contract ID from a transaction result.
func extractContractID(meta *xdr.TransactionMeta) (string, error) {
	if meta == nil {
		return "", fmt.Errorf("nil transaction meta")
	}

	var returnVal *xdr.ScVal

	// Versions below refer to protocol versions (20 and 21+)
	switch meta.V {
	case 4:
		v := meta.MustV4()
		if v.SorobanMeta == nil {
			return "", fmt.Errorf("no soroban meta")
		}
		returnVal = v.SorobanMeta.ReturnValue
	case 3:
		v := meta.MustV3()
		if v.SorobanMeta == nil {
			return "", fmt.Errorf("no soroban meta")
		}
		returnVal = &v.SorobanMeta.ReturnValue
	default:
		return "", fmt.Errorf("unsupported version: %d", meta.V)
	}

	addr, ok := returnVal.GetAddress()
	if !ok {
		return "", fmt.Errorf("return value is not address")
	}

	if addr.Type != xdr.ScAddressTypeScAddressTypeContract {
		return "", fmt.Errorf("address is not contract type")
	}

	contractID := addr.MustContractId()
	return strkey.Encode(strkey.VersionByteContract, contractID[:])
}

// extractReturnValue extracts the return value from a transaction result.
func extractReturnValue(meta *xdr.TransactionMeta) (*xdr.ScVal, error) {
	if meta == nil {
		return nil, nil
	}

	// Versions below refer to protocol versions (20 and 21+)
	switch meta.V {
	case 4:
		v := meta.MustV4()
		if v.SorobanMeta == nil {
			return nil, nil // No return value
		}
		return v.SorobanMeta.ReturnValue, nil // V4 ReturnValue is already a pointer
	case 3:
		v := meta.MustV3()
		if v.SorobanMeta == nil {
			return nil, nil // No return value
		}
		return &v.SorobanMeta.ReturnValue, nil // V3 ReturnValue is a value, need address-of
	default:
		return nil, fmt.Errorf("unsupported transaction meta version: %d", meta.V)
	}
}

// GetEvents returns events from a ledger range.
func (d *Deployer) GetEvents(ctx context.Context, contractID string, startLedger uint32, topics []string) ([]protocolrpc.EventInfo, error) {
	// Build topic filter following the exact pattern from source_reader.go
	// First topic is the symbol, rest use wildcard
	topicScVals := make([]xdr.ScValView, 0, len(topics))
	for _, topic := range topics {
		v, err := scval.SymbolToScValView(topic)
		if err != nil {
			return nil, fmt.Errorf("encode topic symbol %q: %w", topic, err)
		}
		topicScVals = append(topicScVals, v)
	}

	// Use wildcard to match any remaining topics
	zeroOrMore := protocolrpc.WildCardZeroOrMore

	// Build topic filter - use SegmentFilter type from SDK
	topicFilter := protocolrpc.TopicFilter{}
	for _, scVal := range topicScVals {
		topicFilter = append(topicFilter, protocolrpc.SegmentFilter{ScVal: scVal})
	}
	// Add wildcard
	topicFilter = append(topicFilter, protocolrpc.SegmentFilter{Wildcard: &zeroOrMore})

	resp, err := d.rpcClient.GetEvents(ctx, protocolrpc.GetEventsRequest{
		StartLedger: startLedger,
		Filters: []protocolrpc.EventFilter{
			{
				EventType:   protocolrpc.EventTypeSet{protocolrpc.EventTypeContract: nil},
				ContractIDs: []string{contractID},
				Topics:      []protocolrpc.TopicFilter{topicFilter},
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get events: %w", err)
	}

	return resp.Events, nil
}

// GenerateDeterministicSalt generates a deterministic salt for contract deployment.
func GenerateDeterministicSalt(deployerAddress, contractName string) [32]byte {
	saltInput := fmt.Sprintf("%s-%s", deployerAddress, contractName)
	return sha256.Sum256([]byte(saltInput))
}

// getResultXDR attempts to extract the XDR result from SimulateHostFunctionResult.
// This handles different SDK versions that may have different field names.
func getResultXDR(result protocolrpc.SimulateHostFunctionResult) (string, bool) {
	if result.ReturnValueXDR != nil && *result.ReturnValueXDR != "" {
		return *result.ReturnValueXDR, true
	}
	return "", false
}

// getLedgerEntryXDR extracts the XDR from a ledger entry result.
func getLedgerEntryXDR(entry protocolrpc.LedgerEntryResult) (string, bool) {
	if entry.DataXDR != "" {
		return entry.DataXDR, true
	}
	return "", false
}

// NativeAccountState returns the account native balance (stroops) and sequence number from the ledger.
// rawAccountKey must be the 32-byte Ed25519 public key (Stellar account id).
func (d *Deployer) NativeAccountState(ctx context.Context, rawAccountKey []byte) (balance *big.Int, seq uint64, exists bool, err error) {
	if len(rawAccountKey) != 32 {
		return nil, 0, false, fmt.Errorf("expected 32-byte account key, got %d", len(rawAccountKey))
	}
	gAddr, err := strkey.Encode(strkey.VersionByteAccountID, rawAccountKey)
	if err != nil {
		return nil, 0, false, fmt.Errorf("encode account id: %w", err)
	}
	aid, err := xdr.AddressToAccountId(gAddr)
	if err != nil {
		return nil, 0, false, fmt.Errorf("account id from address: %w", err)
	}
	lk := xdr.LedgerKey{
		Type: xdr.LedgerEntryTypeAccount,
		Account: &xdr.LedgerKeyAccount{
			AccountId: aid,
		},
	}
	keyXDR, err := lk.MarshalBinaryBase64()
	if err != nil {
		return nil, 0, false, fmt.Errorf("marshal account ledger key: %w", err)
	}
	resp, err := d.rpcClient.GetLedgerEntries(ctx, protocolrpc.GetLedgerEntriesRequest{
		Keys: []string{keyXDR},
	})
	if err != nil {
		return nil, 0, false, fmt.Errorf("get ledger entries: %w", err)
	}
	if len(resp.Entries) == 0 {
		return big.NewInt(0), 0, false, nil
	}
	entryXDR, ok := getLedgerEntryXDR(resp.Entries[0])
	if !ok || entryXDR == "" {
		return big.NewInt(0), 0, false, nil
	}
	var entry xdr.LedgerEntryData
	if err := xdr.SafeUnmarshalBase64(entryXDR, &entry); err != nil {
		return nil, 0, false, fmt.Errorf("unmarshal account entry: %w", err)
	}
	account := entry.MustAccount()
	seqN := int64(account.SeqNum)
	if seqN < 0 {
		return nil, 0, false, fmt.Errorf("invalid account sequence %d", seqN)
	}
	return big.NewInt(int64(account.Balance)), uint64(seqN), true, nil
}

// SubmitClassicOperation builds, signs, and submits a single classic Stellar
// operation (e.g. ChangeTrust, Payment). Classic ops cannot be simulated via
// the Soroban RPC, so this submits directly.
func (d *Deployer) SubmitClassicOperation(ctx context.Context, op txnbuild.Operation) error {
	d.submitMu.Lock()
	defer d.submitMu.Unlock()

	src, err := d.getSourceAccount(ctx)
	if err != nil {
		return fmt.Errorf("load source account: %w", err)
	}

	txnDeadline := time.Now().Add(d.txnTimeBound)

	tx, err := txnbuild.NewTransaction(
		txnbuild.TransactionParams{
			SourceAccount:        src,
			IncrementSequenceNum: true,
			Operations:           []txnbuild.Operation{op},
			BaseFee:              txnbuild.MinBaseFee,
			Preconditions:        txnbuild.Preconditions{TimeBounds: txnbuild.NewTimebounds(0, txnDeadline.Unix())},
		},
	)
	if err != nil {
		return fmt.Errorf("build transaction: %w", err)
	}

	signedTx, err := d.signer.SignTransaction(ctx, d.networkPassphrase, tx)
	if err != nil {
		return fmt.Errorf("sign transaction: %w", err)
	}

	signedXDR, err := signedTx.Base64()
	if err != nil {
		return fmt.Errorf("encode signed transaction: %w", err)
	}

	submitResult, err := d.rpcClient.SendTransaction(ctx, protocolrpc.SendTransactionRequest{
		Transaction: signedXDR,
	})
	if err != nil {
		return fmt.Errorf("submit transaction: %w", err)
	}

	switch submitResult.Status {
	case "PENDING", "DUPLICATE":
	case "TRY_AGAIN_LATER":
		return fmt.Errorf("transaction submission failed: server overloaded, try again later")
	case "ERROR":
		if submitResult.ErrorResultXDR != "" {
			return fmt.Errorf("transaction rejected: %v (diagnostics: %v)", submitResult.ErrorResultXDR, limitDiagnosticEvents(submitResult.DiagnosticEventsXDR))
		}
		return fmt.Errorf("transaction rejected with status ERROR")
	default:
		return fmt.Errorf("unexpected transaction status: %s", submitResult.Status)
	}

	_, err = d.waitForTransaction(ctx, submitResult.Hash, txnDeadline)
	return err
}

// DeploySACToken deploys the SAC wrapper for a classic asset and returns its
// contract ID (C… strkey). The address is deterministic per network+asset,
// so an existing SAC is adopted as-is.
func (d *Deployer) DeploySACToken(ctx context.Context, asset xdr.Asset) (string, error) {
	contractID, err := ComputeSACContractID(d.networkPassphrase, asset)
	if err != nil {
		return "", fmt.Errorf("compute SAC contract ID: %w", err)
	}
	key, err := ContractInstanceLedgerKey(contractID)
	if err != nil {
		return "", err
	}
	if _, err = d.fetchLedgerEntry(ctx, key); err == nil {
		return contractID, nil
	} else if !errors.Is(err, ErrLedgerEntryNotFound) {
		return "", fmt.Errorf("check existing SAC: %w", err)
	}

	d.submitMu.Lock()
	defer d.submitMu.Unlock()

	src, err := d.getSourceAccount(ctx)
	if err != nil {
		return "", fmt.Errorf("load source account: %w", err)
	}

	op := &txnbuild.InvokeHostFunction{
		HostFunction: xdr.HostFunction{
			Type: xdr.HostFunctionTypeHostFunctionTypeCreateContract,
			CreateContract: &xdr.CreateContractArgs{
				ContractIdPreimage: xdr.ContractIdPreimage{
					Type:      xdr.ContractIdPreimageTypeContractIdPreimageFromAsset,
					FromAsset: &asset,
				},
				Executable: xdr.ContractExecutable{
					Type: xdr.ContractExecutableTypeContractExecutableStellarAsset,
				},
			},
		},
		SourceAccount: d.signer.Address(),
	}

	if _, txHash, err := d.buildAndSubmitTransaction(ctx, src, op); err != nil {
		return "", fmt.Errorf("deploy SAC: %w", err)
	} else {
		d.logSubmittedTx(txHash, "op", "deploy SAC token")
	}
	return contractID, nil
}

// ComputeSACContractID returns the deterministic contract address (C… strkey)
// for a Soroban Asset Contract wrapping the given classic Stellar asset.
func ComputeSACContractID(networkPassphrase string, asset xdr.Asset) (string, error) {
	networkID := sha256.Sum256([]byte(networkPassphrase))
	preimage := xdr.HashIdPreimage{
		Type: xdr.EnvelopeTypeEnvelopeTypeContractId,
		ContractId: &xdr.HashIdPreimageContractId{
			NetworkId: networkID,
			ContractIdPreimage: xdr.ContractIdPreimage{
				Type:      xdr.ContractIdPreimageTypeContractIdPreimageFromAsset,
				FromAsset: &asset,
			},
		},
	}
	b, err := preimage.MarshalBinary()
	if err != nil {
		return "", fmt.Errorf("marshal preimage: %w", err)
	}
	h := sha256.Sum256(b)
	return strkey.Encode(strkey.VersionByteContract, h[:])
}

// ComputeContractID returns the deterministic contract address (C… strkey)
// for deployerAddress+salt without touching the chain; it mirrors the
// preimage built by buildCreateContractHostFunction.
func ComputeContractID(networkPassphrase, deployerAddress string, salt [32]byte) (string, error) {
	raw, err := strkey.Decode(strkey.VersionByteAccountID, deployerAddress)
	if err != nil {
		return "", fmt.Errorf("decode deployer address: %w", err)
	}
	var pubKey256 xdr.Uint256
	copy(pubKey256[:], raw)
	networkID := sha256.Sum256([]byte(networkPassphrase))
	preimage := xdr.HashIdPreimage{
		Type: xdr.EnvelopeTypeEnvelopeTypeContractId,
		ContractId: &xdr.HashIdPreimageContractId{
			NetworkId: networkID,
			ContractIdPreimage: xdr.ContractIdPreimage{
				Type: xdr.ContractIdPreimageTypeContractIdPreimageFromAddress,
				FromAddress: &xdr.ContractIdPreimageFromAddress{
					Address: xdr.ScAddress{
						Type: xdr.ScAddressTypeScAddressTypeAccount,
						AccountId: &xdr.AccountId{
							Type:    xdr.PublicKeyTypePublicKeyTypeEd25519,
							Ed25519: &pubKey256,
						},
					},
					Salt: xdr.Uint256(salt),
				},
			},
		},
	}
	b, err := preimage.MarshalBinary()
	if err != nil {
		return "", fmt.Errorf("marshal preimage: %w", err)
	}
	h := sha256.Sum256(b)
	return strkey.Encode(strkey.VersionByteContract, h[:])
}

// SignerAddress returns the G… strkey of the deployer's signing keypair.
func (d *Deployer) SignerAddress() string {
	return d.signer.Address()
}

// SendNativePayment submits a payment of stroops native XLM from the deployer's account.
func (d *Deployer) SendNativePayment(ctx context.Context, destinationStrkey string, stroops int64) error {
	if stroops <= 0 {
		return fmt.Errorf("payment amount must be positive")
	}
	if _, err := xdr.AddressToAccountId(destinationStrkey); err != nil {
		return fmt.Errorf("invalid destination account: %w", err)
	}
	d.submitMu.Lock()
	defer d.submitMu.Unlock()

	src, err := d.getSourceAccount(ctx)
	if err != nil {
		return fmt.Errorf("load source account: %w", err)
	}
	payment := &txnbuild.Payment{
		Destination: destinationStrkey,
		Amount:      fmt.Sprintf("%d", stroops),
		Asset:       txnbuild.NativeAsset{},
	}
	if _, txHash, err := d.buildAndSubmitTransaction(ctx, src, payment); err != nil {
		return err
	} else {
		d.logSubmittedTx(txHash, "op", "native payment", "destination", destinationStrkey)
	}
	return nil
}
