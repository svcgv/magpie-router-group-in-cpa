package router

// Portions of this file adapt Magpie v0.1.7162 (Copyright yetone, MIT License):
// internal/provider/group.go, grouprule.go, groupeffortgroup.go (accounts, pauses, planning). See THIRD_PARTY_NOTICES.

import (
	"strings"
)

// AccountBinding is one exact (provider, AuthID) leaf target.
type AccountBinding struct {
	Provider string
	AuthID   string
}

// AccountRestriction is a per-provider account allowlist. Restricted=false
// means no provider is restricted; a provider mapped to an empty slice is
// closed (no allowed account).
type AccountRestriction struct {
	byProvider map[string][]string
	restricted bool
}

// ParseAccountEntry splits "provider/auth-id" at the first slash.
func ParseAccountEntry(s string) (provider, authID string, ok bool) {
	prov, auth, found := strings.Cut(strings.TrimSpace(s), "/")
	if !found {
		return "", "", false
	}
	prov, auth = strings.TrimSpace(prov), strings.TrimSpace(auth)
	if prov == "" || auth == "" {
		return "", "", false
	}
	return prov, auth, true
}

func restrictionFromAccounts(entries []string) AccountRestriction {
	var r AccountRestriction
	for _, e := range entries {
		prov, auth, ok := ParseAccountEntry(e)
		if !ok {
			continue
		}
		if r.byProvider == nil {
			r.byProvider = map[string][]string{}
		}
		r.restricted = true
		ids := r.byProvider[prov]
		if !containsString(ids, auth) {
			r.byProvider[prov] = append(ids, auth)
		}
	}
	return r
}

// Any reports whether any provider is restricted.
func (r AccountRestriction) Any() bool { return r.restricted }

// Provider returns the allowed AuthIDs and whether provider is restricted.
func (r AccountRestriction) Provider(provider string) ([]string, bool) {
	if !r.restricted {
		return nil, false
	}
	ids, ok := r.byProvider[provider]
	if !ok {
		return nil, false
	}
	return append([]string{}, ids...), true
}

func (r AccountRestriction) clone() AccountRestriction {
	if !r.restricted {
		return AccountRestriction{}
	}
	out := AccountRestriction{restricted: true, byProvider: make(map[string][]string, len(r.byProvider))}
	for prov, ids := range r.byProvider {
		out.byProvider[prov] = append([]string{}, ids...)
	}
	return out
}

// Intersect returns the per-provider intersection: a provider restricted
// by both with no common AuthID stays present with an empty slice (closed),
// not unrestricted.
func (r AccountRestriction) Intersect(other AccountRestriction) AccountRestriction {
	if !r.restricted {
		return other.clone()
	}
	if !other.restricted {
		return r.clone()
	}
	out := AccountRestriction{restricted: true, byProvider: map[string][]string{}}
	for prov, rids := range r.byProvider {
		oids, ok := other.byProvider[prov]
		if !ok {
			out.byProvider[prov] = append([]string{}, rids...)
			continue
		}
		oset := map[string]bool{}
		for _, id := range oids {
			oset[id] = true
		}
		inter := []string{}
		for _, id := range rids {
			if oset[id] {
				inter = append(inter, id)
			}
		}
		out.byProvider[prov] = inter
	}
	for prov, oids := range other.byProvider {
		if _, ok := r.byProvider[prov]; !ok {
			out.byProvider[prov] = append([]string{}, oids...)
		}
	}
	return out
}

// Apply materializes the exact account bindings for a leaf under this
// restriction. Unknown provider fails closed when any provider is
// restricted, unless the catalog proves every provider serving the model is
// itself unrestricted.
func (r AccountRestriction) Apply(provider, authID, model string, catalog CatalogSnapshot) ([]AccountBinding, bool) {
	if !r.restricted {
		return []AccountBinding{{Provider: provider, AuthID: authID}}, true
	}
	if provider != "" {
		ids, restricted := r.Provider(provider)
		if !restricted {
			return []AccountBinding{{Provider: provider, AuthID: authID}}, true
		}
		if authID != "" {
			if containsString(ids, authID) {
				return []AccountBinding{{Provider: provider, AuthID: authID}}, true
			}
			return nil, false
		}
		if len(ids) == 0 {
			return nil, false
		}
		out := make([]AccountBinding, 0, len(ids))
		for _, id := range ids {
			out = append(out, AccountBinding{Provider: provider, AuthID: id})
		}
		return out, true
	}
	if authID != "" {
		return nil, false
	}
	if !catalog.Available || model == "" {
		return nil, false
	}
	served := false
	for _, cm := range catalog.Models {
		if strings.TrimSpace(cm.Model) != model {
			continue
		}
		prov := strings.TrimSpace(cm.Provider)
		if prov == "" {
			continue
		}
		served = true
		if _, restricted := r.Provider(prov); restricted {
			return nil, false
		}
	}
	if !served {
		return nil, false
	}
	return []AccountBinding{{Provider: "", AuthID: ""}}, true
}

// DirectClassifierTargets resolves the exact account bindings for a direct
// model classifier ref under a group and its effective restriction. When
// every member row of that model pins an explicit provider/auth_id, those
// bindings are intersected with the group restriction; otherwise (or when
// the model is not a member) the classifier is subject to the group
// restriction alone. Group refs are not handled here (plan the group with
// PurposeClassify instead).
func DirectClassifierTargets(g Group, ref string, restriction AccountRestriction, catalog CatalogSnapshot) ([]AccountBinding, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.HasPrefix(ref, "group/") {
		return nil, false
	}
	var rows []Member
	for _, m := range g.Members {
		if m.Group == "" && m.Model == ref {
			rows = append(rows, m)
		}
	}
	allBound := len(rows) > 0
	for _, m := range rows {
		if m.AuthID == "" {
			allBound = false
			break
		}
	}
	var out []AccountBinding
	seen := map[string]bool{}
	add := func(b AccountBinding) {
		key := b.Provider + "\x00" + b.AuthID
		if !seen[key] {
			seen[key] = true
			out = append(out, b)
		}
	}
	if allBound {
		for _, m := range rows {
			if ids, restricted := restriction.Provider(m.Provider); restricted && !containsString(ids, m.AuthID) {
				continue
			}
			add(AccountBinding{Provider: m.Provider, AuthID: m.AuthID})
		}
		return out, len(out) > 0
	}
	unknownProvider := len(rows) == 0
	providers := map[string]bool{}
	for _, m := range rows {
		if m.Provider == "" {
			unknownProvider = true
			continue
		}
		providers[m.Provider] = true
	}
	if unknownProvider {
		if bs, ok := restriction.Apply("", "", ref, catalog); ok {
			for _, b := range bs {
				add(b)
			}
		}
		return out, len(out) > 0
	}
	for _, prov := range sortedKeys(providers) {
		if bs, ok := restriction.Apply(prov, "", ref, catalog); ok {
			for _, b := range bs {
				add(b)
			}
		}
	}
	return out, len(out) > 0
}

// Purpose selects send routing or internal classification-group routing.
type Purpose string

const (
	// PurposeSend is normal request routing (rules and classification apply).
	PurposeSend Purpose = ""
	// PurposeClassify routes an internal classify request to a classifier
	// group's leaves: its own intent/auto classification is suppressed while
	// deterministic conditions, pauses, accounts and strategy still apply.
	PurposeClassify Purpose = "classify"
)

// HoldTarget is an advisory previous successful target (turn/session
// affinity). Matching eligible branches move to the front; manual mode
// ignores it, and pause/disabled/account restrictions still win.
type HoldTarget struct {
	Model    string
	Provider string
	AuthID   string
	Path     []string
}

// Classification is a DecideFunc answer; unresolved intents/effort mean the
// caller could not determine them (preview/simulate or failure).
type Classification struct {
	Intent           string
	IntentUnresolved bool
	Effort           string
	EffortUnresolved bool
}

// ClassifyAsk carries the read-only context of one classification question.
type ClassifyAsk struct {
	Group       Group
	Ref         string
	Intents     []string
	NeedEffort  bool
	Facts       Facts
	Path        []string
	Restriction AccountRestriction
	Purpose     Purpose
}

// DecideFunc answers a classification question. It is called lazily only
// when eligible intents exist or effort:auto needs an answer.
type DecideFunc func(ClassifyAsk) Classification

// PlanOptions configures one lazy plan. Live=true advances the engine's
// ordering counters as groups are visited; Live=false uses a snapshot copy
// (zero side effects, used by preview/simulate).
type PlanOptions struct {
	Facts        Facts
	Catalog      CatalogSnapshot
	Decide       DecideFunc
	Usage        UsageLookup
	Live         bool
	Purpose      Purpose
	Hold         *HoldTarget
	Inherited    AccountRestriction
	legacyDecide bool
}

// Candidate is one concrete leaf model target. AuthID is internal and never
// serialized; BoundAccount reports whether an exact account is pinned.
type Candidate struct {
	Model        string   `json:"model"`
	Provider     string   `json:"provider,omitempty"`
	AuthID       string   `json:"-"`
	BoundAccount bool     `json:"bound_account"`
	Path         []string `json:"path"`
	MemberRef    string   `json:"member_ref"`
	Reason       string   `json:"reason"`
	Effort       string   `json:"effort,omitempty"`
}

// Excluded explains a member or branch omitted from the candidate order.
type Excluded struct {
	Member string   `json:"member_ref"`
	Path   []string `json:"path"`
	Reason string   `json:"reason"`
}

// RuleMatch is one rule that matched (prefer or pause) during this plan.
type RuleMatch struct {
	Group     string   `json:"group"`
	RuleIndex int      `json:"rule_index"`
	Action    string   `json:"action"`
	Targets   []string `json:"targets"`
}

// UnresolvedIntent records a group whose intent could not be determined.
type UnresolvedIntent struct {
	Group   string   `json:"group"`
	Choices []string `json:"choices"`
}

// PatternHit reports the dynamic models one pattern matched.
type PatternHit struct {
	Group   string   `json:"group"`
	Pattern string   `json:"pattern"`
	Models  []string `json:"model_refs"`
}

// PlanResult is the complete observable plan result after draining Next.
type PlanResult struct {
	Group             string             `json:"group"`
	Routing           string             `json:"routing,omitempty"`
	Candidates        []Candidate        `json:"candidates"`
	Excluded          []Excluded         `json:"excluded,omitempty"`
	Matches           []RuleMatch        `json:"matches,omitempty"`
	UnresolvedIntents []UnresolvedIntent `json:"unresolved_intents,omitempty"`
	Patterns          []PatternHit       `json:"patterns,omitempty"`
	Warnings          []Issue            `json:"warnings,omitempty"`
}

type plannedBranch struct {
	kind    int
	ref     string
	reason  string
	member  Member
	groupID string
	dynamic bool
}

const (
	branchLeaf  = 1
	branchGroup = 2
)

type universeMember struct {
	member  Member
	ref     string
	dynamic bool
}

type frame struct {
	cg           *compiledGroup
	path         []string
	ref          string
	restriction  AccountRestriction
	effort       effortContext
	pausedModels map[string]bool
	branches     []plannedBranch
	idx          int
}

// Plan is a lazy candidate iterator over a compiled engine.
type Plan struct {
	engine          *Engine
	opts            PlanOptions
	rootRef         string
	root            *compiledGroup
	snap            *OrderingState
	pending         []Candidate
	emitted         map[string]bool
	frames          []*frame
	strategyOrders  map[string][]int
	enteredStrategy map[string]bool
	results         PlanResult
	warningsSeen    map[string]bool
	done            bool
}

// Plan creates a lazy plan for root "group/<id>".
func (e *Engine) Plan(root string, opts PlanOptions) (*Plan, error) {
	if e == nil {
		return nil, errAt("", "not_configured", "路由尚未配置")
	}
	if opts.Purpose == "" {
		opts.Purpose = PurposeSend
	}
	if !strings.HasPrefix(root, "group/") {
		return nil, errAt("", "unknown_group", "不存在的路由组 %q", root)
	}
	id := strings.TrimPrefix(root, "group/")
	cg, ok := e.groups[id]
	if !ok {
		return nil, errAt("", "unknown_group", "不存在的路由组 %q", root)
	}
	if cg.config.Disabled {
		return nil, errAt("group/"+id, "group_unavailable", "路由组 %q 已停用", root)
	}
	p := &Plan{
		engine:          e,
		opts:            opts,
		rootRef:         root,
		root:            cg,
		emitted:         map[string]bool{},
		strategyOrders:  map[string][]int{},
		enteredStrategy: map[string]bool{},
		warningsSeen:    map[string]bool{},
	}
	p.results.Group = root
	p.results.Routing = cg.config.Routing
	if !opts.Live {
		snap := e.PreviewSnapshot()
		p.snap = &snap
	}
	f := p.makeFrame(cg, []string{root}, opts.Inherited, effortContext{}, map[string]bool{}, opts.Hold)
	p.frames = append(p.frames, f)
	return p, nil
}

func cloneStrings(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneBoolMap(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func containsFold(list []string, v string) bool {
	for _, s := range list {
		if strings.EqualFold(s, v) {
			return true
		}
	}
	return false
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

func pathHasRef(path []string, ref string) bool {
	for _, p := range path {
		if p == ref {
			return true
		}
	}
	return false
}

func (p *Plan) addExcluded(member string, path []string, reason string) {
	for _, ex := range p.results.Excluded {
		if ex.Member == member && ex.Reason == reason && equalStrings(ex.Path, path) {
			return
		}
	}
	p.results.Excluded = append(p.results.Excluded, Excluded{Member: member, Path: cloneStrings(path), Reason: reason})
}

func (p *Plan) addMatch(group string, index int, action string, targets []string) {
	p.results.Matches = append(p.results.Matches, RuleMatch{Group: group, RuleIndex: index, Action: action, Targets: cloneStrings(targets)})
}

func (p *Plan) addUnresolved(group string, choices []string) {
	for _, u := range p.results.UnresolvedIntents {
		if u.Group == group && equalStrings(u.Choices, choices) {
			return
		}
	}
	p.results.UnresolvedIntents = append(p.results.UnresolvedIntents, UnresolvedIntent{Group: group, Choices: cloneStrings(choices)})
}

func (p *Plan) addWarning(code, path, msg string) {
	key := code + "\x00" + path + "\x00" + msg
	if p.warningsSeen[key] {
		return
	}
	p.warningsSeen[key] = true
	p.results.Warnings = append(p.results.Warnings, Issue{Path: path, Code: code, Message: msg})
}

func (p *Plan) stateDo(fn func(round map[string]int, weightMap map[string]map[int]int)) {
	if p.opts.Live {
		p.engine.mu.Lock()
		defer p.engine.mu.Unlock()
		fn(p.engine.round, p.engine.weights)
		return
	}
	if p.snap == nil {
		snap := p.engine.PreviewSnapshot()
		p.snap = &snap
	}
	fn(p.snap.Round, p.snap.Weights)
}

func (p *Plan) orderEligible(cg *compiledGroup, eligible []int, memberWeights []int) []int {
	id := cg.config.ID
	if p.enteredStrategy[id] {
		prior := p.strategyOrders[id]
		set := map[int]bool{}
		for _, i := range eligible {
			set[i] = true
		}
		seen := map[int]bool{}
		var out []int
		for _, i := range prior {
			if set[i] {
				out = append(out, i)
				seen[i] = true
			}
		}
		for _, i := range eligible {
			if !seen[i] {
				out = append(out, i)
			}
		}
		return out
	}
	p.enteredStrategy[id] = true
	order := append([]int(nil), eligible...)
	switch cg.config.Routing {
	case "rotate":
		if len(order) > 0 {
			p.stateDo(func(round map[string]int, _ map[string]map[int]int) {
				n := round[id] % len(order)
				round[id]++
				if n > 0 {
					order = append(append([]int(nil), order[n:]...), order[:n]...)
				}
			})
		}
	case "weight":
		if len(order) > 0 {
			p.stateDo(func(_ map[string]int, weightMap map[string]map[int]int) {
				cur := weightMap[id]
				if cur == nil {
					cur = map[int]int{}
					weightMap[id] = cur
				}
				total, best := 0, order[0]
				for _, idx := range order {
					w := 1
					if idx < len(memberWeights) && memberWeights[idx] > 0 {
						w = memberWeights[idx]
					}
					total += w
					cur[idx] += w
					if cur[idx] > cur[best] {
						best = idx
					}
				}
				cur[best] -= total
				out := make([]int, 0, len(order))
				out = append(out, best)
				for _, idx := range order {
					if idx != best {
						out = append(out, idx)
					}
				}
				order = out
			})
		}
	}
	p.strategyOrders[id] = append([]int(nil), order...)
	return order
}

func (f *frame) isPaused(m Member, ownGroupRefs map[string]bool) bool {
	if m.Group != "" {
		return ownGroupRefs["group/"+m.Group]
	}
	return f.pausedModels[m.Model]
}

func branchFor(u universeMember, reason string) plannedBranch {
	b := plannedBranch{ref: u.ref, reason: reason, member: u.member, dynamic: u.dynamic}
	if u.member.Group != "" {
		b.kind = branchGroup
		b.groupID = u.member.Group
	} else {
		b.kind = branchLeaf
	}
	return b
}

func (p *Plan) makeFrame(cg *compiledGroup, path []string, inherited AccountRestriction, ctx effortContext, parentPaused map[string]bool, hold *HoldTarget) *frame {
	g := &cg.config
	ref := "group/" + g.ID
	f := &frame{
		cg:           cg,
		path:         cloneStrings(path),
		ref:          ref,
		restriction:  inherited.Intersect(cg.restriction),
		effort:       ctx,
		pausedModels: cloneBoolMap(parentPaused),
	}
	facts := p.opts.Facts

	pauseHeld := map[int]bool{}
	ownGroupRefs := map[string]bool{}
	for i, r := range g.Rules {
		if !r.Pause {
			continue
		}
		if p.pauseHolds(cg, r) {
			pauseHeld[i] = true
			if strings.HasPrefix(r.Use, "group/") {
				ownGroupRefs[r.Use] = true
			} else {
				f.pausedModels[r.Use] = true
			}
		}
	}

	static := g.Members
	manual := g.Routing == "manual"
	var dyn []Member
	if !manual && len(g.Match) > 0 {
		var hits []patternHit
		var warnCode, warnMsg string
		dyn, hits, warnCode, warnMsg = expandDynamic(g, p.opts.Catalog)
		for _, h := range hits {
			p.results.Patterns = append(p.results.Patterns, PatternHit{Group: ref, Pattern: h.Pattern, Models: cloneStrings(h.Models)})
		}
		if warnCode != "" {
			p.addWarning(warnCode, cg.path+".match", warnMsg)
		}
	}
	universe := make([]universeMember, 0, len(static)+len(dyn))
	for _, m := range static {
		universe = append(universe, universeMember{member: m, ref: m.Ref()})
	}
	for _, m := range dyn {
		universe = append(universe, universeMember{member: m, ref: m.Ref(), dynamic: true})
	}

	if manual {
		selected := -1
		if g.Pick != "" {
			for i, m := range static {
				if m.Ref() == g.Pick {
					selected = i
					break
				}
			}
		} else {
			for i, m := range static {
				if m.Disabled || f.isPaused(m, ownGroupRefs) {
					continue
				}
				selected = i
				break
			}
		}
		for i, m := range static {
			disabled := m.Disabled
			paused := f.isPaused(m, ownGroupRefs)
			if i == selected && !disabled && !paused {
				f.branches = append(f.branches, branchFor(universe[i], "manual"))
				continue
			}
			if i == selected {
				if disabled {
					p.addExcluded(m.Ref(), f.path, "disabled")
				} else {
					p.addExcluded(m.Ref(), f.path, "paused")
				}
				continue
			}
			if disabled {
				p.addExcluded(m.Ref(), f.path, "disabled")
			} else if paused {
				p.addExcluded(m.Ref(), f.path, "paused")
			} else {
				p.addExcluded(m.Ref(), f.path, "manual_not_selected")
			}
		}
		for i, r := range g.Rules {
			if pauseHeld[i] {
				p.addMatch(ref, i, "pause", []string{r.Use})
			}
		}
		return f
	}

	var eligible []int
	for i := range static {
		m := universe[i].member
		if m.Disabled {
			p.addExcluded(m.Ref(), f.path, "disabled")
			continue
		}
		if f.isPaused(m, ownGroupRefs) {
			p.addExcluded(m.Ref(), f.path, "paused")
			continue
		}
		eligible = append(eligible, i)
	}
	for k, m := range dyn {
		idx := len(static) + k
		if f.pausedModels[m.Model] {
			p.addExcluded(m.Ref(), f.path, "paused")
			continue
		}
		eligible = append(eligible, idx)
	}

	var intents []string
	if p.opts.Purpose != PurposeClassify {
		intents = eligibleIntents(g, facts)
	}
	needEffort := g.Effort == "auto" && facts.Effort != "" && facts.Effort != "off" &&
		f.effort.fixed == "" && f.effort.rule == "" && f.effort.auto == "" &&
		p.opts.Purpose != PurposeClassify
	intent := ""
	resolved := true
	autoEffort := ""
	if p.opts.Purpose == PurposeClassify {
		intent, resolved = "", true
	} else if p.opts.Decide != nil && (len(intents) > 0 || needEffort || p.opts.legacyDecide) {
		ask := ClassifyAsk{
			Group:       g.clone(),
			Ref:         ref,
			Intents:     cloneStrings(intents),
			NeedEffort:  needEffort,
			Facts:       facts,
			Path:        cloneStrings(f.path),
			Restriction: f.restriction.clone(),
			Purpose:     p.opts.Purpose,
		}
		res := p.opts.Decide(ask)
		if p.opts.legacyDecide {
			intent, resolved = res.Intent, true
			if len(intents) == 0 {
				intent = ""
			}
		} else if len(intents) > 0 {
			if res.IntentUnresolved {
				resolved = false
			} else {
				intent, resolved = res.Intent, true
			}
		}
		if needEffort {
			if res.EffortUnresolved {
				p.addWarning("effort_unresolved", ref, "推理等级未决（effort:auto）")
			} else if lvl := strings.ToLower(strings.TrimSpace(res.Effort)); isEffortLevel(lvl) {
				autoEffort = lvl
			}
		}
		if !resolved && len(intents) > 0 {
			p.addUnresolved(ref, intents)
		}
	} else if len(intents) > 0 && p.opts.Purpose != PurposeClassify {
		resolved = false
		p.addUnresolved(ref, intents)
	}

	var matches []int
	for i, r := range g.Rules {
		if r.Pause {
			continue
		}
		if r.Intent != "" {
			if !resolved || intent == "" || len(intents) == 0 || !containsFold(intents, intent) {
				continue
			}
		}
		if r.matches(facts, intent, resolved) {
			if r.Intent != "" && !strings.EqualFold(r.Intent, intent) {
				continue
			}
			matches = append(matches, i)
		}
	}
	matchedSet := map[int]bool{}
	for _, i := range matches {
		matchedSet[i] = true
	}
	for i, r := range g.Rules {
		if r.Pause {
			if pauseHeld[i] {
				p.addMatch(ref, i, "pause", []string{r.Use})
			}
			continue
		}
		if matchedSet[i] {
			p.addMatch(ref, i, "prefer", r.Uses())
		}
	}

	if f.effort.rule == "" && len(matches) > 0 {
		if ue := g.Rules[matches[0]].UseEffort; ue != "" {
			f.effort.rule = ue
		}
	}
	if f.effort.rule == "" && f.effort.auto == "" && autoEffort != "" {
		f.effort.auto = autoEffort
	}

	memberWeights := make([]int, len(universe))
	for i, u := range universe {
		w := 1
		if u.member.Group == "" && u.member.Weight > 0 {
			w = u.member.Weight
		}
		memberWeights[i] = w
	}

	refIdx := map[string][]int{}
	for _, idx := range eligible {
		r := universe[idx].ref
		refIdx[r] = append(refIdx[r], idx)
	}

	type chainRef struct {
		ref    string
		reason string
	}
	var chain []chainRef
	chainSeen := map[string]bool{}
	if len(matches) > 0 {
		first := g.Rules[matches[0]]
		addChain := func(refStr, reason string) {
			if refStr == "" || chainSeen[refStr] {
				return
			}
			chainSeen[refStr] = true
			chain = append(chain, chainRef{ref: refStr, reason: reason})
		}
		addChain(first.Use, "rule_use")
		for _, mref := range first.More {
			addChain(mref, "rule_more")
		}
		for _, mi := range matches[1:] {
			for _, u := range g.Rules[mi].Uses() {
				addChain(u, "later_rule")
			}
		}
	}

	strategy := p.orderEligible(cg, eligible, memberWeights)
	var branches []plannedBranch
	usedRef := map[string]bool{}
	for _, cr := range chain {
		usedRef[cr.ref] = true
		for _, idx := range refIdx[cr.ref] {
			branches = append(branches, branchFor(universe[idx], cr.reason))
		}
	}
	for _, idx := range strategy {
		refStr := universe[idx].ref
		if usedRef[refStr] {
			continue
		}
		branches = append(branches, branchFor(universe[idx], "strategy"))
	}

	if hold != nil && len(branches) > 0 {
		move := -1
		for i, b := range branches {
			if b.kind != branchLeaf {
				continue
			}
			if holdMatchesLeaf(hold, b.member, f.path) {
				branches[i].reason = "affinity"
				move = i
				break
			}
		}
		if move < 0 {
			for i, b := range branches {
				if b.kind != branchGroup {
					continue
				}
				if len(hold.Path) > len(f.path) && equalStrings(hold.Path[:len(f.path)], f.path) && hold.Path[len(f.path)] == "group/"+b.groupID {
					move = i
					break
				}
			}
		}
		if move > 0 {
			br := branches[move]
			copy(branches[1:move+1], branches[:move])
			branches[0] = br
		}
	}
	f.branches = branches
	return f
}

func holdMatchesLeaf(h *HoldTarget, m Member, path []string) bool {
	if h.Model != m.Model {
		return false
	}
	if h.Provider != "" && m.Provider != "" && h.Provider != m.Provider {
		return false
	}
	if h.AuthID != "" && m.AuthID != "" && h.AuthID != m.AuthID {
		return false
	}
	if len(h.Path) > 0 && !equalStrings(h.Path, path) {
		return false
	}
	return true
}

func candidateKey(c Candidate) string {
	return strings.Join(c.Path, "\x00") + "\x01" + c.Model + "\x00" + c.Provider + "\x00" + c.AuthID
}

// Next returns the next leaf candidate, lazily expanding only branches that
// are actually reached.
func (p *Plan) Next() (Candidate, bool) {
	if p == nil {
		return Candidate{}, false
	}
	for {
		if len(p.pending) > 0 {
			c := p.pending[0]
			p.pending = p.pending[1:]
			if p.candidateAmountPaused(c) {
				continue
			}
			p.results.Candidates = append(p.results.Candidates, c)
			return c, true
		}
		if p.done {
			return Candidate{}, false
		}
		if len(p.frames) == 0 {
			p.done = true
			return Candidate{}, false
		}
		f := p.frames[len(p.frames)-1]
		if f.idx >= len(f.branches) {
			p.frames = p.frames[:len(p.frames)-1]
			continue
		}
		b := f.branches[f.idx]
		f.idx++
		if b.kind == branchGroup {
			subID := b.groupID
			subCG, ok := p.engine.groups[subID]
			if !ok || subCG.config.Disabled {
				p.addExcluded(b.ref, f.path, "group_unavailable")
				continue
			}
			if pathHasRef(f.path, "group/"+subID) {
				p.addExcluded(b.ref, f.path, "group_unavailable")
				continue
			}
			childPath := append(cloneStrings(f.path), "group/"+subID)
			ctx := f.effort
			if ctx.fixed == "" {
				if lvl := f.cg.config.GroupEfforts[b.ref]; lvl != "" {
					ctx.fixed = lvl
				}
			}
			child := p.makeFrame(subCG, childPath, f.restriction, ctx, f.pausedModels, p.opts.Hold)
			p.frames = append(p.frames, child)
			continue
		}
		bindings, ok := f.restriction.Apply(b.member.Provider, b.member.AuthID, b.member.Model, p.opts.Catalog)
		if !ok || len(bindings) == 0 {
			p.addExcluded(b.ref, f.path, "account_restricted")
			continue
		}
		for _, bind := range bindings {
			eff, warns := resolveEffort(f.cg.config, f.effort, p.opts.Facts, b.member.Model, bind.Provider, p.opts.Catalog)
			for _, w := range warns {
				p.addWarning(w.Code, f.cg.path+".effort", w.Message)
			}
			c := Candidate{
				Model:        b.member.Model,
				Provider:     bind.Provider,
				AuthID:       bind.AuthID,
				BoundAccount: bind.AuthID != "",
				Path:         cloneStrings(f.path),
				MemberRef:    b.ref,
				Reason:       b.reason,
				Effort:       eff,
			}
			key := candidateKey(c)
			if p.emitted[key] {
				continue
			}
			p.emitted[key] = true
			p.pending = append(p.pending, c)
		}
	}
}

// Result returns a deep copy of the plan result observed so far.
func (p *Plan) Result() PlanResult {
	if p == nil {
		return PlanResult{}
	}
	out := PlanResult{Group: p.results.Group, Routing: p.results.Routing}
	out.Candidates = make([]Candidate, len(p.results.Candidates))
	for i, c := range p.results.Candidates {
		c.Path = cloneStrings(c.Path)
		out.Candidates[i] = c
	}
	out.Excluded = make([]Excluded, len(p.results.Excluded))
	for i, e := range p.results.Excluded {
		e.Path = cloneStrings(e.Path)
		out.Excluded[i] = e
	}
	out.Matches = make([]RuleMatch, len(p.results.Matches))
	for i, m := range p.results.Matches {
		m.Targets = cloneStrings(m.Targets)
		out.Matches[i] = m
	}
	out.UnresolvedIntents = make([]UnresolvedIntent, len(p.results.UnresolvedIntents))
	for i, u := range p.results.UnresolvedIntents {
		u.Choices = cloneStrings(u.Choices)
		out.UnresolvedIntents[i] = u
	}
	out.Patterns = make([]PatternHit, len(p.results.Patterns))
	for i, h := range p.results.Patterns {
		h.Models = cloneStrings(h.Models)
		out.Patterns[i] = h
	}
	out.Warnings = append([]Issue(nil), p.results.Warnings...)
	return out
}

// Visit lazily iterates candidates until visit returns true or the plan is
// exhausted.
func (e *Engine) Visit(root string, opts PlanOptions, visit func(Candidate) bool) error {
	p, err := e.Plan(root, opts)
	if err != nil {
		return err
	}
	for {
		c, ok := p.Next()
		if !ok {
			return nil
		}
		if visit != nil && visit(c) {
			return nil
		}
	}
}

// Preview drains a zero-side-effect plan (snapshot ordering state) and
// returns the full result.
func (e *Engine) Preview(root string, opts PlanOptions) (PlanResult, error) {
	opts.Live = false
	p, err := e.Plan(root, opts)
	if err != nil {
		return PlanResult{}, err
	}
	for {
		if _, ok := p.Next(); !ok {
			break
		}
	}
	return p.Result(), nil
}
