package provider

import (
	"context"
	"sync"
	"time"
)

type cacheEntry[V any] struct {
	val       V
	fetchedAt time.Time
}

type inflightCall[V any] struct {
	done    chan struct{}
	val     V
	err     error
	waiters int
	cancel  context.CancelFunc
	gen     uint64
}

// responseCache is a bounded, TTL-expiring in-memory cache that coalesces
// concurrent fetches for the same key. Errors are never cached. If one waiter's
// context is canceled while another is still waiting, the shared fetch
// continues for the remaining waiters; once every waiter leaves, the shared
// fetch context is canceled. Clear bumps the cache generation so an inflight
// fetch started before an upstream switch cannot populate the cleared cache.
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

	call, ok := c.inflight[key]
	if ok {
		call.waiters++
		c.mu.Unlock()
	} else {
		fetchCtx, fetchCancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &inflightCall[V]{
			done:    make(chan struct{}),
			waiters: 1,
			cancel:  fetchCancel,
			gen:     c.gen,
		}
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
			}
			if err == nil && c.gen == call.gen {
				c.storeLocked(key, val)
			}
			close(call.done)
			c.mu.Unlock()
		}()
	}

	select {
	case <-call.done:
		return call.val, call.err
	case <-ctx.Done():
		c.mu.Lock()
		call.waiters--
		shouldCancel := call.waiters == 0
		if shouldCancel {
			if cur, exists := c.inflight[key]; exists && cur == call {
				delete(c.inflight, key)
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
