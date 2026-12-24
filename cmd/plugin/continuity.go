package main

import (
	"container/list"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
)

type affinityMode string

const (
	affinityOff     affinityMode = "off"
	affinityTurn    affinityMode = "turn"
	affinitySession affinityMode = "session"
	affinityStrict  affinityMode = "strict"
)

func parseAffinity(s string) affinityMode {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "turn":
		return affinityTurn
	case "session":
		return affinitySession
	case "strict":
		return affinityStrict
	case "off":
		return affinityOff
	}
	return affinityOff
}

type holdRecord struct {
	target  router.HoldTarget
	expires time.Time
	elem    *list.Element
}

// continuityRuntime holds non-strict turn/session affinity per runtime
// snapshot. It may be discarded on a legal config update.
type continuityRuntime struct {
	mu         sync.Mutex
	now        func() time.Time
	turnTTL    time.Duration
	sessionTTL time.Duration
	max        int
	turn       map[string]*holdRecord
	turnLRU    *list.List
	session    map[string]*holdRecord
	sessionLRU *list.List
}

func newContinuityRuntime(now func() time.Time) *continuityRuntime {
	if now == nil {
		now = time.Now
	}
	return &continuityRuntime{
		now:        now,
		turnTTL:    15 * time.Minute,
		sessionTTL: 24 * time.Hour,
		max:        1024,
		turn:       map[string]*holdRecord{},
		turnLRU:    list.New(),
		session:    map[string]*holdRecord{},
		sessionLRU: list.New(),
	}
}

func (c *continuityRuntime) turnKey(scope, session, root, turnDigest string, seq int) string {
	return hashParts("hold-turn", scope, session, root, strconv.Itoa(seq), turnDigest)
}

func (c *continuityRuntime) sessionKey(scope, session, root string) string {
	return hashParts("hold-session", scope, session, root)
}

func (c *continuityRuntime) lookupTurn(key string) (router.HoldTarget, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return lookupHoldLocked(c.turn, c.turnLRU, key, c.now())
}

func (c *continuityRuntime) commitTurn(key string, target router.HoldTarget) {
	if key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	putHoldLocked(c.turn, c.turnLRU, key, target, c.now().Add(c.turnTTL), c.max, c.now())
}

func (c *continuityRuntime) lookupSession(key string) (router.HoldTarget, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return lookupHoldLocked(c.session, c.sessionLRU, key, c.now())
}

func (c *continuityRuntime) commitSession(key string, target router.HoldTarget) {
	if key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	putHoldLocked(c.session, c.sessionLRU, key, target, c.now().Add(c.sessionTTL), c.max, c.now())
}

func lookupHoldLocked(m map[string]*holdRecord, lru *list.List, key string, now time.Time) (router.HoldTarget, bool) {
	rec, ok := m[key]
	if !ok {
		return router.HoldTarget{}, false
	}
	if !now.Before(rec.expires) {
		delete(m, key)
		if rec.elem != nil {
			lru.Remove(rec.elem)
		}
		return router.HoldTarget{}, false
	}
	if rec.elem != nil {
		lru.MoveToFront(rec.elem)
	}
	return cloneHoldTarget(rec.target), true
}

func putHoldLocked(m map[string]*holdRecord, lru *list.List, key string, target router.HoldTarget, expires time.Time, max int, now time.Time) {
	target = cloneHoldTarget(target)
	if rec, ok := m[key]; ok {
		rec.target = target
		rec.expires = expires
		if rec.elem != nil {
			lru.MoveToFront(rec.elem)
		}
	} else {
		elem := lru.PushFront(key)
		m[key] = &holdRecord{target: target, expires: expires, elem: elem}
	}
	for k, rec := range m {
		if !now.Before(rec.expires) {
			delete(m, k)
			if rec.elem != nil {
				lru.Remove(rec.elem)
			}
		}
	}
	for len(m) > max {
		back := lru.Back()
		if back == nil {
			break
		}
		k, _ := back.Value.(string)
		lru.Remove(back)
		if rec, ok := m[k]; ok && rec.elem == back {
			delete(m, k)
		}
	}
}

func cloneHoldTarget(t router.HoldTarget) router.HoldTarget {
	out := t
	if t.Path != nil {
		out.Path = append([]string(nil), t.Path...)
	}
	return out
}

func candidateStrictTarget(c router.Candidate) router.HoldTarget {
	return router.HoldTarget{
		Model:    c.Model,
		Provider: c.Provider,
		AuthID:   c.AuthID,
		Path:     append([]string(nil), c.Path...),
	}
}

func candidateNonStrictTarget(c router.Candidate) router.HoldTarget {
	t := router.HoldTarget{
		Model:    c.Model,
		Provider: c.Provider,
		Path:     append([]string(nil), c.Path...),
	}
	if c.BoundAccount {
		t.AuthID = c.AuthID
	}
	return t
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func candidateMatchesTarget(c router.Candidate, t router.HoldTarget) bool {
	return c.Model == t.Model && c.Provider == t.Provider && c.AuthID == t.AuthID && equalStrings(c.Path, t.Path)
}

// strictIdentity returns the confirmed host caller/session identity required
// for strict affinity. Header-only session fallbacks are never accepted here.
func strictIdentity(req execRequest) (scope, session string, ok bool) {
	scope = callerScopeOf(req)
	session = reliableSessionID(req)
	if scope == "" || session == "" {
		return scope, session, false
	}
	return scope, session, true
}

func strictDomain(scope, session string, prefixPath []string) string {
	parts := make([]string, 0, len(prefixPath)+3)
	parts = append(parts, "strict", scope, session)
	parts = append(parts, prefixPath...)
	return hashParts(parts...)
}

type strictBinding struct {
	target   router.HoldTarget
	lastUsed time.Time
	expires  time.Time
}

type strictPending struct {
	done chan struct{}
}

// strictStore is process-instance scoped: legal hot updates keep existing
// strict keys, which are re-validated against the current tree per request.
type strictStore struct {
	mu           sync.Mutex
	now          func() time.Time
	ttl          time.Duration
	max          int
	pollInterval time.Duration
	entries      map[string]*strictBinding
	pending      map[string]*strictPending
}

func newStrictStore(now func() time.Time, ttl time.Duration, max int) *strictStore {
	if now == nil {
		now = time.Now
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	if max <= 0 {
		max = 1024
	}
	return &strictStore{
		now:          now,
		ttl:          ttl,
		max:          max,
		pollInterval: 20 * time.Millisecond,
		entries:      map[string]*strictBinding{},
		pending:      map[string]*strictPending{},
	}
}

var strictState = newStrictStore(time.Now, 24*time.Hour, 1024)

var (
	errStrictSessionRequired   = pluginabi.NewError("strict_session_required", "严格会话保持需要可信的调用方与会话标识", 400)
	errStrictAccountRequired   = pluginabi.NewError("strict_account_required", "严格会话保持需要可确定的精确账号与供应商", 400)
	errStrictTargetUnavailable = pluginabi.NewError("strict_target_unavailable", "严格会话绑定目标当前不可用", 409)
	errStrictSessionLimit      = pluginabi.NewError("strict_session_limit", "严格会话保持容量已满", 409)
	errCanceled                = pluginabi.NewError("canceled", "请求已取消", 408)
)

type strictLease struct {
	store   *strictStore
	domain  string
	leader  bool
	pending *strictPending
	binding *router.HoldTarget
	done    bool
}

func (s *strictStore) pruneLocked(now time.Time) {
	for k, b := range s.entries {
		if !now.Before(b.expires) {
			delete(s.entries, k)
		}
	}
}

// acquire returns either an existing committed binding or elects this caller
// as the single leader for a new strict domain. Waiters poll cancellation and
// may become leader if the previous leader released without committing.
func (s *strictStore) acquire(domain string, cancel func() bool) (*strictLease, error) {
	for {
		if cancel != nil && cancel() {
			return nil, errCanceled
		}
		s.mu.Lock()
		now := s.now()
		s.pruneLocked(now)
		if b, ok := s.entries[domain]; ok && now.Before(b.expires) {
			target := cloneHoldTarget(b.target)
			s.mu.Unlock()
			return &strictLease{store: s, domain: domain, binding: &target}, nil
		}
		if p, ok := s.pending[domain]; ok {
			s.mu.Unlock()
			if err := s.waitPending(p, cancel); err != nil {
				return nil, err
			}
			continue
		}
		if len(s.entries)+len(s.pending) >= s.max {
			s.mu.Unlock()
			return nil, errStrictSessionLimit
		}
		p := &strictPending{done: make(chan struct{})}
		s.pending[domain] = p
		s.mu.Unlock()
		return &strictLease{store: s, domain: domain, leader: true, pending: p}, nil
	}
}

func (s *strictStore) waitPending(p *strictPending, cancel func() bool) error {
	interval := s.pollInterval
	if interval <= 0 {
		interval = 20 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.done:
			return nil
		case <-ticker.C:
			if cancel != nil && cancel() {
				return errCanceled
			}
		}
	}
}

func (l *strictLease) commit(target router.HoldTarget) {
	if l == nil || l.done || !l.leader {
		return
	}
	s := l.store
	target = cloneHoldTarget(target)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[l.domain] = &strictBinding{target: target, lastUsed: now, expires: now.Add(s.ttl)}
	if p, ok := s.pending[l.domain]; ok && p == l.pending {
		delete(s.pending, l.domain)
	}
	close(l.pending.done)
	l.done = true
	l.binding = &target
}

func (l *strictLease) release() {
	if l == nil || l.done || !l.leader {
		return
	}
	s := l.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.pending[l.domain]; ok && p == l.pending {
		delete(s.pending, l.domain)
	}
	close(l.pending.done)
	l.done = true
}

func (l *strictLease) touch() {
	if l == nil || l.binding == nil {
		return
	}
	s := l.store
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.entries[l.domain]; ok {
		b.lastUsed = now
		b.expires = now.Add(s.ttl)
	}
}

func (s *strictStore) touch(domain string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.entries[domain]; ok {
		now := s.now()
		b.lastUsed = now
		b.expires = now.Add(s.ttl)
	}
}

func (s *strictStore) lookup(domain string) (router.HoldTarget, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.pruneLocked(now)
	b, ok := s.entries[domain]
	if !ok || !now.Before(b.expires) {
		return router.HoldTarget{}, false
	}
	return cloneHoldTarget(b.target), true
}

// validateStrictTarget checks a bound target against the current compiled
// tree without classification or strategy side effects.
func validateStrictTarget(engine *router.Engine, root string, target router.HoldTarget, facts router.Facts, catalog router.CatalogSnapshot, usage router.UsageLookup) (router.Candidate, bool) {
	if engine == nil || target.Model == "" || target.Provider == "" || target.AuthID == "" || len(target.Path) == 0 {
		return router.Candidate{}, false
	}
	res, err := engine.Preview(root, router.PlanOptions{Facts: facts, Catalog: catalog, Usage: usage, Live: false})
	if err != nil {
		return router.Candidate{}, false
	}
	for _, c := range res.Candidates {
		if c.AuthID == "" || !c.BoundAccount {
			continue
		}
		if candidateMatchesTarget(c, target) {
			return c, true
		}
	}
	return router.Candidate{}, false
}

// nestedStrictGuard enforces strict affinity for strict subgroups encountered
// along a candidate path. Root strict requests are handled separately.
type nestedStrictGuard struct {
	store      *strictStore
	engine     *router.Engine
	facts      router.Facts
	catalog    router.CatalogSnapshot
	scope      string
	session    string
	affinities map[string]affinityMode
	leases     map[string]*strictLease
	leaderPath map[string]router.Candidate
	existing   map[string]router.HoldTarget
	mismatched map[string]bool
	sawBound   map[string]bool
}

func newNestedStrictGuard(store *strictStore, engine *router.Engine, facts router.Facts, catalog router.CatalogSnapshot, scope, session string) *nestedStrictGuard {
	aff := map[string]affinityMode{}
	if engine != nil {
		for _, g := range engine.AllGroups() {
			aff["group/"+g.ID] = parseAffinity(g.Affinity)
		}
	}
	return &nestedStrictGuard{
		store: store, engine: engine, facts: facts, catalog: catalog,
		scope: scope, session: session, affinities: aff,
		leases: map[string]*strictLease{}, leaderPath: map[string]router.Candidate{},
		existing: map[string]router.HoldTarget{}, mismatched: map[string]bool{}, sawBound: map[string]bool{},
	}
}

type nestedGate struct {
	guard       *nestedStrictGuard
	candidate   router.Candidate
	skip        bool
	leaderDoms  []string
	existingDom []string
}

// prepare checks all nested strict group prefixes on the candidate path.
func (g *nestedStrictGuard) prepare(c router.Candidate, cancel func() bool) (*nestedGate, error) {
	if g == nil || g.store == nil || len(c.Path) <= 1 {
		return &nestedGate{guard: g, candidate: c}, nil
	}
	gate := &nestedGate{guard: g, candidate: c}
	for i := 1; i < len(c.Path); i++ {
		ref := c.Path[i]
		if g.affinities[ref] != affinityStrict {
			continue
		}
		if g.scope == "" || g.session == "" {
			releaseGateLeaders(gate)
			return nil, errStrictSessionRequired
		}
		prefix := c.Path[:i+1]
		domain := strictDomain(g.scope, g.session, prefix)
		if lease, ok := g.leases[domain]; ok && lease.leader {
			if candidateMatchesTarget(c, candidateStrictTarget(g.leaderPath[domain])) {
				gate.leaderDoms = append(gate.leaderDoms, domain)
				continue
			}
			// A strict branch accepts only its selected candidate.
			gate.skip = true
			releaseGateLeaders(gate)
			return gate, nil
		}
		var lease *strictLease
		if b, ok := g.existing[domain]; ok {
			if candidateMatchesTarget(c, b) {
				g.sawBound[domain] = true
				gate.existingDom = append(gate.existingDom, domain)
				continue
			}
			g.mismatched[domain] = true
			gate.skip = true
			releaseGateLeaders(gate)
			return gate, nil
		}
		got, err := g.store.acquire(domain, cancel)
		if err != nil {
			releaseGateLeaders(gate)
			return nil, err
		}
		g.leases[domain] = got
		if got.binding != nil {
			b := cloneHoldTarget(*got.binding)
			g.existing[domain] = b
			if candidateMatchesTarget(c, b) {
				g.sawBound[domain] = true
				gate.existingDom = append(gate.existingDom, domain)
				continue
			}
			g.mismatched[domain] = true
			gate.skip = true
			releaseGateLeaders(gate)
			return gate, nil
		}
		lease = got
		if c.Provider == "" || c.AuthID == "" || !c.BoundAccount {
			lease.release()
			delete(g.leases, domain)
			releaseGateLeaders(gate)
			return nil, errStrictAccountRequired
		}
		g.leaderPath[domain] = c
		gate.leaderDoms = append(gate.leaderDoms, domain)
	}
	return gate, nil
}

func releaseGateLeaders(gate *nestedGate) {
	if gate == nil || gate.guard == nil {
		return
	}
	for _, d := range gate.leaderDoms {
		if lease := gate.guard.leases[d]; lease != nil {
			lease.release()
			delete(gate.guard.leases, d)
			delete(gate.guard.leaderPath, d)
		}
	}
	gate.leaderDoms = nil
}

func (gate *nestedGate) success(c router.Candidate) {
	if gate == nil || gate.guard == nil {
		return
	}
	for _, d := range gate.leaderDoms {
		if lease := gate.guard.leases[d]; lease != nil {
			lease.commit(candidateStrictTarget(c))
			delete(gate.guard.leases, d)
			delete(gate.guard.leaderPath, d)
		}
	}
	for _, d := range gate.existingDom {
		gate.guard.store.touch(d)
	}
}

func (gate *nestedGate) fail() {
	if gate == nil || gate.guard == nil {
		return
	}
	releaseGateLeaders(gate)
}

func (gate *nestedGate) hasStrict() bool {
	return gate != nil && (len(gate.leaderDoms) > 0 || len(gate.existingDom) > 0)
}

func (g *nestedStrictGuard) finish() error {
	if g == nil {
		return nil
	}
	for d := range g.mismatched {
		if !g.sawBound[d] {
			return errStrictTargetUnavailable
		}
	}
	return nil
}
