package main

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestIntentCacheTTLBoundedLRUAndPriorMonotonic(t *testing.T) {
	now := time.Unix(1000, 0)
	cache := newIntentCache(func() time.Time { return now }, 5*time.Minute, 2, 2)
	cache.mu.Lock()
	cache.putLocked("a", intentValue{Value: "one", Outcome: "matched", Resolved: true})
	cache.putLocked("b", intentValue{Value: "two", Outcome: "matched", Resolved: true})
	if _, ok := cache.getLocked("a"); !ok {
		cache.mu.Unlock()
		t.Fatal("a should be present")
	}
	cache.putLocked("c", intentValue{Value: "three", Outcome: "matched", Resolved: true})
	if _, ok := cache.getLocked("b"); ok {
		cache.mu.Unlock()
		t.Fatal("LRU entry b should be evicted, not full-cleared")
	}
	if _, ok := cache.getLocked("a"); !ok {
		cache.mu.Unlock()
		t.Fatal("recently used a must remain")
	}
	cache.mu.Unlock()

	now = now.Add(6 * time.Minute)
	if _, ok := cache.lookup("a"); ok {
		t.Fatal("entry should expire after TTL")
	}

	cache.setPrior("p", "hard", 2)
	now = now.Add(1 * time.Minute)
	cache.setPrior("p", "late-old", 1)
	if got, ok := cache.lookupPrior("p", 3); !ok || got != "hard" {
		t.Fatalf("late older turn overwrote prior: got=%q ok=%v", got, ok)
	}
	cache.setPrior("p", "same", 2)
	if got, ok := cache.lookupPrior("p", 3); !ok || got != "hard" {
		t.Fatalf("same turn overwrote prior: got=%q ok=%v", got, ok)
	}
	// A negative entry for the same turn must not refresh the prior TTL.
	now = now.Add(5 * time.Minute)
	if _, ok := cache.lookupPrior("p", 3); ok {
		t.Fatal("prior TTL should expire from its original success time")
	}
	if _, ok := cache.lookupPrior("p", 0); ok {
		t.Fatal("unknown sequence must not reuse prior")
	}
}

func TestIntentCacheInFlightCoalescesAndLeaderCancelReelected(t *testing.T) {
	cache := newIntentCache(time.Now, time.Minute, 8, 8)
	cache.pollInterval = 2 * time.Millisecond
	started := make(chan struct{})
	release := make(chan struct{})
	var computed atomic.Int32
	val := func() (intentValue, bool, bool) {
		if computed.Add(1) == 1 {
			close(started)
		}
		<-release
		return intentValue{Value: "hard", Outcome: "matched", Resolved: true}, false, true
	}
	var wg sync.WaitGroup
	results := make([]intentValue, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = cache.getOrCompute("k", nil, val)
		}(i)
	}
	<-started
	close(release)
	wg.Wait()
	if results[0].Value != "hard" || results[1].Value != "hard" {
		t.Fatalf("results=%+v", results)
	}
	if computed.Load() != 1 {
		t.Fatalf("compute ran %d times, want once", computed.Load())
	}

	// Leader cancellation releases waiters to become the new leader.
	cache2 := newIntentCache(time.Now, time.Minute, 8, 8)
	cache2.pollInterval = 2 * time.Millisecond
	leaderStarted := make(chan struct{})
	leaderRelease := make(chan struct{})
	leaderDone := make(chan intentValue, 1)
	go func() {
		leaderDone <- cache2.getOrCompute("k2", nil, func() (intentValue, bool, bool) {
			close(leaderStarted)
			<-leaderRelease
			return intentValue{Outcome: "canceled", Failed: true}, true, false
		})
	}()
	<-leaderStarted
	waiterStart := make(chan struct{})
	waiterDone := make(chan intentValue, 1)
	go func() {
		close(waiterStart)
		waiterDone <- cache2.getOrCompute("k2", nil, func() (intentValue, bool, bool) {
			return intentValue{Value: "second", Outcome: "matched", Resolved: true}, false, true
		})
	}()
	<-waiterStart
	close(leaderRelease)
	gotLeader := <-leaderDone
	if gotLeader.Outcome != "canceled" {
		t.Fatalf("leader result=%+v", gotLeader)
	}
	gotWaiter := <-waiterDone
	if gotWaiter.Value != "second" || gotWaiter.Outcome != "matched" {
		t.Fatalf("waiter did not re-elect leader: %+v", gotWaiter)
	}
	if cached, ok := cache2.lookup("k2"); !ok || cached.Value != "second" {
		t.Fatalf("cache after leader cancel=%+v ok=%v", cached, ok)
	}
}

func TestIntentCacheStoresNoRawTextInKeysOrValues(t *testing.T) {
	cache := newIntentCache(time.Now, time.Minute, 8, 8)
	key := hashParts("scope", "secret prompt text", "session")
	if strings.Contains(key, "secret") {
		t.Fatal("hash key leaked raw text")
	}
	cache.getOrCompute(key, nil, func() (intentValue, bool, bool) {
		return intentValue{Value: "hard", Outcome: "matched", Resolved: true}, false, true
	})
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for k, v := range cache.values {
		if strings.Contains(k, "secret") || strings.Contains(v.value.Value, "secret") {
			t.Fatal("cache leaked raw prompt text")
		}
	}
}
