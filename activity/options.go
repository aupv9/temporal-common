package activity

import (
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// WithExternalAPIOptions applies activity options suitable for calls to external
// systems outside your control: third-party APIs, partner systems, SaaS providers,
// external gateways.
//
// Characteristics: moderate timeout, exponential backoff with 5 attempts,
// business errors are non-retryable.
func WithExternalAPIOptions(ctx workflow.Context) workflow.Context {
	return withPreset(ctx, workflow.ActivityOptions{
		ScheduleToCloseTimeout: 5 * time.Minute,
		StartToCloseTimeout:    2 * time.Minute,
		HeartbeatTimeout:       30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    2 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    30 * time.Second,
			MaximumAttempts:    5,
			// Errors from NewBusinessError are already non-retryable via their
			// NonRetryable flag. Infrastructure errors (no type annotation) are
			// always retried.
			NonRetryableErrorTypes: defaultNonRetryableErrorTypes(),
		},
	})
}

// WithFinancialAPIOptions is the former name of WithExternalAPIOptions.
//
// Deprecated: use WithExternalAPIOptions. The options are identical.
func WithFinancialAPIOptions(ctx workflow.Context) workflow.Context {
	return WithExternalAPIOptions(ctx)
}

// WithNotificationOptions applies activity options for best-effort notification
// delivery: email, SMS, push notifications.
//
// Characteristics: short timeout, fixed-rate retry (no backoff), business errors
// are non-retryable. Notification failures should never block the main saga.
func WithNotificationOptions(ctx workflow.Context) workflow.Context {
	return withPreset(ctx, workflow.ActivityOptions{
		ScheduleToCloseTimeout: 2 * time.Minute,
		StartToCloseTimeout:    1 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:        5 * time.Second,
			BackoffCoefficient:     1.0, // fixed rate — notifications don't benefit from backoff
			MaximumInterval:        5 * time.Second,
			MaximumAttempts:        3,
			NonRetryableErrorTypes: defaultNonRetryableErrorTypes(),
		},
	})
}

// WithInternalServiceOptions applies activity options for internal gRPC service calls.
//
// Characteristics: tight timeout, aggressive retry with exponential backoff,
// suitable for services that should recover quickly.
func WithInternalServiceOptions(ctx workflow.Context) workflow.Context {
	return withPreset(ctx, workflow.ActivityOptions{
		ScheduleToCloseTimeout: 1 * time.Minute,
		StartToCloseTimeout:    30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:        500 * time.Millisecond,
			BackoffCoefficient:     2.0,
			MaximumInterval:        10 * time.Second,
			MaximumAttempts:        10,
			NonRetryableErrorTypes: defaultNonRetryableErrorTypes(),
		},
	})
}

// WithLongRunningOptions applies activity options for long-running batch jobs
// or operations that take more than 5 minutes.
//
// Characteristics: 24-hour schedule window, mandatory heartbeat every 60s,
// conservative retry count (job failures are expensive to restart).
func WithLongRunningOptions(ctx workflow.Context) workflow.Context {
	return withPreset(ctx, workflow.ActivityOptions{
		ScheduleToCloseTimeout: 24 * time.Hour,
		StartToCloseTimeout:    23 * time.Hour,
		HeartbeatTimeout:       60 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:        10 * time.Second,
			BackoffCoefficient:     2.0,
			MaximumInterval:        5 * time.Minute,
			MaximumAttempts:        3,
			NonRetryableErrorTypes: defaultNonRetryableErrorTypes(),
		},
	})
}

// WaitForCancellationChangeID is the workflow.GetVersion change ID behind the
// WaitForCancellation setting of the presets and OptionsBuilder.Apply.
//
// When a workflow is cancelled while an activity is running, the presets
// make the workflow wait for that activity's real outcome instead of
// failing it with a CanceledError straight away. An activity that
// completes anyway returns its result, so the workflow still registers its
// saga compensation and rolls it back; an activity that heartbeats sees the
// cancellation and can stop early. Without it, a step that completed on the
// worker after the cancellation was never compensated.
//
// The change is versioned: an execution whose first preset call happened
// before this change keeps the old behaviour for its whole run, so
// executions already running replay without non-determinism errors. New
// executions record a version marker and wait. The trade-off is that
// cancelling waits for in-flight activities: up to StartToCloseTimeout for
// one that does not heartbeat.
const WaitForCancellationChangeID = "temporal-common-wait-for-activity-cancellation-2026-12"

// waitForCancellation reports whether activities scheduled by this execution
// wait for their outcome when the workflow is cancelled.
func waitForCancellation(ctx workflow.Context) bool {
	return workflow.GetVersion(ctx, WaitForCancellationChangeID, workflow.DefaultVersion, 1) >= 1
}

func withPreset(ctx workflow.Context, opts workflow.ActivityOptions) workflow.Context {
	opts.WaitForCancellation = waitForCancellation(ctx)
	return workflow.WithActivityOptions(ctx, opts)
}

// defaultNonRetryableErrorTypes returns the error types every preset treats as
// non-retryable. It contains only error types owned by this library — business
// error codes belong to the consuming project, not here.
//
// Projects do not need to register their business codes: errors built with
// NewBusinessError carry Temporal's NonRetryable flag and are never retried,
// whatever this list says. Only when a project returns typed *retryable*
// ApplicationErrors that a preset should stop retrying does it need
// NewOptionsBuilder().AddNonRetryableErrors(...).
//
// A fresh slice is returned on every call so callers can append safely.
func defaultNonRetryableErrorTypes() []string {
	return []string{compensationErrorType}
}
