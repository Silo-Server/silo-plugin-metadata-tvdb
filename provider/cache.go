package provider

import (
	"context"
	"sync"
	"time"
)

type waitBudgetKey struct{}

type waitBudget struct {
	check func(wait time.Duration, errFn func() error) (clearWait func(), ok bool)
}

func withWaitBudget(ctx context.Context, budget *waitBudget) context.Context {
	return context.WithValue(ctx, waitBudgetKey{}, budget)
}

func waitBudgetFromContext(ctx context.Context) *waitBudget {
	budget, _ := ctx.Value(waitBudgetKey{}).(*waitBudget)
	return budget
}

// checkWaitBudget reports whether at least one active caller can wait the
// requested duration before its deadline. For coalesced cache fetches, waiters
// whose deadlines cannot accommodate wait fail immediately with errFn() while
// waiters with longer (or no) deadlines continue waiting. When ok is true, the
// caller must invoke clearWait once the wait ends.
func checkWaitBudget(ctx context.Context, wait time.Duration, errFn func() error) (clearWait func(), ok bool) {
	if budget := waitBudgetFromContext(ctx); budget != nil {
		return budget.check(wait, errFn)
	}
	if deadline, hasDeadline := ctx.Deadline(); hasDeadline && time.Until(deadline) <= wait {
		return nil, false
	}
	return func() {}, true
}

type cacheEntry[V any] struct {
	val       V
	fetchedAt time.Time
}

type inflightWaiter struct {
	deadline    time.Time
	hasDeadline bool
	failCh      chan error
	removed     bool
}

type inflightCall[V any] struct {
	done      chan struct{}
	val       V
	err       error
	waiters   map[*inflightWaiter]struct{}
	cancel    context.CancelFunc
	gen       uint64
	waitUntil time.Time
	waitErr   error
}

// responseCache is a bounded, TTL-expiring in-memory cache that coalesces
// concurrent fetches for the same key. Errors are never cached. If one waiter's
// context is canceled while another is still waiting, the shared fetch
// continues for the remaining waiters; once every waiter leaves, the shared
// fetch context is canceled and an abandoned fetch cannot populate the cache.
// Clear bumps the cache generation so an inflight fetch started before an
// upstream switch cannot populate the cleared cache. Wait-budget checks on the
// fetch context preserve per-waiter deadline enforcement without terminating
// shared fetches that still have waiters with sufficient remaining time.
type responseCache[K comparable, V any] struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	now        func() time.Time
	gen        uint64
	entries    map[K]cacheEntry[V]
	inflight   map[K]*inflightCall[V]
}

func newResponseCache[K comparable, V any](ttl time.Duration, maxEntries int) *responseCache[K, V] {
	return &responseCache[K, V]{
		ttl:        ttl,
		maxEntries: maxEntries,
		now:        time.Now,
		entries:    make(map[K]cacheEntry[V]),
		inflight:   make(map[K]*inflightCall[V]),
	}
}

func (c *responseCache[K, V]) getOrFetch(ctx context.Context, key K, fetch func(context.Context) (V, error)) (V, error) {
	if err := ctx.Err(); err != nil {
		var zero V
		return zero, err
	}

	c.mu.Lock()
	if entry, ok := c.entries[key]; ok {
		if c.now().Sub(entry.fetchedAt) <= c.ttl {
			c.mu.Unlock()
			return entry.val, nil
		}
		delete(c.entries, key)
	}

	deadline, hasDeadline := ctx.Deadline()
	call, ok := c.inflight[key]
	if ok && hasDeadline && !call.waitUntil.IsZero() && !deadline.After(call.waitUntil) {
		err := call.waitErr
		c.mu.Unlock()
		var zero V
		return zero, err
	}

	waiter := &inflightWaiter{
		deadline:    deadline,
		hasDeadline: hasDeadline,
		failCh:      make(chan error, 1),
	}

	if ok {
		call.waiters[waiter] = struct{}{}
		c.mu.Unlock()
	} else {
		fetchCtx, fetchCancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &inflightCall[V]{
			done:    make(chan struct{}),
			waiters: map[*inflightWaiter]struct{}{waiter: {}},
			cancel:  fetchCancel,
			gen:     c.gen,
		}
		fetchCtx = withWaitBudget(fetchCtx, &waitBudget{
			check: func(wait time.Duration, errFn func() error) (func(), bool) {
				return c.checkWait(key, call, wait, errFn)
			},
		})
		c.inflight[key] = call
		c.mu.Unlock()

		go func() {
			defer fetchCancel()
			val, err := fetch(fetchCtx)
			c.mu.Lock()
			call.val = val
			call.err = err
			if cur, exists := c.inflight[key]; exists && cur == call {
				delete(c.inflight, key)
				if err == nil && c.gen == call.gen {
					c.storeLocked(key, val)
				}
			}
			close(call.done)
			c.mu.Unlock()
		}()
	}

	select {
	case <-call.done:
		return call.val, call.err
	case err := <-waiter.failCh:
		var zero V
		return zero, err
	case <-ctx.Done():
		c.mu.Lock()
		shouldCancel := false
		if !waiter.removed {
			waiter.removed = true
			delete(call.waiters, waiter)
			shouldCancel = len(call.waiters) == 0
			if shouldCancel {
				if cur, exists := c.inflight[key]; exists && cur == call {
					delete(c.inflight, key)
				}
			}
		}
		c.mu.Unlock()
		if shouldCancel {
			call.cancel()
		}
		var zero V
		return zero, ctx.Err()
	}
}

func (c *responseCache[K, V]) checkWait(key K, call *inflightCall[V], wait time.Duration, errFn func() error) (clearWait func(), ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(call.waiters) == 0 {
		return nil, false
	}

	waitUntil := time.Now().Add(wait)
	var exceeded []*inflightWaiter
	remaining := 0
	for w := range call.waiters {
		if w.hasDeadline && !w.deadline.After(waitUntil) {
			exceeded = append(exceeded, w)
		} else {
			remaining++
		}
	}

	if remaining == 0 {
		if cur, exists := c.inflight[key]; exists && cur == call {
			delete(c.inflight, key)
		}
		return nil, false
	}

	err := errFn()
	for _, w := range exceeded {
		w.removed = true
		delete(call.waiters, w)
		w.failCh <- err
	}
	call.waitUntil = waitUntil
	call.waitErr = err

	return func() {
		c.mu.Lock()
		if call.waitUntil.Equal(waitUntil) {
			call.waitUntil = time.Time{}
			call.waitErr = nil
		}
		c.mu.Unlock()
	}, true
}

func (c *responseCache[K, V]) storeLocked(key K, val V) {
	now := c.now()
	if c.maxEntries > 0 && len(c.entries) >= c.maxEntries {
		if _, exists := c.entries[key]; !exists {
			for k, e := range c.entries {
				if now.Sub(e.fetchedAt) > c.ttl {
					delete(c.entries, k)
				}
			}
			if len(c.entries) >= c.maxEntries {
				var oldestKey K
				var oldestTime time.Time
				first := true
				for k, e := range c.entries {
					if first || e.fetchedAt.Before(oldestTime) {
						oldestKey = k
						oldestTime = e.fetchedAt
						first = false
					}
				}
				if !first {
					delete(c.entries, oldestKey)
				}
			}
		}
	}
	c.entries[key] = cacheEntry[V]{val: val, fetchedAt: now}
}

func (c *responseCache[K, V]) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func (c *responseCache[K, V]) clear() {
	c.mu.Lock()
	c.gen++
	clear(c.entries)
	clear(c.inflight)
	c.mu.Unlock()
}
