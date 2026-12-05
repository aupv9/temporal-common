package loandisbursement_test

import (
	"testing"

	loandisbursement "github.com/yourorg/temporal-common/examples/loan-disbursement"
	tctest "github.com/yourorg/temporal-common/testing"
)

// TestReplay_RecordedHistories fails if a change to LoanDisbursementWorkflow
// would break executions that are already running (non-determinism). The
// histories were recorded from a real Temporal server by
// record_histories_test.go; guard incompatible changes with ChangeSet /
// workflow.GetVersion instead of re-recording.
func TestReplay_RecordedHistories(t *testing.T) {
	tctest.ReplayHistoriesFromDir(t, "testdata/histories", loandisbursement.LoanDisbursementWorkflow)
}
