package activity

import (
	"fmt"

	"go.temporal.io/sdk/activity"
)

// IdempotencyKey returns the idempotency key for the current activity
// execution: stable across all retry attempts of the activity, unique per
// workflow run.
//
// Format: "{WorkflowID}/{RunID}/{ActivityID}"
//
// Retries of the same activity reuse the key, so ExecuteIdempotent returns the
// recorded result instead of executing twice when an attempt succeeded but its
// completion was lost. Pass the same key to downstream systems that accept an
// idempotency-key header.
//
// The RunID is part of the key on purpose: activity IDs restart in every run,
// so without it a continue-as-new run, a cron run or a re-started workflow
// with the same ID would receive the previous run's recorded results.
func IdempotencyKey(info activity.Info) string {
	return fmt.Sprintf("%s/%s/%s",
		info.WorkflowExecution.ID,
		info.WorkflowExecution.RunID,
		info.ActivityID,
	)
}

// IdempotencyKeyNoRetry is the former name of IdempotencyKey.
//
// Deprecated: use IdempotencyKey — it is now stable across retries. The old
// IdempotencyKey varied per attempt and therefore did not prevent duplicates.
func IdempotencyKeyNoRetry(info activity.Info) string {
	return IdempotencyKey(info)
}
