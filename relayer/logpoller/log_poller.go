// Package logpoller polls a Stellar RPC node for contract events.
package logpoller

import (
	"context"
	"time"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
)

var _ services.Service = (*LogPoller)(nil)

// LogPoller is a service that polls for events matching its filters on a fixed
// interval between Start and Close.
type LogPoller struct {
	services.Service
	eng *services.Engine

	pollInterval time.Duration
	filters      map[string]Filter // keyed by Filter.Name
}

// New returns a LogPoller that has not been started.
func New(lggr logger.Logger, pollInterval time.Duration) *LogPoller {
	svc, eng := services.NewEngine("LogPoller", lggr)
	lp := &LogPoller{
		Service:      svc,
		eng:          eng,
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

// poll runs once per tick. Polls never overlap: a slow one delays the next.
func (lp *LogPoller) poll(context.Context) {
	for _, filter := range lp.filters {
		lp.eng.Debugw("getEvents will be called here",
			"filter", filter.Name, "contractIDs", filter.EventFilter.ContractIDs, "fromLedger", filter.LastLedger+1)
	}
}
