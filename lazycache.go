// Copyright 2024 Bjørn Erik Pedersen
// SPDX-License-Identifier: MIT

package lazycache

import (
	"sync"

	"github.com/hashicorp/golang-lru/v2/simplelru"
)

// New creates a new Cache.
func New[K comparable, V any](options Options[K, V]) *Cache[K, V] {
	c := &Cache[K, V]{onEvict: options.OnEvict}

	var onEvict simplelru.EvictCallback[K, *valueWrapper[V]] = nil
	if options.OnEvict != nil {
		onEvict = func(key K, value *valueWrapper[V]) {
			if value.ready != nil {
				select {
				case <-value.ready:
				default:
					// GetOrCreate calls OnEvict when done.
					value.evicted = true
					return
				}
			}
			if value.found {
				c.evicted = append(c.evicted, evictedEntry[K, V]{key, value.value})
			}
		}
	}

	lru, err := simplelru.NewLRU[K, *valueWrapper[V]](int(options.MaxEntries), onEvict)
	if err != nil {
		panic(err)
	}
	c.lru = lru
	return c
}

// Options holds the cache options.
type Options[K comparable, V any] struct {
	// MaxEntries is the maximum number of entries that the cache should hold.
	// Note that this can also be adjusted after the cache is created with Resize.
	MaxEntries int

	// OnEvict is an optional callback that is called when an entry is evicted.
	// Entries evicted while being created are passed to OnEvict once created.
	// OnEvict may use the cache and may be called concurrently.
	OnEvict func(key K, value V)
}

// Cache is a thread-safe resizable LRU cache.
type Cache[K comparable, V any] struct {
	lru *simplelru.LRU[K, *valueWrapper[V]]
	mu  sync.RWMutex

	onEvict func(key K, value V)
	evicted []evictedEntry[K, V]

	zerov V
}

type evictedEntry[K comparable, V any] struct {
	key   K
	value V
}

// unlock unlocks c.mu and then calls OnEvict for the entries evicted while it was held.
func (c *Cache[K, V]) unlock() {
	evicted := c.evicted
	c.evicted = nil
	c.mu.Unlock()
	for _, e := range evicted {
		c.onEvict(e.key, e.value)
	}
}

// Delete deletes the item with given key from the cache, returning if the
// key was contained.
func (c *Cache[K, V]) Delete(key K) bool {
	c.mu.Lock()
	defer c.unlock()
	return c.lru.Remove(key)
}

// DeleteFunc deletes all entries for which the given function returns true.
func (c *Cache[K, V]) DeleteFunc(matches func(key K, item V) bool) int {
	c.mu.RLock()
	keys := c.lru.Keys()
	values := c.lru.Values()
	c.mu.RUnlock()

	var toDelete []int
	for i, w := range values {
		if !w.wait().found {
			continue
		}
		if matches(keys[i], w.value) {
			toDelete = append(toDelete, i)
		}
	}

	c.mu.Lock()
	defer c.unlock()
	var deleteCount int
	for _, i := range toDelete {
		// Skip entries replaced since we matched them.
		if w, _ := c.lru.Peek(keys[i]); w == values[i] {
			c.lru.Remove(keys[i])
			deleteCount++
		}
	}

	return deleteCount
}

// Get returns the value associated with key.
func (c *Cache[K, V]) Get(key K) (V, bool) {
	c.mu.Lock()
	w := c.get(key)
	c.mu.Unlock()
	if w == nil {
		return c.zerov, false
	}
	w.wait()
	return w.value, w.found
}

// GetOrCreate returns the value associated with key, or creates it if it doesn't.
// It also returns a bool indicating if the value was found in the cache.
// Note that create, the cache prime function, is called once and then not called again for a given key
// unless the cache entry is evicted; it does not block other goroutines from calling GetOrCreate,
// it is not called with the cache lock held.
// Note that any error returned by create will be returned by GetOrCreate and repeated calls with the same key will
// receive the same error.
func (c *Cache[K, V]) GetOrCreate(key K, create func(key K) (V, error)) (V, bool, error) {
	c.mu.Lock()
	w := c.get(key)
	if w != nil {
		c.mu.Unlock()
		w.wait()
		// If w.ready is nil, we will repeat any error from the create function to concurrent callers.
		return w.value, true, w.err
	}

	w = &valueWrapper[V]{
		ready: make(chan struct{}),
	}

	// Concurrent access to the same key will see w, but needs to wait for w.ready
	// to get the value.
	c.lru.Add(key, w)
	// Leave any evicted entries for a later c.unlock, as OnEvict may wait for w.
	c.mu.Unlock()

	isPanic := true

	v, err := func() (v V, err error) {
		defer func() {
			w.err = err
			w.value = v
			w.found = err == nil && !isPanic
			close(w.ready)

			if w.found && c.onEvict != nil {
				c.mu.Lock()
				if w.evicted {
					c.evicted = append(c.evicted, evictedEntry[K, V]{key, v})
				}
				c.unlock()
			}

			if err != nil || isPanic {
				v = c.zerov
				// Only delete if this wrapper is still the one in the cache.
				// Another goroutine may have replaced it via Set() or GetOrCreate()
				// if our entry was evicted while create() was running.
				c.deleteIfSame(key, w)
			}
		}()

		// Create the value with the lock released.
		v, err = create(key)
		isPanic = false

		return
	}()

	return v, false, err
}

// Resize changes the cache size and returns the number of entries evicted.
func (c *Cache[K, V]) Resize(size int) (evicted int) {
	c.mu.Lock()
	evicted = c.lru.Resize(size)
	c.unlock()
	return evicted
}

// Set associates value with key.
// A value it replaces is not passed to OnEvict; Delete the key first if that's needed.
func (c *Cache[K, V]) Set(key K, value V) {
	c.mu.Lock()
	c.lru.Add(key, &valueWrapper[V]{value: value, found: true})
	c.unlock()
}

func (c *Cache[K, V]) get(key K) *valueWrapper[V] {
	w, ok := c.lru.Get(key)
	if !ok {
		return nil
	}
	return w
}

// deleteIfSame removes the entry for key only if it's still the same wrapper.
// This prevents a failing GetOrCreate from deleting a newer entry that was
// created by another goroutine (via Set or GetOrCreate) after eviction.
func (c *Cache[K, V]) deleteIfSame(key K, w *valueWrapper[V]) {
	c.mu.Lock()
	defer c.unlock()
	if current, ok := c.lru.Peek(key); ok && current == w {
		c.lru.Remove(key)
	}
}

// contains returns true if the given key is in the cache.
// note that this wil also return true if the key is in the cache but the value is not yet ready.
func (c *Cache[K, V]) contains(key K) bool {
	c.mu.RLock()
	b := c.lru.Contains(key)
	c.mu.RUnlock()
	return b
}

// keys returns a slice of the keys in the cache, oldest first.
// note that this wil also include keys that are not yet ready.
func (c *Cache[K, V]) keys() []K {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lru.Keys()
}

// Len returns the number of items in the cache.
// note that this wil also include values that are not yet ready.
func (c *Cache[K, V]) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lru.Len()
}

// valueWrapper holds a cache value that is not available unless the done channel is nil or closed.
// This construct makes more sense if you look at the code in GetOrCreate.
type valueWrapper[V any] struct {
	value V
	found bool
	err   error
	ready chan struct{}

	// evicted is set if the entry was evicted before it was ready.
	evicted bool
}

func (w *valueWrapper[V]) wait() *valueWrapper[V] {
	if w.ready != nil {
		<-w.ready
	}
	return w
}
