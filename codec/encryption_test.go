package codec_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	"github.com/yourorg/temporal-common/codec"
)

func newKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	_, err := rand.Read(k)
	require.NoError(t, err)
	return k
}

func provider(t *testing.T, current string, keys map[string][]byte) *codec.StaticKeyProvider {
	t.Helper()
	p, err := codec.NewStaticKeyProvider(current, keys)
	require.NoError(t, err)
	return p
}

func encode(t *testing.T, dc converter.DataConverter, v interface{}) *commonpb.Payload {
	t.Helper()
	p, err := dc.ToPayload(v)
	require.NoError(t, err)
	return p
}

func TestEncryptionCodec_RoundTrip_AndCiphertextHidesPlaintext(t *testing.T) {
	dc := codec.NewDataConverter(provider(t, "k1", map[string][]byte{"k1": newKey(t)}))

	p := encode(t, dc, "customer-ssn-123-45-6789")

	assert.Equal(t, codec.MetadataEncoding, string(p.Metadata["encoding"]))
	assert.Equal(t, "k1", string(p.Metadata[codec.MetadataKeyID]))
	assert.False(t, bytes.Contains(p.Data, []byte("customer-ssn")), "plaintext must not appear in the payload")

	var got string
	require.NoError(t, dc.FromPayload(p, &got))
	assert.Equal(t, "customer-ssn-123-45-6789", got)
}

func TestEncryptionCodec_RandomNonce(t *testing.T) {
	dc := codec.NewDataConverter(provider(t, "k1", map[string][]byte{"k1": newKey(t)}))
	a, b := encode(t, dc, "same"), encode(t, dc, "same")
	assert.NotEqual(t, a.Data, b.Data, "identical values must not produce identical ciphertext")
}

func TestEncryptionCodec_KeyRotation(t *testing.T) {
	k1, k2 := newKey(t), newKey(t)
	before := codec.NewDataConverter(provider(t, "k1", map[string][]byte{"k1": k1}))
	old := encode(t, before, "written before rotation")

	after := codec.NewDataConverter(provider(t, "k2", map[string][]byte{"k1": k1, "k2": k2}))

	var got string
	require.NoError(t, after.FromPayload(old, &got), "payloads encrypted with the old key must still decrypt")
	assert.Equal(t, "written before rotation", got)

	fresh := encode(t, after, "written after rotation")
	assert.Equal(t, "k2", string(fresh.Metadata[codec.MetadataKeyID]), "new payloads must use the current key")
}

func TestEncryptionCodec_TamperedData_Fails(t *testing.T) {
	dc := codec.NewDataConverter(provider(t, "k1", map[string][]byte{"k1": newKey(t)}))
	p := encode(t, dc, "amount=100")
	p.Data[len(p.Data)-1] ^= 0x01

	var got string
	err := dc.FromPayload(p, &got)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tampered")
	assert.Empty(t, got)
}

func TestEncryptionCodec_SwappedKeyID_Fails(t *testing.T) {
	// The key ID is authenticated: relabelling a payload with another valid
	// key ID must not decrypt.
	keys := map[string][]byte{"k1": newKey(t), "k2": newKey(t)}
	dc := codec.NewDataConverter(provider(t, "k1", keys))
	p := encode(t, dc, "x")
	p.Metadata[codec.MetadataKeyID] = []byte("k2")

	var got string
	require.Error(t, dc.FromPayload(p, &got))
}

func TestEncryptionCodec_UnknownKeyID_Fails(t *testing.T) {
	writer := codec.NewDataConverter(provider(t, "retired", map[string][]byte{"retired": newKey(t)}))
	p := encode(t, writer, "x")

	reader := codec.NewDataConverter(provider(t, "k2", map[string][]byte{"k2": newKey(t)}))
	var got string
	err := reader.FromPayload(p, &got)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown encryption key")
}

func TestEncryptionCodec_TruncatedPayload_Fails(t *testing.T) {
	dc := codec.NewDataConverter(provider(t, "k1", map[string][]byte{"k1": newKey(t)}))
	p := encode(t, dc, "x")
	p.Data = p.Data[:5]

	var got string
	require.Error(t, dc.FromPayload(p, &got))
}

func TestEncryptionCodec_UnencryptedPayload_PassesThrough(t *testing.T) {
	plain, err := converter.GetDefaultDataConverter().ToPayload("legacy value")
	require.NoError(t, err)

	dc := codec.NewDataConverter(provider(t, "k1", map[string][]byte{"k1": newKey(t)}))
	var got string
	require.NoError(t, dc.FromPayload(plain, &got))
	assert.Equal(t, "legacy value", got)
}

func TestNewStaticKeyProvider_Validation(t *testing.T) {
	_, err := codec.NewStaticKeyProvider("", map[string][]byte{"k": newKey(t)})
	assert.Error(t, err, "missing current key ID")

	_, err = codec.NewStaticKeyProvider("k2", map[string][]byte{"k1": newKey(t)})
	assert.Error(t, err, "current key not in the set")

	_, err = codec.NewStaticKeyProvider("k1", map[string][]byte{"k1": make([]byte, 16)})
	assert.Error(t, err, "AES-128 key must be rejected")
}

func TestNewStaticKeyProvider_CopiesKeys(t *testing.T) {
	k := newKey(t)
	original := append([]byte(nil), k...)
	p := provider(t, "k1", map[string][]byte{"k1": k})
	k[0] ^= 0xFF // caller reuses its buffer

	got, err := p.Key("k1")
	require.NoError(t, err)
	assert.Equal(t, original, got)
}

func TestCodecHTTPHandler_RemoteRoundTrip(t *testing.T) {
	encryption := codec.NewEncryptionCodec(provider(t, "k1", map[string][]byte{"k1": newKey(t)}))
	srv := httptest.NewServer(codec.NewCodecHTTPHandler(encryption))
	defer srv.Close()

	// A worker or the CLI using the remote codec gets the same encryption.
	remote := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(),
		converter.NewRemotePayloadCodec(converter.RemotePayloadCodecOptions{Endpoint: srv.URL}))

	p := encode(t, remote, "via codec server")
	assert.Equal(t, codec.MetadataEncoding, string(p.Metadata["encoding"]))

	var got string
	require.NoError(t, remote.FromPayload(p, &got))
	assert.Equal(t, "via codec server", got)
}

// ---------------------------------------------------------------------------
// End-to-end through the SDK: workflow input, activity input/result and the
// workflow result all travel through the encrypting data converter.
// ---------------------------------------------------------------------------

func greetActivity(_ context.Context, name string) (string, error) { return "hello " + name, nil }

func greetWorkflow(ctx workflow.Context, name string) (string, error) {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute})
	var out string
	err := workflow.ExecuteActivity(ctx, greetActivity, name).Get(ctx, &out)
	return out, err
}

// countingProvider counts encryptions so the end-to-end test can prove the
// SDK really sent payloads through the codec.
type countingProvider struct {
	codec.KeyProvider
	encrypts atomic.Int32
}

func (c *countingProvider) CurrentKeyID() string {
	c.encrypts.Add(1)
	return c.KeyProvider.CurrentKeyID()
}

func TestEncryptionCodec_EndToEndWorkflow(t *testing.T) {
	keys := &countingProvider{KeyProvider: provider(t, "k1", map[string][]byte{"k1": newKey(t)})}
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.SetDataConverter(codec.NewDataConverter(keys))
	env.RegisterActivity(greetActivity)

	env.ExecuteWorkflow(greetWorkflow, "alice")

	require.True(t, env.IsWorkflowCompleted())
	require.NoError(t, env.GetWorkflowError())
	var out string
	require.NoError(t, env.GetWorkflowResult(&out))
	assert.Equal(t, "hello alice", out)
	assert.Greater(t, keys.encrypts.Load(), int32(0), "payloads must have been encrypted on the way")
}
