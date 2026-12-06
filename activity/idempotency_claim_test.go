package activity_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"

	"github.com/aupv9/temporal-common/activity"
)

// storeUnderTest pairs a store with a way to advance its clock, so the same
// contract runs against the in-memory store (real time) and Redis (miniredis).
type storeUnderTest struct {
	name    string
	store   activity.IdempotencyStore
	advance func(d time.Duration)
}

func stores(t *testing.T) []storeUnderTest {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return []storeUnderTest{
		{"memory", activity.NewInMemoryIdempotencyStore(), time.Sleep},
		{"redis", activity.NewRedisIdempotencyStore(rdb, "test"), mr.FastForward},
	}
}

// ---------------------------------------------------------------------------
// Store contract
// ---------------------------------------------------------------------------

func TestStoreContract_ClaimIsExclusiveAndOwnerScoped(t *testing.T) {
	ctx := context.Background()
	for _, s := range stores(t) {
		t.Run(s.name, func(t *testing.T) {
			ok, err := s.store.Acquire(ctx, "k", "owner-a", time.Second)
			require.NoError(t, err)
			require.True(t, ok, "first claim must succeed")

			ok, err = s.store.Acquire(ctx, "k", "owner-b", time.Second)
			require.NoError(t, err)
			assert.False(t, ok, "second owner must not claim a held key")

			// A non-owner can neither extend nor release the claim.
			ok, err = s.store.Extend(ctx, "k", "owner-b", time.Second)
			require.NoError(t, err)
			assert.False(t, ok)
			require.NoError(t, s.store.Release(ctx, "k", "owner-b"))
			ok, _ = s.store.Acquire(ctx, "k", "owner-b", time.Second)
			assert.False(t, ok, "release by a non-owner must be ignored")

			// The owner can extend and release.
			ok, err = s.store.Extend(ctx, "k", "owner-a", time.Second)
			require.NoError(t, err)
			assert.True(t, ok)
			require.NoError(t, s.store.Release(ctx, "k", "owner-a"))
			ok, _ = s.store.Acquire(ctx, "k", "owner-b", time.Second)
			assert.True(t, ok, "released key must be claimable")
		})
	}
}

func TestStoreContract_ExpiredClaimCanBeTakenOver(t *testing.T) {
	ctx := context.Background()
	for _, s := range stores(t) {
		t.Run(s.name, func(t *testing.T) {
			ok, _ := s.store.Acquire(ctx, "k", "crashed-worker", 50*time.Millisecond)
			require.True(t, ok)

			s.advance(100 * time.Millisecond)

			ok, err := s.store.Acquire(ctx, "k", "new-worker", time.Second)
			require.NoError(t, err)
			assert.True(t, ok, "an expired claim must not block the key forever")
			ok, _ = s.store.Extend(ctx, "k", "crashed-worker", time.Second)
			assert.False(t, ok, "the old owner must not be able to renew a lost claim")
		})
	}
}

func TestStoreContract_RecordAndCheck(t *testing.T) {
	ctx := context.Background()
	for _, s := range stores(t) {
		t.Run(s.name, func(t *testing.T) {
			_, found, err := s.store.Check(ctx, "k")
			require.NoError(t, err)
			assert.False(t, found)

			require.NoError(t, s.store.Record(ctx, "k", []byte(`"v"`), time.Minute))
			data, found, err := s.store.Check(ctx, "k")
			require.NoError(t, err)
			assert.True(t, found)
			assert.Equal(t, `"v"`, string(data))
		})
	}
}

// ---------------------------------------------------------------------------
// ExecuteIdempotent failure scenarios
// ---------------------------------------------------------------------------

func TestExecuteIdempotent_ConcurrentAttempts_ExecuteOnce(t *testing.T) {
	// Two workers running the same activity at once (e.g. after a heartbeat
	// timeout) must not both perform the side effect.
	for _, s := range stores(t) {
		t.Run(s.name, func(t *testing.T) {
			var executions atomic.Int32
			var wg sync.WaitGroup
			results := make([]string, 8)
			errs := make([]error, 8)

			for i := range results {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					errs[i] = activity.ExecuteIdempotent(context.Background(), s.store, "shared-key", &results[i], func() error {
						executions.Add(1)
						time.Sleep(50 * time.Millisecond) // hold the claim while others arrive
						results[i] = "done"
						return nil
					})
				}(i)
			}
			wg.Wait()

			assert.Equal(t, int32(1), executions.Load(), "side effect must run exactly once")
			for i := range results {
				require.NoError(t, errs[i])
				assert.Equal(t, "done", results[i], "every caller must get the recorded result")
			}
		})
	}
}

func TestExecuteIdempotent_FnError_ReleasesClaimForNextRetry(t *testing.T) {
	store := activity.NewInMemoryIdempotencyStore()
	ctx := context.Background()

	err := activity.ExecuteIdempotent(ctx, store, "k", nil, func() error { return errors.New("transient") })
	require.Error(t, err)

	// The next retry must run immediately, not wait for the claim to expire.
	start := time.Now()
	calls := 0
	err = activity.ExecuteIdempotent(ctx, store, "k", nil, func() error { calls++; return nil })
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.Less(t, time.Since(start), time.Second, "claim must have been released")
}

func TestExecuteIdempotent_CrashedHolder_TakesOverAfterLeaseExpiry(t *testing.T) {
	store := activity.NewInMemoryIdempotencyStore()
	ctx := context.Background()
	// A worker claimed the key and crashed without recording or releasing.
	ok, _ := store.Acquire(ctx, "k", "crashed-worker", 300*time.Millisecond)
	require.True(t, ok)

	calls := 0
	err := activity.ExecuteIdempotent(ctx, store, "k", nil, func() error { calls++; return nil })

	require.NoError(t, err)
	assert.Equal(t, 1, calls, "after the crashed worker's lease expires the retry must execute")
}

func TestExecuteIdempotent_HolderStillRunning_RetryableInProgressError(t *testing.T) {
	store := activity.NewInMemoryIdempotencyStore()
	ok, _ := store.Acquire(context.Background(), "k", "other-worker", time.Hour)
	require.True(t, ok)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	calls := 0
	err := activity.ExecuteIdempotent(ctx, store, "k", nil, func() error { calls++; return nil })

	require.Error(t, err)
	assert.Equal(t, 0, calls)
	var appErr *temporal.ApplicationError
	require.True(t, errors.As(err, &appErr))
	assert.Equal(t, activity.ErrTypeIdempotencyInProgress, appErr.Type())
	assert.False(t, appErr.NonRetryable(), "in-progress must be retried later")
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestExecuteIdempotent_HolderFinishesWhileWaiting_ReturnsItsResult(t *testing.T) {
	store := activity.NewInMemoryIdempotencyStore()
	ctx := context.Background()
	ok, _ := store.Acquire(ctx, "k", "other-worker", time.Hour)
	require.True(t, ok)

	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = store.Record(ctx, "k", []byte(`"from-other-worker"`), time.Hour)
		_ = store.Release(ctx, "k", "other-worker")
	}()

	var result string
	calls := 0
	err := activity.ExecuteIdempotent(ctx, store, "k", &result, func() error { calls++; return nil })

	require.NoError(t, err)
	assert.Equal(t, 0, calls, "waiting attempt must reuse the other worker's result")
	assert.Equal(t, "from-other-worker", result)
}

func TestExecuteIdempotent_RecordFailure_StillSucceeds(t *testing.T) {
	// The side effect already happened: failing the activity now would make
	// Temporal retry it and execute the side effect a second time.
	store := &recordFailsStore{InMemoryIdempotencyStore: activity.NewInMemoryIdempotencyStore()}
	calls := 0
	err := activity.ExecuteIdempotent(context.Background(), store, "k", nil, func() error { calls++; return nil })

	require.NoError(t, err)
	assert.Equal(t, 1, calls)
}

type recordFailsStore struct {
	*activity.InMemoryIdempotencyStore
}

func (r *recordFailsStore) Record(context.Context, string, []byte, time.Duration) error {
	return errConnRefused
}

func TestExecuteIdempotent_AcquireFailure_FailsClosedAndRetryable(t *testing.T) {
	store := &acquireFailsStore{InMemoryIdempotencyStore: activity.NewInMemoryIdempotencyStore()}
	calls := 0
	err := activity.ExecuteIdempotent(context.Background(), store, "k", nil, func() error { calls++; return nil })

	require.Error(t, err)
	assert.Equal(t, 0, calls)
	var appErr *temporal.ApplicationError
	require.True(t, errors.As(err, &appErr))
	assert.Equal(t, activity.ErrTypeIdempotencyUnavailable, appErr.Type())
	assert.False(t, appErr.NonRetryable())
	assert.ErrorIs(t, err, errConnRefused)
}

type acquireFailsStore struct {
	*activity.InMemoryIdempotencyStore
}

func (a *acquireFailsStore) Acquire(context.Context, string, string, time.Duration) (bool, error) {
	return false, errConnRefused
}

func TestExecuteIdempotent_CorruptRecordedResult_NonRetryable(t *testing.T) {
	store := activity.NewInMemoryIdempotencyStore()
	ctx := context.Background()
	require.NoError(t, store.Record(ctx, "k", []byte(`{"not":"a string"}`), time.Hour))

	var result string
	calls := 0
	err := activity.ExecuteIdempotent(ctx, store, "k", &result, func() error { calls++; return nil })

	require.Error(t, err)
	assert.Equal(t, 0, calls, "must not re-execute a side effect that may already have happened")
	var appErr *temporal.ApplicationError
	require.True(t, errors.As(err, &appErr))
	assert.Equal(t, activity.ErrTypeIdempotencyCorruptResult, appErr.Type())
	assert.True(t, appErr.NonRetryable())
}
