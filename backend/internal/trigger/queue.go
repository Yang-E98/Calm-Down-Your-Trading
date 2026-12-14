package trigger

import (
	"sync"
	"sync/atomic"
)

// Queue 有界、按 code 合并最新价。入队必须非阻塞（readLoop 同步回调）。
type Queue struct {
	mu      sync.Mutex
	slots   map[string]QuoteEvent
	cap     int
	dropped atomic.Int64
}

func NewQueue(cap int) *Queue {
	if cap <= 0 {
		cap = 1024
	}
	return &Queue{slots: make(map[string]QuoteEvent, cap), cap: cap}
}

// Enqueue 同 code 即使已满也覆盖；新 code 且已满则丢弃入站并返回 false。
func (q *Queue) Enqueue(ev QuoteEvent) bool {
	code := ev.Quote.Code
	if code == "" {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, exists := q.slots[code]; exists {
		q.slots[code] = ev
		return true
	}
	if len(q.slots) >= q.cap {
		q.dropped.Add(1)
		return false
	}
	q.slots[code] = ev
	return true
}

func (q *Queue) DropNotGeneration(gen uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for c, ev := range q.slots {
		if ev.ConnGeneration != gen {
			delete(q.slots, c)
		}
	}
}

func (q *Queue) TakeAll() []QuoteEvent {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]QuoteEvent, 0, len(q.slots))
	for _, ev := range q.slots {
		out = append(out, ev)
	}
	q.slots = make(map[string]QuoteEvent, q.cap)
	return out
}

func (q *Queue) Dropped() int64 { return q.dropped.Load() }
