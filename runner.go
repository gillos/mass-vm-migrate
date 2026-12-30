package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
)

type State int

const (
	Queued State = iota
	Running
	Done
	Failed
	Skipped
	Unknown // lost track of the task; it may still finish in vCenter
)

func (s State) String() string {
	return [...]string{"queued", "running", "done", "failed", "skipped", "unknown"}[s]
}

type Event struct {
	Index int
	State State
	Pct   int
	Err   error
}

// Runner migrates plans with a fixed number of workers.
type Runner struct {
	client *vim25.Client
	plans  []Plan
	Events chan Event // closed when every plan has finished

	stop, cancel         chan struct{}
	stopOnce, cancelOnce sync.Once
	poll, lostAfter      time.Duration
}

func newRunner(c *vim25.Client, plans []Plan) *Runner {
	return &Runner{client: c, plans: plans, Events: make(chan Event, 64),
		stop: make(chan struct{}), cancel: make(chan struct{}),
		poll: 2 * time.Second, lostAfter: 5 * time.Minute}
}

// Stop lets running migrations finish but starts no more.
func (r *Runner) Stop() { r.stopOnce.Do(func() { close(r.stop) }) }

// Cancel also asks vCenter to cancel the running migrations.
func (r *Runner) Cancel() {
	r.Stop()
	r.cancelOnce.Do(func() { close(r.cancel) })
}

func (r *Runner) Start(ctx context.Context, parallel int) {
	idx := make(chan int, len(r.plans))
	for i := range r.plans {
		idx <- i
	}
	close(idx)
	var wg sync.WaitGroup
	for range min(parallel, len(r.plans)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range idx {
				select {
				case <-r.stop:
					r.emit(Event{Index: i, State: Skipped})
				default:
					r.emit(Event{Index: i, State: Running})
					st, err := r.migrate(ctx, i)
					r.emit(Event{Index: i, State: st, Err: err})
				}
			}
		}()
	}
	go func() { wg.Wait(); close(r.Events) }()
}

func (r *Runner) emit(e Event) {
	if e.State != Running || e.Pct == 0 {
		p := r.plans[e.Index]
		msg := fmt.Sprintf("%s (%s) -> pool %s: %s", p.VM.Name, p.VM.Ref.Value, p.Pool, e.State)
		if e.Err != nil {
			msg += ": " + e.Err.Error()
		}
		log.Print(msg)
	}
	r.Events <- e
}

// migrate moves one VM. If DRS placement fails on a move that vCenter's check
// approves, it tries once more with an explicit host.
func (r *Runner) migrate(ctx context.Context, i int) (State, error) {
	p := r.plans[i]
	st, err := r.attempt(ctx, i, p)
	var pe placementError
	if st != Failed || !errors.As(err, &pe) || p.Fallback == nil {
		return st, err
	}
	select {
	case <-r.cancel:
		return st, err
	default:
	}
	log.Printf("%s (%s): DRS placement failed: %v; retrying on host %s", p.VM.Name, p.VM.Ref.Value, err, p.Fallback.Name)
	p.Host = p.Fallback
	if st, err = r.attempt(ctx, i, p); err != nil {
		err = fmt.Errorf("DRS placement failed (%v), then on host %s: %w", pe, p.Host.Name, err)
	}
	return st, err
}

func (r *Runner) attempt(ctx context.Context, i int, p Plan) (State, error) {
	task, sent, err := startRelocate(ctx, r.client, p)
	if err != nil {
		if sent {
			return Unknown, fmt.Errorf("lost contact while starting; check vCenter: %w", err)
		}
		return Failed, err
	}
	return r.follow(ctx, i, p, task)
}

// follow polls the task. Losing contact with vCenter doesn't stop a migration,
// so read errors are retried and end up as Unknown rather than Failed.
func (r *Runner) follow(ctx context.Context, i int, p Plan, task *object.Task) (State, error) {
	pc := property.DefaultCollector(r.client)
	tick := time.NewTicker(r.poll)
	defer tick.Stop()
	cancel := r.cancel
	lastOK, lastPct := time.Now(), 0
	for {
		var t mo.Task
		rctx, done := context.WithTimeout(ctx, 30*time.Second)
		err := pc.RetrieveOne(rctx, task.Reference(), []string{"info"}, &t)
		done()
		if err == nil {
			lastOK = time.Now()
			switch t.Info.State {
			case types.TaskInfoStateSuccess:
				return Done, nil
			case types.TaskInfoStateError:
				return Failed, explainFailure(ctx, r.client, p, t.Info.Error)
			}
			if pct := int(t.Info.Progress); pct != lastPct {
				lastPct = pct
				r.emit(Event{Index: i, State: Running, Pct: pct})
			}
		} else if ctx.Err() != nil || time.Since(lastOK) > r.lostAfter {
			return Unknown, fmt.Errorf("lost track of %s; check vCenter: %w", task.Reference().Value, err)
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		case <-cancel:
			cancel = nil // ask once, then keep polling for the outcome
			if err := task.Cancel(ctx); err != nil {
				log.Printf("%s: cancel: %v", p.VM.Name, err)
			}
		}
	}
}
