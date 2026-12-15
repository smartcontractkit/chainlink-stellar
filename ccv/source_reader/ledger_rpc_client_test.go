package ccvsourcereader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/xdr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/rs/zerolog"
	"github.com/smartcontractkit/chainlink-stellar/relayer/mocks"
)

const testLedgerHash = "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"

func makeLedgerHeader(t *testing.T, sequence uint32, previous xdr.Hash) string {
	t.Helper()
	header, err := xdr.MarshalBase64(xdr.LedgerHeader{
		LedgerVersion:      22,
		LedgerSeq:          xdr.Uint32(sequence),
		PreviousLedgerHash: previous,
	})
	require.NoError(t, err)
	return header
}

func makeLedgerHeaderHistoryEntry(t *testing.T, sequence uint32, previous xdr.Hash) string {
	t.Helper()
	entry, err := xdr.MarshalBase64(xdr.LedgerHeaderHistoryEntry{
		Header: xdr.LedgerHeader{
			LedgerVersion:      22,
			LedgerSeq:          xdr.Uint32(sequence),
			PreviousLedgerHash: previous,
		},
	})
	require.NoError(t, err)
	return entry
}

func newTestMetadataSkippingClient(t *testing.T, url string, maxBytes int64) RPCClient {
	t.Helper()
	base := mocks.NewMockRPCClient(t)
	client, err := NewMetadataSkippingRPCClient(base, url, 30*time.Second, maxBytes)
	require.NoError(t, err)
	return client
}

func newMethodServer(t *testing.T, method, responseBody string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request jsonRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if request.Method != method {
			http.Error(w, fmt.Sprintf("method = %q, want %q", request.Method, method), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// Set the length explicitly: the old transport rejected this response
		// before reading a byte when the metadata pushed it over the cap.
		w.Header().Set("Content-Length", strconv.Itoa(len(responseBody)))
		_, _ = w.Write([]byte(responseBody))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestLatestAndFinalizedBlockIgnoresMetadataLargerThanRPCCap(t *testing.T) {
	const maxResponseBytes = 32 << 20
	previous := xdr.Hash{0xaa, 0xbb, 0xcc}
	header := makeLedgerHeader(t, 12345, previous)
	// Metadata precedes the header to prove that the decoder can discard an
	// arbitrary-size value and continue with later fields.
	body := `{"jsonrpc":"2.0","id":1,"result":{"metadataXdr":"` +
		strings.Repeat("A", maxResponseBytes+1) +
		`","id":"` + testLedgerHash + `","protocolVersion":22,"sequence":12345,` +
		`"closeTime":"1704067200","headerXdr":"` + header + `"}}`
	server := newMethodServer(t, protocolrpc.GetLatestLedgerMethodName, body)

	client := newTestMetadataSkippingClient(t, server.URL, maxResponseBytes)
	lggr := zerolog.Nop()
	reader, err := NewSourceReaderWithClient(client, nil, "CADDR", "transfer", "RMNREMOTE", &lggr)
	require.NoError(t, err)

	latest, finalized, err := reader.LatestAndFinalizedBlock(context.Background())
	require.NoError(t, err)
	require.NotNil(t, latest)
	assert.Equal(t, uint64(12345), latest.Number)
	assert.Equal(t, previous[:], latest.ParentHash[:])
	assert.Equal(t, latest, finalized)
	assert.Equal(t, uint32(12345), reader.latestSeen.Load())
}

func TestGetBlocksHeadersIgnoresMetadataLargerThanRetainedResponseCap(t *testing.T) {
	const maxResponseBytes = 64 << 10
	previous := xdr.Hash{0x01, 0x02, 0x03}
	header := makeLedgerHeaderHistoryEntry(t, 100, previous)
	body := `{"jsonrpc":"2.0","id":1,"result":{"ledgers":[{` +
		`"metadataXdr":"` + strings.Repeat("A", 256<<10) + `",` +
		`"hash":"` + testLedgerHash + `","sequence":100,"ledgerCloseTime":"1704067200",` +
		`"headerXdr":"` + header + `"}],` +
		`"latestLedger":100,"latestLedgerCloseTime":1704067200,` +
		`"oldestLedger":1,"oldestLedgerCloseTime":1704060000,"cursor":"100"}}`
	server := newMethodServer(t, protocolrpc.GetLedgersMethodName, body)

	client := newTestMetadataSkippingClient(t, server.URL, maxResponseBytes)
	lggr := zerolog.Nop()
	reader, err := NewSourceReaderWithClient(client, nil, "CADDR", "transfer", "RMNREMOTE", &lggr)
	require.NoError(t, err)

	headers, err := reader.GetBlocksHeaders(context.Background(), []uint64{100})
	require.NoError(t, err)
	require.Len(t, headers, 1)
	assert.Equal(t, uint64(100), headers[100].Number)
	assert.Equal(t, previous, xdr.Hash(headers[100].ParentHash))
}

func TestMetadataSkippingClientRejectsOversizedNonMetadata(t *testing.T) {
	const maxResponseBytes = 64 << 10
	body := `{"jsonrpc":"2.0","id":1,"result":{"padding":"` +
		strings.Repeat("A", maxResponseBytes+1) + `","sequence":12345}}`
	server := newMethodServer(t, protocolrpc.GetLatestLedgerMethodName, body)
	client := newTestMetadataSkippingClient(t, server.URL, maxResponseBytes)

	_, err := client.GetLatestLedger(context.Background())
	require.Error(t, err)
	var maxBytesErr *http.MaxBytesError
	require.True(t, errors.As(err, &maxBytesErr), "error = %v", err)
	assert.EqualValues(t, maxResponseBytes, maxBytesErr.Limit)
}

func TestMetadataSkippingClientReturnsJSONRPCError(t *testing.T) {
	body := `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"ledger unavailable",` +
		`"data":{"diagnostic":"not retained"}}}`
	server := newMethodServer(t, protocolrpc.GetLatestLedgerMethodName, body)
	client := newTestMetadataSkippingClient(t, server.URL, 64<<10)

	_, err := client.GetLatestLedger(context.Background())
	require.ErrorContains(t, err, "getLatestLedger failed")
	require.ErrorContains(t, err, "JSON-RPC error -32603: ledger unavailable")
}

func TestMetadataSkippingClientDelegatesOtherMethods(t *testing.T) {
	base := mocks.NewMockRPCClient(t)
	base.On("GetHealth", mock.Anything).Return(protocolrpc.GetHealthResponse{LatestLedger: 123}, nil).Once()
	client, err := NewMetadataSkippingRPCClient(base, "http://unused.invalid", time.Second, 64<<10)
	require.NoError(t, err)

	health, err := client.GetHealth(context.Background())
	require.NoError(t, err)
	assert.Equal(t, uint32(123), health.LatestLedger)
}

func TestParseLatestLedgerStreamsNestedJSONMetadata(t *testing.T) {
	previous := xdr.Hash{0x04, 0x05}
	header := makeLedgerHeader(t, 77, previous)
	// One-byte reads exercise every token boundary. The nested metadata contains
	// escaped strings and a value larger than the retained-response budget.
	body := `{"metadataJson":{"events":[{"value":"` + strings.Repeat("A", 128<<10) +
		`","escaped":"quote: \" slash: \\ unicode:  "}],"nested":[true,false,null,1.25e2]},` +
		`"sequence":77,"closeTime":"1704067200","id":"` + testLedgerHash +
		`","protocolVersion":22,"headerXdr":"` + header + `"}`
	s := newJSONStream(iotest.OneByteReader(strings.NewReader(body)), 64<<10)

	result, err := parseLatestLedgerResult(s)
	require.NoError(t, err)
	require.NoError(t, s.finish())
	assert.Equal(t, uint32(77), result.Sequence)
	assert.Equal(t, int64(1704067200), result.LedgerCloseTime)
	assert.Equal(t, header, result.LedgerHeader)
	assert.Empty(t, result.LedgerMetadata)
}

func TestParseLatestLedgerRejectsMalformedMetadata(t *testing.T) {
	s := newJSONStream(strings.NewReader(`{"metadataXdr":"abc\q","sequence":77}`), 64<<10)
	_, err := parseLatestLedgerResult(s)
	require.ErrorContains(t, err, "invalid escape")
}

func TestMetadataSkippingClientRejectsMoreLedgersThanRequested(t *testing.T) {
	body := `{"jsonrpc":"2.0","id":1,"result":{"ledgers":[{},{}]}}`
	server := newMethodServer(t, protocolrpc.GetLedgersMethodName, body)
	client := newTestMetadataSkippingClient(t, server.URL, 64<<10)

	_, err := client.GetLedgers(context.Background(), protocolrpc.GetLedgersRequest{
		StartLedger: 100,
		Pagination:  &protocolrpc.LedgerPaginationOptions{Limit: 1},
	})
	require.ErrorContains(t, err, "ledger count exceeds requested page limit 1")
}

func TestMetadataSkippingClientRejectsExcessiveRequestedPageLimit(t *testing.T) {
	client := newTestMetadataSkippingClient(t, "http://unused.invalid", 64<<10)
	_, err := client.GetLedgers(context.Background(), protocolrpc.GetLedgersRequest{
		StartLedger: 100,
		Pagination:  &protocolrpc.LedgerPaginationOptions{Limit: maxLedgerPageLimit + 1},
	})
	require.ErrorContains(t, err, "exceeds Stellar RPC maximum 200")
}

func TestMetadataSkippingClientValidatesResponseID(t *testing.T) {
	for _, test := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "missing",
			body: `{"jsonrpc":"2.0","result":{}}`,
			want: "missing JSON-RPC id",
		},
		{
			name: "mismatched",
			body: `{"jsonrpc":"2.0","id":2,"result":{}}`,
			want: "got JSON-RPC id 2, want 1",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newMethodServer(t, protocolrpc.GetLatestLedgerMethodName, test.body)
			client := newTestMetadataSkippingClient(t, server.URL, 64<<10)
			_, err := client.GetLatestLedger(context.Background())
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestNewMetadataSkippingRPCClientValidation(t *testing.T) {
	base := mocks.NewMockRPCClient(t)
	for _, test := range []struct {
		name    string
		base    RPCClient
		url     string
		timeout time.Duration
		max     int64
	}{
		{name: "nil base", url: "http://localhost", timeout: time.Second, max: 1},
		{name: "empty URL", base: base, timeout: time.Second, max: 1},
		{name: "zero timeout", base: base, url: "http://localhost", max: 1},
		{name: "zero cap", base: base, url: "http://localhost", timeout: time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, err := NewMetadataSkippingRPCClient(test.base, test.url, test.timeout, test.max)
			require.Error(t, err)
			assert.Nil(t, client)
		})
	}
}
