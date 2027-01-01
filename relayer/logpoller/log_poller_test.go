package logpoller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
)

func TestLogPoller_StartClose(t *testing.T) {
	lp := New(logger.Test(t), time.Second)
	require.Error(t, lp.Ready(), "not ready before Start")

	require.NoError(t, lp.Start(t.Context()))
	require.NoError(t, lp.Ready())

	require.NoError(t, lp.Close())
	require.Error(t, lp.Ready(), "not ready after Close")
}

func TestLogPoller_PollsEveryFilter(t *testing.T) {
	lggr, logs := logger.TestObserved(t, zapcore.DebugLevel)
	lp := New(lggr, 10*time.Millisecond)
	lp.filters["a"] = Filter{Name: "a"}
	lp.filters["b"] = Filter{Name: "b"}

	require.NoError(t, lp.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, lp.Close()) })

	for _, name := range []string{"a", "b"} {
		require.Eventually(t, func() bool {
			polls := logs.FilterMessage("getEvents will be called here").FilterField(zapcore.Field{Key: "filter", Type: zapcore.StringType, String: name})
			return polls.Len() >= 2
		}, 5*time.Second, 5*time.Millisecond, "filter %q should be polled on every tick", name)
	}
}
