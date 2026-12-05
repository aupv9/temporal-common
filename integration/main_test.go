//go:build integration

// Package integration runs the library against a real Temporal server (the
// Temporal CLI dev server, downloaded on first use) and, when REDIS_ADDR is
// set, a real Redis. These tests cover what the SDK test environment cannot:
// Update validators, schedules, real history length, payload encryption in
// stored history, worker shutdown, metrics and Redis Lua scripts.
//
//	REDIS_ADDR=localhost:6379 go test -tags integration -race ./integration/
//
// Redis tests are skipped when REDIS_ADDR is unset, unless
// INTEGRATION_REQUIRE_REDIS=1 (set in CI) turns the skip into a failure.
package integration_test

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/testsuite"

	temporalcommon "github.com/aupv9/temporal-common"
)

var devServer *testsuite.DevServer

func TestMain(m *testing.M) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	srv, err := testsuite.StartDevServer(ctx, testsuite.DevServerOptions{
		ClientOptions: &client.Options{Identity: "integration-tests"},
		LogLevel:      "error",
	})
	cancel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "integration: start Temporal dev server: %v\n", err)
		os.Exit(1)
	}
	devServer = srv

	code := m.Run()
	_ = srv.Stop()
	os.Exit(code)
}

// rawClient is a client without the library's converters, i.e. what anyone
// with access to the server (UI, CLI, operators) sees.
func rawClient() client.Client { return devServer.Client() }

// uniqueName returns a name unique to this test run, safe for task queues,
// workflow IDs, schedule IDs and Redis key prefixes.
func uniqueName(t *testing.T) string {
	name := strings.NewReplacer("/", "-", " ", "-").Replace(t.Name())
	return fmt.Sprintf("%s-%d", name, time.Now().UnixNano())
}

// startEngine builds an Engine against the dev server, lets register add
// workflows and activities, and runs it until the test ends. cfg.HostPort and
// cfg.TaskQueue are filled in when empty.
func startEngine(t *testing.T, cfg temporalcommon.Config, register func(e *temporalcommon.Engine)) *temporalcommon.Engine {
	t.Helper()
	if cfg.HostPort == "" {
		cfg.HostPort = devServer.FrontendHostPort()
	}
	if cfg.TaskQueue == "" {
		cfg.TaskQueue = uniqueName(t)
	}
	if cfg.Identity == "" {
		cfg.Identity = "integration-" + t.Name()
	}
	engine, err := temporalcommon.New(cfg)
	require.NoError(t, err)
	register(engine)

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- engine.Start(ctx) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(time.Minute):
			t.Error("engine did not stop within a minute")
		}
	})
	return engine
}

// redisClient returns a client for REDIS_ADDR, or skips the test.
func redisClient(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		if os.Getenv("INTEGRATION_REQUIRE_REDIS") == "1" {
			t.Fatal("REDIS_ADDR is not set but INTEGRATION_REQUIRE_REDIS=1")
		}
		t.Skip("REDIS_ADDR not set; skipping Redis integration test")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, rdb.Ping(ctx).Err(), "redis at %s", addr)
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

// freeAddr returns a loopback address with a currently free port.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}
