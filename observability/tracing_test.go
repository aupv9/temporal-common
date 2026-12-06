package observability_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"

	"github.com/aupv9/temporal-common/observability"
)

// collector is a minimal OTLP/gRPC trace receiver.
type collector struct {
	coltracepb.UnimplementedTraceServiceServer
	requests chan *coltracepb.ExportTraceServiceRequest
}

func (c *collector) Export(_ context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	c.requests <- req
	return &coltracepb.ExportTraceServiceResponse{}, nil
}

func startCollector(t *testing.T) (string, chan *coltracepb.ExportTraceServiceRequest) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	c := &collector{requests: make(chan *coltracepb.ExportTraceServiceRequest, 8)}
	coltracepb.RegisterTraceServiceServer(srv, c)
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(srv.Stop)
	return l.Addr().String(), c.requests
}

func TestSetupTracing_DisabledWithoutEndpoint(t *testing.T) {
	tp, shutdown, err := observability.SetupTracing(observability.TracingConfig{})

	require.NoError(t, err)
	assert.Nil(t, tp)
	assert.NoError(t, shutdown(context.Background()))
}

func TestSetupTracing_ExportsSpansWithTheServiceResource(t *testing.T) {
	previous := otel.GetTracerProvider()
	t.Cleanup(func() { otel.SetTracerProvider(previous) })
	addr, requests := startCollector(t)

	tp, shutdown, err := observability.SetupTracing(observability.TracingConfig{
		OTLPEndpoint:   addr,
		ServiceName:    "orders",
		ServiceVersion: "1.2.3",
		Insecure:       true,
	})
	require.NoError(t, err)
	assert.Equal(t, tp, otel.GetTracerProvider(), "registered as the global provider")

	_, span := otel.Tracer("test").Start(context.Background(), "RunWorkflow:Order")
	span.End()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, shutdown(ctx), "shutdown flushes pending spans")

	select {
	case req := <-requests:
		rs := req.GetResourceSpans()[0]
		attrs := map[string]string{}
		for _, kv := range rs.GetResource().GetAttributes() {
			attrs[kv.GetKey()] = kv.GetValue().GetStringValue()
		}
		assert.Equal(t, "orders", attrs["service.name"])
		assert.Equal(t, "1.2.3", attrs["service.version"])
		assert.Equal(t, "RunWorkflow:Order", rs.GetScopeSpans()[0].GetSpans()[0].GetName())
	default:
		t.Fatal("no spans reached the collector")
	}
}
