package activity_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkactivity "go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/yourorg/temporal-common/activity"
)

var (
	idemStore       = activity.NewInMemoryIdempotencyStore()
	sideEffects     atomic.Int32
	lostCompletions atomic.Int32
)

// submitActivity performs a side effect through ExecuteIdempotent. On its first
// attempt it then fails, simulating "side effect done, completion lost" (worker
// crash or network error right after the downstream call succeeded).
func submitActivity(ctx context.Context) (string, error) {
	key := activity.IdempotencyKey(sdkactivity.GetInfo(ctx))
	var receipt string
	err := activity.ExecuteIdempotent(ctx, idemStore, key, &receipt, func() error {
		sideEffects.Add(1)
		receipt = "receipt-1"
		return nil
	})
	if err != nil {
		return "", err
	}
	if sdkactivity.GetInfo(ctx).Attempt == 1 {
		lostCompletions.Add(1)
		return "", activity.NewRetryableError("completion lost after side effect", nil)
	}
	return receipt, nil
}

func submitWorkflow(ctx workflow.Context) (string, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: time.Minute,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, MaximumAttempts: 3},
	})
	var receipt string
	err := workflow.ExecuteActivity(ctx, submitActivity).Get(ctx, &receipt)
	return receipt, err
}

func TestIdempotency_RetryAfterLostCompletion_DoesNotRepeatSideEffect(t *testing.T) {
	idemStore.Flush()
	sideEffects.Store(0)
	lostCompletions.Store(0)

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivity(submitActivity)
	env.ExecuteWorkflow(submitWorkflow)

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var receipt string
	require.NoError(t, env.GetWorkflowResult(&receipt))

	assert.Equal(t, int32(1), lostCompletions.Load(), "first attempt must have been retried")
	assert.Equal(t, int32(1), sideEffects.Load(), "retry must reuse the recorded result, not repeat the side effect")
	assert.Equal(t, "receipt-1", receipt)
}
