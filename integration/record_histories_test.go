//go:build integration && record_histories

package integration_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	tctest "github.com/aupv9/temporal-common/testing"
)

// TestRecordHistories records the replay fixtures in testdata/histories:
//
//	go test -tags 'integration record_histories' -run TestRecordHistories ./integration/
//
// It only writes histories of the current code; fixtures recorded with a
// released version (*.vX.Y.Z.json) are kept as they are.
func TestRecordHistories(t *testing.T) {
	ctx := testCtx(t)
	acts := newMidStepActivities()
	engine := startMidStepEngine(t, acts)

	run := cancelDuringCharge(ctx, t, engine, acts, "replay-saga-cancel-mid-step")
	_ = run.Get(ctx, nil) // the cancelled outcome is what is recorded

	path := filepath.Join("testdata", "histories", "saga-cancel-mid-step.json")
	require.NoError(t, tctest.ExportHistory(ctx, rawClient(), run.GetID(), run.GetRunID(), path))
	scrubHostname(t, path)
}

// scrubHostname removes the recording machine's host name, which the SDK puts
// in sticky task queue names; replay does not depend on it.
func scrubHostname(t *testing.T, path string) {
	t.Helper()
	host, err := os.Hostname()
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	data = bytes.ReplaceAll(data, []byte(host), []byte("recorder-host"))
	require.NoError(t, os.WriteFile(path, data, 0o644)) //nolint:gosec // fixture file
}
