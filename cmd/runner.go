// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"
)

func commandContext(cmd *cobra.Command) context.Context {
	if cmd == nil {
		return context.Background()
	}
	return cmp.Or(cmd.Context(), context.Background())
}

// component is a named unit of work supervised by a lifecycle. run must return
// when its context is cancelled. stop is optional and is called once shutdown
// begins, for servers whose run does not observe the context.
type component struct {
	name    string
	oneShot bool
	run     func(ctx context.Context) error
	stop    func(ctx context.Context) error
}

// lifecycle supervises the components of a command: it stops every component
// when the parent context is cancelled, a termination signal arrives, or any
// component returns, and bounds the whole stop path by shutdownTimeout.
type lifecycle struct {
	logger          *slog.Logger
	shutdownTimeout time.Duration
	// cleanups run after components have drained, within the same budget.
	cleanups *cleanupStack
	// notify derives a context cancelled on termination signals. Defaults to
	// SIGINT/SIGTERM via signal.NotifyContext.
	notify func(context.Context) (context.Context, context.CancelFunc)
}

type componentResult struct {
	name string
	err  error
}

// run starts every component and blocks until shutdown has completed or the
// shutdown budget is exhausted. Component failures and shutdown failures are
// joined, so callers can detect the originating error with errors.Is.
func (l lifecycle) run(parent context.Context, components ...component) error {
	notify := l.notify
	if notify == nil {
		notify = func(ctx context.Context) (context.Context, context.CancelFunc) {
			return signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
		}
	}
	signalCtx, stopSignals := notify(parent)
	defer stopSignals()

	runCtx, cancel := context.WithCancel(signalCtx)
	defer cancel()

	results := make(chan componentResult, len(components))
	running := make(map[string]bool, len(components))
	oneShots := make(map[string]bool, len(components))
	for _, c := range components {
		running[c.name] = true
		oneShots[c.name] = c.oneShot
		go func() {
			results <- componentResult{name: c.name, err: c.run(runCtx)}
		}()
	}

	var errs []error
	record := func(res componentResult, shuttingDown bool) {
		delete(running, res.name)
		l.logger.InfoContext(parent, "Component stopped", "component", res.name)
		if res.err == nil || (shuttingDown && !oneShots[res.name] && errors.Is(res.err, context.Canceled)) {
			return
		}
		errs = append(errs, fmt.Errorf("%s component failed: %w", res.name, res.err))
	}

	if len(components) > 0 {
		select {
		case res := <-results:
			record(res, signalCtx.Err() != nil)
		case <-runCtx.Done():
			l.logger.InfoContext(parent, "Shutdown requested", "cause", context.Cause(runCtx))
		}
	}
	cancel()

	shutdownCtx, cancelShutdown := context.WithTimeout(context.WithoutCancel(parent), l.shutdownTimeout)
	defer cancelShutdown()

	// Reserve a portion of the shared shutdown budget for post-drain client/telemetry cleanup
	// so forced server stops do not hand cleanup an already-expired context.
	stopCtx, cancelStop := context.WithDeadline(shutdownCtx, time.Now().Add(l.shutdownTimeout*4/5))
	defer cancelStop()

	var wg sync.WaitGroup
	stopErrs := make(chan error, len(components))
	for _, c := range components {
		if c.stop == nil {
			continue
		}
		wg.Go(func() {
			if err := callBounded(stopCtx, c.name+" shutdown", c.stop); err != nil {
				stopErrs <- err
			}
		})
	}

	for len(running) > 0 {
		select {
		case res := <-results:
			record(res, true)
		case <-shutdownCtx.Done():
			blocked := make([]string, 0, len(running))
			for name := range running {
				blocked = append(blocked, name)
			}
			slices.Sort(blocked)
			errs = append(errs, fmt.Errorf("components %v did not stop within shutdown timeout %s: %w", blocked, l.shutdownTimeout, shutdownCtx.Err()))
			clear(running)
		}
	}

	wg.Wait()
	close(stopErrs)
	for err := range stopErrs {
		errs = append(errs, err)
	}

	if l.cleanups != nil {
		if err := l.cleanups.run(shutdownCtx); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// callBounded calls fn and waits for it at most until ctx is done. A hook that
// ignores ctx keeps running in the background, but the caller stops waiting.
func callBounded(ctx context.Context, name string, fn func(context.Context) error) error {
	done := make(chan error, 1)
	go func() { done <- fn(ctx) }()

	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("%s failed: %w", name, err)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%s did not finish within shutdown timeout: %w", name, ctx.Err())
	}
}

type cleanupHook struct {
	name string
	fn   func(context.Context) error
}

// cleanupStack runs registered cleanup hooks once, in reverse registration
// order, so resources acquired later are released first.
type cleanupStack struct {
	mu    sync.Mutex
	hooks []cleanupHook
	ran   bool
}

func (s *cleanupStack) push(name string, fn func(context.Context) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hooks = append(s.hooks, cleanupHook{name: name, fn: fn})
}

// run executes the hooks within ctx. Subsequent calls are no-ops.
func (s *cleanupStack) run(ctx context.Context) error {
	s.mu.Lock()
	if s.ran {
		s.mu.Unlock()
		return nil
	}
	s.ran = true
	hooks := slices.Clone(s.hooks)
	s.mu.Unlock()

	var errs []error
	for _, hook := range slices.Backward(hooks) {
		if err := callBounded(ctx, hook.name+" cleanup", hook.fn); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// runWithin executes the hooks with a fresh budget. It is meant for deferred
// cleanup on paths that never reached a lifecycle, which owns the budget otherwise.
func (s *cleanupStack) runWithin(timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return s.run(ctx)
}

// httpServerComponent supervises an HTTP server. Graceful shutdown falls back to
// closing active connections when the shutdown budget expires.
func httpServerComponent(name string, srv *http.Server, logger *slog.Logger) component {
	return component{
		name: name,
		run: func(ctx context.Context) error {
			logger.InfoContext(ctx, "Starting HTTP server", "component", name, "address", srv.Addr)
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		},
		stop: func(ctx context.Context) error {
			if err := srv.Shutdown(ctx); err != nil {
				return errors.Join(err, srv.Close())
			}
			return nil
		},
	}
}

// grpcServer is the subset of server/grpc.Server supervised by a lifecycle.
type grpcServer interface {
	Start() error
	GracefulStop()
	Stop()
}

// grpcServerComponent supervises a gRPC server. Graceful stop waits for
// in-flight RPCs until the shutdown budget expires, then forces a stop.
func grpcServerComponent(name string, srv grpcServer) component {
	return component{
		name: name,
		run: func(context.Context) error {
			if err := srv.Start(); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, grpc.ErrServerStopped) {
				return err
			}
			return nil
		},
		stop: func(ctx context.Context) error {
			stopped := make(chan struct{})
			go func() {
				srv.GracefulStop()
				close(stopped)
			}()
			select {
			case <-stopped:
				return nil
			case <-ctx.Done():
				srv.Stop()
				<-stopped
				return fmt.Errorf("graceful stop interrupted, forced stop: %w", ctx.Err())
			}
		},
	}
}
