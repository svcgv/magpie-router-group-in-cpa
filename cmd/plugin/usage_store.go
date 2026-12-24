package main

import (
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
)

// usageRetention covers every pause window plus a margin for cross-midnight
// and daylight-saving shifts. Billing history is deliberately bounded.
const (
	usageRetention   = 10 * 24 * time.Hour
	maxUsageBuckets  = 250000
	usageBucketWidth = time.Minute
)

type usageModelKey struct {
	Provider string
	Model    string
}

type usageTotals struct {
	Total     int64
	CacheRead int64
}

type usageBucket struct {
	Minute int64
	Totals usageTotals
}

type usageFlight struct {
	Count  int64
	Tokens int64
}

// usageStore accumulates CPA usage callbacks for token-threshold pauses. It
// observes records delivered while this plugin snapshot is active; a plugin
// reload starts a new snapshot and therefore a fresh counter. CPA does not
// expose its historical usage log through the plugin API.
type usageStore struct {
	mu      sync.Mutex
	now     func() time.Time
	buckets map[usageModelKey]map[int64]usageTotals
	flight  map[usageModelKey]usageFlight
	bucketN int
	// lossAt is the oldest partial-window boundary after the bucket budget was
	// exceeded. Queries starting before it are unknown and held, never zero.
	lossAt    time.Time
	lastPrune time.Time
}

func newUsageStore(now func() time.Time) *usageStore {
	if now == nil {
		now = time.Now
	}
	return &usageStore{
		now:     now,
		buckets: map[usageModelKey]map[int64]usageTotals{},
		flight:  map[usageModelKey]usageFlight{},
	}
}

func usageDetails(d pluginapi.UsageDetail) (total, cacheRead int64) {
	total = d.TotalTokens
	if total <= 0 {
		total = d.InputTokens + d.OutputTokens + d.CacheCreationTokens
		if total <= 0 {
			total = d.CachedTokens
		}
	}
	cacheRead = d.CacheReadTokens
	if cacheRead < 0 {
		cacheRead = 0
	}
	if cacheRead > total {
		cacheRead = total
	}
	if total < 0 {
		total = 0
	}
	return total, cacheRead
}

func minuteOf(t time.Time) int64 { return t.Truncate(usageBucketWidth).Unix() / 60 }

func (s *usageStore) Record(record pluginapi.UsageRecord) {
	if s == nil {
		return
	}
	model := strings.TrimSpace(record.Model)
	if model == "" {
		return
	}
	total, cacheRead := usageDetails(record.Detail)
	if total <= 0 {
		return
	}
	at := record.RequestedAt
	if at.IsZero() {
		at = s.now()
	}
	key := usageModelKey{Provider: strings.TrimSpace(record.Provider), Model: model}
	minute := minuteOf(at)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(s.now())
	byMinute := s.buckets[key]
	if byMinute == nil {
		byMinute = map[int64]usageTotals{}
		s.buckets[key] = byMinute
	}
	if _, exists := byMinute[minute]; !exists {
		if s.bucketN >= maxUsageBuckets {
			now := s.now()
			if s.lossAt.IsZero() || now.After(s.lossAt) {
				s.lossAt = now
			}
			return
		}
		s.bucketN++
	}
	b := byMinute[minute]
	b.Total += total
	b.CacheRead += cacheRead
	byMinute[minute] = b
}

func (s *usageStore) pruneLocked(now time.Time) {
	if !s.lastPrune.IsZero() && now.Sub(s.lastPrune) < time.Minute {
		return
	}
	cutoff := minuteOf(now.Add(-usageRetention))
	for key, byMinute := range s.buckets {
		for minute := range byMinute {
			if minute < cutoff {
				delete(byMinute, minute)
				s.bucketN--
			}
		}
		if len(byMinute) == 0 {
			delete(s.buckets, key)
		}
	}
	s.lastPrune = now
}

// Lookup reports tokens recorded in [From, To). An empty Provider in a query
// model counts every provider serving that model. In-flight requests are
// estimated from their body size so parallel work cannot slip past a limit;
// the estimate is intentionally counted alongside completed callbacks.
func (s *usageStore) Lookup(q router.UsageQuery) (int64, bool) {
	if s == nil || len(q.Models) == 0 {
		return 0, false
	}
	fromMinute := q.From.Truncate(usageBucketWidth).Unix() / 60
	toMinute := q.To.Truncate(usageBucketWidth).Unix() / 60
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.pruneLocked(now)
	if !s.lossAt.IsZero() && q.From.Before(s.lossAt) {
		return 0, false
	}
	cutoff := now.Add(-usageRetention)
	if !q.To.After(cutoff) {
		// A window wholly outside retained history cannot overlap any stored
		// bucket. This mainly keeps historical simulation deterministic.
		return 0, true
	}
	if q.From.Before(cutoff) {
		return 0, false
	}
	matches := func(key usageModelKey) bool {
		for _, model := range q.Models {
			provider := strings.TrimSpace(model.Provider)
			if key.Model != strings.TrimSpace(model.Model) {
				continue
			}
			// An unbound query counts every provider. A flight or record with
			// an unknown provider is conservatively attributed to a bound
			// query too.
			if provider == "" || key.Provider == "" || key.Provider == provider {
				return true
			}
		}
		return false
	}

	var used int64
	for key, byMinute := range s.buckets {
		if !matches(key) {
			continue
		}
		for minute, b := range byMinute {
			if minute < fromMinute || minute >= toMinute {
				continue
			}
			used += countedUsage(b, q.CacheReads)
		}
	}
	if !now.Before(q.From) && now.Before(q.To) {
		for key, f := range s.flight {
			if matches(key) {
				used += f.Tokens
			}
		}
	}
	return used, true
}

func countedUsage(b usageTotals, includeCacheReads bool) int64 {
	if includeCacheReads {
		return b.Total
	}
	cacheRead := b.CacheRead
	if cacheRead < 0 {
		cacheRead = 0
	}
	if cacheRead > b.Total {
		cacheRead = b.Total
	}
	return b.Total - cacheRead
}

// BeginFlight counts an estimated request under way until release is called.
// The returned release is safe to call more than once.
func (s *usageStore) BeginFlight(provider, model string, tokens int64) func() {
	if s == nil {
		return func() {}
	}
	if tokens < 0 {
		tokens = 0
	}
	key := usageModelKey{Provider: strings.TrimSpace(provider), Model: strings.TrimSpace(model)}
	s.mu.Lock()
	f := s.flight[key]
	f.Count++
	f.Tokens += tokens
	s.flight[key] = f
	s.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			f := s.flight[key]
			f.Count--
			f.Tokens -= tokens
			if f.Count <= 0 || f.Tokens <= 0 {
				delete(s.flight, key)
			} else {
				s.flight[key] = f
			}
			s.mu.Unlock()
		})
	}
}
