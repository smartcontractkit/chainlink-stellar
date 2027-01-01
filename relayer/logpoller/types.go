package logpoller

import (
	"errors"
	"fmt"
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

// validate reports whether getEvents would accept the filter, and rejects
// filters broad enough to match every contract or every event of a contract.
func (f Filter) validate() error {
	if f.Name == "" {
		return errors.New("name is required")
	}
	if err := f.EventFilter.Valid(); err != nil {
		return err
	}
	if len(f.EventFilter.ContractIDs) == 0 {
		return errors.New("at least one contract ID is required")
	}
	if len(f.EventFilter.Topics) == 0 {
		return errors.New("at least one topic pattern is required")
	}
	for i, topics := range f.EventFilter.Topics {
		if topics[0].ScVal == nil {
			return fmt.Errorf("topic pattern %d: topic 0 must be an exact value, not a wildcard", i+1)
		}
	}
	return nil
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
