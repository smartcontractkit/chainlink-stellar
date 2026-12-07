package destinationreader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/expirable"
	"github.com/rs/zerolog"
	"github.com/stellar/go-stellar-sdk/clients/rpcclient"
	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
)

const (
	defaultStellarPollInterval  = 5 * time.Second
	defaultStellarRetryInterval = 7 * time.Second
	// defaultRetryQueueLimit for the max number of retriable fetches held in the queue
	defaultRetryQueueLimit        = 64
	defaultAttemptCacheQueueLimit = 256
	// maxEventProcessRetries for the limit of event details fetch retry
	maxEventProcessRetries = 3
	// Stellar ledgers close approximately every 5-6 seconds.
	estimatedLedgerCloseTime = 6 * time.Second
	minStellarLedger         = uint32(7)
	expectedExecuteArgCount  = 4
	stellarPollerServiceName = "stellar.executionattemptpoller.Service"
	// specifies the cap of how many attempts to hold for a given message ID
	defaultLastNAttemptsCache = 10
)

var errNotOffRampExecute = errors.New("transaction has no execute call to OffRamp")

// retryTask is a queue entry used for refetching an event's transaction
// details necessary for handling intermittent RPC failures
type retryTask struct {
	event   *ExecutionStateChangedEvent
	retries int
}

// StellarExecutionAttemptPoller polls for ExecutionStateChanged events on the Stellar
// offramp contract and caches the decoded execution attempts by message ID.
type StellarExecutionAttemptPoller struct {
	lggr              *zerolog.Logger
	rpcClient         *rpcclient.Client
	offrampContractID string
	// attemptCacheMu is needed to avoid data races between the retry logic
	// and the regular polling loop when accessing `attemptCache`
	attemptCacheMu   sync.Mutex
	attemptCache     *expirable.LRU[protocol.Bytes32, []protocol.ExecutionAttempt]
	cancelFunc       context.CancelFunc
	wg               sync.WaitGroup
	pollInterval     time.Duration
	retryInterval    time.Duration
	retryQueue       *expirable.LRU[string, retryTask]
	lastPolledLedger uint32
	startLedger      uint32
	lookbackWindow   time.Duration
}

// NewStellarExecutionAttemptPoller creates a new execution attempt poller for the Stellar offramp.
// On startup the poller performs a backfill over the lookback window, then continues
// polling for new events at the configured interval.
func NewStellarExecutionAttemptPoller(
	rpcClient *rpcclient.Client,
	offrampContractID string,
	lggr *zerolog.Logger,
	attemptCacheExpiration time.Duration,
) (*StellarExecutionAttemptPoller, error) {
	if rpcClient == nil {
		return nil, fmt.Errorf("rpc client cannot be nil")
	}
	if lggr == nil {
		return nil, fmt.Errorf("logger cannot be nil")
	}
	if offrampContractID == "" {
		return nil, fmt.Errorf("offramp contract ID cannot be empty")
	}

	attemptCache := expirable.NewLRU[protocol.Bytes32, []protocol.ExecutionAttempt](
		defaultAttemptCacheQueueLimit,
		nil,
		attemptCacheExpiration,
	)

	return &StellarExecutionAttemptPoller{
		lggr:              lggr,
		rpcClient:         rpcClient,
		offrampContractID: offrampContractID,
		attemptCache:      attemptCache,
		pollInterval:      defaultStellarPollInterval,
		retryInterval:     defaultStellarRetryInterval,
		// Keyed by transaction hash (no TTL): doubles as a dedupe guard if the
		// same event fails twice, and bounds pending retries at the queue limit.
		retryQueue:     expirable.NewLRU[string, retryTask](defaultRetryQueueLimit, nil, 0),
		lookbackWindow: attemptCacheExpiration,
	}, nil
}

func (p *StellarExecutionAttemptPoller) Name() string {
	return stellarPollerServiceName
}

func (p *StellarExecutionAttemptPoller) HealthReport() map[string]error {
	return map[string]error{p.Name(): nil}
}

// Start calculates the start ledger, runs an initial backfill, and begins
// the background polling loop.
func (p *StellarExecutionAttemptPoller) Start(ctx context.Context) error {
	if err := p.getStartLedger(ctx); err != nil {
		return fmt.Errorf("failed to calculate start ledger: %w", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	p.cancelFunc = cancel

	if err := p.runBackfill(runCtx); err != nil {
		p.lggr.Error().Err(err).Msg("Initial backfill failed, continuing without complete history")
		p.lastPolledLedger = p.startLedger
	}

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.runPolling(runCtx)
	}()

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.runRetryLoop(runCtx)
	}()

	p.lggr.Info().
		Uint32("startLedger", p.startLedger).
		Uint32("lastPolledLedger", p.lastPolledLedger).
		Msg("Stellar execution attempt poller started")
	return nil
}

// Close stops the poller and waits for the background goroutine to exit.
func (p *StellarExecutionAttemptPoller) Close() error {
	p.lggr.Info().Msg("Stopping stellar execution attempt poller")
	if p.cancelFunc != nil {
		p.cancelFunc()
	}
	p.wg.Wait()
	p.lggr.Info().Msg("Stellar execution attempt poller stopped")
	return nil
}

// GetExecutionAttempts retrieves cached execution attempts for the given message.
func (p *StellarExecutionAttemptPoller) GetExecutionAttempts(_ context.Context, message protocol.Message) ([]protocol.ExecutionAttempt, error) {
	msgID, err := message.MessageID()
	if err != nil {
		return nil, fmt.Errorf("failed to get message ID: %w", err)
	}

	p.attemptCacheMu.Lock()
	defer p.attemptCacheMu.Unlock()

	attempts, exists := p.attemptCache.Get(msgID)
	if !exists {
		return nil, nil
	}

	// Retain at most the last N attempts of a given message in cache
	if len(attempts) > defaultLastNAttemptsCache {
		attempts = attempts[len(attempts)-defaultLastNAttemptsCache:]
	}

	result := make([]protocol.ExecutionAttempt, len(attempts))
	copy(result, attempts)
	return result, nil
}

// getStartLedger estimates the ledger sequence to start polling from based on
// the lookback window and the latest ledger's close time.
func (p *StellarExecutionAttemptPoller) getStartLedger(ctx context.Context) error {
	latest, err := p.rpcClient.GetLatestLedger(ctx)
	if err != nil {
		return fmt.Errorf("failed to get latest ledger: %w", err)
	}

	lookbackLedgers := uint32(p.lookbackWindow / estimatedLedgerCloseTime)
	if lookbackLedgers >= latest.Sequence {
		p.startLedger = minStellarLedger
	} else {
		p.startLedger = max(latest.Sequence-lookbackLedgers, minStellarLedger)
	}

	p.lggr.Info().
		Uint32("latestLedger", latest.Sequence).
		Uint32("startLedger", p.startLedger).
		Uint32("lookbackLedgers", lookbackLedgers).
		Msg("Calculated start ledger for backfill")

	return nil
}

// runBackfill performs a one-shot event query covering the full lookback window.
func (p *StellarExecutionAttemptPoller) runBackfill(ctx context.Context) error {
	p.lggr.Info().Uint32("startLedger", p.startLedger).Msg("Starting backfill")

	p.lastPolledLedger = p.startLedger

	if err := p.pollForEvents(ctx); err != nil {
		return fmt.Errorf("backfill failed: %w", err)
	}

	p.lggr.Info().Uint32("lastPolledLedger", p.lastPolledLedger).Msg("Backfill complete")
	return nil
}

// runPolling runs the ticker-based polling loop.
func (p *StellarExecutionAttemptPoller) runPolling(ctx context.Context) {
	ticker := time.NewTicker(p.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			p.lggr.Debug().Msg("Context cancelled, exiting polling loop")
			return
		case <-ticker.C:
			if err := p.pollForEvents(ctx); err != nil {
				p.lggr.Warn().Err(err).Msg("Failed to poll for execution state changed events")
			}
		}
	}
}

// pollForEvents queries for ExecutionStateChanged events from lastPolledLedger
// to the latest ledger, processes each event, and advances the cursor.
func (p *StellarExecutionAttemptPoller) pollForEvents(ctx context.Context) error {
	latest, err := p.rpcClient.GetLatestLedger(ctx)
	if err != nil {
		return fmt.Errorf("failed to get latest ledger: %w", err)
	}

	toLedger := latest.Sequence
	if toLedger <= p.lastPolledLedger {
		return nil
	}

	events, err := GetEventsInRange(ctx, p.rpcClient, p.offrampContractID, p.lastPolledLedger, toLedger, []string{ExecutionStateChangedEventTopic})
	if err != nil {
		return err
	}

	eventCount := 0
	for _, e := range events {
		parsed, err := ParseExecutionStateChangedEvent(e)
		if err != nil {
			p.lggr.Warn().
				Int("ledger", int(e.Ledger)).
				Str("txHash", e.TransactionHash).
				Err(err).
				Msg("Failed to parse ExecutionStateChanged event, skipping")
			continue
		}

		if err := p.processExecutionStateChanged(ctx, parsed); err != nil {
			p.lggr.Warn().
				Str("txHash", parsed.TxHash).
				Err(err).
				Msg("Failed to process ExecutionStateChanged event, enqueueing for retry")
			p.enqueueRetry(retryTask{event: parsed})
			continue
		}
		eventCount++
	}

	p.lastPolledLedger = toLedger

	if eventCount > 0 {
		p.lggr.Debug().
			Uint32("fromLedger", p.lastPolledLedger).
			Uint32("toLedger", toLedger).
			Int("eventCount", eventCount).
			Msg("Polled execution state changed events")
	}

	return nil
}

// enqueueRetry adds a task to the retry queue. When the queue is full the
// oldest task is evicted; the failed fetch is then unrecoverable until
// process restart.
func (p *StellarExecutionAttemptPoller) enqueueRetry(task retryTask) {
	if evicted := p.retryQueue.Add(task.event.TxHash, task); evicted {
		p.lggr.Error().
			Str("txHash", task.event.TxHash).
			Int("queueLimit", defaultRetryQueueLimit).
			Msg("Retry queue full, evicted oldest ExecutionStateChanged event")
	}
}

// runRetryLoop runs the ticker-based retry loop. It is separate from the
// polling loop so that re-fetching failed transactions never blocks polling.
func (p *StellarExecutionAttemptPoller) runRetryLoop(ctx context.Context) {
	ticker := time.NewTicker(p.retryInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			p.lggr.Debug().Msg("Context cancelled, exiting retry loop")
			return
		case <-ticker.C:
			p.processRetries(ctx)
		}
	}
}

// processRetries drains the tasks that were pending at the start of the tick,
// re-enqueueing the ones that still fail until they exhaust their retries.
// Tasks enqueued during the drain (by this loop or the polling loop) are left
// for the next tick, so a persistently failing task is retried at most once
// per interval.
func (p *StellarExecutionAttemptPoller) processRetries(ctx context.Context) {
	// Keys() snapshots the pending tasks (oldest first): tasks enqueued during
	// this drain are left for the next tick, so a persistently failing task is
	// retried at most once per interval.
	for _, txHash := range p.retryQueue.Keys() {
		task, ok := p.retryQueue.Peek(txHash)
		if !ok {
			continue
		}
		p.retryQueue.Remove(txHash)

		if err := p.processExecutionStateChanged(ctx, task.event); err != nil {
			task.retries++
			if task.retries >= maxEventProcessRetries {
				p.lggr.Error().
					Str("txHash", task.event.TxHash).
					Int("retries", task.retries).
					Err(err).
					Msg("Exhausted retries for ExecutionStateChanged event, dropping")
				continue
			}
			p.lggr.Debug().
				Str("txHash", task.event.TxHash).
				Int("retries", task.retries).
				Err(err).
				Msg("Retry of ExecutionStateChanged event failed, re-enqueueing")
			p.enqueueRetry(task)
			continue
		}

		p.lggr.Debug().
			Str("txHash", task.event.TxHash).
			Int("retries", task.retries).
			Msg("ExecutionStateChanged event processed successfully on retry")
	}
}

// processExecutionStateChanged fetches the transaction that triggered the event,
// parses the InvokeHostFunction args, and caches the resulting ExecutionAttempt.
func (p *StellarExecutionAttemptPoller) processExecutionStateChanged(ctx context.Context, event *ExecutionStateChangedEvent) error {
	txResp, err := p.rpcClient.GetTransaction(ctx, protocolrpc.GetTransactionRequest{
		Hash: event.TxHash,
	})
	if err != nil {
		return fmt.Errorf("failed to get transaction %s: %w", event.TxHash, err)
	}

	if txResp.Status != protocolrpc.TransactionStatusSuccess {
		return fmt.Errorf("transaction %s has non-success status: %s", event.TxHash, txResp.Status)
	}

	executeArgs, err := extractInvokeContractArgs(txResp.EnvelopeXDR, p.offrampContractID, event.MessageId)
	if errors.Is(err, errNotOffRampExecute) {
		p.lggr.Warn().
			Str("txHash", event.TxHash).
			Err(err).
			Msg("ExecutionStateChanged event not emitted by an OffRamp execute call, dropping")
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to extract execute args from transaction %s: %w", event.TxHash, err)
	}

	attempt, err := decodeExecuteArgsToAttempt(executeArgs)
	if err != nil {
		return fmt.Errorf("failed to decode execute args from transaction %s: %w", event.TxHash, err)
	}

	// Invariant check: assert that the computed messageID matches the on-chain event.
	attemptMsgID := attempt.Report.Message.MustMessageID()
	if !bytes.Equal(event.MessageId[:], attemptMsgID[:]) {
		p.lggr.Error().
			Str("eventMessageID", fmt.Sprintf("%x", event.MessageId)).
			Str("computedMessageID", fmt.Sprintf("%x", attemptMsgID)).
			Msg("MessageID mismatch between event and computed value")
		return fmt.Errorf("computed message id does not match event message id")
	}

	msgID := protocol.Bytes32(event.MessageId)
	p.attemptCacheMu.Lock()
	attempts, _ := p.attemptCache.Get(msgID)
	attempts = append(attempts, *attempt)
	p.attemptCache.Add(msgID, attempts)
	p.attemptCacheMu.Unlock()

	p.lggr.Debug().
		Str("messageID", fmt.Sprintf("%x", msgID)).
		Str("txHash", event.TxHash).
		Msg("Cached execution attempt")

	return nil
}

// extractInvokeContractArgs parses the transaction envelope XDR and returns
// the args of the one OffRamp execute() call whose encoded_message hashes to messageID.
func extractInvokeContractArgs(envelopeXDR, offrampContractID string, messageID [32]byte) ([]xdr.ScVal, error) {
	var envelope xdr.TransactionEnvelope
	if err := xdr.SafeUnmarshalBase64(envelopeXDR, &envelope); err != nil {
		return nil, fmt.Errorf("failed to unmarshal transaction envelope: %w", err)
	}

	var ops []xdr.Operation
	switch envelope.Type {
	case xdr.EnvelopeTypeEnvelopeTypeTxV0:
		ops = envelope.V0.Tx.Operations
	case xdr.EnvelopeTypeEnvelopeTypeTx:
		ops = envelope.V1.Tx.Operations
	case xdr.EnvelopeTypeEnvelopeTypeTxFeeBump:
		ops = envelope.FeeBump.Tx.InnerTx.V1.Tx.Operations
	default:
		return nil, fmt.Errorf("unsupported envelope type: %v", envelope.Type)
	}

	if len(ops) == 0 {
		return nil, fmt.Errorf("transaction has no operations")
	}

	var found []string
	var executeCalls, matches int
	var matched []xdr.ScVal
	for i, op := range ops {
		if op.Body.Type != xdr.OperationTypeInvokeHostFunction {
			found = append(found, fmt.Sprintf("op %d: %v", i, op.Body.Type))
			continue
		}
		hostFn := op.Body.InvokeHostFunctionOp.HostFunction
		if hostFn.Type != xdr.HostFunctionTypeHostFunctionTypeInvokeContract || hostFn.InvokeContract == nil {
			found = append(found, fmt.Sprintf("op %d: %v", i, hostFn.Type))
			continue
		}
		invokeArgs := hostFn.InvokeContract
		contractID, err := invokeArgs.ContractAddress.String()
		if err != nil {
			return nil, fmt.Errorf("failed to encode contract address of op %d: %w", i, err)
		}
		if contractID != offrampContractID || string(invokeArgs.FunctionName) != "execute" {
			found = append(found, fmt.Sprintf("op %d: %s.%s", i, contractID, invokeArgs.FunctionName))
			continue
		}
		executeCalls++
		if len(invokeArgs.Args) == 0 {
			continue
		}
		encodedMsg, err := scval.BytesFromScVal(invokeArgs.Args[0])
		if err != nil || protocol.Keccak256(encodedMsg) != messageID {
			continue
		}
		matches++
		matched = invokeArgs.Args
	}

	if executeCalls == 0 {
		return nil, fmt.Errorf("%w %s, found %v", errNotOffRampExecute, offrampContractID, found)
	}
	if matches != 1 {
		return nil, fmt.Errorf("expected 1 OffRamp execute call for message id %x, found %d", messageID, matches)
	}
	return matched, nil
}

// decodeExecuteArgsToAttempt converts the ScVal arguments of the offramp execute()
// call into a protocol.ExecutionAttempt.
//
// execute(encoded_message: Bytes, ccvs: Vec<Address>, verifier_results: Vec<Bytes>, gas_limit_override: u32)
func decodeExecuteArgsToAttempt(args []xdr.ScVal) (*protocol.ExecutionAttempt, error) {
	if len(args) != expectedExecuteArgCount {
		return nil, fmt.Errorf("expected %d args, got %d", expectedExecuteArgCount, len(args))
	}

	encodedMsg, err := scval.BytesFromScVal(args[0])
	if err != nil {
		return nil, fmt.Errorf("failed to decode encoded_message: %w", err)
	}

	ccvAddresses, err := scval.AddressVecFromScVal(args[1])
	if err != nil {
		return nil, fmt.Errorf("failed to decode ccvs: %w", err)
	}

	verifierResults, err := scval.BytesVecFromScVal(args[2])
	if err != nil {
		return nil, fmt.Errorf("failed to decode verifier_results: %w", err)
	}

	gasLimitOverride, ok := args[3].GetU32()
	if !ok {
		return nil, fmt.Errorf("failed to decode gas_limit_override: not a u32")
	}

	message, err := protocol.DecodeMessage(encodedMsg)
	if err != nil {
		return nil, fmt.Errorf("failed to decode message: %w", err)
	}

	ccvs := make([]protocol.UnknownAddress, len(ccvAddresses))
	for i, addr := range ccvAddresses {
		ccvs[i] = protocol.UnknownAddress(addr)
	}

	report := protocol.AbstractAggregatedReport{
		CCVS:    ccvs,
		CCVData: verifierResults,
		Message: *message,
	}

	return &protocol.ExecutionAttempt{
		Report:              report,
		TransactionGasLimit: new(big.Int).SetUint64(uint64(gasLimitOverride)),
	}, nil
}
