// Package worker runs the single serial background task queue shared by
// service deployments and nginx configuration applies.
package worker

import (
	"context"
	"log/slog"
	"time"

	"github.com/cuipeiyu/dockroll/internal/store"
)

// Handler executes one task and returns a human-readable final step and an
// error when the task failed.
type Handler func(ctx context.Context, task *store.Task) (step string, err error)

type Worker struct {
	st     *store.Store
	byKind map[string]Handler
	log    *slog.Logger
	wake   chan struct{}
}

func New(st *store.Store, handlers map[string]Handler, log *slog.Logger) *Worker {
	return &Worker{st: st, byKind: handlers, log: log, wake: make(chan struct{}, 1)}
}

// Notify wakes the queue loop after a new task was enqueued.
func (w *Worker) Notify() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Run processes queued tasks serially (FIFO) until ctx is cancelled.
func (w *Worker) Run(ctx context.Context) {
	for {
		task, err := w.st.NextQueuedTask()
		if err != nil {
			w.log.Error("task queue: next task", "err", err)
		}
		if task == nil {
			select {
			case <-ctx.Done():
				return
			case <-w.wake:
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}
		ok, cerr := w.st.ClaimTask(task.ID)
		if cerr != nil {
			w.log.Error("task queue: claim", "task", task.ID, "err", cerr)
			time.Sleep(200 * time.Millisecond)
			continue
		}
		if !ok {
			continue
		}
		h := w.byKind[task.Kind]
		if h == nil {
			_ = w.st.FinishTask(task.ID, "failed", "dispatch", "unknown task kind "+task.Kind)
			continue
		}
		w.log.Info("task started", "task", task.ID, "kind", task.Kind)
		_ = w.st.UpdateTaskStep(task.ID, "running", "")
		step, herr := h(ctx, task)
		if herr != nil {
			w.log.Warn("task failed", "task", task.ID, "kind", task.Kind, "step", step, "err", herr)
			_ = w.st.FinishTask(task.ID, "failed", step, herr.Error())
			continue
		}
		if step == "" {
			step = "done"
		}
		w.log.Info("task succeeded", "task", task.ID, "kind", task.Kind, "step", step)
		_ = w.st.FinishTask(task.ID, "succeeded", step, "")
	}
}
