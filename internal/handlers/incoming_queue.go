package handlers

import (
	"context"
	"sync"
	"time"
)

// incomingQueue runs a contact's inbound messages one at a time, in the order
// they arrived. Webhooks used to start one goroutine per message, so two quick
// replies from the same contact could run the chatbot at the same time: both
// read the same session step, and one answer could be lost or stored against
// the wrong question. Different contacts still run in parallel.
type incomingQueue struct {
	mu     sync.Mutex
	queues map[string][]func()
}

func newIncomingQueue() *incomingQueue {
	return &incomingQueue{queues: make(map[string][]func())}
}

// enqueue adds fn to key's queue and starts a worker for key if none is
// running. It never blocks the caller.
func (q *incomingQueue) enqueue(key string, fn func()) {
	q.mu.Lock()
	pending, running := q.queues[key]
	q.queues[key] = append(pending, fn)
	q.mu.Unlock()
	if !running {
		go q.drain(key)
	}
}

func (q *incomingQueue) drain(key string) {
	for {
		q.mu.Lock()
		pending := q.queues[key]
		if len(pending) == 0 {
			delete(q.queues, key)
			q.mu.Unlock()
			return
		}
		fn := pending[0]
		q.queues[key] = pending[1:]
		q.mu.Unlock()
		fn()
	}
}

var inboundMessages = newIncomingQueue()

const (
	contactLockTTL  = 60 * time.Second
	contactLockWait = 30 * time.Second
)

// lockContactAcrossInstances takes a short Redis lock for one contact, so that
// two server instances behind the same webhook URL cannot run the chatbot for
// the same contact at once. Without Redis it is a no-op. If the lock cannot be
// taken within contactLockWait the message is processed anyway: replying late
// beats not replying.
func (a *App) lockContactAcrossInstances(key string) func() {
	if a.Redis == nil {
		return func() {}
	}
	ctx := context.Background()
	lockKey := "whatomate:inbound-lock:" + key
	deadline := time.Now().Add(contactLockWait)
	for {
		ok, err := a.Redis.SetNX(ctx, lockKey, "1", contactLockTTL).Result()
		if err != nil {
			return func() {}
		}
		if ok {
			return func() { a.Redis.Del(ctx, lockKey) }
		}
		if time.Now().After(deadline) {
			return func() {}
		}
		time.Sleep(50 * time.Millisecond)
	}
}
