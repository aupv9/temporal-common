package temporalcommon_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/workflow"

	temporalcommon "github.com/aupv9/temporal-common"
)

// Stand-ins for the services an application would call.

func chargeWithGateway(_ context.Context, _, idempotencyKey string) (string, error) {
	return "receipt-for-" + idempotencyKey, nil
}

func SendReceipt(context.Context, string) error { return nil }

func PageOnCall(context.Context, temporalcommon.SLABreach) error { return nil }

func DailyReportWorkflow(workflow.Context, string) error { return nil }

func loadEncryptionKey() []byte { return bytes.Repeat([]byte{0x42}, 32) } // from a secret manager

func verifyBearerToken(string) error { return nil }

// A service creates one Engine, registers its workflows and activities, and
// runs the worker until SIGTERM. Start then drains the activities in flight
// for up to Config.ShutdownTimeout.
func Example() {
	engine, err := temporalcommon.New(temporalcommon.Config{
		HostPort:  "localhost:7233",
		Namespace: "default",
		TaskQueue: "orders",
		Metrics:   temporalcommon.MetricsConfig{Enabled: true},
	})
	if err != nil {
		log.Fatal(err)
	}
	engine.RegisterWorkflow(OrderWorkflow)
	for _, a := range []interface{}{ReserveStock, ChargeCard, ShipOrder, ReleaseStock, RefundCard} {
		engine.RegisterActivity(a)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() { _ = engine.ServeMetrics(ctx, ":9090") }()
	if err := engine.Start(ctx); err != nil {
		log.Print(err)
	}
}

// Activities classify their errors: a business error fails the activity at
// once, a retryable error is retried by the preset's retry policy.
func Example_errors() {
	declined := temporalcommon.NewBusinessError("CardDeclined", "card declined by the issuer", nil)
	timeout := temporalcommon.NewRetryableError("payment gateway timeout", context.DeadlineExceeded)

	fmt.Println(temporalcommon.IsBusinessError(declined, "CardDeclined"))
	fmt.Println(temporalcommon.IsBusinessError(timeout, "CardDeclined"))
	fmt.Println(errors.Is(timeout, context.DeadlineExceeded))
	// Output:
	// true
	// false
	// true
}

// An activity with a side effect runs it once per idempotency key: a retry
// after a lost completion gets the recorded result, and concurrent attempts
// wait for the one that holds the key. Forward the key to services that
// accept one.
func Example_idempotency() {
	store := temporalcommon.NewInMemoryIdempotencyStore() // in production: NewRedisIdempotencyStore

	chargeActivity := func(ctx context.Context, orderID string) (string, error) {
		key := temporalcommon.IdempotencyKey(activity.GetInfo(ctx)) // {WorkflowID}/{RunID}/{ActivityID}
		var receipt string
		err := temporalcommon.ExecuteIdempotent(ctx, store, key, &receipt, func() error {
			var err error
			receipt, err = chargeWithGateway(ctx, orderID, key)
			return err
		})
		return receipt, err
	}
	_ = chargeActivity
}

// Payloads are encrypted with AES-256-GCM before they leave the process, so
// workflow inputs, results and failure messages are stored encrypted. Set
// Config.Encryption to the key provider to use it in an Engine.
func Example_encryption() {
	keys, err := temporalcommon.NewStaticKeyProvider("2026-12", map[string][]byte{
		"2026-12": loadEncryptionKey(),
	})
	if err != nil {
		log.Fatal(err)
	}
	dc := temporalcommon.NewEncryptedDataConverter(keys)

	payload, err := dc.ToPayload("card 4111 1111 1111 1111")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("encoding:", string(payload.GetMetadata()["encoding"]))
	fmt.Println("plaintext stored:", bytes.Contains(payload.GetData(), []byte("4111")))

	var decoded string
	if err := dc.FromPayload(payload, &decoded); err != nil {
		log.Fatal(err)
	}
	fmt.Println("decoded:", decoded)
	// Output:
	// encoding: binary/encrypted
	// plaintext stored: false
	// decoded: card 4111 1111 1111 1111
}

// The Temporal Web UI decodes encrypted payloads through a codec server
// called from the browser. Allow the UI's origin and check the access token
// it forwards.
func Example_codecServer() {
	keys, err := temporalcommon.NewStaticKeyProvider("2026-12", map[string][]byte{
		"2026-12": loadEncryptionKey(),
	})
	if err != nil {
		log.Fatal(err)
	}
	http.Handle("/codec/", temporalcommon.NewCodecServer(temporalcommon.CodecServerOptions{
		AllowedOrigins: []string{"https://temporal-ui.example.com"},
		Authorize: func(r *http.Request) error {
			return verifyBearerToken(r.Header.Get("Authorization"))
		},
	}, temporalcommon.NewEncryptionCodec(keys)))
	log.Fatal(http.ListenAndServeTLS(":8443", "codec.crt", "codec.key", nil))
}

// Call UpsertSchedule on every deploy: it creates the schedule, updates it
// when the options change and keeps a paused schedule paused.
func Example_schedule() {
	engine, err := temporalcommon.New(temporalcommon.Config{TaskQueue: "reports"})
	if err != nil {
		log.Fatal(err)
	}
	err = temporalcommon.UpsertSchedule(context.Background(), engine.Client(), engine.TaskQueue(),
		DailyReportWorkflow, "eu-west", temporalcommon.ScheduleOptions{
			ScheduleID:     "daily-report-eu-west",
			CronExpression: "0 6 * * *",
		})
	if err != nil {
		log.Fatal(err)
	}
}

// A workflow waits for a decision addressed to its approval ID. The service
// that receives the decision submits it with SubmitApproval, which uses the
// workflow Update API: a decision from someone who is not an approver is
// rejected and never reaches the workflow history.
func ExampleWaitForApproval() {
	refundWorkflow := func(ctx workflow.Context, refundID string) error {
		approval, err := temporalcommon.WaitForApproval(ctx, temporalcommon.ApprovalRequest{
			ApprovalID: refundID,
			Approvers:  []string{"alice", "bob"},
			Timeout:    48 * time.Hour,
		})
		if err != nil {
			return err
		}
		if approval.TimedOut || !approval.Approved {
			return temporalcommon.NewBusinessError("RefundNotApproved", approval.Comment, nil)
		}
		return nil // continue with the refund
	}
	_ = refundWorkflow

	// In the service that receives the decision:
	var c client.Client // engine.Client()
	_, err := temporalcommon.SubmitApproval(context.Background(), c, "refund-workflow-r-42",
		temporalcommon.ApprovalResult{ApprovalID: "r-42", Approved: true, ApproverID: "alice"})
	if err != nil {
		log.Print(err) // e.g. "alice" is not an approver
	}
}

// Run one activity per item with at most 10 running at a time.
func ExampleExecuteParallelWithOptions() {
	sendReceipts := func(ctx workflow.Context, customerIDs []string) error {
		ctx = temporalcommon.WithNotificationOptions(ctx)
		calls := make([]temporalcommon.ActivityCall, len(customerIDs))
		for i, id := range customerIDs {
			calls[i] = temporalcommon.ActivityCall{Fn: SendReceipt, Args: []interface{}{id}}
		}
		results, err := temporalcommon.ExecuteParallelWithOptions(ctx, calls,
			temporalcommon.ParallelOptions{MaxConcurrency: 10})
		for _, r := range results {
			if r.Err != nil {
				workflow.GetLogger(ctx).Warn("receipt not sent", "customer", customerIDs[r.Index], "error", r.Err)
			}
		}
		return err
	}
	_ = sendReceipts
}

// Warn after one hour and breach after four, each at most once per workflow,
// from durable timers: no polling, no duplicate alerts across workers. Each
// level increments temporal_common_sla_breach_total and calls PageOnCall.
func ExampleWatchSLA() {
	reviewWorkflow := func(ctx workflow.Context, caseID string) error {
		stop := temporalcommon.WatchSLA(ctx, temporalcommon.SLAPolicy{
			WarnAfter:        time.Hour,
			BreachAfter:      4 * time.Hour,
			OnBreachActivity: PageOnCall,
		})
		defer stop()
		// ... the review steps ...
		return nil
	}
	_ = reviewWorkflow
}
