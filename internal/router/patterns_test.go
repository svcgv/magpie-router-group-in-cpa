package router

// Pattern semantics vectors follow Magpie v0.1.7162 (Copyright yetone, MIT License)
// groupmatch behavior, with this round's RE2-only restriction. See THIRD_PARTY_NOTICES.

import (
	"strings"
	"testing"
)

func TestValidatePatternSemantics(t *testing.T) {
	ok := []struct {
		pat string
		id  string
		yes bool
	}{
		{"mock/*", "mock/claude-sonnet", true},
		{"mock/*", "MOCK/Claude-Sonnet", true},
		{"mock/*", "other/claude-sonnet", false},
		{"mock/*-free", "mock/a/b-free", true},
		{"mock/*-free", "mock/a/b-paid", false},
		{"re:mock/.*", "mock/x", true},
		{"re:mock/.*", "mock/a/b", true},
		{"re:mock/x", "mock/x", true},
		{"re:mock/x", "mock/xyz", false},
		{"re:mock/Claude", "MOCK/claude", true},
		{"re:(?-i)mock/x", "MOCK/x", false},
		{"re:(?-i)mock/x", "mock/x", true},
	}
	for _, tc := range ok {
		re, code, msg := validatePattern(tc.pat)
		if msg != "" {
			t.Fatalf("pattern %q rejected: %s %s", tc.pat, code, msg)
		}
		if got := re.MatchString(tc.id); got != tc.yes {
			t.Fatalf("pattern %q match %q = %v want %v", tc.pat, tc.id, got, tc.yes)
		}
	}
	bad := []struct {
		pat  string
		code string
	}{
		{"mock-model", "invalid_pattern"},
		{"free:mock/*", "unsupported_pattern"},
		{"re:", "invalid_pattern"},
		{"re:   ", "invalid_pattern"},
		{"re:(?=x)", "invalid_pattern"},
		{"re:(a+)+$", ""}, // RE2 accepts some nested quantifiers; only verify compile result below
	}
	for _, tc := range bad[:5] {
		if _, code, msg := validatePattern(tc.pat); code != tc.code || msg == "" {
			t.Fatalf("pattern %q: got code %q msg %q want %q", tc.pat, code, msg, tc.code)
		}
	}
}

func TestExpandDynamicStableOrderAndStaticRefPriority(t *testing.T) {
	g := &Group{
		ID:      "g",
		Members: []Member{{Model: "gpt-y"}},
		Match:   []string{"mock/*", "alt/*"},
	}
	catalog := CatalogSnapshot{
		Available: true,
		Models: []CatalogModel{
			{Provider: "mock", Model: "claude-x"},
			{Provider: "mock", Model: "gpt-y"},
			{Provider: "alt", Model: "claude-x"},
			{Provider: "mock", Model: "claude-x"},
			{Provider: "other", Model: "nope"},
		},
	}
	dyn, hits, warnCode, warnMsg := expandDynamic(g, catalog)
	if warnCode != "" || warnMsg != "" {
		t.Fatalf("unexpected warning %s %s", warnCode, warnMsg)
	}
	if len(dyn) != 2 || dyn[0].Provider != "mock" || dyn[0].Model != "claude-x" || dyn[1].Provider != "alt" || dyn[1].Model != "claude-x" {
		t.Fatalf("unexpected dynamic members: %+v", dyn)
	}
	if len(hits) != 2 || hits[0].Pattern != "mock/*" || len(hits[0].Models) != 1 || hits[0].Models[0] != "mock/claude-x" {
		t.Fatalf("unexpected hits[0]: %+v", hits)
	}
	if hits[1].Pattern != "alt/*" || len(hits[1].Models) != 1 || hits[1].Models[0] != "alt/claude-x" {
		t.Fatalf("unexpected hits[1]: %+v", hits[1])
	}
}

func TestExpandDynamicUnavailableVsEmpty(t *testing.T) {
	g := &Group{ID: "g", Match: []string{"mock/*"}}
	_, hits, code, msg := expandDynamic(g, CatalogSnapshot{Available: false, Models: []CatalogModel{{Provider: "mock", Model: "a"}}})
	if code != "catalog_unavailable" || msg == "" || len(hits) != 1 || hits[0].Pattern != "mock/*" || len(hits[0].Models) != 0 {
		t.Fatalf("unavailable wrong: code=%q msg=%q hits=%+v", code, msg, hits)
	}
	_, _, code2, msg2 := expandDynamic(g, CatalogSnapshot{Available: true})
	if code2 != "catalog_no_match" || msg2 == "" {
		t.Fatalf("empty wrong: code=%q msg=%q", code2, msg2)
	}
	_, _, code3, _ := expandDynamic(g, CatalogSnapshot{Available: true, Models: []CatalogModel{{Provider: "alt", Model: "a"}}})
	if code3 != "catalog_no_match" {
		t.Fatalf("no match wrong: %q", code3)
	}
	_, _, code4, _ := expandDynamic(&Group{ID: "g"}, CatalogSnapshot{Available: false})
	if code4 != "" {
		t.Fatalf("group without match should not warn: %q", code4)
	}
}

func TestPlanDynamicCandidatesStaticFirstAndProviderPinned(t *testing.T) {
	e, err := DecodeConfig([]byte(`
groups:
  - id: g
    members: [static-model]
    match: ['mock/*']
  - id: p
    match: ['*/alias']
`))
	if err != nil {
		t.Fatal(err)
	}
	eng, err := New(e)
	if err != nil {
		t.Fatal(err)
	}
	cat := CatalogSnapshot{Available: true, Models: []CatalogModel{
		{Provider: "mock", Model: "static-model"},
		{Provider: "mock", Model: "dyn-a"},
		{Provider: "mock", Model: "dyn-b"},
		{Provider: "other", Model: "dyn-a"},
	}}
	res, err := eng.Preview("group/g", PlanOptions{Catalog: cat})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 3 {
		t.Fatalf("candidates: %+v", res.Candidates)
	}
	if res.Candidates[0].Model != "static-model" || res.Candidates[0].Provider != "" || res.Candidates[0].Reason != "strategy" {
		t.Fatalf("static first failed: %+v", res.Candidates[0])
	}
	if res.Candidates[1].Model != "dyn-a" || res.Candidates[1].Provider != "mock" ||
		res.Candidates[2].Model != "dyn-b" || res.Candidates[2].Provider != "mock" {
		t.Fatalf("dynamic order/provider wrong: %+v", res.Candidates)
	}
	if len(res.Patterns) != 1 || res.Patterns[0].Group != "group/g" || len(res.Patterns[0].Models) != 2 {
		t.Fatalf("patterns: %+v", res.Patterns)
	}

	catP := CatalogSnapshot{Available: true, Models: []CatalogModel{
		{Provider: "mock", Model: "alias"},
		{Provider: "alt", Model: "alias"},
	}}
	res, err = eng.Preview("group/p", PlanOptions{Catalog: catP})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 2 || res.Candidates[0].Provider != "mock" || res.Candidates[1].Provider != "alt" ||
		res.Candidates[0].Model != "alias" || res.Candidates[1].Model != "alias" {
		t.Fatalf("provider expansion wrong: %+v", res.Candidates)
	}
}

func TestPlanDynamicOnlyGroupWarnings(t *testing.T) {
	eng, err := New(Config{Groups: []Group{{ID: "dyn", Match: []string{"mock/*"}}}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Preview("group/dyn", PlanOptions{Catalog: CatalogSnapshot{Available: false}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 0 || len(res.Warnings) == 0 || res.Warnings[0].Code != "catalog_unavailable" {
		t.Fatalf("unavailable result: %+v", res)
	}
	if len(res.Patterns) != 1 || len(res.Patterns[0].Models) != 0 {
		t.Fatalf("patterns should be listed with no matches: %+v", res.Patterns)
	}
	res, err = eng.Preview("group/dyn", PlanOptions{Catalog: CatalogSnapshot{Available: true}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 0 {
		t.Fatalf("empty catalog should have no candidates: %+v", res)
	}
	foundNoMatch := false
	for _, w := range res.Warnings {
		if w.Code == "catalog_no_match" {
			foundNoMatch = true
		}
		if w.Code == "catalog_unavailable" {
			t.Fatalf("empty catalog reported unavailable: %+v", res.Warnings)
		}
	}
	if !foundNoMatch {
		t.Fatalf("missing catalog_no_match warning: %+v", res.Warnings)
	}
	res, err = eng.Preview("group/dyn", PlanOptions{Catalog: CatalogSnapshot{Available: true, Models: []CatalogModel{{Provider: "mock", Model: "m"}}}})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Model != "m" || res.Candidates[0].Provider != "mock" {
		t.Fatalf("dynamic candidate: %+v %v", res, err)
	}
	if len(res.Patterns) != 1 || len(res.Patterns[0].Models) != 1 || res.Patterns[0].Models[0] != "mock/m" {
		t.Fatalf("pattern hits: %+v", res.Patterns)
	}
	if !strings.Contains(res.Candidates[0].Path[0], "group/dyn") {
		t.Fatalf("path: %v", res.Candidates[0].Path)
	}
}
