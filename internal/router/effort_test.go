package router

// Reasoning-level vectors follow Magpie v0.1.7162 (Copyright yetone, MIT License)
// groupeffortmap/groupeffortgroup behavior. See THIRD_PARTY_NOTICES.

import (
	"strings"
	"testing"
)

func mustEngine(t *testing.T, cfg Config) *Engine {
	t.Helper()
	e, err := New(cfg)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	return e
}

func catalogWith(model, provider string, levels ...string) CatalogSnapshot {
	return CatalogSnapshot{Available: true, Models: []CatalogModel{{Provider: provider, Model: model, Levels: levels}}}
}

func TestEffortLeafMapAndFitting(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{{
		ID: "g", Members: []Member{{Model: "m", Provider: "mock"}},
		EffortMaps: map[string]map[string]string{"m": {"high": "xhigh"}},
	}}})
	cat := catalogWith("m", "mock", "low", "high", "xhigh", "max")
	res, err := e.Preview("group/g", PlanOptions{Facts: Facts{Effort: "high"}, Catalog: cat})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Effort != "xhigh" {
		t.Fatalf("leaf map: %+v %v", res, err)
	}

	// Tie chooses upward: medium between low(0) and high(2) -> high.
	e2 := mustEngine(t, Config{Groups: []Group{{ID: "g", Members: []Member{{Model: "m", Provider: "mock"}}}}})
	res, err = e2.Preview("group/g", PlanOptions{Facts: Facts{Effort: "medium"}, Catalog: catalogWith("m", "mock", "low", "high")})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Effort != "high" {
		t.Fatalf("tie upward: %+v %v", res, err)
	}
	// Clamp low when model starts higher; clamp high when model max is lower.
	res, _ = e2.Preview("group/g", PlanOptions{Facts: Facts{Effort: "low"}, Catalog: catalogWith("m", "mock", "high", "max")})
	if len(res.Candidates) != 1 || res.Candidates[0].Effort != "high" {
		t.Fatalf("clamp up: %+v", res.Candidates)
	}
	res, _ = e2.Preview("group/g", PlanOptions{Facts: Facts{Effort: "max"}, Catalog: catalogWith("m", "mock", "low", "medium")})
	if len(res.Candidates) != 1 || res.Candidates[0].Effort != "medium" {
		t.Fatalf("clamp down: %+v", res.Candidates)
	}
	// Unchanged client level emits no rewrite.
	res, _ = e2.Preview("group/g", PlanOptions{Facts: Facts{Effort: "high"}, Catalog: catalogWith("m", "mock", "low", "high")})
	if len(res.Candidates) != 1 || res.Candidates[0].Effort != "" || len(res.Warnings) != 0 {
		t.Fatalf("unchanged level should not rewrite: %+v", res)
	}
	// Unknown client effort (on) without override stays unchanged.
	res, _ = e2.Preview("group/g", PlanOptions{Facts: Facts{Effort: "on"}, Catalog: catalogWith("m", "mock", "low", "high")})
	if len(res.Candidates) != 1 || res.Candidates[0].Effort != "" {
		t.Fatalf("effort on without level: %+v", res.Candidates)
	}
}

func TestEffortExplicitOffNeverOpened(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{{
		ID: "g", Members: []Member{{Model: "m", Provider: "mock"}},
		Rules:      []Rule{{Images: true, Use: "m", UseEffort: "high"}},
		EffortMaps: map[string]map[string]string{"m": {"high": "max"}},
	}}})
	res, err := e.Preview("group/g", PlanOptions{Facts: Facts{Images: true, Effort: "off"}, Catalog: catalogWith("m", "mock", "low", "high", "max")})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Effort != "off" {
		t.Fatalf("explicit off changed: %+v %v", res, err)
	}
	if res.Candidates[0].Reason != "rule_use" {
		t.Fatalf("rule should still match: %+v", res.Candidates[0])
	}
}

func TestEffortGroupEffortsFixedSkipsLeafMap(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{
		{ID: "root", Members: []Member{{Group: "sub"}}, GroupEfforts: map[string]string{"group/sub": "high"}},
		{ID: "sub", Members: []Member{{Model: "m", Provider: "mock"}}, EffortMaps: map[string]map[string]string{"m": {"high": "low"}}},
	}})
	cat := catalogWith("m", "mock", "low", "medium", "high")
	res, err := e.Preview("group/root", PlanOptions{Facts: Facts{Effort: "low"}, Catalog: cat})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Effort != "high" {
		t.Fatalf("fixed groupEfforts should skip leaf map: %+v %v", res, err)
	}
	if len(res.Candidates[0].Path) != 2 || res.Candidates[0].Path[1] != "group/sub" {
		t.Fatalf("path: %v", res.Candidates[0].Path)
	}
	// Unknown capability preserves original request and warns.
	unknown := CatalogSnapshot{Available: true, Models: []CatalogModel{{Provider: "mock", Model: "m"}}}
	res, err = e.Preview("group/root", PlanOptions{Facts: Facts{Effort: "low"}, Catalog: unknown})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Effort != "" {
		t.Fatalf("unknown capability should preserve request: %+v %v", res, err)
	}
	found := false
	for _, w := range res.Warnings {
		if w.Code == "effort_capability_unknown" && strings.Contains(w.Message, "m") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing effort_capability_unknown: %+v", res.Warnings)
	}
}

func TestEffortFixedBeatsRuleAndOuterRuleWins(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{
		{ID: "root", Members: []Member{{Group: "sub"}}, GroupEfforts: map[string]string{"group/sub": "medium"}},
		{ID: "sub", Members: []Member{{Model: "m", Provider: "mock"}}, Rules: []Rule{{Images: true, Use: "m", UseEffort: "high"}}},
	}})
	cat := catalogWith("m", "mock", "low", "medium", "high", "xhigh")
	res, err := e.Preview("group/root", PlanOptions{Facts: Facts{Images: true, Effort: "low"}, Catalog: cat})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Effort != "medium" {
		t.Fatalf("fixed should beat inner rule: %+v %v", res, err)
	}

	outer := mustEngine(t, Config{Groups: []Group{
		{ID: "root", Members: []Member{{Group: "sub"}}, Rules: []Rule{{Images: true, Use: "group/sub", UseEffort: "high"}}},
		{ID: "sub", Members: []Member{{Model: "m", Provider: "mock"}}, Rules: []Rule{{Images: true, Use: "m", UseEffort: "low"}}},
	}})
	res, err = outer.Preview("group/root", PlanOptions{Facts: Facts{Images: true, Effort: "medium"}, Catalog: cat})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Effort != "high" {
		t.Fatalf("outer rule should win: %+v %v", res, err)
	}
}

func TestEffortFirstRuleBenefitsFallbackButLaterRuleDoesNot(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{{
		ID: "g",
		Members: []Member{
			{Model: "a", Provider: "mock"},
			{Model: "b", Provider: "mock"},
		},
		Rules: []Rule{
			{Images: true, Use: "a", UseEffort: "medium"},
			{Images: true, Use: "b", UseEffort: "high"},
		},
	}}})
	cat := CatalogSnapshot{Available: true, Models: []CatalogModel{
		{Provider: "mock", Model: "a", Levels: []string{"low", "medium", "high"}},
		{Provider: "mock", Model: "b", Levels: []string{"low", "medium", "high"}},
	}}
	res, err := e.Preview("group/g", PlanOptions{Facts: Facts{Images: true, Effort: "low"}, Catalog: cat})
	if err != nil || len(res.Candidates) != 2 {
		t.Fatalf("candidates: %+v %v", res, err)
	}
	if res.Candidates[0].Model != "a" || res.Candidates[0].Reason != "rule_use" || res.Candidates[0].Effort != "medium" {
		t.Fatalf("first candidate: %+v", res.Candidates[0])
	}
	if res.Candidates[1].Model != "b" || res.Candidates[1].Reason != "later_rule" || res.Candidates[1].Effort != "medium" {
		t.Fatalf("later rule fallback should inherit first useEffort only: %+v", res.Candidates[1])
	}
	if len(res.Matches) != 2 || res.Matches[0].RuleIndex != 0 || res.Matches[1].RuleIndex != 1 {
		t.Fatalf("matches: %+v", res.Matches)
	}
}

func TestEffortAutoOnlyWhenNeeded(t *testing.T) {
	var asks []ClassifyAsk
	e := mustEngine(t, Config{Groups: []Group{{
		ID: "g", Classifier: "judge", Effort: "auto",
		Members: []Member{{Model: "m", Provider: "mock"}},
	}}})
	cat := catalogWith("m", "mock", "low", "medium", "high")
	decide := func(ask ClassifyAsk) Classification {
		asks = append(asks, ask)
		return Classification{Effort: "high"}
	}
	res, err := e.Preview("group/g", PlanOptions{Facts: Facts{Effort: "low"}, Catalog: cat, Decide: decide})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Effort != "high" {
		t.Fatalf("auto effort: %+v %v", res, err)
	}
	if len(asks) != 1 || !asks[0].NeedEffort || asks[0].Restriction.Any() {
		t.Fatalf("ask mismatch: %+v", asks)
	}
	asks = nil
	// Explicit off must not ask.
	res, err = e.Preview("group/g", PlanOptions{Facts: Facts{Effort: "off"}, Catalog: cat, Decide: decide})
	if err != nil || len(asks) != 0 || res.Candidates[0].Effort != "off" {
		t.Fatalf("off asked or modified: %+v %+v %v", asks, res.Candidates, err)
	}
	asks = nil
	// Outer override suppresses asking.
	outer := mustEngine(t, Config{Groups: []Group{
		{ID: "root", Members: []Member{{Group: "sub"}}, GroupEfforts: map[string]string{"group/sub": "medium"}},
		{ID: "sub", Classifier: "judge", Effort: "auto", Members: []Member{{Model: "m", Provider: "mock"}}},
	}})
	res, err = outer.Preview("group/root", PlanOptions{Facts: Facts{Effort: "low"}, Catalog: cat, Decide: decide})
	if err != nil || len(asks) != 0 || res.Candidates[0].Effort != "medium" {
		t.Fatalf("outer override should suppress auto ask: asks=%+v cand=%+v err=%v", asks, res.Candidates, err)
	}
	// Unresolved auto effort warns and falls back to client level (no rewrite).
	asks = nil
	res, err = e.Preview("group/g", PlanOptions{Facts: Facts{Effort: "low"}, Catalog: cat, Decide: func(ask ClassifyAsk) Classification {
		return Classification{EffortUnresolved: true}
	}})
	if err != nil || res.Candidates[0].Effort != "" {
		t.Fatalf("unresolved auto: %+v %v", res.Candidates, err)
	}
	found := false
	for _, w := range res.Warnings {
		if w.Code == "effort_unresolved" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing effort_unresolved: %+v", res.Warnings)
	}
}
