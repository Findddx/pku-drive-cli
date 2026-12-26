package transfer

import (
	"context"
	"sync"
)

// runPool dispatches tasks in order to jobs workers; the first task error
// cancels the remaining work and is returned, even if the parent is canceled
// while the other workers are shutting down.
func runPool(ctx context.Context, jobs int, tasks []func(ctx context.Context) error) error {
	if len(tasks) == 0 || ctx.Err() != nil {
		return ctx.Err()
	}
	if jobs > len(tasks) {
		jobs = len(tasks)
	}
	if jobs <= 1 {
		// Serial fast path: no goroutines, deterministic first error.
		for _, task := range tasks {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := task(ctx); err != nil {
				return err
			}
		}
		return ctx.Err()
	}

	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobCh := make(chan func(ctx context.Context) error)
	var firstErr error
	var first sync.Once
	var workers sync.WaitGroup
	worker := func() {
		defer workers.Done()
		for task := range jobCh {
			if workerCtx.Err() != nil {
				return
			}
			if err := task(workerCtx); err != nil {
				first.Do(func() {
					if workerCtx.Err() == nil {
						firstErr = err
						cancel()
					}
				})
				return
			}
		}
	}
	for i := 0; i < jobs; i++ {
		workers.Add(1)
		go worker()
	}

produce:
	for _, task := range tasks {
		if workerCtx.Err() != nil {
			break
		}
		select {
		case jobCh <- task:
		case <-workerCtx.Done():
			break produce
		}
	}
	close(jobCh)
	workers.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}
