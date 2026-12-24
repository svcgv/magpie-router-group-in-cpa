package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
)

// hostCaller is the narrow host RPC surface shared with draft.go and tests.
// All higher-level host callbacks go through Do so fakes stay simple.
type hostCaller interface {
	Do(string, any, any, bool) error
}

const defaultClassifierPrompt = "You sort a user's message, sent to an AI assistant, into one of several kinds. Given numbered kinds and the user's message, answer with the number of the kind that fits the message best. The kinds may be topics or levels of difficulty. Answer 0 only when the message is plainly none of the kinds. Answer with the number only."

const defaultEffortPrompt = "You rate how much reasoning effort a user's message needs. Given numbered levels and the user's message, answer with the number of the level that fits best. Answer 0 when no level can be determined. Answer with the number only."

const defaultClassifyBudget = 8

const (
	classifyQuestionIntent = "intent"
	classifyQuestionEffort = "effort"
)

// classifyBudget bounds classifier host.model.execute calls per request,
// including nested classifier groups and the independent effort question.
type classifyBudget struct {
	used  int
	limit int
}

func newClassifyBudget(limit int) *classifyBudget {
	if limit <= 0 {
		limit = defaultClassifyBudget
	}
	return &classifyBudget{limit: limit}
}

func (b *classifyBudget) take() bool {
	if b == nil {
		return true
	}
	if b.limit <= 0 {
		b.limit = defaultClassifyBudget
	}
	if b.used >= b.limit {
		return false
	}
	b.used++
	return true
}

// classifyRuntime carries one request's classification context. It is not
// shared across requests; cross-request state lives in the per-generation
// intentCache owned by runtimeSnapshot.
type classifyRuntime struct {
	host       hostCaller
	req        execRequest
	engine     *router.Engine
	facts      requestFacts
	catalog    router.CatalogSnapshot
	cache      *intentCache
	scope      string
	session    string
	turnSeq    int
	turnDig    string
	hasTurn    bool
	cancel     func() bool
	budget     *classifyBudget
	usage      *usageStore
	memo       map[string]intentValue
	now        func() time.Time
	rootRef    string
	rootIntent string
	rootEffort string
	rootSeen   bool

	readOnlyOrdering bool
}

func newClassifyRuntime(host hostCaller, req execRequest, engine *router.Engine, facts requestFacts, catalog router.CatalogSnapshot, cache *intentCache, cancel func() bool, budget *classifyBudget) *classifyRuntime {
	if budget == nil {
		budget = newClassifyBudget(defaultClassifyBudget)
	}
	scope := callerScopeOf(req)
	if facts.CallerScope != "" {
		scope = facts.CallerScope
	}
	session := facts.SessionID
	return &classifyRuntime{
		host: host, req: req, engine: engine, facts: facts, catalog: catalog, cache: cache,
		scope: scope, session: session,
		turnSeq: facts.UserCount, turnDig: facts.TurnDigest, hasTurn: facts.HasTurnHistory,
		cancel: cancel, budget: budget, memo: map[string]intentValue{}, now: time.Now,
	}
}

func (cr *classifyRuntime) usageLookup() router.UsageLookup {
	if cr == nil || cr.usage == nil {
		return nil
	}
	return cr.usage.Lookup
}

func classifierRefs(g router.Group) []string {
	var out []string
	seen := map[string]bool{}
	add := func(ref string) {
		ref = strings.TrimSpace(ref)
		if ref == "" || seen[ref] {
			return
		}
		seen[ref] = true
		out = append(out, ref)
	}
	add(g.Classifier)
	for _, ref := range g.ClassifierMore {
		add(ref)
	}
	return out
}

func groupIntentLabels(g router.Group) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range g.Rules {
		label := strings.TrimSpace(r.Intent)
		if label == "" {
			continue
		}
		key := strings.ToLower(label)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, label)
	}
	return out
}

func containsStringFold(list []string, value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item), value) {
			return true
		}
	}
	return false
}

func classifySignature(g router.Group, choices []string, kind string) string {
	parts := []string{"sig", kind, g.ID, string(g.Routing), strings.TrimSpace(g.Classifier), strings.Join(g.ClassifierMore, "\x1f"), g.ClassifyPrompt}
	parts = append(parts, choices...)
	return hashParts(parts...)
}

func buildClassifierPrompt(g router.Group, kind string, choices []string, priorHint string, f requestFacts) (system, prompt string) {
	userText := f.ClassifyText
	if strings.TrimSpace(userText) == "" && f.LastImages > 0 {
		userText = fmt.Sprintf("(The user sent %d image(s) without text.)", f.LastImages)
	}
	var b strings.Builder
	if kind == classifyQuestionEffort {
		system = defaultEffortPrompt
		b.WriteString("Levels:\n")
		for i, lvl := range router.Efforts {
			fmt.Fprintf(&b, "%d. %s\n", i+1, lvl)
		}
	} else {
		custom := strings.TrimSpace(g.ClassifyPrompt)
		if custom == "" {
			system = defaultClassifierPrompt
		} else {
			system = custom + "\n\nAnswer with the number of the matching kind, or 0 when none fits. Answer with the number only."
		}
		b.WriteString("Kinds:\n")
		for i, label := range choices {
			fmt.Fprintf(&b, "%d. %s\n", i+1, strings.TrimSpace(label))
		}
		if priorHint != "" && containsStringFold(choices, priorHint) {
			fmt.Fprintf(&b, "\nThe previous user turn had kind %s. A message that only continues it has the same kind; a new request has the kind that best fits it.\n", priorHint)
		}
	}
	if f.Images > 0 {
		fmt.Fprintf(&b, "\nImages in request: %d\n", f.Images)
	}
	b.WriteString("\nUser message:\n")
	b.WriteString(userText)
	return system, b.String()
}

type classifyAttempt int

const (
	attemptOK classifyAttempt = iota
	attemptFailed
	attemptCanceled
	attemptBudget
)

type classifierCall int

const (
	callOK classifierCall = iota
	callFailed
	callCanceled
)

func (cr *classifyRuntime) isCanceled() bool {
	if cr == nil || cr.cancel == nil {
		return false
	}
	return cr.cancel()
}

var classifierNumberRE = regexp.MustCompile(`-?\d+`)

func parseClassifierNumber(content string) (int, bool) {
	m := classifierNumberRE.FindString(strings.TrimSpace(content))
	if m == "" {
		return 0, false
	}
	n, err := strconv.Atoi(m)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// classifyQuestion resolves one independent question (intent or effort) with
// turn-scoped cache/in-flight coalescing, fallback through all classifier
// leaves, and prior inheritance only for a confirmed previous turn after all
// classifiers failed.
func (cr *classifyRuntime) classifyQuestion(ask router.ClassifyAsk, kind string, choices []string) intentValue {
	if cr == nil || cr.host == nil || len(choices) == 0 {
		return intentValue{Outcome: "failed", Failed: true}
	}
	refs := classifierRefs(ask.Group)
	if len(refs) == 0 {
		return intentValue{Outcome: "failed", Failed: true}
	}
	sig := classifySignature(ask.Group, choices, kind)
	memoKey := hashParts("memo", strings.Join(ask.Path, "\x00"), ask.Ref, kind, sig)
	if v, ok := cr.memo[memoKey]; ok {
		return v
	}
	cacheable := cr.cache != nil && cr.scope != "" && cr.session != "" && cr.turnDig != "" && cr.hasTurn
	priorKey := ""
	priorHint := ""
	if kind == classifyQuestionIntent && cacheable {
		priorKey = hashParts("prior", cr.scope, cr.session, ask.Ref)
		if p, ok := cr.cache.lookupPrior(priorKey, cr.turnSeq); ok && containsStringFold(choices, p) {
			priorHint = p
		}
	}
	if !cacheable {
		result := cr.computeAnswer(ask, kind, choices, priorKey, priorHint, false)
		if cr.memo != nil && result.Outcome != "canceled" {
			cr.memo[memoKey] = result
		}
		return result
	}
	cacheKey := hashParts("cq", cr.scope, cr.session, ask.Ref, string(ask.Purpose), strconv.Itoa(cr.turnSeq), cr.turnDig, sig, kind)
	result := cr.cache.getOrCompute(cacheKey, cr.cancel, func() (intentValue, bool, bool) {
		v := cr.computeAnswer(ask, kind, choices, priorKey, priorHint, true)
		if v.Outcome == "canceled" {
			return v, true, false
		}
		if v.Outcome == "budget" {
			return intentValue{Outcome: "failed", Failed: true}, false, false
		}
		return v, false, true
	})
	if cr.memo != nil && result.Outcome != "canceled" {
		cr.memo[memoKey] = result
	}
	return result
}

func (cr *classifyRuntime) computeAnswer(ask router.ClassifyAsk, kind string, choices []string, priorKey, priorHint string, cacheable bool) intentValue {
	if cr.isCanceled() {
		return intentValue{Outcome: "canceled", Failed: true}
	}
	system, prompt := buildClassifierPrompt(ask.Group, kind, choices, priorHint, cr.facts)
	ans, status := cr.attemptQuestion(ask, kind, choices, system, prompt)
	switch status {
	case attemptOK:
		v := *ans
		if cacheable && kind == classifyQuestionIntent && cr.cache != nil {
			cr.cache.setPrior(priorKey, v.Value, cr.turnSeq)
		}
		return v
	case attemptCanceled:
		return intentValue{Outcome: "canceled", Failed: true}
	case attemptBudget:
		return intentValue{Outcome: "budget", Failed: true}
	}
	if kind == classifyQuestionIntent && cacheable && cr.cache != nil {
		if prior, ok := cr.cache.lookupPrior(priorKey, cr.turnSeq); ok && containsStringFold(choices, prior) {
			return intentValue{Value: prior, Resolved: true, Outcome: "prior", Source: "prior"}
		}
	}
	return intentValue{Outcome: "failed", Failed: true}
}

func (cr *classifyRuntime) attemptQuestion(ask router.ClassifyAsk, kind string, choices []string, system, prompt string) (*intentValue, classifyAttempt) {
	refs := classifierRefs(ask.Group)
	for _, ref := range refs {
		if cr.isCanceled() {
			return nil, attemptCanceled
		}
		if strings.HasPrefix(ref, "group/") {
			if cr.engine == nil {
				continue
			}
			plan, err := cr.engine.Plan(ref, router.PlanOptions{
				Facts:     ask.Facts,
				Catalog:   cr.catalog,
				Live:      !cr.readOnlyOrdering,
				Purpose:   router.PurposeClassify,
				Inherited: ask.Restriction,
				Usage:     cr.usageLookup(),
			})
			if err != nil {
				continue
			}
			for {
				if cr.isCanceled() {
					return nil, attemptCanceled
				}
				cand, ok := plan.Next()
				if !ok {
					break
				}
				if !cr.budget.take() {
					return nil, attemptBudget
				}
				v, result := cr.callClassifier(cand.Model, cand.Provider, cand.AuthID, system, prompt, choices)
				switch result {
				case callOK:
					return &v, attemptOK
				case callCanceled:
					return nil, attemptCanceled
				}
			}
			continue
		}
		bindings, ok := router.DirectClassifierTargets(ask.Group, ref, ask.Restriction, cr.catalog)
		if !ok {
			continue
		}
		for _, b := range bindings {
			if cr.isCanceled() {
				return nil, attemptCanceled
			}
			if !cr.budget.take() {
				return nil, attemptBudget
			}
			v, result := cr.callClassifier(ref, b.Provider, b.AuthID, system, prompt, choices)
			switch result {
			case callOK:
				return &v, attemptOK
			case callCanceled:
				return nil, attemptCanceled
			}
		}
	}
	return nil, attemptFailed
}

func (cr *classifyRuntime) callClassifier(model, provider, authID, system, prompt string, choices []string) (intentValue, classifierCall) {
	if cr.isCanceled() {
		return intentValue{}, callCanceled
	}
	body, err := json.Marshal(map[string]any{
		"model": model,
		"messages": []any{
			map[string]any{"role": "system", "content": system},
			map[string]any{"role": "user", "content": prompt},
		},
		"stream":     false,
		"max_tokens": 256,
	})
	if err != nil {
		return intentValue{}, callFailed
	}
	in := hostRequest{HostModelExecutionRequest: pluginapi.HostModelExecutionRequest{
		EntryProtocol:  "openai",
		ExitProtocol:   "openai",
		Model:          model,
		Stream:         false,
		Body:           body,
		CallerScope:    cr.scope,
		ForcedProvider: provider,
		AuthID:         authID,
	}, HostCallbackID: cr.req.HostCallbackID}
	var out pluginapi.HostModelExecutionResponse
	release := func() {}
	if cr.usage != nil {
		release = cr.usage.BeginFlight(provider, model, int64((len(body)+3)/4))
	}
	err = cr.host.Do(pluginabi.MethodHostModelExecute, in, &out, false)
	release()
	if err != nil {
		if cr.isCanceled() {
			return intentValue{}, callCanceled
		}
		return intentValue{}, callFailed
	}
	if out.StatusCode >= 400 {
		return intentValue{}, callFailed
	}
	if cr.isCanceled() {
		return intentValue{}, callCanceled
	}
	var resp struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []any  `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(out.Body, &resp); err != nil || len(resp.Choices) == 0 {
		if cr.isCanceled() {
			return intentValue{}, callCanceled
		}
		return intentValue{}, callFailed
	}
	msg := resp.Choices[0].Message
	if len(msg.ToolCalls) > 0 {
		return intentValue{}, callFailed
	}
	number, ok := parseClassifierNumber(msg.Content)
	if !ok || number < 0 || number > len(choices) {
		return intentValue{}, callFailed
	}
	if number == 0 {
		return intentValue{Value: "", Resolved: true, Outcome: "none", Source: "classifier"}, callOK
	}
	return intentValue{Value: strings.TrimSpace(choices[number-1]), Resolved: true, Outcome: "matched", Source: "classifier"}, callOK
}

func (cr *classifyRuntime) decide(ask router.ClassifyAsk) router.Classification {
	out := router.Classification{}
	if ask.Purpose == router.PurposeClassify {
		return out
	}
	if len(ask.Intents) > 0 {
		v := cr.classifyQuestion(ask, classifyQuestionIntent, ask.Intents)
		cr.captureRoot(ask, classifyQuestionIntent, v)
		out.Intent = v.Value
		out.IntentUnresolved = !v.Resolved
	}
	if ask.NeedEffort {
		v := cr.classifyQuestion(ask, classifyQuestionEffort, router.Efforts)
		cr.captureRoot(ask, classifyQuestionEffort, v)
		out.Effort = v.Value
		out.EffortUnresolved = !v.Resolved
	}
	return out
}

func (cr *classifyRuntime) captureRoot(ask router.ClassifyAsk, kind string, v intentValue) {
	if cr.rootRef == "" || len(ask.Path) != 1 || ask.Path[0] != cr.rootRef {
		return
	}
	cr.rootSeen = true
	if kind == classifyQuestionIntent {
		cr.rootIntent = v.Value
	} else if kind == classifyQuestionEffort {
		cr.rootEffort = v.Value
	}
}

// ClassifyRuleContext is the rule/classification context handed to one
// classification question. It is owned by the caller (planner/executor).
type ClassifyRuleContext struct {
	Engine  *router.Engine
	Facts   requestFacts
	Catalog router.CatalogSnapshot
	Request execRequest
	Host    hostCaller
	Cache   *intentCache
	Scope   string
	Session string
	Cancel  func() bool
	Budget  *classifyBudget
	Memo    map[string]intentValue
	Now     func() time.Time
}

// ClassifyInput is one classification request with explicit eligible intents
// and the read-only rule context.
type ClassifyInput struct {
	EligibleIntents []string
	RuleContext     ClassifyRuleContext
	NeedEffort      bool
	Accounts        router.AccountRestriction
	Purpose         router.Purpose
	Group           router.Group
	Ref             string
	Path            []string
}

// Classification is the runtime-level classification output. Intent and
// Effort are resolved independently; unresolved means preserve the original
// request / skip intent rules instead of guessing.
type Classification struct {
	Intent           string
	Effort           string
	Source           string
	Outcome          string
	IntentUnresolved bool
	EffortUnresolved bool
}

// runClassification answers the intent and/or effort questions described by
// in using the shared classifier chain.
func runClassification(in ClassifyInput) Classification {
	rc := in.RuleContext
	cr := &classifyRuntime{
		host: rc.Host, req: rc.Request, engine: rc.Engine, facts: rc.Facts, catalog: rc.Catalog, cache: rc.Cache,
		scope: rc.Scope, session: rc.Session, cancel: rc.Cancel, budget: rc.Budget, memo: rc.Memo, now: rc.Now,
	}
	if cr.scope == "" {
		cr.scope = callerScopeOf(rc.Request)
	}
	if cr.session == "" {
		cr.session = rc.Facts.SessionID
	}
	if cr.scope != "" && rc.Scope == "" {
		cr.scope = callerScopeOf(rc.Request)
	}
	cr.turnSeq = rc.Facts.UserCount
	cr.turnDig = rc.Facts.TurnDigest
	cr.hasTurn = rc.Facts.HasTurnHistory
	if cr.budget == nil {
		cr.budget = newClassifyBudget(defaultClassifyBudget)
	}
	if cr.memo == nil {
		cr.memo = map[string]intentValue{}
	}
	if cr.now == nil {
		cr.now = time.Now
	}
	ref := in.Ref
	if ref == "" && in.Group.ID != "" {
		ref = "group/" + in.Group.ID
	}
	ask := router.ClassifyAsk{
		Group: in.Group, Ref: ref, Intents: append([]string(nil), in.EligibleIntents...),
		NeedEffort: in.NeedEffort, Facts: rc.Facts.Facts, Path: append([]string(nil), in.Path...),
		Restriction: in.Accounts, Purpose: in.Purpose,
	}
	out := Classification{}
	if len(in.EligibleIntents) > 0 {
		v := cr.classifyQuestion(ask, classifyQuestionIntent, in.EligibleIntents)
		out.Intent = v.Value
		out.IntentUnresolved = !v.Resolved
		out.Source = v.Source
		out.Outcome = v.Outcome
	}
	if in.NeedEffort {
		v := cr.classifyQuestion(ask, classifyQuestionEffort, router.Efforts)
		out.Effort = v.Value
		out.EffortUnresolved = !v.Resolved
		if out.Source == "" || v.Resolved {
			out.Source = v.Source
		}
		if out.Outcome == "" || (!v.Resolved && out.IntentUnresolved) {
			out.Outcome = v.Outcome
		}
	}
	if out.Outcome == "" && !out.IntentUnresolved {
		out.Outcome = "none"
	}
	return out
}

var legacyCacheMu sync.Mutex
var legacyIntentCache = newIntentCache(time.Now, 15*time.Minute, 512, 512)

func legacyRuntimeCache() *intentCache {
	legacyCacheMu.Lock()
	defer legacyCacheMu.Unlock()
	return legacyIntentCache
}

// clearIntentCache resets the legacy adapter cache used by old call sites and
// tests. Runtime snapshots own independent generation-scoped caches.
func clearIntentCache() {
	legacyCacheMu.Lock()
	legacyIntentCache = newIntentCache(time.Now, 15*time.Minute, 512, 512)
	legacyCacheMu.Unlock()
}

// classifyIntent is the historical helper kept for draft.go and compatibility
// tests. Runtime execution uses classifyRuntime.decide through router.Plan.
func classifyIntent(host hostCaller, req execRequest, g router.Group, engine *router.Engine) string {
	if g.Routing == "manual" || len(g.Rules) == 0 || strings.TrimSpace(g.Classifier) == "" {
		return ""
	}
	intents := groupIntentLabels(g)
	if len(intents) == 0 {
		return ""
	}
	facts := FactsFromRequest(req)
	cr := newClassifyRuntime(host, req, engine, facts, router.CatalogSnapshot{}, legacyRuntimeCache(), nil, nil)
	ref := "group/" + g.ID
	ask := router.ClassifyAsk{
		Group: g, Ref: ref, Intents: intents, Facts: facts.Facts,
		Path: []string{ref}, Restriction: router.AccountRestriction{}, Purpose: router.PurposeSend,
	}
	v := cr.classifyQuestion(ask, classifyQuestionIntent, intents)
	if !v.Resolved {
		return ""
	}
	return v.Value
}
