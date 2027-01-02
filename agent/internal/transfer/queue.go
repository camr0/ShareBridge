package transfer

import (
	"context"
	"sync"
)

type job struct {
	request
	ctx    context.Context
	cancel context.CancelFunc
}

// queue runs the requests of one channel in order, one at a time.
type queue struct {
	ctx  context.Context
	jobs chan *job

	mu   sync.Mutex
	open map[*job]struct{} // waiting or running
}

func newQueue(ctx context.Context) *queue {
	return &queue{ctx: ctx, jobs: make(chan *job, maxQueued), open: make(map[*job]struct{})}
}

func (q *queue) add(req request) bool {
	j := &job{request: req}
	j.ctx, j.cancel = context.WithCancel(q.ctx)
	q.mu.Lock()
	q.open[j] = struct{}{}
	q.mu.Unlock()
	select {
	case q.jobs <- j:
		return true
	default:
		return false
	}
}

func (q *queue) cancel(requestID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for j := range q.open {
		if j.RequestID == requestID {
			j.cancel()
		}
	}
}

func (q *queue) work(run func(*job)) {
	for {
		select {
		case <-q.ctx.Done():
			return
		case j := <-q.jobs:
			if j.ctx.Err() == nil {
				run(j)
			}
			j.cancel()
			q.mu.Lock()
			delete(q.open, j)
			q.mu.Unlock()
		}
	}
}
