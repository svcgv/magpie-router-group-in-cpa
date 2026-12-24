package main

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
)

func TestUsageStoreTokenAccountingAndRetention(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	s := newUsageStore(func() time.Time { return now })
	at := now.Add(-2 * time.Hour)
	for _, rec := range []pluginapi.UsageRecord{
		{Provider: "mock", Model: "a", RequestedAt: at, Detail: pluginapi.UsageDetail{TotalTokens: 1000, CacheReadTokens: 300}},
		{Provider: "mock", Model: "a", RequestedAt: at.Add(30 * time.Second), Detail: pluginapi.UsageDetail{TotalTokens: 500, CacheReadTokens: 100}},
		{Provider: "other", Model: "a", RequestedAt: at.Add(time.Minute), Detail: pluginapi.UsageDetail{TotalTokens: 200, CacheReadTokens: 0}},
	} {
		s.Record(rec)
	}
	from, to := at.Truncate(time.Minute), at.Add(2*time.Minute)
	q := router.UsageQuery{Models: []router.UsageModel{{Provider: "mock", Model: "a"}}, From: from, To: to}
	used, known := s.Lookup(q)
	if !known || used != 1100 {
		t.Fatalf("without cache reads = %d,%v want 1100,true", used, known)
	}
	q.CacheReads = true
	used, known = s.Lookup(q)
	if !known || used != 1500 {
		t.Fatalf("with cache reads = %d,%v want 1500,true", used, known)
	}
	// Empty provider is a wildcard for unbound members.
	if used, known := s.Lookup(router.UsageQuery{Models: []router.UsageModel{{Model: "a"}}, From: from, To: to}); !known || used != 1300 {
		t.Fatalf("unbound model = %d,%v want 1300,true", used, known)
	}
	// Calls outside [From,To) do not count.
	if used, known := s.Lookup(router.UsageQuery{Models: []router.UsageModel{{Model: "a"}}, From: at.Add(3 * time.Minute), To: at.Add(4 * time.Minute)}); !known || used != 0 {
		t.Fatalf("outside range = %d,%v want 0,true", used, known)
	}
	// History older than the bounded retention is explicitly unknown.
	if _, known := s.Lookup(router.UsageQuery{Models: []router.UsageModel{{Model: "a"}}, From: now.Add(-11 * 24 * time.Hour), To: now}); known {
		t.Fatal("expired history reported as known")
	}
	// A window wholly before retained history contains no recorded calls and
	// is deterministic for historical simulation.
	if used, known := s.Lookup(router.UsageQuery{Models: []router.UsageModel{{Model: "a"}}, From: now.Add(-12 * 24 * time.Hour), To: now.Add(-11 * 24 * time.Hour)}); !known || used != 0 {
		t.Fatalf("fully expired window = %d,%v want 0,true", used, known)
	}
}

func TestUsageStoreFlightAndRelease(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	s := newUsageStore(func() time.Time { return now })
	release := s.BeginFlight("mock", "a", 250)
	q := router.UsageQuery{Models: []router.UsageModel{{Provider: "mock", Model: "a"}}, From: now.Add(-time.Hour), To: now.Add(time.Hour)}
	if used, known := s.Lookup(q); !known || used != 250 {
		t.Fatalf("in-flight = %d,%v want 250,true", used, known)
	}
	// An unbound flight can land on any provider and is included when the
	// rule names a concrete provider.
	releaseUnbound := s.BeginFlight("", "a", 50)
	if used, _ := s.Lookup(q); used != 300 {
		t.Fatalf("unbound in-flight not included: %d", used)
	}
	release()
	release()
	releaseUnbound()
	if used, _ := s.Lookup(q); used != 0 {
		t.Fatalf("flight not released: %d", used)
	}
}

func TestUsageHandleDispatchesToCurrentSnapshot(t *testing.T) {
	snap, err := compileSnapshot([]byte("groups:\n - id: g\n   members: [a]\n"))
	if err != nil {
		t.Fatal(err)
	}
	old := current.Load()
	current.Store(snap)
	defer current.Store(old)

	record := pluginapi.UsageRecord{
		Provider: "mock", Model: "a", RequestedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
		Detail: pluginapi.UsageDetail{TotalTokens: 1234, CacheReadTokens: 200},
	}
	key, ok := wire.Lookup(wire.Plugin, pluginabi.MethodUsageHandle)
	if !ok {
		t.Fatal("missing usage.handle wire key")
	}
	frame, err := wire.Encode(key, wire.Request, record)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wire.Handle(frame, nil, dispatch); err != nil {
		t.Fatalf("usage.handle failed: %v", err)
	}
	used, known := snap.usage.Lookup(router.UsageQuery{
		Models: []router.UsageModel{{Provider: "mock", Model: "a"}},
		From:   time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC),
		To:     time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC),
	})
	if !known || used != 1034 {
		t.Fatalf("dispatched usage = %d,%v want 1034,true", used, known)
	}
}
