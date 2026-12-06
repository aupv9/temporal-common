package testing_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/mocks"
	goworkflow "go.temporal.io/sdk/workflow"

	loandisbursement "github.com/aupv9/temporal-common/examples/loan-disbursement"
	tctest "github.com/aupv9/temporal-common/testing"
)

const fixture = "../examples/loan-disbursement/testdata/histories/happy-path.json"

// recordingTB captures failures instead of failing the real test, so the
// helpers' failure paths can be asserted.
type recordingTB struct {
	testing.TB
	failed bool
}

func (r *recordingTB) Helper()                       {}
func (r *recordingTB) Errorf(string, ...interface{}) { r.failed = true }
func (r *recordingTB) Error(...interface{})          { r.failed = true }
func (r *recordingTB) Fatalf(string, ...interface{}) { r.failed = true }

type sliceIterator struct {
	events []*historypb.HistoryEvent
	next   int
}

func (s *sliceIterator) HasNext() bool { return s.next < len(s.events) }
func (s *sliceIterator) Next() (*historypb.HistoryEvent, error) {
	e := s.events[s.next]
	s.next++
	return e, nil
}

func loadFixture(t *testing.T) *historypb.History {
	f, err := os.Open(fixture)
	require.NoError(t, err)
	defer f.Close()
	h, err := client.HistoryFromJSON(f, client.HistoryJSONOptions{})
	require.NoError(t, err)
	return h
}

func TestExportHistory_RoundTripReplays(t *testing.T) {
	hist := loadFixture(t)
	c := &mocks.Client{}
	c.On("GetWorkflowHistory", mock.Anything, "wf-1", "run-1", false, mock.Anything).
		Return(&sliceIterator{events: hist.Events})

	out := filepath.Join(t.TempDir(), "exported", "wf-1.json")
	require.NoError(t, tctest.ExportHistory(context.Background(), c, "wf-1", "run-1", out))

	// The exported file must be readable by the replayer and still deterministic.
	tctest.ReplayHistoryFile(t, out, loandisbursement.LoanDisbursementWorkflow)
}

func TestExportHistory_EmptyHistoryIsAnError(t *testing.T) {
	c := &mocks.Client{}
	c.On("GetWorkflowHistory", mock.Anything, "wf-1", "", false, mock.Anything).Return(&sliceIterator{})

	err := tctest.ExportHistory(context.Background(), c, "wf-1", "", filepath.Join(t.TempDir(), "x.json"))
	assert.Error(t, err)
}

// LoanDisbursementWorkflow here is a different implementation registered under
// the recorded workflow type name — a stand-in for an incompatible change.
func LoanDisbursementWorkflow(ctx goworkflow.Context, _ loandisbursement.LoanDisbursementInput) error {
	return nil
}

func TestReplayHistoryFile_ReportsNonDeterminism(t *testing.T) {
	rec := &recordingTB{TB: t}
	tctest.ReplayHistoryFile(rec, fixture, LoanDisbursementWorkflow)
	assert.True(t, rec.failed, "an incompatible implementation must fail replay")
}

func TestReplayHistoriesFromDir_NoHistoriesFails(t *testing.T) {
	rec := &recordingTB{TB: t}
	tctest.ReplayHistoriesFromDir(rec, t.TempDir(), loandisbursement.LoanDisbursementWorkflow)
	assert.True(t, rec.failed, "an empty fixture directory must not pass silently")
}
