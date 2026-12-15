package ccvsourcereader

import (
	"context"
	"encoding/hex"
	"fmt"
	"math"
	"math/big"
	"strings"
	"sync/atomic"
	"time"

	"github.com/stellar/go-stellar-sdk/clients/rpcclient"
	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/xdr"

	"github.com/rs/zerolog"

	"github.com/smartcontractkit/chainlink-ccv/pkg/chainaccess"
	"github.com/smartcontractkit/chainlink-ccv/protocol"
	"github.com/smartcontractkit/chainlink-stellar/bindings"
	rmnremotebindings "github.com/smartcontractkit/chainlink-stellar/bindings/contracts/rmn_remote"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
	eventsfetcher "github.com/smartcontractkit/chainlink-stellar/ccv/common/events_fetcher"
)

// minStellarLedger is the lowest ledger sequence getEvents can be queried from.
const minStellarLedger = uint32(7)

// Compile-time check to ensure we satisfy the chainaccess.SourceReader interface.
var _ chainaccess.SourceReader = (*SourceReader)(nil)

// Compile-time check to ensure we satisfy the chainaccess.SourceHealthReporter
// interface, so the verifier's readiness reports the reader's own health.
var _ chainaccess.SourceHealthReporter = (*SourceReader)(nil)

// Healthy implements chainaccess.SourceHealthReporter. A checkpoint below the
// RPC's oldest retained ledger is permanent without operator action: messages
// that left the window cannot be re-read, so recovery needs the admin rebuild
// op — auto-clamping would silently attest an incomplete range. The latch
// decays after stallTTL without a re-classification, so a rebuilt checkpoint
// does not hold the reader unhealthy forever.
func (s *SourceReader) Healthy() error {
	if u := s.stallUntil.Load(); u != 0 && time.Now().UnixNano() < u {
		return fmt.Errorf("source reader checkpoint is below the RPC's oldest retained ledger %d; recover via the verifier admin rebuild op, and size the RPC history-retention window to the verifier's maximum downtime", s.stallFloor.Load())
	}
	return nil
}

// RPCClient defines the interface for Stellar RPC client methods used by SourceReader.
// This interface allows for mocking in unit tests.
type RPCClient interface {
	// GetLatestLedger returns the latest ledger information.
	GetLatestLedger(ctx context.Context) (protocolrpc.GetLatestLedgerResponse, error)
	// GetLedgers returns ledger data for a range of ledgers.
	GetLedgers(ctx context.Context, req protocolrpc.GetLedgersRequest) (protocolrpc.GetLedgersResponse, error)
	// GetEvents returns contract events matching the specified filters.
	GetEvents(ctx context.Context, req protocolrpc.GetEventsRequest) (protocolrpc.GetEventsResponse, error)
	// GetHealth returns the node's ledger retention window.
	GetHealth(ctx context.Context) (protocolrpc.GetHealthResponse, error)
}

// Compile-time check to ensure rpcclient.Client satisfies our interface.
var _ RPCClient = (*rpcclient.Client)(nil)

// ReaderConfig is the configuration required to create a Stellar source reader.
type ReaderConfig struct {
	// NetworkPassphrase is the Stellar network passphrase (e.g., "Standalone Network ; February 2017").
	NetworkPassphrase string `toml:"network_passphrase"`
	// OnRampContractID is the contract ID of the Stellar OnRamp contract.
	OnRampContractID string `toml:"onramp_contract_id"`
	// RMNRemoteContractID is the contract ID of the RMN Remote contract.
	RMNRemoteContractID string `toml:"rmn_remote_contract_id"`
	// SorobanRPCURL is the URL of the Soroban RPC endpoint.
	SorobanRPCURL string `toml:"soroban_rpc_url"`
}

// SourceReader is the Stellar implementation of chainaccess.SourceReader.
type SourceReader struct {
	client               RPCClient
	invoker              bindings.Invoker
	ccipOnrampAddress    string
	ccipMessageSentTopic string
	rmnRemoteAddress     string
	lggr                 *zerolog.Logger
	// latestSeen is the highest ledger reported as latest by any RPC call, so
	// a toBlock=0 fetch never scans short of a ledger the caller already saw.
	latestSeen atomic.Uint32
	// stallFloor/stallUntil latch a below-retention classification. Set only
	// when a fetch classifies below the node's oldest retained ledger and
	// decayed via stallTTL: a live stall re-arms every poll cycle, and only
	// recovery (classification stops happening) lets it lapse. Unrelated
	// in-window fetches (e.g. the recovery path's ranges) never touch it.
	stallFloor atomic.Uint32
	stallUntil atomic.Int64
}

// stallTTL is how long a below-retention classification outlives its last
// occurrence. Well above the verifier's poll interval, so a live stall never
// lapses. Package var for tests.
var stallTTL = 10 * time.Minute

// NewSourceReaderWithClient constructs a Stellar source reader with a RPC client.
//
// Production callers must pass a client built by NewMetadataSkippingRPCClient.
// getLatestLedger and getLedgers responses carry the full LedgerCloseMeta,
// whose size any account can inflate with unpriced diagnostic events; a plain
// size-capped rpcclient.Client would then fail to read heads and headers.
func NewSourceReaderWithClient(
	client RPCClient,
	invoker bindings.Invoker,
	ccipOnrampAddress string,
	ccipMessageSentTopic string,
	rmnRemoteAddress string,
	lggr *zerolog.Logger,
) (*SourceReader, error) {
	if client == nil {
		return nil, fmt.Errorf("rpc client is required")
	}
	if lggr == nil {
		return nil, fmt.Errorf("logger is required")
	}
	if ccipOnrampAddress == "" {
		return nil, fmt.Errorf("ccip onramp address is required")
	}
	if ccipMessageSentTopic == "" {
		return nil, fmt.Errorf("ccip message sent topic is required")
	}
	if rmnRemoteAddress == "" {
		return nil, fmt.Errorf("rmn remote address is required")
	}

	return &SourceReader{
		client:               client,
		invoker:              invoker,
		ccipOnrampAddress:    ccipOnrampAddress,
		ccipMessageSentTopic: ccipMessageSentTopic,
		rmnRemoteAddress:     rmnRemoteAddress,
		lggr:                 lggr,
	}, nil
}

// FetchMessageSentEvents fetches CCIP MessageSent events emitted by the Stellar
// OnRamp in the inclusive ledger range [fromBlock, toBlock]. A toBlock of 0
// queries up to the latest ledger.
//
// The result covers the whole range or the call fails: the caller
// (chainlink-ccv's verifier) checkpoints past the range it asked for, so a
// short result would lose messages permanently, whereas an error makes it
// retry the same range.
func (s *SourceReader) FetchMessageSentEvents(ctx context.Context, fromBlock, toBlock uint64) ([]protocol.MessageSentEvent, error) {
	if fromBlock > math.MaxUint32 {
		return nil, fmt.Errorf("block number exceeds uint32 (ledger seq) range: %d", fromBlock)
	}

	var toLedger uint32
	if toBlock != 0 {
		if toBlock > math.MaxUint32 {
			return nil, fmt.Errorf("block number exceeds uint32 (ledger seq) range: %d", toBlock)
		}
		toLedger = uint32(toBlock)
	} else {
		latestLedger, err := s.client.GetLatestLedger(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get latest ledger: %w", err)
		}
		// The caller advances its checkpoint to the latest ledger it saw via
		// LatestAndFinalizedBlock, which may have come from a node ahead of
		// the one that just answered. Never scan short of a ledger already
		// reported as latest; if the events node lags it, FetchRange errors
		// and the caller retries instead of skipping the gap.
		toLedger = max(latestLedger.Sequence, s.observeLatest(latestLedger.Sequence))
	}

	// On Stellar, ledger 7 is the min starting ledger number.
	fromLedger := max(uint32(fromBlock), minStellarLedger)
	if fromLedger > toLedger {
		return []protocol.MessageSentEvent{}, nil
	}

	filter, err := eventsfetcher.ContractTopicFilter(s.ccipOnrampAddress, s.ccipMessageSentTopic)
	if err != nil {
		return nil, fmt.Errorf("build CCIPMessageSent filter: %w", err)
	}
	res, err := eventsfetcher.FetchRange(ctx, s.client, []protocolrpc.EventFilter{filter}, fromLedger, toLedger, eventsfetcher.Options{})
	if err != nil {
		// A checkpoint below the node's retention floor fails every fetch the
		// same way; latch the condition so Healthy can report it as a permanent
		// stall rather than a transient poll error. The latch only decays
		// (stallTTL) — successful fetches never clear it, so in-window ranges
		// fetched by the recovery path cannot mask a stalled checkpoint.
		if h, herr := s.client.GetHealth(ctx); herr == nil && fromLedger < h.OldestLedger {
			s.stallFloor.Store(h.OldestLedger)
			s.stallUntil.Store(time.Now().Add(stallTTL).UnixNano())
			return nil, fmt.Errorf("checkpoint ledger %d is below the RPC's oldest retained ledger %d (history-retention window exhausted; admin rebuild required): %w", fromLedger, h.OldestLedger, err)
		}
		return nil, fmt.Errorf("failed to fetch CCIPMessageSent events: %w", err)
	}

	results := make([]protocol.MessageSentEvent, 0, len(res.Events))
	for _, e := range res.Events {
		msgEvent, err := s.decodeCCIPMessageSentEvent(e)
		if err != nil {
			s.lggr.Error().
				Int("ledger", int(e.Ledger)).
				Str("txHash", e.TransactionHash).
				Str("eventID", e.ID).
				Err(err).
				Msg("Failed to decode CCIPMessageSent event, skipping")
			continue
		}
		results = append(results, *msgEvent)
	}

	s.lggr.Info().
		Uint32("fromLedger", fromLedger).
		Uint32("toLedger", toLedger).
		Int("pages", res.Pages).
		Int("count", len(results)).
		Msg("Fetched CCIPMessageSent events")

	return results, nil
}

// observeLatest raises the latest-ledger high-water mark to seq and returns
// the resulting mark.
func (s *SourceReader) observeLatest(seq uint32) uint32 {
	for {
		cur := s.latestSeen.Load()
		if seq <= cur {
			return cur
		}
		if s.latestSeen.CompareAndSwap(cur, seq) {
			return seq
		}
	}
}

// Rust event struct (contracts/onramp/src/events.rs):
//
//	CCIPMessageSentEvent {
//	    dest_chain_selector: u64,
//	    sequence_number: u64,
//	    sender: Address,
//	    message_id: BytesN<32>,
//	    fee_token: Address,
//	    token_amount_before_fees: i128,
//	    encoded_message: Bytes,
//	    receipts: Vec<Receipt>,
//	    verifier_blobs: Vec<Bytes>,
//	}
func (s *SourceReader) decodeCCIPMessageSentEvent(e protocolrpc.EventInfo) (*protocol.MessageSentEvent, error) {
	var eventVal xdr.ScVal
	if err := xdr.SafeUnmarshalBase64(e.ValueXDR, &eventVal); err != nil {
		return nil, fmt.Errorf("failed to decode event value: %w", err)
	}

	scMap, ok := eventVal.GetMap()
	if !ok || scMap == nil {
		return nil, fmt.Errorf("event value is not a map")
	}

	var (
		destChainSelector     uint64
		sequenceNumber        uint64
		sender                string
		messageID             [32]byte
		feeToken              string
		tokenAmountBeforeFees *big.Int
		encodedMessage        []byte
		receipts              []protocol.ReceiptWithBlob
		verifierBlobs         [][]byte
	)

	for _, entry := range *scMap {
		key, ok := entry.Key.GetSym()
		if !ok {
			continue
		}

		switch string(key) {
		case "dest_chain_selector":
			if u64, ok := entry.Val.GetU64(); ok {
				destChainSelector = uint64(u64)
			}
		case "sequence_number":
			if u64, ok := entry.Val.GetU64(); ok {
				sequenceNumber = uint64(u64)
			}
		case "sender":
			if addr, err := scval.AddressFromScVal(entry.Val); err == nil {
				sender = addr
			}
		case "message_id":
			if b, ok := entry.Val.GetBytes(); ok && len(b) == 32 {
				copy(messageID[:], b)
			}
		case "fee_token":
			if addr, err := scval.AddressFromScVal(entry.Val); err == nil {
				feeToken = addr
			}
		case "token_amount_before_fees":
			if i128, ok := entry.Val.GetI128(); ok {
				hi := big.NewInt(int64(i128.Hi))
				hi.Lsh(hi, 64)
				lo := new(big.Int).SetUint64(uint64(i128.Lo))
				tokenAmountBeforeFees = hi.Add(hi, lo)
			}
		case "encoded_message":
			if b, ok := entry.Val.GetBytes(); ok {
				encodedMessage = []byte(b)
			}
		case "receipts":
			parsed, err := parseReceipts(entry.Val)
			if err != nil {
				s.lggr.Warn().Err(err).Msg("Failed to parse receipts")
			} else {
				receipts = parsed
			}
		case "verifier_blobs":
			parsed, err := scval.BytesVecFromScVal(entry.Val)
			if err != nil {
				s.lggr.Warn().Err(err).Msg("Failed to parse verifier_blobs")
			} else {
				verifierBlobs = parsed
			}
		}
	}

	// Pair verifier blobs with receipts (matched by index)
	for i := range receipts {
		if i < len(verifierBlobs) {
			receipts[i].Blob = protocol.ByteSlice(verifierBlobs[i])
		}
	}

	ev := s.lggr.Debug().
		Uint64("destChainSelector", destChainSelector).
		Uint64("sequenceNumber", sequenceNumber).
		Str("sender", sender).
		Str("feeToken", feeToken).
		Str("messageId", hex.EncodeToString(messageID[:])).
		Int("receiptsCount", len(receipts)).
		Int("verifierBlobsCount", len(verifierBlobs)).
		Int("ledger", int(e.Ledger))
	if tokenAmountBeforeFees != nil {
		ev = ev.Str("tokenAmountBeforeFees", tokenAmountBeforeFees.String())
	}
	ev.Msg("Decoded CCIPMessageSent event")

	// Decode the canonical MessageV1 encoding emitted by the OnRamp.
	// This reconstructs the full protocol.Message so that MessageID()
	// (re-encode + keccak256) matches the onchain-computed message ID.
	msg, err := protocol.DecodeMessage(encodedMessage)
	if err != nil {
		return nil, fmt.Errorf("failed to decode encoded_message as MessageV1: %w", err)
	}

	return &protocol.MessageSentEvent{
		MessageID:   protocol.Bytes32(messageID),
		Message:     *msg,
		Receipts:    receipts,
		BlockNumber: uint64(e.Ledger),
		TxHash:      protocol.ByteSlice([]byte(e.TransactionHash)),
	}, nil
}

// parseReceipts decodes Vec<Receipt> from an ScVal vector.
//
// Each Receipt is a map with fields: issuer (Address), dest_gas_limit (u32),
// dest_bytes_overhead (u32), fee_token_amount (i128), extra_args (Bytes).
func parseReceipts(val xdr.ScVal) ([]protocol.ReceiptWithBlob, error) {
	vec, ok := val.GetVec()
	if !ok || vec == nil {
		return nil, fmt.Errorf("receipts is not a vec")
	}

	receipts := make([]protocol.ReceiptWithBlob, 0, len(*vec))
	for _, item := range *vec {
		r, err := parseReceipt(item)
		if err != nil {
			return nil, fmt.Errorf("parse receipt: %w", err)
		}
		receipts = append(receipts, *r)
	}
	return receipts, nil
}

func parseReceipt(val xdr.ScVal) (*protocol.ReceiptWithBlob, error) {
	m, ok := val.GetMap()
	if !ok || m == nil {
		return nil, fmt.Errorf("receipt is not a map")
	}

	r := &protocol.ReceiptWithBlob{}
	for _, entry := range *m {
		key, ok := entry.Key.GetSym()
		if !ok {
			continue
		}
		switch string(key) {
		case "issuer":
			if raw, err := scval.RawBytesFromAddressScVal(entry.Val); err == nil {
				r.Issuer = protocol.UnknownAddress(raw)
			}
		case "dest_gas_limit":
			if u32, ok := entry.Val.GetU32(); ok {
				r.DestGasLimit = uint64(u32)
			}
		case "dest_bytes_overhead":
			if u32, ok := entry.Val.GetU32(); ok {
				r.DestBytesOverhead = uint32(u32)
			}
		case "fee_token_amount":
			if i128, ok := entry.Val.GetI128(); ok {
				hi := big.NewInt(int64(i128.Hi))
				hi.Lsh(hi, 64)
				lo := new(big.Int).SetUint64(uint64(i128.Lo))
				r.FeeTokenAmount = hi.Add(hi, lo)
			}
		case "extra_args":
			if b, ok := entry.Val.GetBytes(); ok {
				r.ExtraArgs = protocol.ByteSlice(b)
			}
		}
	}
	return r, nil
}

// GetBlocksHeaders returns the block headers for the requested ledger sequence numbers.
// Every requested ledger must be returned. In particular, an RPC or decoding
// failure is an error rather than a missing map entry: the finality checker
// rejects incomplete ranges either way, and an explicit error preserves the
// reason instead of disguising an unreadable ledger as a missing block.
func (s *SourceReader) GetBlocksHeaders(ctx context.Context, ledgerNumbers []uint64) (map[uint64]protocol.BlockHeader, error) {
	headers := make(map[uint64]protocol.BlockHeader, len(ledgerNumbers))

	for _, seq := range ledgerNumbers {
		if seq > math.MaxUint32 {
			return nil, fmt.Errorf("block number exceeds uint32 (ledger seq) range: %d", seq)
		}

		req := protocolrpc.GetLedgersRequest{
			StartLedger: uint32(seq),
			Pagination: &protocolrpc.LedgerPaginationOptions{
				Limit: 1,
			},
		}

		resp, err := s.client.GetLedgers(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("failed to get ledger %d: %w", seq, err)
		}
		if len(resp.Ledgers) == 0 {
			return nil, fmt.Errorf("ledger %d not found", seq)
		}
		ledger := resp.Ledgers[0]
		if ledger.Sequence != uint32(seq) {
			return nil, fmt.Errorf("ledger sequence mismatch: requested %d, got %d", seq, ledger.Sequence)
		}

		// getLedgers provides the small LedgerHeaderHistoryEntry separately from
		// the full LedgerCloseMeta. Only the former is needed for finality checks.
		blockHeader, err := buildBlockHeaderFromHistoryEntry(ledger.Hash, ledger.LedgerHeader, ledger.Sequence, ledger.LedgerCloseTime)
		if err != nil {
			return nil, fmt.Errorf("failed to build header for ledger %d: %w", seq, err)
		}
		headers[seq] = blockHeader
	}

	return headers, nil
}

// LatestAndFinalizedBlock returns the latest and finalized ledger headers.
// Stellar does not have re-orgs, so the latest and finalized ledger headers are the same.
func (s *SourceReader) LatestAndFinalizedBlock(ctx context.Context) (latest, finalized *protocol.BlockHeader, err error) {
	latestLedger, err := s.client.GetLatestLedger(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get latest ledger: %w", err)
	}

	header, err := ledgerToBlockHeader(latestLedger)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to build block header: %w", err)
	}
	s.observeLatest(latestLedger.Sequence)

	// Stellar ledgers are finalized on close; latest == finalized.
	return &header, &header, nil
}

// LatestSafeBlock returns nil because Stellar has no "safe" head concept — all
// closed ledgers are immediately final.
func (s *SourceReader) LatestSafeBlock(_ context.Context) (*protocol.BlockHeader, error) {
	return nil, nil
}

// GetRMNCursedSubjects gets the cursed subjects from the RMN Remote contract.
func (s *SourceReader) GetRMNCursedSubjects(ctx context.Context) ([]protocol.Bytes16, error) {
	rmnRemoteClient := rmnremotebindings.NewRmnRemoteClient(s.invoker, s.rmnRemoteAddress)
	cursedSubjects, err := rmnRemoteClient.GetCursedSubjects(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get cursed subjects: %w", err)
	}

	result := make([]protocol.Bytes16, len(cursedSubjects))
	for i, s := range cursedSubjects {
		result[i] = protocol.Bytes16(s)
	}
	return result, nil
}

// toBytes32 normalizes a hex string (with or without 0x prefix) into protocol.Bytes32.
func toBytes32(hexStr string) (protocol.Bytes32, error) {
	if !strings.HasPrefix(hexStr, "0x") {
		hexStr = "0x" + strings.TrimPrefix(hexStr, "0X")
	}

	// Require exactly 64 hex characters (32 bytes): both callers pass 32-byte
	// ledger hashes, so a shorter (odd- or even-length) value is a truncated
	// hash that must surface as an error, not silently zero-tail into a
	// different 32-byte hash (report L-6).
	h := strings.TrimPrefix(hexStr, "0x")
	if len(h) != 64 {
		return protocol.Bytes32{}, fmt.Errorf("hex string must be exactly 64 characters (32 bytes), got %d: %s", len(h), hexStr)
	}

	decoded, err := hex.DecodeString(h)
	if err != nil {
		return protocol.Bytes32{}, fmt.Errorf("decode hex: %w", err)
	}

	var out protocol.Bytes32
	copy(out[:], decoded)
	return out, nil
}

// ledgerToBlockHeader converts a GetLatestLedgerResponse into a protocol.BlockHeader.
func ledgerToBlockHeader(resp protocolrpc.GetLatestLedgerResponse) (protocol.BlockHeader, error) {
	return buildBlockHeader(resp.Hash, resp.LedgerHeader, resp.Sequence, resp.LedgerCloseTime)
}

// buildBlockHeader constructs a BlockHeader from getLatestLedger fields.
// Its headerXdr contains an xdr.LedgerHeader.
func buildBlockHeader(hashHex, headerB64 string, sequence uint32, closeTime int64) (protocol.BlockHeader, error) {
	var hdr xdr.LedgerHeader
	if err := xdr.SafeUnmarshalBase64(headerB64, &hdr); err != nil {
		return protocol.BlockHeader{}, fmt.Errorf("unmarshal ledger header: %w", err)
	}
	return newBlockHeader(hashHex, hdr.PreviousLedgerHash, sequence, closeTime)
}

// buildBlockHeaderFromHistoryEntry constructs a BlockHeader from getLedgers
// fields. Its headerXdr contains an xdr.LedgerHeaderHistoryEntry, not the bare
// LedgerHeader returned by getLatestLedger.
func buildBlockHeaderFromHistoryEntry(hashHex, headerB64 string, sequence uint32, closeTime int64) (protocol.BlockHeader, error) {
	var entry xdr.LedgerHeaderHistoryEntry
	if err := xdr.SafeUnmarshalBase64(headerB64, &entry); err != nil {
		return protocol.BlockHeader{}, fmt.Errorf("unmarshal ledger header history entry: %w", err)
	}
	return newBlockHeader(hashHex, entry.Header.PreviousLedgerHash, sequence, closeTime)
}

func newBlockHeader(hashHex string, previousHash xdr.Hash, sequence uint32, closeTime int64) (protocol.BlockHeader, error) {
	hash, err := toBytes32(hashHex)
	if err != nil {
		return protocol.BlockHeader{}, fmt.Errorf("parse ledger hash: %w", err)
	}

	return protocol.BlockHeader{
		Number:     uint64(sequence),
		Hash:       hash,
		ParentHash: protocol.Bytes32(previousHash),
		Timestamp:  time.Unix(closeTime, 0).UTC(),
	}, nil
}
