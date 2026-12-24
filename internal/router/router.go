// Package router validates routing groups and plans their concrete model candidates.
package router

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Member is one row of a group: either a CPA model (optionally bound to a
// provider and exact AuthID) or a nested routing group.
type Member struct {
	Model    string `yaml:"model,omitempty" json:"model,omitempty"`
	Provider string `yaml:"provider,omitempty" json:"provider,omitempty"`
	AuthID   string `yaml:"auth_id,omitempty" json:"auth_id,omitempty"`
	Group    string `yaml:"group,omitempty" json:"group,omitempty"`
	Weight   int    `yaml:"weight,omitempty" json:"weight,omitempty"`
	Disabled bool   `yaml:"disabled,omitempty" json:"disabled,omitempty"`
}

// Ref is the config reference used by rules, pick and maps: the model alias
// for a leaf member or "group/<id>" for a nested group.
func (m Member) Ref() string {
	if m.Group != "" {
		return "group/" + m.Group
	}
	return m.Model
}

// Rule sends matching requests to Use, then More, and leaves Use out while
// Pause holds. Conditions are ANDed; each list (agents, folders, where) is
// evaluated as described in rules.go.
type Rule struct {
	Intent        string      `yaml:"intent,omitempty" json:"intent,omitempty"`
	Use           string      `yaml:"use,omitempty" json:"use,omitempty"`
	More          []string    `yaml:"more,omitempty" json:"more,omitempty"`
	UseEffort     string      `yaml:"useEffort,omitempty" json:"useEffort,omitempty"`
	Tokens        int         `yaml:"tokens,omitempty" json:"tokens,omitempty"`
	Images        bool        `yaml:"images,omitempty" json:"images,omitempty"`
	Effort        string      `yaml:"effort,omitempty" json:"effort,omitempty"`
	Agents        []string    `yaml:"agents,omitempty" json:"agents,omitempty"`
	Time          *TimeWindow `yaml:"time,omitempty" json:"time,omitempty"`
	Folders       []string    `yaml:"folders,omitempty" json:"folders,omitempty"`
	ExceptFolders []string    `yaml:"exceptFolders,omitempty" json:"exceptFolders,omitempty"`
	Where         []Cond      `yaml:"where,omitempty" json:"where,omitempty"`
	Pause         bool        `yaml:"pause,omitempty" json:"pause,omitempty"`
	// After turns a pause into a token threshold: the named member is held
	// only once its calls in the rule's active window (or local day) reach
	// this many tokens. A nil After keeps the ordinary time/agent pause.
	After *PauseAfter `yaml:"after,omitempty" json:"after,omitempty"`
}

// PauseAfter is the token amount a pause rule waits for before holding its
// member. CacheReads includes cache-read input tokens in the amount; without
// it only the remaining reported tokens count.
type PauseAfter struct {
	Tokens     int64 `yaml:"tokens" json:"tokens"`
	CacheReads bool  `yaml:"cacheReads,omitempty" json:"cacheReads,omitempty"`
}

// Uses are the members the rule sends to in order: Use, then More.
func (r Rule) Uses() []string {
	if r.Use == "" {
		return append([]string(nil), r.More...)
	}
	out := make([]string, 0, 1+len(r.More))
	out = append(out, r.Use)
	out = append(out, r.More...)
	return out
}

// Names reports whether the rule names ref.
func (r Rule) Names(ref string) bool {
	if r.Use == ref {
		return true
	}
	for _, m := range r.More {
		if m == ref {
			return true
		}
	}
	return false
}

// TimeWindow is hours of the day [From, To) in Zone (an IANA name; empty
// means the server's local time), optionally limited to Days. From after To
// wraps past midnight and belongs to the day it starts; From == To is the
// whole day.
type TimeWindow struct {
	From string   `yaml:"from" json:"from"`
	To   string   `yaml:"to" json:"to"`
	Days []string `yaml:"days,omitempty" json:"days,omitempty"`
	Zone string   `yaml:"zone,omitempty" json:"zone,omitempty"`
}

// Cond is one condition of a rule's Where list.
type Cond struct {
	Field string `yaml:"field" json:"field"`
	Op    string `yaml:"op" json:"op"`
	Value string `yaml:"value,omitempty" json:"value,omitempty"`
}

// Group is one routing group. ID is the stable identifier behind the
// reserved "group/<id>" reference namespace.
type Group struct {
	ID             string                       `yaml:"id" json:"id"`
	Name           string                       `yaml:"name,omitempty" json:"name,omitempty"`
	Routing        string                       `yaml:"routing,omitempty" json:"routing,omitempty"`
	Pick           string                       `yaml:"pick,omitempty" json:"pick,omitempty"`
	Disabled       bool                         `yaml:"disabled,omitempty" json:"disabled,omitempty"`
	Members        []Member                     `yaml:"members,omitempty" json:"members,omitempty"`
	Classifier     string                       `yaml:"classifier,omitempty" json:"classifier,omitempty"`
	ClassifierMore []string                     `yaml:"classifierMore,omitempty" json:"classifierMore,omitempty"`
	ClassifyPrompt string                       `yaml:"classifyPrompt,omitempty" json:"classifyPrompt,omitempty"`
	Rules          []Rule                       `yaml:"rules,omitempty" json:"rules,omitempty"`
	Match          []string                     `yaml:"match,omitempty" json:"match,omitempty"`
	Accounts       []string                     `yaml:"accounts,omitempty" json:"accounts,omitempty"`
	Affinity       string                       `yaml:"affinity,omitempty" json:"affinity,omitempty"`
	Effort         string                       `yaml:"effort,omitempty" json:"effort,omitempty"`
	EffortMaps     map[string]map[string]string `yaml:"effortMaps,omitempty" json:"effortMaps,omitempty"`
	GroupEfforts   map[string]string            `yaml:"groupEfforts,omitempty" json:"groupEfforts,omitempty"`
}

// Config is the plugin config subtree. Enabled defaults to true while
// decoding; Priority belongs to the CPA envelope and never affects routing.
type Config struct {
	Enabled  bool    `yaml:"enabled" json:"enabled"`
	Priority int     `yaml:"priority,omitempty" json:"priority,omitempty"`
	Groups   []Group `yaml:"groups" json:"groups"`
}

// Engine is an immutable compiled config plus mutable ordering counters.
// Public slices and maps are always copies; callers cannot write through.
type Engine struct {
	groups   map[string]*compiledGroup
	order    []string
	config   Config
	revision string
	mu       sync.Mutex
	round    map[string]int
	weights  map[string]map[int]int
}

// New compiles c, preserving the historical constructor signature.
func New(c Config) (*Engine, error) { return Compile(c) }

// Groups returns enabled groups sorted by ID (historical behaviour).
func (e *Engine) Groups() []Group {
	if e == nil {
		return nil
	}
	out := make([]Group, 0, len(e.order))
	for _, id := range e.order {
		cg := e.groups[id]
		if !cg.config.Disabled {
			out = append(out, cg.config.clone())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// AllGroups returns every configured group in config order, disabled included.
func (e *Engine) AllGroups() []Group {
	if e == nil {
		return nil
	}
	out := make([]Group, 0, len(e.order))
	for _, id := range e.order {
		out = append(out, e.groups[id].config.clone())
	}
	return out
}

// Config returns a deep copy of the normalized runtime config.
func (e *Engine) Config() Config {
	if e == nil {
		return Config{}
	}
	return e.config.clone()
}

// ConfigRevision is a stable digest of the normalized runtime config.
func (e *Engine) ConfigRevision() string {
	if e == nil {
		return ""
	}
	return e.revision
}

// Has reports whether model is an enabled "group/<id>" reference.
func (e *Engine) Has(model string) bool {
	if e == nil || !strings.HasPrefix(model, "group/") {
		return false
	}
	cg, ok := e.groups[strings.TrimPrefix(model, "group/")]
	return ok && !cg.config.Disabled
}

// Group returns a deep copy of the enabled group referenced by "group/<id>".
func (e *Engine) Group(model string) (Group, bool) {
	if e == nil || !strings.HasPrefix(model, "group/") {
		return Group{}, false
	}
	cg, ok := e.groups[strings.TrimPrefix(model, "group/")]
	if !ok || cg.config.Disabled {
		return Group{}, false
	}
	return cg.config.clone(), true
}

// OrderingState is a snapshot of mutable round-robin and weighted counters.
type OrderingState struct {
	Round   map[string]int
	Weights map[string]map[int]int
}

// PreviewSnapshot copies the current ordering state without mutating it.
func (e *Engine) PreviewSnapshot() OrderingState {
	if e == nil {
		return OrderingState{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.snapshotLocked()
}

func (e *Engine) snapshotLocked() OrderingState {
	st := OrderingState{Round: make(map[string]int, len(e.round)), Weights: make(map[string]map[int]int, len(e.weights))}
	for k, v := range e.round {
		st.Round[k] = v
	}
	for k, m := range e.weights {
		cp := make(map[int]int, len(m))
		for i, v := range m {
			cp[i] = v
		}
		st.Weights[k] = cp
	}
	return st
}

func canonicalRevision(c Config) string {
	raw, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	return sha256Hex(raw)
}

func (c Config) clone() Config {
	out := Config{Enabled: c.Enabled, Priority: c.Priority}
	if c.Groups != nil {
		out.Groups = make([]Group, len(c.Groups))
		for i := range c.Groups {
			out.Groups[i] = c.Groups[i].clone()
		}
	}
	return out
}

func (g Group) clone() Group {
	out := g
	if g.Members != nil {
		out.Members = append([]Member(nil), g.Members...)
	}
	if g.ClassifierMore != nil {
		out.ClassifierMore = append([]string(nil), g.ClassifierMore...)
	}
	if g.Match != nil {
		out.Match = append([]string(nil), g.Match...)
	}
	if g.Accounts != nil {
		out.Accounts = append([]string(nil), g.Accounts...)
	}
	if g.Rules != nil {
		out.Rules = make([]Rule, len(g.Rules))
		for i, r := range g.Rules {
			out.Rules[i] = r.clone()
		}
	}
	if g.EffortMaps != nil {
		out.EffortMaps = make(map[string]map[string]string, len(g.EffortMaps))
		for k, m := range g.EffortMaps {
			if m == nil {
				out.EffortMaps[k] = nil
				continue
			}
			cp := make(map[string]string, len(m))
			for a, b := range m {
				cp[a] = b
			}
			out.EffortMaps[k] = cp
		}
	}
	if g.GroupEfforts != nil {
		out.GroupEfforts = make(map[string]string, len(g.GroupEfforts))
		for k, v := range g.GroupEfforts {
			out.GroupEfforts[k] = v
		}
	}
	return out
}

func (r Rule) clone() Rule {
	out := r
	if r.After != nil {
		a := *r.After
		out.After = &a
	}
	if r.More != nil {
		out.More = append([]string(nil), r.More...)
	}
	if r.Agents != nil {
		out.Agents = append([]string(nil), r.Agents...)
	}
	if r.Folders != nil {
		out.Folders = append([]string(nil), r.Folders...)
	}
	if r.ExceptFolders != nil {
		out.ExceptFolders = append([]string(nil), r.ExceptFolders...)
	}
	if r.Where != nil {
		out.Where = append([]Cond(nil), r.Where...)
	}
	if r.Time != nil {
		w := *r.Time
		if r.Time.Days != nil {
			w.Days = append([]string(nil), r.Time.Days...)
		}
		out.Time = &w
	}
	return out
}

// ForEachCandidate is the legacy eager-free visitor. It uses lazy planning
// with live ordering state; visit returns true to stop after a candidate.
func (e *Engine) ForEachCandidate(model string, decide func(Group) string, visit func(Member) bool) error {
	if e == nil {
		return fmt.Errorf("router not configured")
	}
	opts := PlanOptions{Live: true, legacyDecide: decide != nil}
	if decide != nil {
		opts.Decide = func(ask ClassifyAsk) Classification {
			return Classification{Intent: decide(ask.Group)}
		}
	}
	plan, err := e.Plan(model, opts)
	if err != nil {
		return err
	}
	visited := false
	stopped := false
	for {
		c, ok := plan.Next()
		if !ok {
			break
		}
		visited = true
		m := Member{Model: c.Model, Provider: c.Provider, AuthID: c.AuthID}
		if visit != nil && visit(m) {
			stopped = true
			break
		}
	}
	if stopped {
		return nil
	}
	if !visited {
		return fmt.Errorf("group %s has no available members", strings.TrimPrefix(model, "group/"))
	}
	return nil
}

// Candidates returns all leaf candidates in order using live state.
func (e *Engine) Candidates(model string) ([]Member, error) {
	return e.CandidatesForIntents(model, nil)
}

// CandidatesForIntents returns all leaf candidates with classifier answers
// from decide, using live state.
func (e *Engine) CandidatesForIntents(model string, decide func(Group) string) ([]Member, error) {
	var out []Member
	err := e.ForEachCandidate(model, decide, func(m Member) bool {
		out = append(out, m)
		return false
	})
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("group %s has no available members", strings.TrimPrefix(model, "group/"))
	}
	return out, nil
}

// CandidatesForIntent returns all leaf candidates for one explicit intent of
// the root group (empty intent means no intent); nested groups are not asked.
func (e *Engine) CandidatesForIntent(model, intent string) ([]Member, error) {
	id := strings.TrimPrefix(model, "group/")
	return e.CandidatesForIntents(model, func(g Group) string {
		if g.ID == id {
			return intent
		}
		return ""
	})
}
