package logpoller

import (
	"time"

	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
)

// Filter selects the events to poll for.
type Filter struct {
	// Name uniquely identifies the filter.
	Name string
	// EventFilter is sent to getEvents unchanged. An event matches if it comes from
	// any of the contracts and matches any of the topic patterns. Topic 0 is
	// normally the event name.
	EventFilter protocolrpc.EventFilter
	// Retention is how long matching logs are kept.
	Retention time.Duration

	// LastLedger is the last ledger fully polled for this filter. It is
	// maintained by the LogPoller, not by whoever registers the filter.
	LastLedger uint32
}

// Log is one contract event that matched a filter.
type Log struct {
	// EventID is Stellar's ID for the event. IDs sort in the order events were emitted.
	EventID    string
	ContractID string
	// Topics and Value are XDR-encoded ScVals.
	Topics [][]byte
	Value  []byte

	TxHash         string
	Ledger         uint32
	LedgerClosedAt time.Time
}
