package observability_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/aupv9/temporal-common/observability"
)

func TestZapLogger_LevelsAndFields(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	l := observability.NewZapLogger(zap.New(core))

	l.Debug("polling", "taskQueue", "orders")
	l.Info("started", "workflowID", "wf-1", "attempt", 2)
	l.Warn("slow")
	l.Error("failed", "error", errors.New("boom"))

	entries := logs.AllUntimed()
	require.Len(t, entries, 4)
	for i, want := range []zapcore.Level{zapcore.DebugLevel, zapcore.InfoLevel, zapcore.WarnLevel, zapcore.ErrorLevel} {
		assert.Equal(t, want, entries[i].Level, entries[i].Message)
	}
	assert.Equal(t, map[string]interface{}{"taskQueue": "orders"}, entries[0].ContextMap())
	assert.Equal(t, map[string]interface{}{"workflowID": "wf-1", "attempt": int64(2)}, entries[1].ContextMap())
	assert.Empty(t, entries[2].Context)
	assert.Equal(t, map[string]interface{}{"error": "boom"}, entries[3].ContextMap())
}

// Malformed key-value pairs are kept rather than dropped or panicking.
func TestZapLogger_MalformedKeyvals(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	l := observability.NewZapLogger(zap.New(core))

	l.Info("odd", 42, "value", "dangling")

	assert.Equal(t, map[string]interface{}{"unknown": "value", "extra": "dangling"},
		logs.AllUntimed()[0].ContextMap())
}
