//go:build integration

package integration_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/workflow"

	temporalcommon "github.com/aupv9/temporal-common"
)

// pinnedEchoWorkflow is echoWorkflow under another name, registered as pinned.
func pinnedEchoWorkflow(ctx workflow.Context, s string) (string, error) {
	return echoWorkflow(ctx, s)
}

func TestVersioning_WorkflowsRunOnTheCurrentBuild(t *testing.T) {
	ctx := testCtx(t)
	deployment := uniqueName(t)
	engine := startEngine(t, temporalcommon.Config{Versioning: temporalcommon.VersioningConfig{
		DeploymentName: deployment, BuildID: "build-1",
	}}, func(e *temporalcommon.Engine) {
		e.RegisterWorkflow(echoWorkflow) // Config default: auto-upgrade
		e.RegisterWorkflowWithOptions(pinnedEchoWorkflow, workflow.RegisterOptions{
			VersioningBehavior: workflow.VersioningBehaviorPinned,
		})
		e.RegisterActivity(&echoActivities{})
	})

	// The server only accepts the build once its workers have polled.
	require.Eventually(t, func() bool {
		return engine.SetCurrentDeploymentVersion(ctx) == nil
	}, 30*time.Second, 200*time.Millisecond, "build-1 never became the current version")

	for _, tc := range []struct {
		workflow interface{}
		behavior enumspb.VersioningBehavior
	}{
		{echoWorkflow, enumspb.VERSIONING_BEHAVIOR_AUTO_UPGRADE},
		{pinnedEchoWorkflow, enumspb.VERSIONING_BEHAVIOR_PINNED},
	} {
		run, err := engine.Client().ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			ID: uniqueName(t), TaskQueue: engine.TaskQueue(),
		}, tc.workflow, "hi")
		require.NoError(t, err)
		var out string
		require.NoError(t, run.Get(ctx, &out))
		assert.Equal(t, "hi", out)

		desc, err := engine.Client().DescribeWorkflow(ctx, run.GetID(), run.GetRunID())
		require.NoError(t, err)
		info := desc.RawResponse.GetWorkflowExecutionInfo().GetVersioningInfo()
		assert.Equal(t, tc.behavior, info.GetBehavior())
		assert.Equal(t, deployment, info.GetDeploymentVersion().GetDeploymentName())
		assert.Equal(t, "build-1", info.GetDeploymentVersion().GetBuildId())
	}
}

// recordingLogger keeps every message it receives.
type recordingLogger struct {
	mu   sync.Mutex
	msgs []string
}

func (l *recordingLogger) add(msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = append(l.msgs, msg)
}

func (l *recordingLogger) has(msg string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Contains(l.msgs, msg)
}

func (l *recordingLogger) Debug(msg string, _ ...interface{}) { l.add(msg) }
func (l *recordingLogger) Info(msg string, _ ...interface{})  { l.add(msg) }
func (l *recordingLogger) Warn(msg string, _ ...interface{})  { l.add(msg) }
func (l *recordingLogger) Error(msg string, _ ...interface{}) { l.add(msg) }

func loggingWorkflow(ctx workflow.Context) error {
	workflow.GetLogger(ctx).Info("hello from the workflow")
	return nil
}

func TestLogger_ReceivesEngineSDKAndWorkflowLogs(t *testing.T) {
	ctx := testCtx(t)
	logs := &recordingLogger{}
	engine := startEngine(t, temporalcommon.Config{Logger: logs}, func(e *temporalcommon.Engine) {
		e.RegisterWorkflow(loggingWorkflow)
	})

	run, err := engine.Client().ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: uniqueName(t), TaskQueue: engine.TaskQueue(),
	}, loggingWorkflow)
	require.NoError(t, err)
	require.NoError(t, run.Get(ctx, nil))

	assert.True(t, logs.has("temporal worker started"), "engine log")
	assert.True(t, logs.has("Started Worker"), "SDK log")
	assert.True(t, logs.has("hello from the workflow"), "workflow.GetLogger")
	assert.Same(t, logs, engine.Logger())
}

type rateActivities struct{}

func (*rateActivities) Tick(context.Context) error { return nil }

func fanOutWorkflow(ctx workflow.Context, n int) error {
	ctx = temporalcommon.WithInternalServiceOptions(ctx)
	var a *rateActivities
	futures := make([]workflow.Future, n)
	for i := range futures {
		futures[i] = workflow.ExecuteActivity(ctx, a.Tick)
	}
	for _, f := range futures {
		if err := f.Get(ctx, nil); err != nil {
			return err
		}
	}
	return nil
}

func TestWorkerRateLimit_ThrottlesActivities(t *testing.T) {
	ctx := testCtx(t)
	engine := startEngine(t, temporalcommon.Config{Worker: temporalcommon.WorkerConfig{
		ActivitiesPerSecond: 4,
	}}, func(e *temporalcommon.Engine) {
		e.RegisterWorkflow(fanOutWorkflow)
		e.RegisterActivity(&rateActivities{})
	})

	start := time.Now()
	run, err := engine.Client().ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: uniqueName(t), TaskQueue: engine.TaskQueue(),
	}, fanOutWorkflow, 12)
	require.NoError(t, err)
	require.NoError(t, run.Get(ctx, nil))

	// At 4/s, 12 activities need about 2s (the limiter lets a first burst
	// through); without the limit they finish in well under a second.
	assert.GreaterOrEqual(t, time.Since(start), 1500*time.Millisecond)
}
