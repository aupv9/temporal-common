package client

import (
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/log"
	"go.temporal.io/sdk/workflow"
)

func TestBuildWorkerOptions_RateAndConcurrencyLimits(t *testing.T) {
	cfg := Config{TaskQueue: "tq", Worker: WorkerConfig{
		MaxConcurrentWorkflowTaskExecutionSize:  50,
		MaxConcurrentLocalActivityExecutionSize: 20,
		ActivitiesPerSecond:                     0.5,
		TaskQueueActivitiesPerSecond:            10,
	}}
	require.NoError(t, cfg.validate())
	cfg.applyDefaults()

	opts := buildWorkerOptions(cfg)

	assert.Equal(t, 50, opts.MaxConcurrentWorkflowTaskExecutionSize)
	assert.Equal(t, 20, opts.MaxConcurrentLocalActivityExecutionSize)
	assert.InDelta(t, 0.5, opts.WorkerActivitiesPerSecond, 0)
	assert.InDelta(t, 10.0, opts.TaskQueueActivitiesPerSecond, 0)
}

func TestBuildWorkerOptions_NoLimitsByDefault(t *testing.T) {
	cfg := Config{TaskQueue: "tq"}
	cfg.applyDefaults()

	opts := buildWorkerOptions(cfg)

	// Zero means "SDK default" for every one of these.
	assert.Zero(t, opts.WorkerActivitiesPerSecond)
	assert.Zero(t, opts.TaskQueueActivitiesPerSecond)
	assert.Zero(t, opts.MaxConcurrentWorkflowTaskExecutionSize)
	assert.False(t, opts.DeploymentOptions.UseVersioning)
}

func TestBuildWorkerOptions_Versioning(t *testing.T) {
	t.Run("defaults to auto-upgrade", func(t *testing.T) {
		cfg := Config{TaskQueue: "tq", Versioning: VersioningConfig{DeploymentName: "payments", BuildID: "abc123"}}
		require.NoError(t, cfg.validate())
		cfg.applyDefaults()

		d := buildWorkerOptions(cfg).DeploymentOptions

		assert.True(t, d.UseVersioning)
		assert.Equal(t, "payments", d.Version.DeploymentName)
		assert.Equal(t, "abc123", d.Version.BuildID)
		assert.Equal(t, workflow.VersioningBehaviorAutoUpgrade, d.DefaultVersioningBehavior,
			"without a default, workflows registered without a behavior would fail to register")
	})
	t.Run("pinned", func(t *testing.T) {
		cfg := Config{TaskQueue: "tq", Versioning: VersioningConfig{
			DeploymentName: "payments", BuildID: "abc123", DefaultBehavior: workflow.VersioningBehaviorPinned,
		}}
		cfg.applyDefaults()

		assert.Equal(t, workflow.VersioningBehaviorPinned, buildWorkerOptions(cfg).DeploymentOptions.DefaultVersioningBehavior)
	})
}

func TestConfigValidate(t *testing.T) {
	cases := map[string]Config{
		"no task queue":        {},
		"deployment, no build": {TaskQueue: "tq", Versioning: VersioningConfig{DeploymentName: "payments"}},
		"build, no deployment": {TaskQueue: "tq", Versioning: VersioningConfig{BuildID: "abc123"}},
		"behavior only":        {TaskQueue: "tq", Versioning: VersioningConfig{DefaultBehavior: workflow.VersioningBehaviorPinned}},
		"negative worker rate": {TaskQueue: "tq", Worker: WorkerConfig{ActivitiesPerSecond: -1}},
		"negative queue rate":  {TaskQueue: "tq", Worker: WorkerConfig{TaskQueueActivitiesPerSecond: -1}},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			assert.Error(t, cfg.validate())
		})
	}
}

func TestSetCurrentDeploymentVersion_RequiresVersioning(t *testing.T) {
	e := &Engine{config: Config{TaskQueue: "tq"}}
	assert.ErrorContains(t, e.SetCurrentDeploymentVersion(context.Background()), "Versioning is not set")
	assert.Error(t, SetCurrentDeploymentVersion(context.Background(), nil, "", "abc123"))
}

func TestNewLogger_UsesConfigLogger(t *testing.T) {
	custom := log.NewStructuredLogger(slog.New(slog.DiscardHandler))

	got, sync, err := newLogger(Config{Logger: custom})

	require.NoError(t, err)
	assert.Same(t, custom, got)
	sync() // no-op for a logger the caller owns
}

func TestNewLogger_DefaultsToZap(t *testing.T) {
	got, sync, err := newLogger(Config{})

	require.NoError(t, err)
	require.NotNil(t, got)
	require.NotNil(t, sync)
}
