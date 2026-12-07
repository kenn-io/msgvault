package lifecycle

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"go.uber.org/fx"
)

// Workers owns an application's background goroutines so that none outlives
// the dependencies it uses.
//
// A worker runs until the context its function was built with ends. Workers
// does not cancel that context: the application cancels it in a stop hook
// registered after Attach, which therefore runs before the workers are joined.
type Workers struct {
	mu       sync.Mutex
	holding  bool
	held     []heldWorker
	stopping bool
	running  map[string]int
	idle     chan struct{} // closed while no worker is running
}

type heldWorker struct {
	name string
	run  func()
}

// NewWorkers returns a group whose workers start as soon as they are added.
func NewWorkers() *Workers {
	idle := make(chan struct{})
	close(idle)
	return &Workers{running: map[string]int{}, idle: idle}
}

// Hold defers the workers added from now on until the hook Attach registers
// starts them.
// An application holds its workers while it is being built so that none
// starts before startup has succeeded.
func (w *Workers) Hold() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.stopping {
		w.holding = true
	}
}

// Go adds a worker. It reports false, without running the worker, once the
// group has begun to stop.
func (w *Workers) Go(name string, run func()) bool {
	if run == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopping {
		return false
	}
	if w.holding {
		w.held = append(w.held, heldWorker{name: name, run: run})
		return true
	}
	w.launchLocked(name, run)
	return true
}

// launchLocked starts run and tracks it until it returns.
func (w *Workers) launchLocked(name string, run func()) {
	if len(w.running) == 0 {
		w.idle = make(chan struct{})
	}
	w.running[name]++
	go func() {
		defer func() {
			w.mu.Lock()
			if w.running[name]--; w.running[name] == 0 {
				delete(w.running, name)
			}
			if len(w.running) == 0 {
				close(w.idle)
			}
			w.mu.Unlock()
		}()
		run()
	}()
}

// Attach hands the group to fx. Its start hook starts the held workers in the
// order they were added, after the start hooks registered before Attach. Its
// stop hook is Wait, so every worker is joined before fx stops anything
// registered before Attach.
func (w *Workers) Attach(lc fx.Lifecycle) {
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			w.mu.Lock()
			defer w.mu.Unlock()
			held := w.held
			w.held = nil
			w.holding = false
			for _, worker := range held {
				w.launchLocked(worker.name, worker.run)
			}
			return nil
		},
		OnStop: w.Wait,
	})
}

// Wait refuses new workers and blocks until every running worker has
// returned. When ctx ends first it names the workers still running.
func (w *Workers) Wait(ctx context.Context) error {
	w.mu.Lock()
	w.stopping = true
	w.holding = false
	w.held = nil
	idle := w.idle
	w.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
	}
	w.mu.Lock()
	names := slices.Sorted(maps.Keys(w.running))
	w.mu.Unlock()
	if len(names) == 0 {
		return nil
	}
	return fmt.Errorf("workers did not stop: %s: %w", strings.Join(names, ", "), context.Cause(ctx))
}
