package activity_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	goactivity "go.temporal.io/sdk/activity"

	tc "github.com/yourorg/temporal-common/activity"
)

// makeInfo builds an activity.Info for testing without referencing internal types.
// Fields are set via dot access — Go allows this even for aliased internal structs.
func makeInfo(workflowID, runID, activityID string, attempt int32) goactivity.Info {
	var info goactivity.Info
	info.WorkflowExecution.ID = workflowID
	info.WorkflowExecution.RunID = runID
	info.ActivityID = activityID
	info.Attempt = attempt
	return info
}

func TestIdempotencyKey_Format(t *testing.T) {
	info := makeInfo("wf-123", "run-1", "submit-act", 2)
	assert.Equal(t, "wf-123/run-1/submit-act", tc.IdempotencyKey(info))
}

func TestIdempotencyKey_StableAcrossAttempts(t *testing.T) {
	// The whole point of the key: a retry must find the previous attempt's result.
	key1 := tc.IdempotencyKey(makeInfo("wf-1", "run-1", "act", 1))
	assert.Equal(t, key1, tc.IdempotencyKey(makeInfo("wf-1", "run-1", "act", 2)))
	assert.Equal(t, key1, tc.IdempotencyKey(makeInfo("wf-1", "run-1", "act", 99)))
}

func TestIdempotencyKey_UniqueAcrossRuns(t *testing.T) {
	// Activity IDs restart in every run (continue-as-new, cron, re-start with
	// the same workflow ID) — a new run must never reuse the old run's results.
	assert.NotEqual(t,
		tc.IdempotencyKey(makeInfo("wf-1", "run-1", "1", 1)),
		tc.IdempotencyKey(makeInfo("wf-1", "run-2", "1", 1)))
}

func TestIdempotencyKey_UniqueAcrossWorkflows(t *testing.T) {
	assert.NotEqual(t,
		tc.IdempotencyKey(makeInfo("wf-1", "run-1", "act", 1)),
		tc.IdempotencyKey(makeInfo("wf-2", "run-1", "act", 1)))
}

func TestIdempotencyKey_UniqueAcrossActivities(t *testing.T) {
	assert.NotEqual(t,
		tc.IdempotencyKey(makeInfo("wf-1", "run-1", "act-A", 1)),
		tc.IdempotencyKey(makeInfo("wf-1", "run-1", "act-B", 1)))
}

func TestIdempotencyKeyNoRetry_IsDeprecatedAlias(t *testing.T) {
	info := makeInfo("wf-1", "run-1", "act", 3)
	assert.Equal(t, tc.IdempotencyKey(info), tc.IdempotencyKeyNoRetry(info))
}
