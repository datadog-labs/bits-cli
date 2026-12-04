package tui

import (
	"slices"
	"time"
)

// expiringCache keeps at most max values, each for ttl, dropping the oldest
// first: what the user asks for again within moments costs no request.
type expiringCache[K comparable, V any] struct {
	ttl     time.Duration
	max     int
	entries map[K]expiring[V]
	order   []K // oldest first
}

type expiring[V any] struct {
	value     V
	expiresAt time.Time
}

func newExpiringCache[K comparable, V any](ttl time.Duration, max int) expiringCache[K, V] {
	return expiringCache[K, V]{ttl: ttl, max: max, entries: make(map[K]expiring[V])}
}

// get returns the value kept for key, unless it expired by now.
func (c *expiringCache[K, V]) get(key K, now time.Time) (V, bool) {
	entry, ok := c.entries[key]
	if ok && now.Before(entry.expiresAt) {
		return entry.value, true
	}
	if ok {
		c.drop(key)
	}
	var none V
	return none, false
}

// put keeps value for key from now.
func (c *expiringCache[K, V]) put(key K, value V, now time.Time) {
	c.drop(key)
	c.order = append(c.order, key)
	c.entries[key] = expiring[V]{value: value, expiresAt: now.Add(c.ttl)}
	for len(c.order) > c.max {
		c.drop(c.order[0])
	}
}

// peek is get without dropping an expired value, for drawing, which changes
// nothing.
func (c *expiringCache[K, V]) peek(key K, now time.Time) (V, bool) {
	entry, ok := c.entries[key]
	if ok && now.Before(entry.expiresAt) {
		return entry.value, true
	}
	var none V
	return none, false
}

func (c *expiringCache[K, V]) drop(key K) {
	delete(c.entries, key)
	c.order = slices.DeleteFunc(c.order, func(k K) bool { return k == key })
}

func (c *expiringCache[K, V]) len() int { return len(c.entries) }
