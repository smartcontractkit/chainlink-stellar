package ccvsourcereader

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
)

// metadataSkippingRPCClient delegates ordinary calls to the capped SDK client,
// but reads ledger heads and headers with a streaming JSON decoder. Stellar RPC
// always includes the complete LedgerCloseMeta in getLatestLedger and
// getLedgers responses. The source reader only needs headerXdr, so retaining or
// buffering metadataXdr would make an otherwise readable header unavailable
// whenever the metadata crosses the normal HTTP response cap.
type metadataSkippingRPCClient struct {
	RPCClient
	url        string
	httpClient *http.Client
	maxBytes   int64
}

var _ RPCClient = (*metadataSkippingRPCClient)(nil)

const (
	jsonRPCID              = 1
	defaultLedgerPageLimit = 50
	maxLedgerPageLimit     = 200
)

// NewMetadataSkippingRPCClient wraps base with metadata-independent ledger
// head/header reads. base serves every other RPC method. The two overridden
// methods return responses with LedgerMetadata empty; callers that need ledger
// metadata must use base directly.
//
// maxResponseBytes applies to all response bytes except the contents of
// metadataXdr/metadataJson. Metadata is validated and discarded while streaming,
// so neither a large ledger nor a hostile endpoint can force a whole-body
// allocation through these methods.
func NewMetadataSkippingRPCClient(
	base RPCClient,
	rpcURL string,
	timeout time.Duration,
	maxResponseBytes int64,
) (RPCClient, error) {
	if base == nil {
		return nil, fmt.Errorf("base rpc client is required")
	}
	if rpcURL == "" {
		return nil, fmt.Errorf("rpc url is required")
	}
	if timeout <= 0 {
		return nil, fmt.Errorf("rpc timeout must be positive")
	}
	if maxResponseBytes <= 0 {
		return nil, fmt.Errorf("maximum retained response bytes must be positive")
	}
	return &metadataSkippingRPCClient{
		RPCClient: base,
		url:       rpcURL,
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: http.DefaultTransport,
		},
		maxBytes: maxResponseBytes,
	}, nil
}

func (c *metadataSkippingRPCClient) GetLatestLedger(ctx context.Context) (protocolrpc.GetLatestLedgerResponse, error) {
	var result protocolrpc.GetLatestLedgerResponse
	err := c.call(ctx, protocolrpc.GetLatestLedgerMethodName, nil, func(s *jsonStream) error {
		var err error
		result, err = parseLatestLedgerResult(s)
		return err
	})
	if err != nil {
		return protocolrpc.GetLatestLedgerResponse{}, err
	}
	return result, nil
}

func (c *metadataSkippingRPCClient) GetLedgers(
	ctx context.Context,
	req protocolrpc.GetLedgersRequest,
) (protocolrpc.GetLedgersResponse, error) {
	// Stellar RPC defaults to 50 ledgers and currently accepts at most 200.
	// Enforce the requested limit while decoding too: a hostile endpoint could
	// otherwise turn millions of tiny objects within the byte cap into a much
	// larger []LedgerInfo allocation.
	if req.Format == protocolrpc.FormatJSON {
		return protocolrpc.GetLedgersResponse{}, fmt.Errorf("JSON header format is not supported by the metadata-skipping RPC client")
	}

	maxLedgers := defaultLedgerPageLimit
	if req.Pagination != nil && req.Pagination.Limit > 0 {
		if req.Pagination.Limit > maxLedgerPageLimit {
			return protocolrpc.GetLedgersResponse{}, fmt.Errorf("requested ledger limit %d exceeds Stellar RPC maximum %d", req.Pagination.Limit, maxLedgerPageLimit)
		}
		maxLedgers = int(req.Pagination.Limit)
	}

	var result protocolrpc.GetLedgersResponse
	err := c.call(ctx, protocolrpc.GetLedgersMethodName, req, func(s *jsonStream) error {
		var err error
		result, err = parseLedgersResult(s, maxLedgers)
		return err
	})
	if err != nil {
		return protocolrpc.GetLedgersResponse{}, err
	}
	return result, nil
}

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type jsonRPCError struct {
	Code    int64
	Message string
}

func (e *jsonRPCError) Error() string {
	return fmt.Sprintf("JSON-RPC error %d: %s", e.Code, e.Message)
}

func (c *metadataSkippingRPCClient) call(
	ctx context.Context,
	method string,
	params any,
	parseResult func(*jsonStream) error,
) error {
	requestBody, err := json.Marshal(jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      jsonRPCID,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return fmt.Errorf("marshal %s request: %w", method, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(requestBody))
	if err != nil {
		return fmt.Errorf("create %s request: %w", method, err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s request failed: %w", method, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s request returned HTTP status %s", method, resp.Status)
	}

	s := newJSONStream(resp.Body, c.maxBytes)
	if err := s.expect('{'); err != nil {
		return fmt.Errorf("decode %s response: %w", method, err)
	}

	var (
		rpcErr      *jsonRPCError
		resultSeen  bool
		versionSeen bool
		idSeen      bool
	)
	first := true
	for {
		key, done, err := s.nextObjectKey(first)
		if err != nil {
			return fmt.Errorf("decode %s response: %w", method, err)
		}
		if done {
			break
		}
		first = false

		switch key {
		case "jsonrpc":
			version, err := s.readString(maxJSONNameBytes)
			if err != nil {
				return fmt.Errorf("decode %s jsonrpc version: %w", method, err)
			}
			versionSeen = true
			if version != "2.0" {
				return fmt.Errorf("decode %s response: unsupported JSON-RPC version %q", method, version)
			}
		case "id":
			id, err := s.readUint32()
			if err != nil {
				return fmt.Errorf("decode %s response id: %w", method, err)
			}
			idSeen = true
			if id != jsonRPCID {
				return fmt.Errorf("decode %s response: got JSON-RPC id %d, want %d", method, id, jsonRPCID)
			}
		case "result":
			resultSeen = true
			if err := parseResult(s); err != nil {
				return fmt.Errorf("decode %s result: %w", method, err)
			}
		case "error":
			rpcErr, err = parseJSONRPCError(s)
			if err != nil {
				return fmt.Errorf("decode %s error: %w", method, err)
			}
		default:
			if err := s.skipValue(0); err != nil {
				return fmt.Errorf("decode %s response field %q: %w", method, key, err)
			}
		}
	}
	if err := s.finish(); err != nil {
		return fmt.Errorf("decode %s response: %w", method, err)
	}
	if !versionSeen {
		return fmt.Errorf("decode %s response: missing JSON-RPC version", method)
	}
	if !idSeen {
		return fmt.Errorf("decode %s response: missing JSON-RPC id", method)
	}
	if rpcErr != nil {
		return fmt.Errorf("%s failed: %w", method, rpcErr)
	}
	if !resultSeen {
		return fmt.Errorf("decode %s response: missing result", method)
	}
	return nil
}

func parseJSONRPCError(s *jsonStream) (*jsonRPCError, error) {
	if b, err := s.peek(); err != nil {
		return nil, err
	} else if b == 'n' {
		if err := s.expectLiteral("null"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if err := s.expect('{'); err != nil {
		return nil, err
	}
	result := &jsonRPCError{}
	first := true
	for {
		key, done, err := s.nextObjectKey(first)
		if err != nil {
			return nil, err
		}
		if done {
			return result, nil
		}
		first = false
		switch key {
		case "code":
			result.Code, err = s.readInt64()
		case "message":
			result.Message, err = s.readString(maxJSONStringBytes)
		default:
			err = s.skipValue(0)
		}
		if err != nil {
			return nil, fmt.Errorf("field %q: %w", key, err)
		}
	}
}

func parseLatestLedgerResult(s *jsonStream) (protocolrpc.GetLatestLedgerResponse, error) {
	var result protocolrpc.GetLatestLedgerResponse
	if err := s.expect('{'); err != nil {
		return result, err
	}
	first := true
	for {
		key, done, err := s.nextObjectKey(first)
		if err != nil {
			return result, err
		}
		if done {
			return result, nil
		}
		first = false

		switch key {
		case "id":
			result.Hash, err = s.readString(maxJSONStringBytes)
		case "protocolVersion":
			result.ProtocolVersion, err = s.readUint32()
		case "sequence":
			result.Sequence, err = s.readUint32()
		case "closeTime":
			result.LedgerCloseTime, err = s.readStringInt64()
		case "headerXdr":
			result.LedgerHeader, err = s.readString(maxJSONStringBytes)
		case "metadataXdr", "metadataJson":
			err = s.skipMetadata()
		default:
			err = s.skipValue(0)
		}
		if err != nil {
			return result, fmt.Errorf("field %q: %w", key, err)
		}
	}
}

func parseLedgersResult(s *jsonStream, maxLedgers int) (protocolrpc.GetLedgersResponse, error) {
	var result protocolrpc.GetLedgersResponse
	if err := s.expect('{'); err != nil {
		return result, err
	}
	first := true
	for {
		key, done, err := s.nextObjectKey(first)
		if err != nil {
			return result, err
		}
		if done {
			return result, nil
		}
		first = false

		switch key {
		case "ledgers":
			result.Ledgers, err = parseLedgerInfos(s, maxLedgers)
		case "latestLedger":
			result.LatestLedger, err = s.readUint32()
		case "latestLedgerCloseTime":
			result.LatestLedgerCloseTime, err = s.readInt64()
		case "oldestLedger":
			result.OldestLedger, err = s.readUint32()
		case "oldestLedgerCloseTime":
			result.OldestLedgerCloseTime, err = s.readInt64()
		case "cursor":
			result.Cursor, err = s.readString(maxJSONStringBytes)
		default:
			err = s.skipValue(0)
		}
		if err != nil {
			return result, fmt.Errorf("field %q: %w", key, err)
		}
	}
}

func parseLedgerInfos(s *jsonStream, maxLedgers int) ([]protocolrpc.LedgerInfo, error) {
	if b, err := s.peek(); err != nil {
		return nil, err
	} else if b == 'n' {
		if err := s.expectLiteral("null"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if err := s.expect('['); err != nil {
		return nil, err
	}
	var result []protocolrpc.LedgerInfo
	first := true
	for {
		ok, err := s.nextArrayElement(first)
		if err != nil {
			return nil, err
		}
		if !ok {
			return result, nil
		}
		if len(result) >= maxLedgers {
			return nil, fmt.Errorf("ledger count exceeds requested page limit %d", maxLedgers)
		}
		first = false
		ledger, err := parseLedgerInfo(s)
		if err != nil {
			return nil, fmt.Errorf("ledger %d: %w", len(result), err)
		}
		result = append(result, ledger)
	}
}

func parseLedgerInfo(s *jsonStream) (protocolrpc.LedgerInfo, error) {
	var result protocolrpc.LedgerInfo
	if err := s.expect('{'); err != nil {
		return result, err
	}
	first := true
	for {
		key, done, err := s.nextObjectKey(first)
		if err != nil {
			return result, err
		}
		if done {
			return result, nil
		}
		first = false

		switch key {
		case "hash":
			result.Hash, err = s.readString(maxJSONStringBytes)
		case "sequence":
			result.Sequence, err = s.readUint32()
		case "ledgerCloseTime":
			result.LedgerCloseTime, err = s.readStringInt64()
		case "headerXdr":
			result.LedgerHeader, err = s.readString(maxJSONStringBytes)
		case "metadataXdr", "metadataJson":
			err = s.skipMetadata()
		default:
			err = s.skipValue(0)
		}
		if err != nil {
			return result, fmt.Errorf("field %q: %w", key, err)
		}
	}
}
