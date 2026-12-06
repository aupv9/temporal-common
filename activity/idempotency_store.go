package activity

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	sdkactivity "go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
)

// IdempotencyStore deduplicates activity executions across retries and across
// concurrent attempts of the same activity.
//
// Every activity that calls external services MUST go through ExecuteIdempotent,
// which uses the store to (1) return a previously recorded result instead of
// executing again and (2) make sure only one execution per key runs at a time.
//
// Implementations must be safe for concurrent use, and Acquire must be atomic
// across all workers sharing the store.
type IdempotencyStore interface {
	// Check returns the previously recorded result for key, if any.
	// found=false means the activity has not completed yet.
	Check(ctx context.Context, key string) (result []byte, found bool, err error)

	// Record persists the result for key after successful execution.
	// Calling Record twice for the same key overwrites the result.
	Record(ctx context.Context, key string, result []byte, ttl time.Duration) error

	// Acquire atomically claims key for one execution identified by owner.
	// It returns false (and no error) while another owner holds an unexpired
	// claim. The claim expires after lease, so a crashed worker cannot block
	// the key forever.
	Acquire(ctx context.Context, key, owner string, lease time.Duration) (bool, error)

	// Extend renews owner's claim for another lease. It returns false if owner
	// no longer holds the claim (it expired or another owner took it).
	Extend(ctx context.Context, key, owner string, lease time.Duration) (bool, error)

	// Release drops the claim if, and only if, owner still holds it.
	Release(ctx context.Context, key, owner string) error
}

// DefaultTTL is the default time-to-live for recorded idempotency results.
// After this duration the record is eligible for eviction.
// Should be longer than the workflow's maximum execution time.
const DefaultTTL = 7 * 24 * time.Hour // 7 days

// DefaultLease is how long an execution's claim on a key lasts without renewal.
// ExecuteIdempotent renews the claim every DefaultLease/3 while fn runs, so the
// lease only bounds how long a crashed worker blocks other attempts.
const DefaultLease = 30 * time.Second

// Error types returned by ExecuteIdempotent (Temporal ApplicationError types).
const (
	// ErrTypeIdempotencyUnavailable: the store could not be read or claimed.
	// Retryable — the activity is retried once the store recovers. Failing
	// closed is deliberate: executing without the store could duplicate work.
	ErrTypeIdempotencyUnavailable = "IdempotencyStoreUnavailable"

	// ErrTypeIdempotencyInProgress: another attempt is still executing the same
	// key and did not finish before this attempt's deadline. Retryable.
	ErrTypeIdempotencyInProgress = "IdempotencyInProgress"

	// ErrTypeIdempotencyCorruptResult: a recorded result cannot be decoded into
	// resultPtr (usually the result type changed between deployments).
	// Non-retryable: retrying cannot fix it, and re-executing could duplicate
	// the side effect. Delete the key or fix the type, then reset the workflow.
	ErrTypeIdempotencyCorruptResult = "IdempotencyCorruptResult"
)

// ExecuteIdempotent wraps an activity body so it executes at most once per key,
// even across retries, concurrent attempts and worker crashes.
//
// If the store already has a result for key, it is decoded into resultPtr and
// returned without calling fn. Otherwise ExecuteIdempotent claims the key,
// calls fn, records the JSON-encoded resultPtr and releases the claim.
// While another attempt holds the claim, it waits (heartbeating) until that
// attempt records a result or its claim expires.
//
// Pass the same key to the downstream system when it supports idempotency
// keys: that covers the window where fn's side effect happened but the worker
// crashed before Record.
//
// Usage inside an activity:
//
//	func SubmitActivity(ctx context.Context, input SubmitInput) (SubmitResult, error) {
//	    key := temporalcommon.IdempotencyKey(activity.GetInfo(ctx))
//	    var result SubmitResult
//	    err := temporalcommon.ExecuteIdempotent(ctx, store, key, &result, func() error {
//	        r, err := externalAPI.Submit(input, key)
//	        if err != nil { return err }
//	        result = r
//	        return nil
//	    })
//	    return result, err
//	}
func ExecuteIdempotent(
	ctx context.Context,
	store IdempotencyStore,
	key string,
	resultPtr interface{},
	fn func() error,
) error {
	return executeIdempotent(ctx, store, key, resultPtr, DefaultTTL, DefaultLease, fn)
}

// ExecuteIdempotentWithTTL is like ExecuteIdempotent but lets the caller
// specify a custom TTL for the stored result.
func ExecuteIdempotentWithTTL(
	ctx context.Context,
	store IdempotencyStore,
	key string,
	resultPtr interface{},
	ttl time.Duration,
	fn func() error,
) error {
	return executeIdempotent(ctx, store, key, resultPtr, ttl, DefaultLease, fn)
}

// Polling bounds while waiting for another attempt that holds the claim.
const (
	minClaimPoll = 100 * time.Millisecond
	maxClaimPoll = 2 * time.Second
)

func executeIdempotent(
	ctx context.Context,
	store IdempotencyStore,
	key string,
	resultPtr interface{},
	ttl, lease time.Duration,
	fn func() error,
) error {
	// 1. Fast path: already executed.
	if hit, err := loadRecorded(ctx, store, key, resultPtr); hit || err != nil {
		return err
	}

	// 2. Claim the key, waiting while another attempt holds it.
	owner, err := newOwnerToken()
	if err != nil {
		return temporal.NewApplicationErrorWithCause("idempotency: cannot generate owner token", ErrTypeIdempotencyUnavailable, err)
	}
	if hit, err := claim(ctx, store, key, owner, lease, resultPtr); hit || err != nil {
		return err
	}

	// 3. Execute while keeping the claim alive.
	stopRenewal := keepClaim(ctx, store, key, owner, lease)
	execErr := fn()
	stopRenewal()

	if execErr != nil {
		// Let the next retry proceed immediately instead of waiting for expiry.
		if err := store.Release(ctx, key, owner); err != nil {
			logWarn(ctx, "idempotency: release after failure failed", "key", key, "error", err)
		}
		return execErr
	}

	// 4. Record the result. The side effect already happened, so a recording
	// failure must not fail the activity: Temporal records the completion in
	// history, and the claim (left to expire) still blocks concurrent attempts.
	data := []byte("null")
	if resultPtr != nil {
		if data, err = json.Marshal(resultPtr); err != nil {
			logWarn(ctx, "idempotency: result not recorded — cannot encode it", "key", key, "error", err)
			return nil
		}
	}
	if err := store.Record(ctx, key, data, ttl); err != nil {
		logWarn(ctx, "idempotency: result not recorded — store write failed", "key", key, "error", err)
		return nil
	}
	if err := store.Release(ctx, key, owner); err != nil {
		logWarn(ctx, "idempotency: release after success failed", "key", key, "error", err)
	}
	return nil
}

// loadRecorded returns hit=true when a result for key exists and was decoded
// into resultPtr.
func loadRecorded(ctx context.Context, store IdempotencyStore, key string, resultPtr interface{}) (bool, error) {
	data, found, err := store.Check(ctx, key)
	if err != nil {
		return false, temporal.NewApplicationErrorWithCause(
			fmt.Sprintf("idempotency: store check failed for key %q", key), ErrTypeIdempotencyUnavailable, err)
	}
	if !found {
		return false, nil
	}
	if resultPtr != nil && len(data) > 0 {
		if err := json.Unmarshal(data, resultPtr); err != nil {
			return false, temporal.NewNonRetryableApplicationError(
				fmt.Sprintf("idempotency: recorded result for key %q cannot be decoded", key),
				ErrTypeIdempotencyCorruptResult, err)
		}
	}
	return true, nil
}

// claim acquires key for owner. While another attempt holds the claim it polls
// until that attempt records a result (hit=true), the claim frees up, or ctx
// ends. It heartbeats while waiting so the waiting attempt is not timed out.
func claim(ctx context.Context, store IdempotencyStore, key, owner string, lease time.Duration, resultPtr interface{}) (bool, error) {
	poll := minClaimPoll
	for {
		ok, err := store.Acquire(ctx, key, owner, lease)
		if err != nil {
			return false, temporal.NewApplicationErrorWithCause(
				fmt.Sprintf("idempotency: store claim failed for key %q", key), ErrTypeIdempotencyUnavailable, err)
		}
		// Re-check after every Acquire: the previous holder may have recorded
		// a result between our Check and Acquire.
		hit, err := loadRecorded(ctx, store, key, resultPtr)
		if ok && (hit || err != nil) {
			if relErr := store.Release(ctx, key, owner); relErr != nil {
				logWarn(ctx, "idempotency: release failed", "key", key, "error", relErr)
			}
		}
		if hit || err != nil || ok {
			return hit, err
		}

		if sdkactivity.IsActivity(ctx) {
			sdkactivity.RecordHeartbeat(ctx, "idempotency: waiting for in-flight execution of "+key)
		}
		select {
		case <-ctx.Done():
			return false, temporal.NewApplicationErrorWithCause(
				fmt.Sprintf("idempotency: key %q is still being executed by another attempt", key),
				ErrTypeIdempotencyInProgress, ctx.Err())
		case <-time.After(poll):
		}
		if poll *= 2; poll > maxClaimPoll {
			poll = maxClaimPoll
		}
	}
}

// keepClaim renews owner's claim every lease/3 until the returned stop
// function is called. Losing the claim cannot stop fn safely, so it is logged.
func keepClaim(ctx context.Context, store IdempotencyStore, key, owner string, lease time.Duration) (stop func()) {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(lease / 3)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				ok, err := store.Extend(context.WithoutCancel(ctx), key, owner, lease)
				if err != nil {
					logWarn(ctx, "idempotency: claim renewal failed", "key", key, "error", err)
				} else if !ok {
					logWarn(ctx, "idempotency: claim lost while executing — a concurrent execution is possible", "key", key)
					return
				}
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

func newOwnerToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// logWarn logs through the activity logger when ctx is an activity context.
func logWarn(ctx context.Context, msg string, keyvals ...interface{}) {
	if sdkactivity.IsActivity(ctx) {
		sdkactivity.GetLogger(ctx).Warn(msg, keyvals...)
	}
}

// ---------------------------------------------------------------------------
// In-memory implementation (for tests and local development)
// ---------------------------------------------------------------------------

type memEntry struct {
	data      []byte
	expiresAt time.Time
}

type memClaim struct {
	owner     string
	expiresAt time.Time
}

// InMemoryIdempotencyStore is a thread-safe in-memory IdempotencyStore.
// Suitable for tests and single-process local development only.
// NOT suitable for production (data lost on restart, not shared across workers).
type InMemoryIdempotencyStore struct {
	mu      sync.Mutex
	entries map[string]memEntry
	claims  map[string]memClaim
}

// NewInMemoryIdempotencyStore creates a new in-memory store.
func NewInMemoryIdempotencyStore() *InMemoryIdempotencyStore {
	return &InMemoryIdempotencyStore{
		entries: make(map[string]memEntry),
		claims:  make(map[string]memClaim),
	}
}

func (s *InMemoryIdempotencyStore) Check(_ context.Context, key string) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[key]
	if !ok {
		return nil, false, nil
	}
	if time.Now().After(entry.expiresAt) {
		delete(s.entries, key)
		return nil, false, nil
	}
	return entry.data, true, nil
}

func (s *InMemoryIdempotencyStore) Record(_ context.Context, key string, result []byte, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[key] = memEntry{data: result, expiresAt: time.Now().Add(ttl)}
	return nil
}

func (s *InMemoryIdempotencyStore) Acquire(_ context.Context, key, owner string, lease time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if c, ok := s.claims[key]; ok && now.Before(c.expiresAt) {
		return false, nil
	}
	s.claims[key] = memClaim{owner: owner, expiresAt: now.Add(lease)}
	return true, nil
}

func (s *InMemoryIdempotencyStore) Extend(_ context.Context, key, owner string, lease time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	c, ok := s.claims[key]
	if !ok || c.owner != owner || !now.Before(c.expiresAt) {
		return false, nil
	}
	s.claims[key] = memClaim{owner: owner, expiresAt: now.Add(lease)}
	return true, nil
}

func (s *InMemoryIdempotencyStore) Release(_ context.Context, key, owner string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.claims[key]; ok && c.owner == owner {
		delete(s.claims, key)
	}
	return nil
}

// Flush removes all entries and claims. Useful between tests.
func (s *InMemoryIdempotencyStore) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = make(map[string]memEntry)
	s.claims = make(map[string]memClaim)
}

// Len returns the number of stored results (including expired ones not yet evicted).
func (s *InMemoryIdempotencyStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// ---------------------------------------------------------------------------
// Redis-backed implementation (production)
// ---------------------------------------------------------------------------

// RedisIdempotencyStore stores idempotency results and claims in Redis.
// It works with a single node, Sentinel (failover) or Cluster: every operation
// touches a single key, so keys never need to share a hash slot.
//
// Setup:
//
//	rdb := redis.NewClient(&redis.Options{Addr: "localhost:6379"})
//	store := temporalcommon.NewRedisIdempotencyStore(rdb, "my-service")
type RedisIdempotencyStore struct {
	client    redis.UniversalClient
	keyPrefix string
}

// NewRedisIdempotencyStore creates a Redis-backed store from any go-redis v9
// client (*redis.Client, *redis.ClusterClient, failover or universal client).
// keyPrefix namespaces keys, e.g. "my-service" → "my-service:idem:{key}".
func NewRedisIdempotencyStore(client redis.UniversalClient, keyPrefix string) *RedisIdempotencyStore {
	return &RedisIdempotencyStore{client: client, keyPrefix: keyPrefix}
}

func (s *RedisIdempotencyStore) resultKey(key string) string {
	return s.keyPrefix + ":idem:" + key
}

func (s *RedisIdempotencyStore) claimKey(key string) string {
	return s.keyPrefix + ":idem-claim:" + key
}

func (s *RedisIdempotencyStore) Check(ctx context.Context, key string) ([]byte, bool, error) {
	val, err := s.client.Get(ctx, s.resultKey(key)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("idempotency store check: %w", err)
	}
	return val, true, nil
}

func (s *RedisIdempotencyStore) Record(ctx context.Context, key string, result []byte, ttl time.Duration) error {
	if err := s.client.Set(ctx, s.resultKey(key), result, ttl).Err(); err != nil {
		return fmt.Errorf("idempotency store record: %w", err)
	}
	return nil
}

func (s *RedisIdempotencyStore) Acquire(ctx context.Context, key, owner string, lease time.Duration) (bool, error) {
	ok, err := s.client.SetNX(ctx, s.claimKey(key), owner, lease).Result()
	if err != nil {
		return false, fmt.Errorf("idempotency store acquire: %w", err)
	}
	return ok, nil
}

// Owner-checked renew and release: only the current holder may touch the claim.
var (
	extendClaimScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("PEXPIRE", KEYS[1], ARGV[2])
end
return 0`)

	releaseClaimScript = redis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
  return redis.call("DEL", KEYS[1])
end
return 0`)
)

func (s *RedisIdempotencyStore) Extend(ctx context.Context, key, owner string, lease time.Duration) (bool, error) {
	n, err := extendClaimScript.Run(ctx, s.client, []string{s.claimKey(key)}, owner, lease.Milliseconds()).Int()
	if err != nil {
		return false, fmt.Errorf("idempotency store extend: %w", err)
	}
	return n == 1, nil
}

func (s *RedisIdempotencyStore) Release(ctx context.Context, key, owner string) error {
	if err := releaseClaimScript.Run(ctx, s.client, []string{s.claimKey(key)}, owner).Err(); err != nil {
		return fmt.Errorf("idempotency store release: %w", err)
	}
	return nil
}
