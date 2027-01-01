package logpoller

import (
	"testing"
	"time"

	protocolrpc "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-stellar/bindings/scval"
)

func TestLogPoller_StartClose(t *testing.T) {
	lp := New(logger.Test(t), nil, time.Second)
	require.Error(t, lp.Ready(), "not ready before Start")

	require.NoError(t, lp.Start(t.Context()))
	require.NoError(t, lp.Ready())

	require.NoError(t, lp.Close())
	require.Error(t, lp.Ready(), "not ready after Close")
}

func TestLogPoller_PollsRegisteredFilters(t *testing.T) {
	lggr, logs := logger.TestObserved(t, zapcore.DebugLevel)
	lp := New(lggr, nil, 10*time.Millisecond)
	require.NoError(t, lp.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, lp.Close()) })

	// polls returns how many times the named filter has been polled so far, by
	// counting the lines poll has logged for it.
	polls := func(name string) int {
		field := zapcore.Field{Key: "filter", Type: zapcore.StringType, String: name}
		return logs.FilterMessage("getEvents will be called here").FilterField(field).Len()
	}
	// requirePolledAgain waits until the named filter has been polled twice more,
	// and fails the test if that takes over 5s. Twice, because the first could come
	// from a poll that was already running when this was called. The second can only
	// come from a poll that started afterwards, with the current filters.
	requirePolledAgain := func(name string) {
		t.Helper()
		before := polls(name)
		require.Eventually(t, func() bool { return polls(name) >= before+2 }, 5*time.Second, 5*time.Millisecond)
	}

	require.NoError(t, lp.RegisterFilter(t.Context(), testFilter(t, "a")))
	require.NoError(t, lp.RegisterFilter(t.Context(), testFilter(t, "b")))
	requirePolledAgain("a")
	requirePolledAgain("b")

	require.NoError(t, lp.UnregisterFilter(t.Context(), "a"))
	requirePolledAgain("b") // lets a poll that was already running finish
	stopped := polls("a")
	requirePolledAgain("b")
	require.Equal(t, stopped, polls("a"), "unregistered filter should not be polled")
}

func TestLogPoller_RegisterFilter(t *testing.T) {
	lp := New(logger.Test(t), nil, time.Second)

	filter := testFilter(t, "a")
	require.NoError(t, lp.RegisterFilter(t.Context(), filter))
	require.Equal(t, []Filter{filter}, lp.registeredFilters())

	filter.Retention = time.Hour
	require.NoError(t, lp.RegisterFilter(t.Context(), filter))
	require.Equal(t, []Filter{filter}, lp.registeredFilters(), "same name should replace")

	require.NoError(t, lp.UnregisterFilter(t.Context(), "unknown"))
	require.Len(t, lp.registeredFilters(), 1)

	require.NoError(t, lp.UnregisterFilter(t.Context(), "a"))
	require.Empty(t, lp.registeredFilters())
}

func TestLogPoller_RegisterFilter_Invalid(t *testing.T) {
	wildcard := protocolrpc.WildCardExactOne
	for name, tc := range map[string]struct {
		change  func(*Filter)
		wantErr string
	}{
		"no name":          {func(f *Filter) { f.Name = "" }, "name is required"},
		"no contract":      {func(f *Filter) { f.EventFilter.ContractIDs = nil }, "at least one contract ID"},
		"bad contract":     {func(f *Filter) { f.EventFilter.ContractIDs = []string{"nope"} }, "contract ID 1 invalid"},
		"no topics":        {func(f *Filter) { f.EventFilter.Topics = nil }, "at least one topic pattern"},
		"wildcard topic 0": {func(f *Filter) { f.EventFilter.Topics[0][0] = protocolrpc.SegmentFilter{Wildcard: &wildcard} }, "topic 0 must be an exact value"},
	} {
		t.Run(name, func(t *testing.T) {
			lp := New(logger.Test(t), nil, time.Second)
			filter := testFilter(t, "a")
			tc.change(&filter)
			require.ErrorContains(t, lp.RegisterFilter(t.Context(), filter), tc.wantErr)
			require.Empty(t, lp.registeredFilters())
		})
	}
}

// testFilter returns a valid filter for "transfer" events.
func testFilter(t *testing.T, name string) Filter {
	t.Helper()
	contractID, err := strkey.Encode(strkey.VersionByteContract, make([]byte, 32))
	require.NoError(t, err)
	transfer, err := scval.SymbolToScValView("transfer")
	require.NoError(t, err)
	anyMore := protocolrpc.WildCardZeroOrMore
	return Filter{
		Name: name,
		EventFilter: protocolrpc.EventFilter{
			ContractIDs: []string{contractID},
			Topics:      []protocolrpc.TopicFilter{{{ScVal: transfer}, {Wildcard: &anyMore}}},
		},
	}
}
