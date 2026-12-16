// Package worker claims runs and drives them through the harness (ADR-0001 D3, D11): a pool of
// goroutines polls the store, each claim is held with a heartbeat for as long as the harness
// works, and a claim that is lost (fenced) stops the harness at the next write.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"idp-host/internal/run"
)

// Store is what the worker needs beyond the harness.
type Store interface {
	Claim(ctx context.Context, workerID string, lease time.Duration) (*run.Claim, error)
	Heartbeat(ctx context.Context, c *run.Claim, lease time.Duration) error
	// Sweep ends the runs that are past their deadline at rest and expires the confirmations that are past theirs (D245); it is called by the worker's
	// sweeper, not by a worker that serves runs.
	Sweep(ctx context.Context) (run.SweepResult, error)
}

// Runner drives one claimed run's turn; the harness is the one in production.
type Runner interface {
	Run(ctx context.Context, c *run.Claim) error
}

// Aborter is a Runner that can fail a run it could not finish: the worker calls it when a run panicked.
type Aborter interface {
	Abort(ctx context.Context, c *run.Claim, message string) error
}

// Worker is the pool.
type Worker struct {
	ID          string
	Store       Store
	Harness     Runner
	Concurrency int
	Lease       time.Duration
	Poll        time.Duration
	// SweepEvery is how often the sweeper runs (default 5 s).
	SweepEvery time.Duration
	// StopGrace is how long the runs in progress may go on after Run's context ends (D47): the worker stops claiming at
	// once, and the harness's calls, a tool call among them, are let finish so that a stop does not interrupt them; after
	// StopGrace they are cut short, and whoever resumes the run handles a call still EXECUTING as D47 says. It must be
	// shorter than the termination grace period of the platform that stops the process. Zero cuts them short at once.
	StopGrace time.Duration
	Log       *slog.Logger

	busy    sync.WaitGroup
	stopped <-chan struct{}
}

// Run polls until ctx ends, then claims nothing more and returns after every in-flight run has ended its turn: within
// StopGrace of ctx ending the runs finish, and past it they are cut short (D47).
func (w *Worker) Run(ctx context.Context) {
	if w.Concurrency <= 0 {
		w.Concurrency = 2
	}
	if w.Lease == 0 {
		w.Lease = 30 * time.Second
	}
	if w.Poll == 0 {
		w.Poll = 500 * time.Millisecond
	}
	if w.Log == nil {
		w.Log = slog.Default()
	}
	// the runs live on hard, which ends StopGrace after ctx does (the claims are held and heartbeaten until then)
	hard, cancelHard := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelHard()
	// stop is closed when ctx ends: the runs in progress are told (run.WithStop) to start nothing new and to hand the run
	// over at the next boundary, and are cut short only when the grace period is over
	stopped := make(chan struct{})
	w.stopped = stopped
	go func() {
		select {
		case <-hard.Done():
			return
		case <-ctx.Done():
		}
		close(stopped)
		if w.StopGrace > 0 {
			w.Log.Info("worker stopping: no new runs; runs in progress have a grace period", "grace", w.StopGrace)
			select {
			case <-hard.Done():
				return
			case <-time.After(w.StopGrace):
				w.Log.Warn("grace period over: runs still in progress are cut short")
			}
		}
		cancelHard()
	}()
	var wg sync.WaitGroup
	if w.SweepEvery == 0 {
		w.SweepEvery = 5 * time.Second
	}
	// D246: one sweeper for the process, in a goroutine of its own: a worker that serves a run for as long as its deadline does not stop it
	wg.Add(1)
	go func() {
		defer wg.Done()
		w.sweepLoop(ctx)
	}()
	for i := 0; i < w.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.loop(ctx, hard)
		}()
	}
	wg.Wait()
}

// sweepLoop ends the runs that are past their deadline at rest, expires the confirmations that are past theirs and says so (D245): once at the start
// and then every SweepEvery, whatever the workers are doing. A pass that fails is logged and made again at the next time.
func (w *Worker) sweepLoop(ctx context.Context) {
	for ctx.Err() == nil {
		res, err := w.Store.Sweep(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			w.Log.Warn("sweep failed", "error", err)
		case res.Ended+res.Requeued+res.Failed+res.Repaired > 0:
			w.Log.Info("sweep", "ended", res.Ended, "requeued", res.Requeued, "repaired", res.Repaired, "failed", res.Failed)
		}
		for _, e := range res.Errors {
			w.Log.Warn("sweep: a run could not be dealt with", "error", e)
		}
		sleep(ctx, w.SweepEvery)
	}
}

func (w *Worker) loop(ctx, hard context.Context) {
	for ctx.Err() == nil {
		c, err := w.Store.Claim(ctx, w.ID, w.Lease)
		if err != nil {
			if ctx.Err() == nil {
				w.Log.Warn("claim failed", "error", err)
				sleep(ctx, w.Poll)
			}
			continue
		}
		if c == nil {
			sleep(ctx, w.Poll)
			continue
		}
		w.serve(hard, c)
	}
}

// Once claims and serves at most one run (tests, idp-host worker --once).
func (w *Worker) Once(ctx context.Context) (bool, error) {
	if w.Lease == 0 {
		w.Lease = 30 * time.Second
	}
	if w.Log == nil {
		w.Log = slog.Default()
	}
	c, err := w.Store.Claim(ctx, w.ID, w.Lease)
	if err != nil || c == nil {
		return false, err
	}
	w.serve(ctx, c)
	return true, nil
}

func (w *Worker) serve(ctx context.Context, c *run.Claim) {
	hctx, cancel := context.WithCancel(run.WithStop(ctx, w.stopped))
	defer cancel()
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(w.Lease / 3)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if err := w.Store.Heartbeat(hctx, c, w.Lease); err != nil {
					if errors.Is(err, run.ErrFenced) {
						w.Log.Warn("claim lost, stopping", "run", c.RunID, "epoch", c.Epoch)
						cancel()
						return
					}
					w.Log.Warn("heartbeat failed", "run", c.RunID, "error", err)
				}
			}
		}
	}()
	start := time.Now()
	err := w.runGuarded(hctx, c)
	close(stop)
	switch {
	case err == nil:
		w.Log.Info("run turn finished", "run", c.RunID, "tenant", c.TenantID, "duration", time.Since(start).Round(time.Millisecond))
	case errors.Is(err, run.ErrFenced):
		w.Log.Warn("run turn fenced", "run", c.RunID, "epoch", c.Epoch)
	default:
		var f *run.Failure
		if errors.As(err, &f) {
			w.Log.Info("run failed", "run", c.RunID, "code", f.Code, "message", f.Message)
		} else {
			w.Log.Error("run turn aborted", "run", c.RunID, "error", err)
		}
	}
}

// runGuarded is Harness.Run with a recover: one run's panic fails that run with an internal error and a logged stack, and never takes the process (and
// every other run in it) down (D137). The run is failed under a context of its own, bounded, because the run's may be the one that ended.
func (w *Worker) runGuarded(ctx context.Context, c *run.Claim) (err error) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		w.Log.Error("run panicked", "run", c.RunID, "tenant", c.TenantID, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
		err = fmt.Errorf("run panicked: %v", r)
		if a, ok := w.Harness.(Aborter); ok {
			actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			if aerr := a.Abort(actx, c, "the run stopped on an internal error"); aerr != nil {
				w.Log.Error("a panicked run could not be failed", "run", c.RunID, "error", aerr)
			}
		}
	}()
	return w.Harness.Run(ctx, c)
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
