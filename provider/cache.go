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
	size      int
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

	// Entries have a fixed lifetime from insertion. The oldest is both
	// the first to expire and the first to evict when the cache fills.
	order []K
	// Only the movie and translation caches budget bytes and reclaim expired
	// entries while idle. The other caches expire on access as before.
	maxBytes int
	sizeOf   func(V) int
	bytes    int
	expiry   *time.Timer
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
	return c.getOrFetchConditional(ctx, key, func(ctx context.Context) (V, bool, error) {
		val, err := fetch(ctx)
		return val, true, err
	})
}

// getOrFetchConditional shares the result with all current waiters, but
// keeps it for later requests only when fetch returns true and no error.
func (c *responseCache[K, V]) getOrFetchConditional(ctx context.Context, key K, fetch func(context.Context) (V, bool, error)) (V, error) {
	if err := ctx.Err(); err != nil {
		var zero V
		return zero, err
	}

	c.mu.Lock()
	if entry, ok := c.entries[key]; ok {
		now := c.now()
		if now.Sub(entry.fetchedAt) < c.ttl {
			c.mu.Unlock()
			return entry.val, nil
		}
		c.expireLocked(now)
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
			val, keep, err := fetch(fetchCtx)
			c.mu.Lock()
			call.val = val
			call.err = err
			if cur, exists := c.inflight[key]; exists && cur == call {
				delete(c.inflight, key)
				if err == nil && keep && c.gen == call.gen {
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

// Only a cache miss can start a fetch, and only the current fetch can
// store its result. Each key therefore appears just once in order.
func (c *responseCache[K, V]) storeLocked(key K, val V) {
	var size int
	if c.maxBytes > 0 {
		size = c.sizeOf(val)
		if size > c.maxBytes {
			return
		}
	}
	now := c.now()
	c.expireLocked(now)
	for (c.maxEntries > 0 && len(c.entries) >= c.maxEntries) || (c.maxBytes > 0 && c.bytes+size > c.maxBytes) {
		c.dropOldestLocked()
	}
	c.entries[key] = cacheEntry[V]{val: val, fetchedAt: now, size: size}
	c.order = append(c.order, key)
	c.bytes += size
	if c.maxBytes > 0 && c.expiry == nil {
		c.expiry = time.AfterFunc(c.ttl, c.expire)
	}
}

func (c *responseCache[K, V]) dropOldestLocked() {
	key := c.order[0]
	c.bytes -= c.entries[key].size
	delete(c.entries, key)
	c.order = c.order[1:]
}

func (c *responseCache[K, V]) expireLocked(now time.Time) {
	for len(c.order) > 0 && now.Sub(c.entries[c.order[0]].fetchedAt) >= c.ttl {
		c.dropOldestLocked()
	}
}

func (c *responseCache[K, V]) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.expireLocked(now)
	if len(c.order) == 0 {
		c.expiry = nil
		return
	}
	// Eviction may have removed the entry that armed the timer.
	c.expiry.Reset(c.entries[c.order[0]].fetchedAt.Add(c.ttl).Sub(now))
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
	c.order = nil
	c.bytes = 0
	// A callback already running will inspect the cleared cache under mu.
	if c.expiry != nil && c.expiry.Stop() {
		c.expiry = nil
	}
	c.mu.Unlock()
}
