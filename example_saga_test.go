package temporalcommon_test

import (
	"context"
	"fmt"
	"log/slog"

	sdklog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	temporalcommon "github.com/aupv9/temporal-common"
)

// The activities print what they do, to show the order in which the steps
// and their compensations run.

func ReserveStock(_ context.Context, orderID string) (string, error) {
	fmt.Println("reserve stock for", orderID)
	return "rsv-" + orderID, nil
}

func ChargeCard(_ context.Context, orderID string) error {
	fmt.Println("charge card for", orderID)
	return nil
}

func ShipOrder(_ context.Context, orderID string) error {
	fmt.Println("ship", orderID, "- no carrier available")
	return temporalcommon.NewBusinessError("NoCarrier", "no carrier available", nil)
}

func ReleaseStock(_ context.Context, reservationID string) error {
	fmt.Println("release", reservationID)
	return nil
}

func RefundCard(_ context.Context, orderID string) error {
	fmt.Println("refund", orderID)
	return nil
}

// OrderWorkflow reserves stock, charges the card and ships the order. When a
// step fails, the saga runs the compensations of the completed steps, newest
// first. Compensations retry until they succeed and also run when the
// workflow is cancelled.
func OrderWorkflow(ctx workflow.Context, orderID string) error {
	ctx = temporalcommon.WithExternalAPIOptions(ctx)
	saga := temporalcommon.NewSaga(ctx)
	defer saga.Compensate()

	var reservationID string
	if err := workflow.ExecuteActivity(ctx, ReserveStock, orderID).Get(ctx, &reservationID); err != nil {
		return err
	}
	saga.AddCompensation(ReleaseStock, reservationID)

	if err := workflow.ExecuteActivity(ctx, ChargeCard, orderID).Get(ctx, nil); err != nil {
		return err
	}
	saga.AddCompensation(RefundCard, orderID)

	if err := workflow.ExecuteActivity(ctx, ShipOrder, orderID).Get(ctx, nil); err != nil {
		return err
	}
	saga.Complete()
	return nil
}

// Shipping fails with a business error, which is not retried: the card is
// refunded, then the stock is released.
func ExampleNewSaga() {
	err := runInTestEnvironment(OrderWorkflow, "order-1")
	fmt.Println("rolled back:", temporalcommon.IsBusinessError(err, "NoCarrier"))
	// Output:
	// reserve stock for order-1
	// charge card for order-1
	// ship order-1 - no carrier available
	// refund order-1
	// release rsv-order-1
	// rolled back: true
}

// runInTestEnvironment runs a workflow in the Temporal SDK test environment,
// without a server, and returns its error. In a service, the Engine's worker
// runs it.
func runInTestEnvironment(workflowFn interface{}, args ...interface{}) error {
	var suite testsuite.WorkflowTestSuite
	suite.SetLogger(sdklog.NewStructuredLogger(slog.New(slog.DiscardHandler)))
	env := suite.NewTestWorkflowEnvironment()
	for _, a := range []interface{}{ReserveStock, ChargeCard, ShipOrder, ReleaseStock, RefundCard} {
		env.RegisterActivity(a)
	}
	env.ExecuteWorkflow(workflowFn, args...)
	return env.GetWorkflowError()
}
