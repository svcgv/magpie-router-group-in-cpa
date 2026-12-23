package router

import (
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestPlanPriorityChainAndRuleOrder(t *testing.T) {
	cfg := Config{Groups: []Group{{
		ID: "g", Classifier: "j",
		Members: []Member{{Model: "A"}, {Model: "B"}, {Model: "C"}, {Model: "D"}},
		Rules: []Rule{
			{Intent: "hard", Use: "B", More: []string{"C"}},
			{Intent: "hard", Use: "C", More: []string{"D"}},
		},
	}}}
	e := mustEngine(t, cfg)
	decide := func(ClassifyAsk) Classification { return Classification{Intent: "hard"} }
	res, err := e.Preview("group/g", PlanOptions{Decide: decide})
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ model, reason string }{
		{"B", "rule_use"}, {"C", "rule_more"}, {"D", "later_rule"}, {"A", "strategy"},
	}
	if len(res.Candidates) != len(want) {
		t.Fatalf("candidates: %+v", res.Candidates)
	}
	for i, w := range want {
		if res.Candidates[i].Model != w.model || res.Candidates[i].Reason != w.reason {
			t.Fatalf("candidate %d = %+v want %+v", i, res.Candidates[i], w)
		}
	}
	if len(res.Matches) != 2 || res.Matches[0].RuleIndex != 0 || res.Matches[1].RuleIndex != 1 {
		t.Fatalf("matches: %+v", res.Matches)
	}

	// Swapping rule order changes the chain.
	cfg.Groups[0].Rules[0], cfg.Groups[0].Rules[1] = cfg.Groups[0].Rules[1], cfg.Groups[0].Rules[0]
	e = mustEngine(t, cfg)
	res, err = e.Preview("group/g", PlanOptions{Decide: decide})
	if err != nil {
		t.Fatal(err)
	}
	want = []struct{ model, reason string }{
		{"C", "rule_use"}, {"D", "rule_more"}, {"B", "later_rule"}, {"A", "strategy"},
	}
	if len(res.Candidates) != len(want) {
		t.Fatalf("candidates after swap: %+v", res.Candidates)
	}
	for i, w := range want {
		if res.Candidates[i].Model != w.model || res.Candidates[i].Reason != w.reason {
			t.Fatalf("swapped candidate %d = %+v want %+v", i, res.Candidates[i], w)
		}
	}
}

func TestPlanRuleSameRefKeepsAccountVariantsDistinct(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{{
		ID: "g",
		Members: []Member{
			{Model: "A", Provider: "mock", AuthID: "one"},
			{Model: "A", Provider: "mock", AuthID: "two"},
			{Model: "B"},
		},
		Rules: []Rule{{Images: true, Use: "A"}},
	}}})
	res, err := e.Preview("group/g", PlanOptions{Facts: Facts{Images: true}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 3 {
		t.Fatalf("candidates: %+v", res.Candidates)
	}
	if res.Candidates[0].Model != "A" || res.Candidates[0].AuthID != "one" || res.Candidates[0].Reason != "rule_use" ||
		res.Candidates[1].Model != "A" || res.Candidates[1].AuthID != "two" || res.Candidates[1].Reason != "rule_use" ||
		res.Candidates[2].Model != "B" || res.Candidates[2].Reason != "strategy" {
		t.Fatalf("account variants merged or reordered: %+v", res.Candidates)
	}
}

func TestPlanDedupesAccountMaterializationCollisions(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{{
		ID: "g", Accounts: []string{"mock/id-a"},
		Members: []Member{
			{Model: "m", Provider: "mock"},
			{Model: "m", Provider: "mock", AuthID: "id-a"},
		},
	}}})
	res, err := e.Preview("group/g", PlanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 1 || res.Candidates[0].Model != "m" || res.Candidates[0].AuthID != "id-a" {
		t.Fatalf("materialized duplicate not deduped: %+v", res.Candidates)
	}
}

func TestPlanUnresolvedAndDeterministicRules(t *testing.T) {
	cfg := Config{Groups: []Group{{
		ID: "g", Classifier: "j",
		Members: []Member{{Model: "a"}, {Model: "b"}},
		Rules: []Rule{
			{Intent: "hard", Use: "b"},
			{Images: true, Use: "a"},
		},
	}}}
	e := mustEngine(t, cfg)
	res, err := e.Preview("group/g", PlanOptions{Facts: Facts{Images: true}, Decide: func(ClassifyAsk) Classification {
		return Classification{IntentUnresolved: true}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.UnresolvedIntents) != 1 || res.UnresolvedIntents[0].Group != "group/g" || len(res.UnresolvedIntents[0].Choices) != 1 || res.UnresolvedIntents[0].Choices[0] != "hard" {
		t.Fatalf("unresolved: %+v", res.UnresolvedIntents)
	}
	if len(res.Candidates) != 2 || res.Candidates[0].Model != "a" || res.Candidates[0].Reason != "rule_use" || res.Candidates[1].Model != "b" || res.Candidates[1].Reason != "strategy" {
		t.Fatalf("deterministic fallback: %+v", res.Candidates)
	}
	if len(res.Matches) != 1 || res.Matches[0].RuleIndex != 1 {
		t.Fatalf("matches: %+v", res.Matches)
	}

	// No Decide callback still records unresolved intents and uses deterministic rules.
	res, err = e.Preview("group/g", PlanOptions{Facts: Facts{Images: true}})
	if err != nil || len(res.UnresolvedIntents) != 1 || res.Candidates[0].Model != "a" {
		t.Fatalf("nil decide: %+v %v", res, err)
	}

	// Explicit no intent is resolved and records no unresolved intents.
	res, err = e.Preview("group/g", PlanOptions{Facts: Facts{Images: true}, Decide: func(ClassifyAsk) Classification {
		return Classification{Intent: ""}
	}})
	if err != nil || len(res.UnresolvedIntents) != 0 || res.Candidates[0].Model != "a" {
		t.Fatalf("explicit none: %+v %v", res, err)
	}

	// Intent match is case-insensitive.
	res, err = e.Preview("group/g", PlanOptions{Facts: Facts{Images: true}, Decide: func(ClassifyAsk) Classification {
		return Classification{Intent: "HARD"}
	}})
	if err != nil || len(res.Candidates) != 2 || res.Candidates[0].Model != "b" || res.Candidates[0].Reason != "rule_use" || res.Candidates[1].Model != "a" || res.Candidates[1].Reason != "later_rule" {
		t.Fatalf("case-insensitive intent: %+v %v", res, err)
	}
}

func TestPlanAccountsMaterializeAndIntersect(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{{
		ID: "g", Accounts: []string{"mock/a", "mock/b"},
		Members: []Member{{Model: "m", Provider: "mock"}},
	}}})
	res, err := e.Preview("group/g", PlanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 2 || res.Candidates[0].AuthID != "a" || res.Candidates[1].AuthID != "b" ||
		!res.Candidates[0].BoundAccount || res.Candidates[0].Provider != "mock" {
		t.Fatalf("materialization: %+v", res.Candidates)
	}
	raw, _ := json.Marshal(res.Candidates[0])
	if strings.Contains(string(raw), "auth_id") || strings.Contains(string(raw), "\"a\"") {
		t.Fatalf("candidate JSON leaked account id: %s", raw)
	}

	// Explicit auth outside allowlist is excluded, not rerouted.
	e = mustEngine(t, Config{Groups: []Group{{
		ID: "g", Accounts: []string{"mock/a"},
		Members: []Member{
			{Model: "m", Provider: "mock", AuthID: "a"},
			{Model: "m", Provider: "mock", AuthID: "c"},
		},
	}}})
	res, err = e.Preview("group/g", PlanOptions{})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].AuthID != "a" {
		t.Fatalf("explicit auth restriction: %+v %v", res, err)
	}
	foundExcluded := false
	for _, ex := range res.Excluded {
		if ex.Member == "m" && ex.Reason == "account_restricted" {
			foundExcluded = true
		}
	}
	if !foundExcluded {
		t.Fatalf("missing account_restricted exclusion: %+v", res.Excluded)
	}

	// Parent/child account intersection closes a provider when empty.
	e = mustEngine(t, Config{Groups: []Group{
		{ID: "root", Accounts: []string{"mock/a", "mock/b"}, Members: []Member{{Group: "sub"}}},
		{ID: "sub", Accounts: []string{"mock/c"}, Members: []Member{{Model: "m", Provider: "mock"}}},
	}})
	res, err = e.Preview("group/root", PlanOptions{})
	if err != nil || len(res.Candidates) != 0 {
		t.Fatalf("closed provider should yield no candidates: %+v %v", res, err)
	}
	foundClosed := false
	for _, ex := range res.Excluded {
		if ex.Member == "m" && ex.Reason == "account_restricted" && len(ex.Path) == 2 && ex.Path[1] == "group/sub" {
			foundClosed = true
		}
	}
	if !foundClosed {
		t.Fatalf("missing closed exclusion: %+v", res.Excluded)
	}
	e = mustEngine(t, Config{Groups: []Group{
		{ID: "root", Accounts: []string{"mock/a", "mock/b"}, Members: []Member{{Group: "sub"}}},
		{ID: "sub", Accounts: []string{"mock/b"}, Members: []Member{{Model: "m", Provider: "mock"}}},
	}})
	res, err = e.Preview("group/root", PlanOptions{})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].AuthID != "b" {
		t.Fatalf("intersection should keep b: %+v %v", res, err)
	}
}

func TestPlanUnknownProviderFailsClosedUnlessCatalogProvesAllowed(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{{
		ID: "g", Accounts: []string{"mock/a"},
		Members: []Member{{Model: "u"}},
	}}})
	res, err := e.Preview("group/g", PlanOptions{})
	if err != nil || len(res.Candidates) != 0 {
		t.Fatalf("unknown provider without catalog should fail closed: %+v %v", res, err)
	}
	found := false
	for _, ex := range res.Excluded {
		if ex.Member == "u" && ex.Reason == "account_restricted" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing exclusion: %+v", res.Excluded)
	}
	res, err = e.Preview("group/g", PlanOptions{Catalog: CatalogSnapshot{Available: true, Models: []CatalogModel{{Provider: "alt", Model: "u"}}}})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Model != "u" || res.Candidates[0].Provider != "" {
		t.Fatalf("catalog proves alt only: %+v %v", res, err)
	}
	for _, cat := range []CatalogSnapshot{
		{Available: true, Models: []CatalogModel{{Provider: "mock", Model: "u"}}},
		{Available: true, Models: []CatalogModel{{Provider: "mock", Model: "u"}, {Provider: "alt", Model: "u"}}},
	} {
		res, err = e.Preview("group/g", PlanOptions{Catalog: cat})
		if err != nil || len(res.Candidates) != 0 {
			t.Fatalf("catalog with restricted provider should fail closed: %+v %v", res, err)
		}
	}
}

func TestPlanClassifierAskRestrictionAndPath(t *testing.T) {
	var asks []ClassifyAsk
	e := mustEngine(t, Config{Groups: []Group{
		{ID: "root", Members: []Member{{Group: "sub"}}, Accounts: []string{"mock/id-a"}},
		{ID: "sub", Classifier: "judge", Members: []Member{{Model: "m", Provider: "mock"}}, Rules: []Rule{{Intent: "hard", Use: "m"}}},
	}})
	_, err := e.Preview("group/root", PlanOptions{Decide: func(ask ClassifyAsk) Classification {
		asks = append(asks, ask)
		return Classification{Intent: "hard"}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(asks) != 1 {
		t.Fatalf("asks: %+v", asks)
	}
	ask := asks[0]
	if ask.Ref != "group/sub" || len(ask.Intents) != 1 || ask.Intents[0] != "hard" {
		t.Fatalf("ask: %+v", ask)
	}
	if len(ask.Path) != 2 || ask.Path[0] != "group/root" || ask.Path[1] != "group/sub" {
		t.Fatalf("ask path: %v", ask.Path)
	}
	ids, restricted := ask.Restriction.Provider("mock")
	if !restricted || len(ids) != 1 || ids[0] != "id-a" {
		t.Fatalf("ask restriction: %v %v", ids, restricted)
	}
	// The classifier ask group is a copy.
	ask.Group.Name = "mutated"
	if e.AllGroups()[1].Name == "mutated" {
		t.Fatal("ask group shares engine storage")
	}
}

func TestPlanManualSkipsRulesClassificationAndRestrictionsApply(t *testing.T) {
	var calls int
	e := mustEngine(t, Config{Groups: []Group{{
		ID: "m", Routing: "manual", Pick: "a", Classifier: "judge",
		Members: []Member{
			{Model: "a", Provider: "mock"},
			{Model: "b", Provider: "mock"},
		},
		Rules:    []Rule{{Intent: "hard", Use: "b"}},
		Accounts: []string{"mock/id-a"},
	}}})
	res, err := e.Preview("group/m", PlanOptions{Decide: func(ClassifyAsk) Classification {
		calls++
		return Classification{Intent: "hard"}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("manual mode called classifier %d times", calls)
	}
	if len(res.Candidates) != 1 || res.Candidates[0].Model != "a" || res.Candidates[0].Reason != "manual" || res.Candidates[0].AuthID != "id-a" {
		t.Fatalf("manual candidates: %+v", res.Candidates)
	}
	if len(res.Matches) != 0 {
		t.Fatalf("manual should skip positive rules: %+v", res.Matches)
	}
	foundNotSelected := false
	for _, ex := range res.Excluded {
		if ex.Member == "b" && ex.Reason == "manual_not_selected" {
			foundNotSelected = true
		}
	}
	if !foundNotSelected {
		t.Fatalf("missing manual_not_selected: %+v", res.Excluded)
	}
}

func TestPlanManualPauseAndDisabledPrecedence(t *testing.T) {
	// Selected member paused: no fallback to b.
	e := mustEngine(t, Config{Groups: []Group{{
		ID: "m", Routing: "manual", Pick: "a",
		Members: []Member{{Model: "a"}, {Model: "b"}},
		Rules:   []Rule{{Pause: true, Use: "a", Agents: []string{"codex"}}},
	}}})
	res, err := e.Preview("group/m", PlanOptions{Facts: Facts{Agent: "codex"}})
	if err != nil || len(res.Candidates) != 0 {
		t.Fatalf("paused manual target should yield none: %+v %v", res, err)
	}
	foundPaused, foundOther := false, false
	for _, ex := range res.Excluded {
		if ex.Member == "a" && ex.Reason == "paused" {
			foundPaused = true
		}
		if ex.Member == "b" && ex.Reason == "manual_not_selected" {
			foundOther = true
		}
	}
	if !foundPaused || !foundOther {
		t.Fatalf("pause exclusions: %+v", res.Excluded)
	}
	if len(res.Matches) != 1 || res.Matches[0].Action != "pause" || res.Matches[0].RuleIndex != 0 {
		t.Fatalf("pause match: %+v", res.Matches)
	}

	// Selected disabled: no fallback.
	e = mustEngine(t, Config{Groups: []Group{{
		ID: "m", Routing: "manual", Pick: "a",
		Members: []Member{{Model: "a", Disabled: true}, {Model: "b"}},
	}}})
	res, err = e.Preview("group/m", PlanOptions{})
	if err != nil || len(res.Candidates) != 0 {
		t.Fatalf("disabled manual target should yield none: %+v %v", res, err)
	}
	foundDisabled := false
	for _, ex := range res.Excluded {
		if ex.Member == "a" && ex.Reason == "disabled" {
			foundDisabled = true
		}
	}
	if !foundDisabled {
		t.Fatalf("disabled exclusion: %+v", res.Excluded)
	}

	// Empty pick uses first available static member, skipping disabled.
	e = mustEngine(t, Config{Groups: []Group{{
		ID: "m", Routing: "manual",
		Members: []Member{{Model: "a", Disabled: true}, {Model: "b"}},
	}}})
	res, err = e.Preview("group/m", PlanOptions{})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Model != "b" || res.Candidates[0].Reason != "manual" {
		t.Fatalf("empty pick fallback: %+v %v", res, err)
	}
}

func TestPlanHoldReorderAndPrecedence(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{{
		ID: "g", Members: []Member{{Model: "a"}, {Model: "b"}},
	}}})
	res, err := e.Preview("group/g", PlanOptions{Hold: &HoldTarget{Model: "b", Path: []string{"group/g"}}})
	if err != nil || len(res.Candidates) != 2 || res.Candidates[0].Model != "b" || res.Candidates[0].Reason != "affinity" || res.Candidates[1].Model != "a" || res.Candidates[1].Reason != "strategy" {
		t.Fatalf("hold reorder: %+v %v", res, err)
	}
	// Pause wins over hold.
	e = mustEngine(t, Config{Groups: []Group{{
		ID: "g", Members: []Member{{Model: "a"}, {Model: "b"}},
		Rules: []Rule{{Pause: true, Use: "b", Agents: []string{"codex"}}},
	}}})
	res, err = e.Preview("group/g", PlanOptions{Facts: Facts{Agent: "codex"}, Hold: &HoldTarget{Model: "b", Path: []string{"group/g"}}})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Model != "a" {
		t.Fatalf("pause should block hold: %+v %v", res, err)
	}
	// Manual ignores hold.
	e = mustEngine(t, Config{Groups: []Group{{
		ID: "m", Routing: "manual", Pick: "a", Members: []Member{{Model: "a"}, {Model: "b"}},
	}}})
	res, err = e.Preview("group/m", PlanOptions{Hold: &HoldTarget{Model: "b", Path: []string{"group/m"}}})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Model != "a" || res.Candidates[0].Reason != "manual" {
		t.Fatalf("manual should ignore hold: %+v %v", res, err)
	}
}

func TestPlanSubgroupPathAndDisabledSubgroup(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{
		{ID: "root", Members: []Member{{Group: "disabledSub"}, {Group: "sub"}, {Model: "x"}}},
		{ID: "disabledSub", Disabled: true, Members: []Member{{Model: "w"}}},
		{ID: "sub", Members: []Member{{Model: "y"}, {Model: "z"}}},
	}})
	res, err := e.Preview("group/root", PlanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 3 || res.Candidates[0].Model != "y" || res.Candidates[1].Model != "z" || res.Candidates[2].Model != "x" {
		t.Fatalf("nested candidates: %+v", res.Candidates)
	}
	if !reflect.DeepEqual(res.Candidates[0].Path, []string{"group/root", "group/sub"}) || res.Candidates[2].Path[0] != "group/root" || len(res.Candidates[2].Path) != 1 {
		t.Fatalf("paths: %+v", res.Candidates)
	}
	foundDisabledSub := false
	for _, ex := range res.Excluded {
		if ex.Member == "group/disabledSub" && ex.Reason == "group_unavailable" {
			foundDisabledSub = true
		}
	}
	if !foundDisabledSub {
		t.Fatalf("missing disabled subgroup exclusion: %+v", res.Excluded)
	}
}

func TestPlanLazyVisitDoesNotExpandOrAdvanceUnvisitedSubgroup(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{
		{ID: "root", Routing: "rotate", Members: []Member{{Model: "a"}, {Group: "fallback"}}},
		{ID: "fallback", Routing: "rotate", Classifier: "judge", Members: []Member{{Model: "b"}, {Model: "c"}}, Rules: []Rule{{Intent: "hard", Use: "b"}}},
	}})
	var decided []string
	err := e.Visit("group/root", PlanOptions{Live: true, Decide: func(ask ClassifyAsk) Classification {
		decided = append(decided, ask.Ref)
		return Classification{Intent: "hard"}
	}}, func(c Candidate) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if len(decided) != 0 {
		t.Fatalf("fallback classifier called before entering: %v", decided)
	}
	snap := e.PreviewSnapshot()
	if snap.Round["root"] != 1 || snap.Round["fallback"] != 0 {
		t.Fatalf("unexpected counters: %+v", snap.Round)
	}
	// Draining the plan enters fallback exactly once and advances its counter.
	decided = nil
	err = e.Visit("group/root", PlanOptions{Live: true, Decide: func(ask ClassifyAsk) Classification {
		decided = append(decided, ask.Ref)
		return Classification{Intent: "hard"}
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(decided) != 1 || decided[0] != "group/fallback" {
		t.Fatalf("fallback classification: %v", decided)
	}
	snap = e.PreviewSnapshot()
	if snap.Round["root"] != 2 || snap.Round["fallback"] != 1 {
		t.Fatalf("unexpected counters after full visit: %+v", snap.Round)
	}
}

func TestPlanPreviewZeroSideEffectsAndSnapshot(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{{
		ID: "g", Routing: "weight",
		Members: []Member{{Model: "a", Weight: 3}, {Model: "b", Weight: 1}},
	}, {ID: "r", Routing: "rotate", Members: []Member{{Model: "x"}, {Model: "y"}}}}})
	before := e.PreviewSnapshot()
	for i := 0; i < 5; i++ {
		res, err := e.Preview("group/r", PlanOptions{})
		if err != nil || len(res.Candidates) != 2 || res.Candidates[0].Model != "x" || res.Candidates[1].Model != "y" {
			t.Fatalf("preview rotate %d: %+v %v", i, res, err)
		}
		res, err = e.Preview("group/g", PlanOptions{})
		if err != nil || len(res.Candidates) != 2 || res.Candidates[0].Model != "a" || res.Candidates[1].Model != "b" {
			t.Fatalf("preview weight %d: %+v %v", i, res, err)
		}
	}
	after := e.PreviewSnapshot()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("preview mutated ordering state: before=%+v after=%+v", before, after)
	}
	// A live plan advances the real counters once.
	if _, err := e.Candidates("group/r"); err != nil {
		t.Fatal(err)
	}
	live := e.PreviewSnapshot()
	if live.Round["r"] != 1 {
		t.Fatalf("live rotate did not advance: %+v", live)
	}
	// Preview now snapshots the live state (rotated order) without advancing it.
	res, err := e.Preview("group/r", PlanOptions{})
	if err != nil || res.Candidates[0].Model != "y" || res.Candidates[1].Model != "x" {
		t.Fatalf("preview after live advance: %+v %v", res, err)
	}
	if again := e.PreviewSnapshot(); !reflect.DeepEqual(live, again) {
		t.Fatalf("preview advanced state: %+v vs %+v", live, again)
	}
}

func TestPlanConcurrentPreviewDoesNotMutateSharedState(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{{
		ID: "g", Routing: "rotate", Members: []Member{{Model: "a"}, {Model: "b"}},
	}}})
	before := e.PreviewSnapshot()
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				res, err := e.Preview("group/g", PlanOptions{})
				if err != nil || len(res.Candidates) != 2 {
					t.Errorf("preview failed: %+v %v", res, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if after := e.PreviewSnapshot(); !reflect.DeepEqual(before, after) {
		t.Fatalf("concurrent preview mutated state: %+v vs %+v", before, after)
	}
}

func TestDirectClassifierTargets(t *testing.T) {
	r := restrictionFromAccounts([]string{"p/b"})
	g := Group{Members: []Member{
		{Model: "judge", Provider: "p", AuthID: "a"},
		{Model: "judge", Provider: "p", AuthID: "b"},
		{Model: "other", Provider: "p", AuthID: "b"},
	}}
	bs, ok := DirectClassifierTargets(g, "judge", r, CatalogSnapshot{})
	if !ok || len(bs) != 1 || bs[0].Provider != "p" || bs[0].AuthID != "b" {
		t.Fatalf("explicit binding intersection: %+v %v", bs, ok)
	}
	bs, ok = DirectClassifierTargets(g, "judge", AccountRestriction{}, CatalogSnapshot{})
	if !ok || len(bs) != 2 || bs[0].AuthID != "a" || bs[1].AuthID != "b" {
		t.Fatalf("explicit bindings unrestricted: %+v %v", bs, ok)
	}
	// A single unbound row for the same model falls back to group restriction.
	g2 := Group{Members: []Member{
		{Model: "judge", Provider: "p", AuthID: "a"},
		{Model: "judge", Provider: "p"},
	}}
	bs, ok = DirectClassifierTargets(g2, "judge", restrictionFromAccounts([]string{"p/c"}), CatalogSnapshot{})
	if !ok || len(bs) != 1 || bs[0].Provider != "p" || bs[0].AuthID != "c" {
		t.Fatalf("unbound row uses group restriction: %+v %v", bs, ok)
	}
	// Unbound row with unknown provider fails closed when a provider is restricted.
	g3 := Group{Members: []Member{{Model: "judge"}}}
	if bs, ok = DirectClassifierTargets(g3, "judge", restrictionFromAccounts([]string{"mock/a"}), CatalogSnapshot{}); ok || len(bs) != 0 {
		t.Fatalf("unknown provider should fail closed: %+v %v", bs, ok)
	}
	// ...but may pass when the catalog proves only unrestricted providers serve it.
	catAlt := CatalogSnapshot{Available: true, Models: []CatalogModel{{Provider: "alt", Model: "judge"}}}
	bs, ok = DirectClassifierTargets(g3, "judge", restrictionFromAccounts([]string{"mock/a"}), catAlt)
	if !ok || len(bs) != 1 || bs[0].Provider != "" || bs[0].AuthID != "" {
		t.Fatalf("catalog proven unrestricted: %+v %v", bs, ok)
	}
	// No restriction and not a member -> host default binding.
	bs, ok = DirectClassifierTargets(Group{}, "judge", AccountRestriction{}, CatalogSnapshot{})
	if !ok || len(bs) != 1 || bs[0].Provider != "" || bs[0].AuthID != "" {
		t.Fatalf("unrestricted direct: %+v %v", bs, ok)
	}
	if bs, ok = DirectClassifierTargets(g, "other", AccountRestriction{}, CatalogSnapshot{}); !ok || len(bs) != 1 || bs[0].AuthID != "b" {
		t.Fatalf("explicit single row: %+v %v", bs, ok)
	}
	if _, ok = DirectClassifierTargets(g, "group/x", AccountRestriction{}, CatalogSnapshot{}); ok {
		t.Fatal("group refs are not direct classifiers")
	}
}

func TestPlanPurposeClassifySuppressesClassification(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{
		{
			ID: "judges", Classifier: "inner",
			Members: []Member{{Model: "j1", Provider: "mock"}, {Model: "j2", Provider: "mock"}},
			Rules: []Rule{
				{Intent: "hard", Use: "j2"},
				{Images: true, Use: "j1"},
			},
		},
		{ID: "inner", Members: []Member{{Model: "i"}}},
	}})
	var calls int
	res, err := e.Preview("group/judges", PlanOptions{
		Purpose: PurposeClassify,
		Facts:   Facts{Images: true},
		Decide: func(ClassifyAsk) Classification {
			calls++
			return Classification{Intent: "hard"}
		},
	})
	if err != nil || calls != 0 {
		t.Fatalf("classify purpose asked classifier: calls=%d err=%v", calls, err)
	}
	if len(res.Candidates) != 2 || res.Candidates[0].Model != "j1" || res.Candidates[0].Reason != "rule_use" || res.Candidates[1].Model != "j2" || res.Candidates[1].Reason != "strategy" {
		t.Fatalf("deterministic rules should still apply: %+v", res.Candidates)
	}
	if len(res.UnresolvedIntents) != 0 {
		t.Fatalf("classify purpose should not record unresolved intents: %+v", res.UnresolvedIntents)
	}
	// Without a deterministic match, the intent rule stays inert and strategy runs.
	res, err = e.Preview("group/judges", PlanOptions{Purpose: PurposeClassify, Decide: func(ClassifyAsk) Classification {
		calls++
		return Classification{Intent: "hard"}
	}})
	if err != nil || calls != 0 || len(res.Candidates) != 2 || res.Candidates[0].Model != "j1" || res.Candidates[0].Reason != "strategy" {
		t.Fatalf("intent rule should not match in classify purpose: %+v calls=%d err=%v", res.Candidates, calls, err)
	}
}

func TestPlanManualSubgroupExhaustionDoesNotFallback(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{
		{ID: "parent", Routing: "manual", Pick: "group/sub", Members: []Member{{Group: "sub"}, {Model: "other"}}},
		{ID: "sub", Members: []Member{{Model: "x"}}},
	}})
	res, err := e.Preview("group/parent", PlanOptions{})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Model != "x" ||
		!reflect.DeepEqual(res.Candidates[0].Path, []string{"group/parent", "group/sub"}) || res.Candidates[0].Reason != "strategy" {
		t.Fatalf("manual subgroup: %+v %v", res, err)
	}
	e = mustEngine(t, Config{Groups: []Group{
		{ID: "parent", Routing: "manual", Pick: "group/sub", Members: []Member{{Group: "sub"}, {Model: "other"}}},
		{ID: "sub", Disabled: true, Members: []Member{{Model: "x"}}},
	}})
	res, err = e.Preview("group/parent", PlanOptions{})
	if err != nil || len(res.Candidates) != 0 {
		t.Fatalf("disabled manual subgroup must not fall back to parent member: %+v %v", res, err)
	}
	found := false
	for _, ex := range res.Excluded {
		if ex.Member == "group/sub" && ex.Reason == "group_unavailable" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing group_unavailable: %+v", res.Excluded)
	}
}

func TestPlanRuleTargetSubgroupAndAccountExclusionFallback(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{
		{
			ID: "g", Classifier: "judge",
			Members: []Member{{Model: "a"}, {Group: "sub"}, {Model: "b"}},
			Rules:   []Rule{{Intent: "hard", Use: "group/sub"}},
		},
		{ID: "sub", Members: []Member{{Model: "y"}, {Model: "z"}}},
		{ID: "judge", Members: []Member{{Model: "j"}}},
	}})
	res, err := e.Preview("group/g", PlanOptions{Decide: func(ClassifyAsk) Classification {
		return Classification{Intent: "hard"}
	}})
	if err != nil || len(res.Candidates) != 4 {
		t.Fatalf("rule subgroup: %+v %v", res, err)
	}
	if res.Candidates[0].Model != "y" || res.Candidates[1].Model != "z" ||
		!reflect.DeepEqual(res.Candidates[0].Path, []string{"group/g", "group/sub"}) ||
		res.Candidates[2].Model != "a" || res.Candidates[3].Model != "b" {
		t.Fatalf("rule subgroup order/path: %+v", res.Candidates)
	}
	if len(res.Matches) != 1 || len(res.Matches[0].Targets) != 1 || res.Matches[0].Targets[0] != "group/sub" {
		t.Fatalf("rule match targets: %+v", res.Matches)
	}

	// A prioritized member excluded by accounts is skipped, not resurrected with
	// an unbound fallback; later strategy member still runs under the restriction.
	e = mustEngine(t, Config{Groups: []Group{{
		ID: "g", Accounts: []string{"mock/a"},
		Members: []Member{
			{Model: "A", Provider: "mock", AuthID: "c"},
			{Model: "B", Provider: "mock", AuthID: "a"},
		},
		Rules: []Rule{{Images: true, Use: "A"}},
	}}})
	res, err = e.Preview("group/g", PlanOptions{Facts: Facts{Images: true}})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Model != "B" || res.Candidates[0].AuthID != "a" || res.Candidates[0].Reason != "strategy" {
		t.Fatalf("account excluded rule target: %+v %v", res, err)
	}
	found := false
	for _, ex := range res.Excluded {
		if ex.Member == "A" && ex.Reason == "account_restricted" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing account_restricted for A: %+v", res.Excluded)
	}
}

func TestPlanPauseGroupAndAllAccountVariants(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{
		{
			ID: "root",
			Members: []Member{
				{Group: "sub"},
				{Model: "m", Provider: "p", AuthID: "one"},
				{Model: "m", Provider: "p", AuthID: "two"},
				{Model: "x"},
			},
			Rules: []Rule{
				{Pause: true, Use: "group/sub", Agents: []string{"codex"}},
				{Pause: true, Use: "m", Agents: []string{"codex"}},
			},
		},
		{ID: "sub", Members: []Member{{Model: "y"}}},
	}})
	res, err := e.Preview("group/root", PlanOptions{Facts: Facts{Agent: "codex"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 1 || res.Candidates[0].Model != "x" {
		t.Fatalf("paused subgroup/accounts leaked: %+v", res.Candidates)
	}
	pausedSub, pausedM := false, false
	for _, ex := range res.Excluded {
		if ex.Member == "group/sub" && ex.Reason == "paused" {
			pausedSub = true
		}
		if ex.Member == "m" && ex.Reason == "paused" {
			pausedM = true
		}
	}
	if !pausedSub || !pausedM {
		t.Fatalf("pause exclusions: %+v", res.Excluded)
	}
	if len(res.Matches) != 2 || res.Matches[0].Action != "pause" || res.Matches[1].Action != "pause" {
		t.Fatalf("pause matches: %+v", res.Matches)
	}
	// Without the agent match, pause does not apply.
	res, err = e.Preview("group/root", PlanOptions{Facts: Facts{Agent: "claude"}})
	if err != nil {
		t.Fatal(err)
	}
	models := map[string]int{}
	for _, cand := range res.Candidates {
		models[cand.Model]++
	}
	if models["y"] != 1 || models["m"] != 2 || models["x"] != 1 {
		t.Fatalf("unexpected candidates when pause inactive: %+v", res.Candidates)
	}
}

func TestPlanDeterministicCutoffDoesNotStartClassification(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{{
		ID: "g", Classifier: "judge",
		Members: []Member{{Model: "a"}, {Model: "b"}},
		Rules: []Rule{
			{Images: true, Use: "a"},
			{Intent: "hard", Use: "b"},
		},
	}}})
	calls := 0
	res, err := e.Preview("group/g", PlanOptions{Facts: Facts{Images: true}, Decide: func(ClassifyAsk) Classification {
		calls++
		return Classification{Intent: "hard"}
	}})
	if err != nil || calls != 0 {
		t.Fatalf("deterministic first rule should prevent classification: calls=%d err=%v", calls, err)
	}
	if len(res.UnresolvedIntents) != 0 {
		t.Fatalf("no intent question was asked: %+v", res.UnresolvedIntents)
	}
	if len(res.Candidates) != 2 || res.Candidates[0].Model != "a" || res.Candidates[0].Reason != "rule_use" || res.Candidates[1].Model != "b" || res.Candidates[1].Reason != "strategy" {
		t.Fatalf("candidates: %+v", res.Candidates)
	}
	// Without images the deterministic rule cannot match, so the intent rule is
	// eligible and the classifier is asked.
	calls = 0
	res, err = e.Preview("group/g", PlanOptions{Facts: Facts{}, Decide: func(ClassifyAsk) Classification {
		calls++
		return Classification{Intent: "hard"}
	}})
	if err != nil || calls != 1 || len(res.Candidates) != 2 || res.Candidates[0].Model != "b" || res.Candidates[0].Reason != "rule_use" || res.Candidates[1].Model != "a" || res.Candidates[1].Reason != "strategy" {
		t.Fatalf("intent rule after non-matching deterministic rule: calls=%d res=%+v err=%v", calls, res, err)
	}
}

func TestPlanPauseCannotBeRestoredByRuleChain(t *testing.T) {
	e := mustEngine(t, Config{Groups: []Group{{
		ID: "g", Classifier: "judge",
		Members: []Member{{Model: "a"}, {Model: "b"}},
		Rules: []Rule{
			{Intent: "hard", Use: "b"},
			{Pause: true, Use: "b", Agents: []string{"codex"}},
		},
	}}})
	res, err := e.Preview("group/g", PlanOptions{Facts: Facts{Agent: "codex"}, Decide: func(ClassifyAsk) Classification {
		return Classification{Intent: "hard"}
	}})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Model != "a" || res.Candidates[0].Reason != "strategy" {
		t.Fatalf("paused prioritized member was restored: %+v %v", res.Candidates, err)
	}
	foundPaused := false
	for _, ex := range res.Excluded {
		if ex.Member == "b" && ex.Reason == "paused" {
			foundPaused = true
		}
	}
	if !foundPaused {
		t.Fatalf("missing paused exclusion: %+v", res.Excluded)
	}
}
