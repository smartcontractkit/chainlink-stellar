// Package logpoller polls a Stellar RPC node for contract events.
package logpoller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
)

// RPCClient is the subset of the Stellar RPC client used by the LogPoller.
type RPCClient interface {
	GetEvents(ctx context.Context, req protocolrpc.GetEventsRequest) (protocolrpc.GetEventsResponse, error)
}

var _ services.Service = (*LogPoller)(nil)

// LogPoller is a service that polls for events matching its filters on a fixed
// interval between Start and Close.
type LogPoller struct {
	services.Service
	eng *services.Engine

	getClient    func(context.Context) (RPCClient, error)
	pollInterval time.Duration

	filtersMu sync.RWMutex
	filters   map[string]Filter // keyed by Filter.Name
}

// New returns a LogPoller that has not been started. getClient returns a healthy
// RPC client; it is a function so that the LogPoller is not tied to one node.
func New(lggr logger.Logger, getClient func(context.Context) (RPCClient, error), pollInterval time.Duration) *LogPoller {
	svc, eng := services.NewEngine("LogPoller", lggr)
	lp := &LogPoller{
		Service:      svc,
		eng:          eng,
		getClient:    getClient,
		pollInterval: pollInterval,
		filters:      make(map[string]Filter),
	}
	eng.OnStart(lp.start)
	return lp
}

func (lp *LogPoller) start(context.Context) error {
	lp.eng.GoTick(services.NewTicker(lp.pollInterval), lp.poll)
	return nil
}

// RegisterFilter starts polling for the filter's events from the next tick. A
// filter already registered under the same name is replaced.
func (lp *LogPoller) RegisterFilter(_ context.Context, filter Filter) error {
	if err := filter.validate(); err != nil {
		return fmt.Errorf("invalid filter %q: %w", filter.Name, err)
	}

	lp.filtersMu.Lock()
	defer lp.filtersMu.Unlock()
	lp.filters[filter.Name] = filter
	return nil
}

// UnregisterFilter stops polling for the named filter from the next tick. It
// does nothing if there is no such filter.
func (lp *LogPoller) UnregisterFilter(_ context.Context, name string) error {
	lp.filtersMu.Lock()
	defer lp.filtersMu.Unlock()
	delete(lp.filters, name)
	return nil
}

// registeredFilters returns a copy of the registered filters, so that callers
// can work through them without holding the lock.
func (lp *LogPoller) registeredFilters() []Filter {
	lp.filtersMu.RLock()
	defer lp.filtersMu.RUnlock()
	return slices.Collect(maps.Values(lp.filters))
}

// poll runs once per tick. Polls never overlap: a slow one delays the next.
func (lp *LogPoller) poll(context.Context) {
	for _, filter := range lp.registeredFilters() {
		lp.eng.Debugw("getEvents will be called here",
			"filter", filter.Name, "contractIDs", filter.EventFilter.ContractIDs, "fromLedger", filter.LastLedger+1)
	}
}
