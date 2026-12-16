package worker

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"idp-host/internal/run"
)

// claimsOnce hands out one run and then none, and counts the claims asked for.
type claimsOnce struct {
	handed atomic.Bool
	asked  atomic.Int32
	sweeps atomic.Int32
}

func (s *claimsOnce) Claim(context.Context, string, time.Duration) (*run.Claim, error) {
	s.asked.Add(1)
	if s.handed.CompareAndSwap(false, true) {
		return &run.Claim{TenantID: "t", RunID: "run_1", WorkerID: "w", Epoch: 1}, nil
	}
	return nil, nil
}
func (s *claimsOnce) Heartbeat(context.Context, *run.Claim, time.Duration) error { return nil }
func (s *claimsOnce) Sweep(context.Context) (run.SweepResult, error) {
	s.sweeps.Add(1)
	return run.SweepResult{}, nil
}

// slowRun is a run turn that works until `finish` is closed, noting whether its context was cut short first.
type slowRun struct {
	started chan struct{}
	finish  chan struct{}
	cut     atomic.Bool
	cutAt   atomic.Int64 // unix nanoseconds
	ended   atomic.Bool
}

func newSlowRun() *slowRun {
	return &slowRun{started: make(chan struct{}), finish: make(chan struct{})}
}

func (r *slowRun) Run(ctx context.Context, _ *run.Claim) error {
	close(r.started)
	select {
	case <-r.finish:
		r.ended.Store(true)
		return nil
	case <-ctx.Done():
		r.cut.Store(true)
		r.cutAt.Store(time.Now().UnixNano())
		return run.ErrFenced
	}
}

func startWorker(t *testing.T, st Store, r Runner, grace time.Duration) (stop func(), exited <-chan struct{}) {
	t.Helper()
	w := &Worker{ID: "w", Store: st, Harness: r, Concurrency: 1, Lease: time.Minute, Poll: 5 * time.Millisecond, StopGrace: grace, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	t.Cleanup(cancel)
	return cancel, done
}

// D47: told to stop while a run is in progress, the worker claims nothing more but lets the run finish within the grace
// period: its context is not cut short, so a tool call in progress is not interrupted.
func TestAWorkerToldToStopLetsTheRunInProgressFinishWithinTheGracePeriod(t *testing.T) {
	st, r := &claimsOnce{}, newSlowRun()
	stop, exited := startWorker(t, st, r, 5*time.Second)
	<-r.started
	stop()
	time.Sleep(150 * time.Millisecond) // well past the moment the run would have been cut short without a grace period
	if r.cut.Load() {
		t.Fatal("the run was cut short although the grace period had not passed")
	}
	select {
	case <-exited:
		t.Fatal("the worker returned while a run was still in progress")
	default:
	}
	asked := st.asked.Load()
	time.Sleep(50 * time.Millisecond)
	if st.asked.Load() != asked {
		t.Error("the worker went on claiming runs after it was told to stop")
	}
	close(r.finish)
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("the worker did not return after the run finished")
	}
	if !r.ended.Load() || r.cut.Load() {
		t.Errorf("the run should have finished by itself: ended %v, cut short %v", r.ended.Load(), r.cut.Load())
	}
}

// D47: past the grace period the run is cut short and the worker returns: shutdown is not blocked beyond it.
func TestAWorkerCutsTheRunShortWhenTheGracePeriodIsOver(t *testing.T) {
	st, r := &claimsOnce{}, newSlowRun()
	stop, exited := startWorker(t, st, r, 200*time.Millisecond)
	<-r.started
	stoppedAt := time.Now()
	stop()
	select {
	case <-exited:
	case <-time.After(3 * time.Second):
		t.Fatal("the worker did not return after the grace period")
	}
	if !r.cut.Load() {
		t.Fatal("the run was not cut short")
	}
	if d := time.Duration(r.cutAt.Load() - stoppedAt.UnixNano()); d < 190*time.Millisecond || d > time.Second {
		t.Errorf("the run was cut short %v after the stop; want about the 200ms grace period", d)
	}
}

// Without a grace period (the default of the type) the run is cut short at once, as before D47.
func TestAWorkerWithoutAGracePeriodCutsTheRunShortAtOnce(t *testing.T) {
	st, r := &claimsOnce{}, newSlowRun()
	stop, exited := startWorker(t, st, r, 0)
	<-r.started
	stop()
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("the worker did not return")
	}
	if !r.cut.Load() {
		t.Error("the run was not cut short")
	}
}

// obeyingRun hands the run over as soon as it is told to stop, as the harness does at its next boundary.
type obeyingRun struct {
	started chan struct{}
	cut     atomic.Bool
	handed  atomic.Bool
}

func (r *obeyingRun) Run(ctx context.Context, _ *run.Claim) error {
	close(r.started)
	select {
	case <-run.StopChan(ctx):
		r.handed.Store(ctx.Err() == nil)
		return nil
	case <-ctx.Done():
		r.cut.Store(true)
		return run.ErrFenced
	}
}

// D47: the worker tells a run in progress that it was told to stop (run.WithStop) without cancelling it, so the run can
// stop at its next boundary and hand itself over long before the grace period is over.
func TestAWorkerTellsTheRunInProgressToStopWithoutCancellingIt(t *testing.T) {
	st, r := &claimsOnce{}, &obeyingRun{started: make(chan struct{})}
	stop, exited := startWorker(t, st, r, time.Minute)
	<-r.started
	at := time.Now()
	stop()
	select {
	case <-exited:
	case <-time.After(3 * time.Second):
		t.Fatal("the worker did not return after the run handed itself over")
	}
	if !r.handed.Load() || r.cut.Load() || time.Since(at) > 2*time.Second {
		t.Errorf("handed over %v, cut short %v after %v", r.handed.Load(), r.cut.Load(), time.Since(at))
	}
}

type panics struct{ aborted chan string }

func (p *panics) Run(context.Context, *run.Claim) error { panic("boom: a nil dereference in a run") }
func (p *panics) Abort(_ context.Context, c *run.Claim, msg string) error {
	p.aborted <- c.RunID + ": " + msg
	return nil
}

// Review 1, must-fix 3 (defence in depth): one run's panic fails that run with an internal error and a logged stack; the process and the other runs go on
func TestAPanicInARunFailsThatRunAndNotTheProcess(t *testing.T) {
	p := &panics{aborted: make(chan string, 2)}
	var logs strings.Builder
	w := &Worker{ID: "w", Store: &claimsOnce{}, Harness: p, Concurrency: 1, Lease: time.Minute, Poll: 5 * time.Millisecond, Log: slog.New(slog.NewTextHandler(&logs, nil))}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	select {
	case got := <-p.aborted:
		if !strings.Contains(got, "run_1") {
			t.Errorf("%s", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the run was not failed")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not stop")
	}
	if !strings.Contains(logs.String(), "boom") || !strings.Contains(logs.String(), "goroutine") {
		t.Errorf("no stack in the log: %s", logs.String())
	}
}

// D246: the sweep of the runs that wait has a goroutine of its own: while every worker is busy with a run (one that goes on for as long as its deadline),
// the sweep goes on, and a process has one sweeper whatever its concurrency.
func TestTheSweepRunsWhileEveryWorkerIsBusy(t *testing.T) {
	st, r := &claimsOnce{}, newSlowRun()
	w := &Worker{ID: "w", Store: st, Harness: r, Concurrency: 1, Lease: time.Minute, Poll: 5 * time.Millisecond, SweepEvery: 10 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	<-r.started // the only worker is serving the run, and is for the rest of the test
	before := st.sweeps.Load()
	deadline := time.After(3 * time.Second)
	for st.sweeps.Load() < before+3 {
		select {
		case <-deadline:
			t.Fatalf("the sweep stopped while the worker was busy: %d sweeps", st.sweeps.Load())
		case <-time.After(5 * time.Millisecond):
		}
	}
	close(r.finish)
	cancel()
	<-done
}

func TestAProcessHasOneSweeperWhateverItsConcurrency(t *testing.T) {
	st := &claimsOnce{}
	w := &Worker{ID: "w", Store: st, Harness: newSlowRun(), Concurrency: 4, Lease: time.Minute, Poll: time.Hour, SweepEvery: 50 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx, cancel := context.WithTimeout(context.Background(), 520*time.Millisecond)
	defer cancel()
	w.Run(ctx)
	// a pass at the start and one every 50 ms: about ten, not forty
	if n := st.sweeps.Load(); n < 5 || n > 14 {
		t.Fatalf("%d sweeps in 520 ms at one every 50 ms", n)
	}
}

// a sweep that fails is logged and tried again; it never ends the worker
func TestAFailingSweepIsTriedAgain(t *testing.T) {
	st := &failingSweep{}
	w := &Worker{ID: "w", Store: st, Harness: newSlowRun(), Concurrency: 1, Lease: time.Minute, Poll: time.Hour, SweepEvery: 10 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	w.Run(ctx)
	if st.sweeps.Load() < 5 {
		t.Fatalf("%d sweeps", st.sweeps.Load())
	}
}

type failingSweep struct {
	claimsOnce
	sweeps atomic.Int32
}

func (s *failingSweep) Claim(context.Context, string, time.Duration) (*run.Claim, error) {
	return nil, nil
}
func (s *failingSweep) Sweep(context.Context) (run.SweepResult, error) {
	s.sweeps.Add(1)
	return run.SweepResult{}, context.DeadlineExceeded
}
