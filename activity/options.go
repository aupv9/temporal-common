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
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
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
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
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
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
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
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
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
