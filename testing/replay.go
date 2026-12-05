package testing

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"testing"

	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	sdklog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/encoding/protojson"
)

// ReplayHistoriesFromDir replays every *.json workflow history in dir against
// the current code of the given workflow functions and fails t if any replay
// is non-deterministic — i.e. the change would break running executions.
//
// Keep a few real histories per workflow type in the repository (export them
// with ExportHistory or `temporal workflow show --output json`) and run this
// in CI: it is the check that a workflow change is safe to deploy, or that a
// workflow.GetVersion / ChangeSet guard is missing.
//
//	func TestReplay(t *testing.T) {
//	    tctest.ReplayHistoriesFromDir(t, "testdata/histories", MyWorkflow)
//	}
func ReplayHistoriesFromDir(t testing.TB, dir string, workflows ...interface{}) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		t.Fatalf("replay: list %s: %v", dir, err)
	}
	if len(files) == 0 {
		t.Fatalf("replay: no *.json histories in %s", dir)
	}
	sort.Strings(files)
	for _, f := range files {
		ReplayHistoryFile(t, f, workflows...)
	}
}

// ReplayHistoryFile replays one JSON workflow history; see ReplayHistoriesFromDir.
func ReplayHistoryFile(t testing.TB, path string, workflows ...interface{}) {
	t.Helper()
	if err := replayHistoryFile(path, workflows...); err != nil {
		t.Errorf("replay %s: %v", filepath.Base(path), err)
	}
}

func replayHistoryFile(path string, workflows ...interface{}) error {
	if len(workflows) == 0 {
		return fmt.Errorf("no workflow functions to replay against")
	}
	r := worker.NewWorkflowReplayer()
	for _, wf := range workflows {
		r.RegisterWorkflow(wf)
	}
	quiet := sdklog.NewStructuredLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))
	return r.ReplayWorkflowHistoryFromJSONFile(quiet, path)
}

// ExportHistory writes the full event history of a workflow execution to path
// as JSON, in the format ReplayHistoryFile reads. Use it to capture fixtures
// for replay tests from a real cluster. An empty runID means the latest run.
func ExportHistory(ctx context.Context, c client.Client, workflowID, runID, path string) error {
	iter := c.GetWorkflowHistory(ctx, workflowID, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	hist := &historypb.History{}
	for iter.HasNext() {
		event, err := iter.Next()
		if err != nil {
			return fmt.Errorf("export history %s: %w", workflowID, err)
		}
		hist.Events = append(hist.Events, event)
	}
	if len(hist.Events) == 0 {
		return fmt.Errorf("export history %s: no events", workflowID)
	}
	data, err := protojson.MarshalOptions{Multiline: true, Indent: "  "}.Marshal(hist)
	if err != nil {
		return fmt.Errorf("export history %s: encode: %w", workflowID, err)
	}
	// Fixtures are committed to the repository, so use ordinary file modes.
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // fixture directory
		return fmt.Errorf("export history %s: %w", workflowID, err)
	}
	return os.WriteFile(path, data, 0o644) //nolint:gosec // fixture file
}
