package start

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/caesium-cloud/caesium/api"
	"github.com/caesium-cloud/caesium/internal/runlife"
	"github.com/caesium-cloud/caesium/pkg/db"
	"github.com/caesium-cloud/caesium/pkg/log"
	"golang.org/x/sync/errgroup"
)

const defaultShutdownGracePeriod = 30 * time.Second

type shutdownConfig struct {
	supervisor       *runlife.Supervisor
	cancel           context.CancelFunc
	gracePeriod      time.Duration
	apiShutdown      func(context.Context) error
	internalShutdown func(context.Context) error
	pprofShutdown    func(context.Context) error
	closeDB          func() error
}

type shutdownCoordinator struct {
	once sync.Once
	wg   sync.WaitGroup

	supervisor       *runlife.Supervisor
	cancel           context.CancelFunc
	gracePeriod      time.Duration
	apiShutdown      func(context.Context) error
	internalShutdown func(context.Context) error
	pprofShutdown    func(context.Context) error
	closeDB          func() error

	err error
}

var (
	activeShutdownMu sync.Mutex
	activeShutdown   *shutdownCoordinator
)

func newShutdownCoordinator(config shutdownConfig) *shutdownCoordinator {
	if config.gracePeriod <= 0 {
		config.gracePeriod = defaultShutdownGracePeriod
	}
	if config.apiShutdown == nil {
		config.apiShutdown = api.Shutdown
	}
	if config.internalShutdown == nil {
		config.internalShutdown = func(context.Context) error { return nil }
	}
	if config.pprofShutdown == nil {
		config.pprofShutdown = func(context.Context) error { return nil }
	}
	if config.closeDB == nil {
		config.closeDB = func() error {
			return db.DefaultRouter().Close()
		}
	}

	return &shutdownCoordinator{
		cancel:           config.cancel,
		supervisor:       config.supervisor,
		gracePeriod:      config.gracePeriod,
		apiShutdown:      config.apiShutdown,
		internalShutdown: config.internalShutdown,
		pprofShutdown:    config.pprofShutdown,
		closeDB:          config.closeDB,
	}
}

func activateShutdownCoordinator(coordinator *shutdownCoordinator) func() {
	activeShutdownMu.Lock()
	previous := activeShutdown
	activeShutdown = coordinator
	activeShutdownMu.Unlock()

	return func() {
		activeShutdownMu.Lock()
		if activeShutdown == coordinator {
			activeShutdown = previous
		}
		activeShutdownMu.Unlock()
	}
}

func (s *shutdownCoordinator) runAsync(fn func()) {
	s.wg.Go(func() {
		fn()
	})
}

func shutdown() error {
	activeShutdownMu.Lock()
	coordinator := activeShutdown
	activeShutdownMu.Unlock()

	if coordinator == nil {
		return nil
	}
	return coordinator.Shutdown()
}

func (s *shutdownCoordinator) Shutdown() error {
	if s == nil {
		return nil
	}

	s.once.Do(func() {
		s.err = s.shutdown()
	})
	return s.err
}

func (s *shutdownCoordinator) shutdown() error {
	graceCtx, cancel := context.WithTimeout(context.Background(), s.gracePeriod)
	defer cancel()

	// Cap HTTP drain at a fraction of the grace period so a slow drain cannot
	// starve the goroutine-wait phase. Background loops (e.g. the auth
	// last-used flusher) do a final DB write when their context is cancelled,
	// and that write must land before closeDB() runs. Both contexts start now,
	// so total shutdown time stays bounded by the grace period while wait() is
	// guaranteed the remainder.
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), s.gracePeriod/3)
	defer cancelDrain()

	var shutdownErrs []error
	if err := s.drainHTTP(drainCtx); err != nil {
		shutdownErrs = append(shutdownErrs, err)
	}

	if s.supervisor != nil {
		s.supervisor.CloseAndCancelCause(runlife.ErrServerShutdown)
	}
	if s.cancel != nil {
		s.cancel()
	}

	var joins errgroup.Group
	joins.Go(func() error { return s.wait(graceCtx) })
	joins.Go(func() error { return s.supervisor.Wait(graceCtx) })
	if err := joins.Wait(); err != nil {
		log.Error("shutdown timed out waiting for background routines", "error", err)
		shutdownErrs = append(shutdownErrs, err)
	}

	if err := s.closeDB(); err != nil {
		log.Error("database close failed during shutdown", "error", err)
		shutdownErrs = append(shutdownErrs, err)
	}

	return errors.Join(shutdownErrs...)
}

func (s *shutdownCoordinator) drainHTTP(ctx context.Context) error {
	var group errgroup.Group
	group.Go(func() error {
		return s.apiShutdown(ctx)
	})
	group.Go(func() error {
		return s.internalShutdown(ctx)
	})
	group.Go(func() error {
		return s.pprofShutdown(ctx)
	})
	return group.Wait()
}

func (s *shutdownCoordinator) wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
