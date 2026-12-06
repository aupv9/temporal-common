package temporalcommon_test

import (
	"go.temporal.io/sdk/workflow"

	temporalcommon "github.com/aupv9/temporal-common"
)

// AccountEventsWorkflow processes an account's events for as long as the
// account exists. Before its history grows too long it continues as new,
// carrying its state over; ContinueAsNew waits for running signal and update
// handlers to finish first.
func AccountEventsWorkflow(ctx workflow.Context, balance int) error {
	deposits := workflow.GetSignalChannel(ctx, "deposit")
	for {
		var amount int
		deposits.Receive(ctx, &amount)
		balance += amount

		if temporalcommon.ShouldContinueAsNew(ctx, temporalcommon.ContinueAsNewOptions{}) {
			// Deposits received after this point are delivered to the next run.
			return temporalcommon.ContinueAsNew(ctx, AccountEventsWorkflow, balance)
		}
	}
}

func ExampleShouldContinueAsNew() {
	engine, err := temporalcommon.New(temporalcommon.Config{TaskQueue: "accounts"})
	if err != nil {
		panic(err)
	}
	engine.RegisterWorkflow(AccountEventsWorkflow)
}
