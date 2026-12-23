package main

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"sync"
	"time"
)

// intentValue is a cached classifier answer. It stores only labels, reason
// codes and digests, never request text or credentials.
type intentValue struct {
	Value    string // matched intent/effort label; "" for explicit none or failure
	Outcome  string // matched|none|prior|failed|canceled
	Source   string // classifier|prior
	Resolved bool   // true when the classifier or a valid prior answered
	Failed   bool   // true for negative cache entries
}

type cacheEntry struct {
	value   intentValue
	expires time.Time
	elem    *list.Element
}

type priorEntry struct {
	value   string
	seq     int
	expires time.Time
	elem    *list.Element
}

type inflightCall struct {
	done      chan struct{}
	value     intentValue
	hasResult bool
	canceled  bool
}

// intentCache is a bounded TTL/LRU cache with in-flight coalescing and a
// monotonic per-(caller,session,group) prior table. One runtime snapshot owns
// one instance, so a replaced generation cannot be polluted by old callbacks.
type intentCache struct {
	mu           sync.Mutex
	now          func() time.Time
	ttl          time.Duration
	maxValues    int
	maxPrior     int
	pollInterval time.Duration
	values       map[string]*cacheEntry
	lru          *list.List
	prior        map[string]*priorEntry
	priorLRU     *list.List
	inflight     map[string]*inflightCall
}

func newIntentCache(now func() time.Time, ttl time.Duration, maxValues, maxPrior int) *intentCache {
	if now == nil {
		now = time.Now
	}
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	if maxValues <= 0 {
		maxValues = 1024
	}
	if maxPrior <= 0 {
		maxPrior = 1024
	}
	return &intentCache{
		now:          now,
		ttl:          ttl,
		maxValues:    maxValues,
		maxPrior:     maxPrior,
		pollInterval: 10 * time.Millisecond,
		values:       map[string]*cacheEntry{},
		lru:          list.New(),
		prior:        map[string]*priorEntry{},
		priorLRU:     list.New(),
		inflight:     map[string]*inflightCall{},
	}
}

func hashParts(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(strconv.Itoa(len(p))))
		h.Write([]byte{':'})
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (c *intentCache) getLocked(key string) (intentValue, bool) {
	entry, ok := c.values[key]
	if !ok {
		return intentValue{}, false
	}
	if !c.now().Before(entry.expires) {
		delete(c.values, key)
		if entry.elem != nil {
			c.lru.Remove(entry.elem)
		}
		return intentValue{}, false
	}
	if entry.elem != nil {
		c.lru.MoveToFront(entry.elem)
	}
	return entry.value, true
}

func (c *intentCache) putLocked(key string, value intentValue) {
	now := c.now()
	if entry, ok := c.values[key]; ok {
		entry.value = value
		entry.expires = now.Add(c.ttl)
		if entry.elem != nil {
			c.lru.MoveToFront(entry.elem)
		}
		c.evictValuesLocked()
		return
	}
	elem := c.lru.PushFront(key)
	c.values[key] = &cacheEntry{value: value, expires: now.Add(c.ttl), elem: elem}
	c.evictValuesLocked()
}

func (c *intentCache) evictValuesLocked() {
	now := c.now()
	for k, e := range c.values {
		if !now.Before(e.expires) {
			delete(c.values, k)
			if e.elem != nil {
				c.lru.Remove(e.elem)
			}
		}
	}
	for len(c.values) > c.maxValues {
		back := c.lru.Back()
		if back == nil {
			break
		}
		key, _ := back.Value.(string)
		c.lru.Remove(back)
		if entry, ok := c.values[key]; ok && entry.elem == back {
			delete(c.values, key)
		}
	}
}

func (c *intentCache) lookup(key string) (intentValue, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.getLocked(key)
}

// getOrCompute returns a cached answer or elects one leader to compute it.
// Waiters follow their own cancel function; a canceled leader never writes a
// failure cache and leaves the next live waiter free to become leader.
func (c *intentCache) getOrCompute(key string, cancel func() bool, compute func() (intentValue, bool, bool)) intentValue {
	for {
		if cancel != nil && cancel() {
			return intentValue{Outcome: "canceled", Failed: true}
		}
		c.mu.Lock()
		if value, ok := c.getLocked(key); ok {
			c.mu.Unlock()
			return value
		}
		if call, ok := c.inflight[key]; ok {
			c.mu.Unlock()
			if err := c.waitCall(call, cancel); err != nil {
				return intentValue{Outcome: "canceled", Failed: true}
			}
			if call.hasResult {
				return call.value
			}
			continue
		}
		call := &inflightCall{done: make(chan struct{})}
		c.inflight[key] = call
		c.mu.Unlock()

		value, canceled, cacheable := compute()
		c.mu.Lock()
		if current, ok := c.inflight[key]; ok && current == call {
			delete(c.inflight, key)
		}
		if canceled {
			call.canceled = true
			close(call.done)
			c.mu.Unlock()
			return intentValue{Outcome: "canceled", Failed: true}
		}
		if cacheable {
			c.putLocked(key, value)
		}
		call.value = value
		call.hasResult = true
		close(call.done)
		c.mu.Unlock()
		return value
	}
}

var errCacheWaitCanceled = &cacheWaitCanceledError{}

type cacheWaitCanceledError struct{}

func (*cacheWaitCanceledError) Error() string { return "canceled" }

func (c *intentCache) waitCall(call *inflightCall, cancel func() bool) error {
	interval := c.pollInterval
	if interval <= 0 {
		interval = 10 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-call.done:
			return nil
		case <-ticker.C:
			if cancel != nil && cancel() {
				return errCacheWaitCanceled
			}
		}
	}
}

func (c *intentCache) getPriorLocked(key string) (priorEntry, bool) {
	entry, ok := c.prior[key]
	if !ok {
		return priorEntry{}, false
	}
	if !c.now().Before(entry.expires) {
		delete(c.prior, key)
		if entry.elem != nil {
			c.priorLRU.Remove(entry.elem)
		}
		return priorEntry{}, false
	}
	if entry.elem != nil {
		c.priorLRU.MoveToFront(entry.elem)
	}
	return *entry, true
}

// setPrior records the latest definitive success for a session domain. A
// delayed older turn (smaller sequence) cannot overwrite a newer one, and
// sequence 0 (unknown order) is never stored for reuse.
func (c *intentCache) setPrior(key, value string, seq int) {
	if seq <= 0 || key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if existing, ok := c.prior[key]; ok {
		if !now.Before(existing.expires) {
			delete(c.prior, key)
			if existing.elem != nil {
				c.priorLRU.Remove(existing.elem)
			}
		} else if existing.seq > seq {
			return
		} else if existing.seq == seq {
			return
		}
	}
	elem := c.priorLRU.PushFront(key)
	c.prior[key] = &priorEntry{value: value, seq: seq, expires: now.Add(c.ttl), elem: elem}
	c.evictPriorLocked()
}

func (c *intentCache) evictPriorLocked() {
	now := c.now()
	for k, e := range c.prior {
		if !now.Before(e.expires) {
			delete(c.prior, k)
			if e.elem != nil {
				c.priorLRU.Remove(e.elem)
			}
		}
	}
	for len(c.prior) > c.maxPrior {
		back := c.priorLRU.Back()
		if back == nil {
			break
		}
		key, _ := back.Value.(string)
		c.priorLRU.Remove(back)
		if entry, ok := c.prior[key]; ok && entry.elem == back {
			delete(c.prior, key)
		}
	}
}

func (c *intentCache) lookupPrior(key string, currentSeq int) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if currentSeq <= 0 {
		return "", false
	}
	entry, ok := c.getPriorLocked(key)
	if !ok || entry.seq >= currentSeq || entry.value == "" {
		return "", false
	}
	return entry.value, true
}
