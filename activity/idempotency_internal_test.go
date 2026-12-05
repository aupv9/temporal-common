package activity

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A long-running fn must keep its claim alive: without renewal the lease would
// expire mid-execution and a concurrent attempt could run the side effect again.
func TestExecuteIdempotent_LongRunningFn_RenewsClaim(t *testing.T) {
	store := NewInMemoryIdempotencyStore()
	ctx := context.Background()
	const lease = 150 * time.Millisecond

	var stolen atomic.Bool
	err := executeIdempotent(ctx, store, "k", nil, time.Hour, lease, func() error {
		// Run for well over one lease, probing whether another owner can claim.
		deadline := time.Now().Add(4 * lease)
		for time.Now().Before(deadline) {
			if ok, _ := store.Acquire(ctx, "k", "intruder", lease); ok {
				stolen.Store(true)
			}
			time.Sleep(lease / 5)
		}
		return nil
	})

	require.NoError(t, err)
	assert.False(t, stolen.Load(), "claim must be renewed while fn is still running")
}
