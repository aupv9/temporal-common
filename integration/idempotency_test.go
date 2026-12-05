//go:build integration

package integration_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/workflow"

	temporalcommon "github.com/aupv9/temporal-common"
	tcactivity "github.com/aupv9/temporal-common/activity"
)

// redisStore returns a store under a prefix unique to the test and deletes the
// test's keys afterwards.
func redisStore(t *testing.T) (*tcactivity.RedisIdempotencyStore, *redis.Client, string) {
	t.Helper()
	rdb := redisClient(t)
	prefix := uniqueName(t)
	t.Cleanup(func() {
		ctx := context.Background()
		for key := range rdb.Scan(ctx, 0, prefix+":*", 100).Iterator().Vals(ctx) {
			_ = rdb.Del(ctx, key).Err()
		}
	})
	return temporalcommon.NewRedisIdempotencyStore(rdb, prefix), rdb, prefix
}

func TestRedisStore_ClaimsAreOwnerChecked(t *testing.T) {
	store, rdb, prefix := redisStore(t)
	ctx := testCtx(t)
	const key = "payment-1"

	ok, err := store.Acquire(ctx, key, "owner-a", 30*time.Second)
	require.NoError(t, err)
	assert.True(t, ok, "first claim wins")

	ok, err = store.Acquire(ctx, key, "owner-b", 30*time.Second)
	require.NoError(t, err)
	assert.False(t, ok, "second claim loses while the first is held")

	ok, err = store.Extend(ctx, key, "owner-b", time.Minute)
	require.NoError(t, err)
	assert.False(t, ok, "only the holder may extend")
	ok, err = store.Extend(ctx, key, "owner-a", time.Minute)
	require.NoError(t, err)
	assert.True(t, ok)
	ttl, err := rdb.PTTL(ctx, prefix+":idem-claim:"+key).Result()
	require.NoError(t, err)
	assert.Greater(t, ttl, 30*time.Second, "extend sets the new lease")

	require.NoError(t, store.Release(ctx, key, "owner-b"))
	ok, err = store.Acquire(ctx, key, "owner-c", 30*time.Second)
	require.NoError(t, err)
	assert.False(t, ok, "a non-holder's release is a no-op")

	require.NoError(t, store.Release(ctx, key, "owner-a"))
	ok, err = store.Acquire(ctx, key, "owner-c", 30*time.Second)
	require.NoError(t, err)
	assert.True(t, ok, "the claim is free after the holder releases it")
}

func TestRedisStore_LeaseExpires(t *testing.T) {
	store, _, _ := redisStore(t)
	ctx := testCtx(t)

	ok, err := store.Acquire(ctx, "k", "crashed-worker", 300*time.Millisecond)
	require.NoError(t, err)
	require.True(t, ok)

	assert.Eventually(t, func() bool {
		ok, err := store.Acquire(ctx, "k", "next-attempt", time.Second)
		return err == nil && ok
	}, 5*time.Second, 50*time.Millisecond, "a crashed holder's claim must expire")
}

func TestRedisStore_RecordAndCheckWithTTL(t *testing.T) {
	store, rdb, prefix := redisStore(t)
	ctx := testCtx(t)

	_, found, err := store.Check(ctx, "k")
	require.NoError(t, err)
	assert.False(t, found)

	require.NoError(t, store.Record(ctx, "k", []byte(`{"id":"tx-1"}`), time.Hour))
	got, found, err := store.Check(ctx, "k")
	require.NoError(t, err)
	assert.True(t, found)
	assert.JSONEq(t, `{"id":"tx-1"}`, string(got))

	ttl, err := rdb.TTL(ctx, prefix+":idem:k").Result()
	require.NoError(t, err)
	assert.InDelta(t, time.Hour.Seconds(), ttl.Seconds(), 5)
}

// chargeActivities performs a side effect guarded by ExecuteIdempotent.
type chargeActivities struct {
	store   temporalcommon.IdempotencyStore
	charges atomic.Int32
}

func (a *chargeActivities) Charge(ctx context.Context, businessKey string) (string, error) {
	var receipt string
	err := temporalcommon.ExecuteIdempotent(ctx, a.store, businessKey, &receipt, func() error {
		n := a.charges.Add(1)
		time.Sleep(time.Second) // long enough for the other attempt to contend
		receipt = fmt.Sprintf("receipt-%s-%d", businessKey, n)
		return nil
	})
	return receipt, err
}

func chargeWorkflow(ctx workflow.Context, businessKey string) (string, error) {
	ctx = temporalcommon.WithInternalServiceOptions(ctx)
	var a *chargeActivities
	var receipt string
	err := workflow.ExecuteActivity(ctx, a.Charge, businessKey).Get(ctx, &receipt)
	return receipt, err
}

func TestExecuteIdempotent_ConcurrentAttemptsRunOnceWithRedis(t *testing.T) {
	store, _, _ := redisStore(t)
	ctx := testCtx(t)
	acts := &chargeActivities{store: store}
	engine := startEngine(t, temporalcommon.Config{}, func(e *temporalcommon.Engine) {
		e.RegisterWorkflow(chargeWorkflow)
		e.RegisterActivity(acts)
	})

	// Two workflows (e.g. a duplicate request) charge the same business key
	// at the same time.
	const businessKey = "order-42"
	runs := make([]client.WorkflowRun, 2)
	for i := range runs {
		run, err := engine.Client().ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			ID: uniqueName(t), TaskQueue: engine.TaskQueue(),
		}, chargeWorkflow, businessKey)
		require.NoError(t, err)
		runs[i] = run
	}

	receipts := make([]string, len(runs))
	for i, run := range runs {
		require.NoError(t, run.Get(ctx, &receipts[i]))
	}
	assert.Equal(t, int32(1), acts.charges.Load(), "the side effect ran exactly once")
	assert.Equal(t, receipts[0], receipts[1], "both callers get the recorded result")
}
