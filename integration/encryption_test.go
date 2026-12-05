//go:build integration

package integration_test

import (
	"bytes"
	"crypto/rand"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"

	temporalcommon "github.com/aupv9/temporal-common"
	"github.com/aupv9/temporal-common/codec"
)

const secret = "4111-1111-1111-1111"

func declineWorkflow(_ workflow.Context, card string) error {
	return temporal.NewNonRetryableApplicationError("card "+card+" declined", "Declined", nil)
}

func encryptedEngine(t *testing.T) *temporalcommon.Engine {
	t.Helper()
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	keys, err := temporalcommon.NewStaticKeyProvider("k1", map[string][]byte{"k1": key})
	require.NoError(t, err)
	return startEngine(t, temporalcommon.Config{Encryption: keys}, func(e *temporalcommon.Engine) {
		e.RegisterWorkflow(echoWorkflow)
		e.RegisterWorkflow(declineWorkflow)
		e.RegisterActivity(&echoActivities{})
	})
}

// rawHistory returns every event of the run as serialized protobuf, exactly
// as stored by the server, plus the events themselves.
func rawHistory(t *testing.T, workflowID, runID string) ([]byte, []enumspb.EventType) {
	t.Helper()
	ctx := testCtx(t)
	var all []byte
	var types []enumspb.EventType
	iter := rawClient().GetWorkflowHistory(ctx, workflowID, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for iter.HasNext() {
		e, err := iter.Next()
		require.NoError(t, err)
		b, err := proto.Marshal(e)
		require.NoError(t, err)
		all = append(all, b...)
		types = append(types, e.GetEventType())
		if a := e.GetWorkflowExecutionStartedEventAttributes(); a != nil {
			for _, p := range a.GetInput().GetPayloads() {
				assert.Equal(t, codec.MetadataEncoding, string(p.GetMetadata()["encoding"]), "workflow input is encrypted")
				assert.Equal(t, "k1", string(p.GetMetadata()[codec.MetadataKeyID]))
			}
		}
	}
	return all, types
}

func TestEncryption_PayloadsAreEncryptedInHistory(t *testing.T) {
	ctx := testCtx(t)
	engine := encryptedEngine(t)

	run, err := engine.Client().ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: uniqueName(t), TaskQueue: engine.TaskQueue(),
	}, echoWorkflow, secret)
	require.NoError(t, err)
	var out string
	require.NoError(t, run.Get(ctx, &out))
	assert.Equal(t, secret, out, "the library's client decrypts transparently")

	stored, types := rawHistory(t, run.GetID(), run.GetRunID())
	assert.Contains(t, types, enumspb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED)
	assert.False(t, bytes.Contains(stored, []byte(secret)),
		"plaintext must not appear anywhere in stored history (inputs, activity args, results)")

	// Without the key, the result cannot be decoded.
	var leaked string
	err = rawClient().GetWorkflow(ctx, run.GetID(), run.GetRunID()).Get(ctx, &leaked)
	assert.Error(t, err)
	assert.Empty(t, leaked)
}

func TestEncryption_FailureMessagesAreEncryptedInHistory(t *testing.T) {
	ctx := testCtx(t)
	engine := encryptedEngine(t)

	run, err := engine.Client().ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID: uniqueName(t), TaskQueue: engine.TaskQueue(),
	}, declineWorkflow, secret)
	require.NoError(t, err)

	err = run.Get(ctx, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "card "+secret+" declined", "the library's client decodes the failure")

	stored, types := rawHistory(t, run.GetID(), run.GetRunID())
	assert.Contains(t, types, enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED)
	assert.False(t, bytes.Contains(stored, []byte(secret)), "failure message must be encrypted in history")
}
