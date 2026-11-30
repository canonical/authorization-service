// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package cmd

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/authorization-service/internal/health"
)

func testLifecycle(timeout time.Duration, cleanups *cleanupStack) lifecycle {
	return lifecycle{
		logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		shutdownTimeout: timeout,
		cleanups:        cleanups,
	}
}

// waitForCancel is a cooperative component that exits when its context ends.
func waitForCancel(name string, started chan<- struct{}) component {
	return component{name: name, run: func(ctx context.Context) error {
		if started != nil {
			started <- struct{}{}
		}
		<-ctx.Done()
		return ctx.Err()
	}}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

func TestLifecycle_ParentCancellationStopsComponentsAndRunsCleanup(t *testing.T) {
	cleanups := &cleanupStack{}
	var cleaned atomic.Int32
	cleanups.push("telemetry", func(context.Context) error { cleaned.Add(1); return nil })

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{}, 2)
	done := make(chan error, 1)
	go func() {
		done <- testLifecycle(time.Second, cleanups).run(ctx, waitForCancel("worker", started), waitForCancel("reaper", started))
	}()
	<-started
	<-started
	cancel()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("lifecycle did not stop after parent cancellation")
	}
	assert.Equal(t, int32(1), cleaned.Load())
}

func TestLifecycle_TerminationSignalStopsComponents(t *testing.T) {
	started := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- testLifecycle(time.Second, nil).run(context.Background(), waitForCancel("worker", started))
	}()
	<-started

	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("lifecycle did not stop after SIGTERM")
	}
}

func TestLifecycle_ComponentFailureCancelsSiblingsAndPreservesError(t *testing.T) {
	errBoom := errors.New("boom")
	siblingStopped := make(chan struct{})
	sibling := component{name: "health", run: func(ctx context.Context) error {
		<-ctx.Done()
		close(siblingStopped)
		return nil
	}}
	failing := component{name: "worker", run: func(context.Context) error { return errBoom }}

	err := testLifecycle(time.Second, nil).run(context.Background(), sibling, failing)

	require.ErrorIs(t, err, errBoom)
	assert.ErrorContains(t, err, "worker component failed")
	select {
	case <-siblingStopped:
	default:
		t.Fatal("sibling component was not cancelled and drained")
	}
}

func TestLifecycle_SimultaneousFailuresAreAllReported(t *testing.T) {
	errA, errB := errors.New("a failed"), errors.New("b failed")
	release := make(chan struct{})
	a := component{name: "a", run: func(context.Context) error { <-release; return errA }}
	b := component{name: "b", run: func(context.Context) error { <-release; return errB }}
	close(release)

	err := testLifecycle(time.Second, nil).run(context.Background(), a, b)

	require.ErrorIs(t, err, errA)
	require.ErrorIs(t, err, errB)
}

func TestLifecycle_OneShotCompletionReturnsWithoutSignal(t *testing.T) {
	cleanups := &cleanupStack{}
	var cleaned atomic.Bool
	cleanups.push("integrations", func(context.Context) error { cleaned.Store(true); return nil })
	var calls atomic.Int32

	start := time.Now()
	err := testLifecycle(time.Second, cleanups).run(context.Background(), component{name: "reaper", run: func(context.Context) error {
		calls.Add(1)
		return nil
	}})

	require.NoError(t, err)
	assert.Equal(t, int32(1), calls.Load())
	assert.True(t, cleaned.Load())
	assert.Less(t, time.Since(start), 500*time.Millisecond)
}

func TestLifecycle_CleanupRunsAfterCooperativeComponentsDrain(t *testing.T) {
	var drained atomic.Bool
	cleanups := &cleanupStack{}
	var drainedAtCleanup atomic.Bool
	cleanups.push("postgres", func(context.Context) error { drainedAtCleanup.Store(drained.Load()); return nil })
	slowDrain := component{name: "worker", run: func(ctx context.Context) error {
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond)
		drained.Store(true)
		return nil
	}}
	trigger := component{name: "trigger", run: func(context.Context) error { return nil }}

	require.NoError(t, testLifecycle(time.Second, cleanups).run(context.Background(), slowDrain, trigger))
	assert.True(t, drainedAtCleanup.Load(), "clients must close only after components drain")
}

func TestLifecycle_NonCooperativeComponentIsBoundedAndNamed(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	cleanups := &cleanupStack{}
	var cleaned atomic.Bool
	cleanups.push("telemetry", func(context.Context) error { cleaned.Store(true); return nil })
	stuck := component{name: "stuck", run: func(context.Context) error { <-release; return nil }}
	trigger := component{name: "trigger", run: func(context.Context) error { return nil }}

	start := time.Now()
	err := testLifecycle(100*time.Millisecond, cleanups).run(context.Background(), stuck, trigger)

	require.ErrorContains(t, err, "[stuck] did not stop within shutdown timeout")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), time.Second)
	assert.True(t, cleaned.Load(), "cleanup must still be attempted after a drain timeout")
}

func TestLifecycle_BlockingStopAndCleanupShareOneBudget(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	cleanups := &cleanupStack{}
	cleanups.push("telemetry", func(context.Context) error { <-release; return nil })
	blockingStop := component{
		name: "grpc",
		run:  func(ctx context.Context) error { <-ctx.Done(); return nil },
		stop: func(context.Context) error { <-release; return nil },
	}
	trigger := component{name: "trigger", run: func(context.Context) error { return nil }}

	start := time.Now()
	err := testLifecycle(120*time.Millisecond, cleanups).run(context.Background(), blockingStop, trigger)

	require.ErrorContains(t, err, "grpc shutdown did not finish within shutdown timeout")
	require.ErrorContains(t, err, "telemetry cleanup did not finish within shutdown timeout")
	assert.Less(t, time.Since(start), 200*time.Millisecond, "stop and cleanup must not each receive a fresh timeout")
}

func TestCleanupStack_RunsOnceInReverseOrder(t *testing.T) {
	s := &cleanupStack{}
	var order []string
	var mu sync.Mutex
	for _, name := range []string{"telemetry", "integrations"} {
		s.push(name, func(context.Context) error { mu.Lock(); order = append(order, name); mu.Unlock(); return nil })
	}

	require.NoError(t, s.runWithin(time.Second))
	require.NoError(t, s.runWithin(time.Second))

	assert.Equal(t, []string{"integrations", "telemetry"}, order)
}

func TestCleanupStack_JoinsHookErrors(t *testing.T) {
	errClose := errors.New("close failed")
	s := &cleanupStack{}
	s.push("sts", func(context.Context) error { return errClose })

	err := s.runWithin(time.Second)

	require.ErrorIs(t, err, errClose)
	assert.ErrorContains(t, err, "sts cleanup failed")
}

func TestHTTPServerComponent_ServesUntilShutdownThenRefusesConnections(t *testing.T) {
	addr := freeAddr(t)
	healthComponent := httpServerComponent("health", health.NewServer(addr), slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- testLifecycle(time.Second, nil).run(ctx, healthComponent) }()

	require.Eventually(t, func() bool {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 2*time.Second, 10*time.Millisecond)

	cancel()
	require.NoError(t, <-done)
	_, err := http.Get("http://" + addr + "/healthz")
	require.Error(t, err, "health endpoint must stop accepting connections after shutdown")
}

func TestHTTPServerComponent_BindFailureStopsSiblings(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	siblingStopped := make(chan struct{})
	sibling := component{name: "worker", run: func(ctx context.Context) error { <-ctx.Done(); close(siblingStopped); return nil }}

	err = testLifecycle(time.Second, nil).run(context.Background(), sibling, httpServerComponent("health", health.NewServer(ln.Addr().String()), logger))

	require.ErrorContains(t, err, "health component failed")
	<-siblingStopped
}

// fakeGRPCServer blocks GracefulStop until Stop is called, like an in-flight RPC.
type fakeGRPCServer struct {
	served   chan struct{}
	forced   chan struct{}
	stopOnce sync.Once
	stopped  atomic.Bool
}

func newFakeGRPCServer() *fakeGRPCServer {
	return &fakeGRPCServer{served: make(chan struct{}), forced: make(chan struct{})}
}

func (f *fakeGRPCServer) Start() error { <-f.served; return nil }
func (f *fakeGRPCServer) GracefulStop() {
	<-f.forced
	f.stopOnce.Do(func() { close(f.served) })
}
func (f *fakeGRPCServer) Stop() {
	f.stopped.Store(true)
	close(f.forced)
}

func TestGRPCServerComponent_ForceStopsAtDeadline(t *testing.T) {
	srv := newFakeGRPCServer()
	trigger := component{name: "trigger", run: func(context.Context) error { return nil }}

	start := time.Now()
	err := testLifecycle(100*time.Millisecond, nil).run(context.Background(), grpcServerComponent("grpc", srv), trigger)

	// The forced stop and the drain deadline race at the same instant, so only
	// require that shutdown reported the gRPC server and forced it to stop.
	require.ErrorContains(t, err, "grpc shutdown")
	assert.Eventually(t, srv.stopped.Load, time.Second, 10*time.Millisecond)
	assert.Less(t, time.Since(start), time.Second)
}

func TestLifecycle_OneShotInterruptedReturnsError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	oneShot := component{
		name:    "reaper",
		oneShot: true,
		run: func(runCtx context.Context) error {
			<-runCtx.Done()
			return runCtx.Err()
		},
	}

	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	err := testLifecycle(200*time.Millisecond, nil).run(ctx, oneShot)
	require.ErrorIs(t, err, context.Canceled)
}

func TestLifecycle_CleanupRunsWithLiveContextAfterForcedGRPCStop(t *testing.T) {
	srv := newFakeGRPCServer()
	trigger := component{name: "trigger", run: func(context.Context) error { return nil }}

	var cleanupCtxErr error
	cleanups := &cleanupStack{}
	cleanups.push("postgres", func(ctx context.Context) error {
		cleanupCtxErr = ctx.Err()
		return nil
	})

	err := testLifecycle(200*time.Millisecond, cleanups).run(context.Background(), grpcServerComponent("grpc", srv), trigger)
	require.ErrorContains(t, err, "grpc shutdown")
	assert.NoError(t, cleanupCtxErr, "cleanup hook must receive a non-expired context after forced gRPC stop")
}
