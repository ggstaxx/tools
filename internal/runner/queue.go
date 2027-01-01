package runner

import (
	"container/heap"
	"context"
	"sync"
)

// partQueue is a thread-safe max-cost priority queue for LPT scheduling.
type partQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  partHeap
	closed bool
}

func newPartQueue() *partQueue {
	q := &partQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *partQueue) Push(parts ...part) {
	q.mu.Lock()
	for _, p := range parts {
		heap.Push(&q.items, p)
	}
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *partQueue) Close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *partQueue) Wake() {
	q.mu.Lock()
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *partQueue) Pop(ctx context.Context) (part, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 && !q.closed && ctx.Err() == nil {
		q.cond.Wait()
	}
	if ctx.Err() != nil || len(q.items) == 0 {
		return part{}, false
	}
	return heap.Pop(&q.items).(part), true
}

type partHeap []part

func (h partHeap) Len() int { return len(h) }
func (h partHeap) Less(i, j int) bool {
	a, b := h[i], h[j]
	if a.priority != b.priority {
		return a.priority > b.priority
	}
	if a.cost != b.cost {
		return a.cost > b.cost
	}
	if a.pkg == nil || b.pkg == nil {
		return a.pkg != nil
	}
	if a.ImportPath != b.ImportPath {
		return a.ImportPath < b.ImportPath
	}
	if len(a.tests) == 0 || len(b.tests) == 0 {
		return len(a.tests) > len(b.tests)
	}
	return a.tests[0] < b.tests[0]
}
func (h partHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *partHeap) Push(x any)   { *h = append(*h, x.(part)) }
func (h *partHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func eachCtx[T any](ctx context.Context, n int, items []T, do func(T)) {
	if len(items) == 0 {
		return
	}
	next := make(chan T)
	var wg sync.WaitGroup
	for range min(max(n, 1), len(items)) {
		wg.Go(func() {
			for item := range next {
				if ctx.Err() != nil {
					return
				}
				do(item)
			}
		})
	}
sendLoop:
	for _, item := range items {
		select {
		case <-ctx.Done():
			break sendLoop
		case next <- item:
		}
	}
	close(next)
	wg.Wait()
}

// prioritizeDirect preserves failure-first ordering and leaves spot probes alone.
func prioritizeDirect(parts []part, depth *int) {
	if depth == nil || *depth > 1 || *depth < 0 {
		return
	}
	for i := range parts {
		if !parts[i].spot && parts[i].priority == 0 {
			parts[i].priority = 1
		}
	}
}
