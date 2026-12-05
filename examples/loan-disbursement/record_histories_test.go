//go:build record_histories

// Records real workflow histories from a local Temporal dev server into
// testdata/histories, the fixtures replay_test.go checks the workflow against.
// Re-record after an intentional, versioned workflow change:
//
//	go test -tags record_histories -run TestRecordHistories ./examples/loan-disbursement/
//
// testsuite.StartDevServer downloads the Temporal CLI on first use.
package loandisbursement_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"

	temporalcommon "github.com/yourorg/temporal-common"
	loandisbursement "github.com/yourorg/temporal-common/examples/loan-disbursement"
	tctest "github.com/yourorg/temporal-common/testing"
)

func TestRecordHistories(t *testing.T) {
	ctx := context.Background()
	// Fixed identities keep host names and PIDs out of the committed fixtures.
	const identity = "history-recorder"
	srv, err := testsuite.StartDevServer(ctx, testsuite.DevServerOptions{
		ClientOptions: &client.Options{Identity: identity},
		LogLevel:      "warn",
		ExtraArgs: []string{
			"--search-attribute", "LoanID=Keyword",
			"--search-attribute", "BorrowerID=Keyword",
			"--search-attribute", "Stage=Keyword",
		},
	})
	require.NoError(t, err)
	defer func() { _ = srv.Stop() }()
	c := srv.Client()

	w := worker.New(c, loandisbursement.TaskQueue, worker.Options{Identity: identity})
	w.RegisterWorkflow(loandisbursement.LoanDisbursementWorkflow)
	w.RegisterActivity(loandisbursement.KYCCheckActivity)
	w.RegisterActivity(loandisbursement.ReserveFundsActivity)
	w.RegisterActivity(loandisbursement.DisbursementActivity)
	w.RegisterActivity(loandisbursement.NotifyBorrowerActivity)
	w.RegisterActivity(loandisbursement.ReleaseReservationActivity)
	require.NoError(t, w.Start())
	defer w.Stop()

	record := func(name string, in loandisbursement.LoanDisbursementInput, during func(id string)) {
		run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			ID: "replay-" + name, TaskQueue: loandisbursement.TaskQueue,
		}, loandisbursement.LoanDisbursementWorkflow, in)
		require.NoError(t, err)
		if during != nil {
			during(run.GetID())
		}
		_ = run.Get(ctx, nil) // failure outcomes are recorded too
		path := filepath.Join("testdata", "histories", name+".json")
		require.NoError(t, tctest.ExportHistory(ctx, c, run.GetID(), run.GetRunID(), path))
		scrubHostname(t, path)
	}

	base := loandisbursement.LoanDisbursementInput{
		LoanID: "loan-001", BorrowerID: "borrower-42", Amount: 50_000, AccountNumber: "ACC-12345678",
	}
	record("happy-path", base, nil)

	rejected := base
	rejected.LoanID, rejected.BorrowerID = "loan-002", "" // KYC rejects an empty borrower
	record("kyc-rejected", rejected, nil)

	large := base
	large.LoanID, large.RequiresApproval = "loan-003", true
	record("approved-via-update", large, func(id string) {
		// The update is rejected until the gate is waiting; retry briefly.
		deadline := time.Now().Add(20 * time.Second)
		for {
			_, err := temporalcommon.SubmitApproval(ctx, c, id, temporalcommon.ApprovalResult{
				ApprovalID: "loan-003", Approved: true, ApproverID: "risk-manager",
			})
			if err == nil {
				return
			}
			require.True(t, time.Now().Before(deadline), "approval update never accepted: %v", err)
			time.Sleep(200 * time.Millisecond)
		}
	})
}

// scrubHostname removes the recording machine's host name, which the SDK puts
// in sticky task queue names; replay does not depend on it.
func scrubHostname(t *testing.T, path string) {
	host, err := os.Hostname()
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	data = bytes.ReplaceAll(data, []byte(host), []byte("recorder-host"))
	require.NoError(t, os.WriteFile(path, data, 0o644))
}
