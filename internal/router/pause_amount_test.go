package router

import (
	"reflect"
	"testing"
	"time"
)

func afterRule(use string, tokens int64, cacheReads bool) Rule {
	return Rule{Pause: true, Use: use, After: &PauseAfter{Tokens: tokens, CacheReads: cacheReads}}
}

func TestPauseAfterDecodeFlatAndMagpieShape(t *testing.T) {
	flat := mustDecodeConfig(t, `
groups:
  - id: g
    members: [a, b]
    rules:
      - pause: true
        use: a
        time: {from: '08:30', to: '17:30', zone: Asia/Shanghai}
        after: {tokens: 100m, cacheReads: true}
`)
	r := flat.Groups[0].Rules[0]
	if r.After == nil || r.After.Tokens != 100_000_000 || !r.After.CacheReads {
		t.Fatalf("flat after not normalized: %+v", r.After)
	}

	nested := mustDecodeConfig(t, `
groups:
  - id: g
    members: [a, b]
    rules:
      - pause: true
        use: a
        after:
          tokens: 1.5b
          cacheReads: true
          time: {from: '09:00', to: '18:00', days: [mon, tue], zone: Asia/Shanghai}
          agents: [codex]
          folders: [/work]
          where: [{field: agent, op: is, value: claude}]
`)
	r = nested.Groups[0].Rules[0]
	if r.After == nil || r.After.Tokens != 1_500_000_000 || !r.After.CacheReads {
		t.Fatalf("nested after not normalized: %+v", r.After)
	}
	if r.Time == nil || r.Time.From != "09:00" || r.Time.To != "18:00" || !reflect.DeepEqual(r.Time.Days, []string{"mon", "tue"}) {
		t.Fatalf("nested time not lifted: %+v", r.Time)
	}
	if !reflect.DeepEqual(r.Agents, []string{"codex"}) || !reflect.DeepEqual(r.Folders, []string{"/work"}) || len(r.Where) != 1 {
		t.Fatalf("nested conditions not lifted: %+v", r)
	}
}

func TestPauseAfterValidation(t *testing.T) {
	for _, tc := range []struct {
		name, src, path, code string
	}{
		{"after on send", "groups:\n - id: g\n   members: [a]\n   rules:\n    - use: a\n      after: {tokens: 10}\n", "groups[0].rules[0].after", "invalid_value"},
		{"after zero", "groups:\n - id: g\n   members: [a]\n   rules:\n    - pause: true\n      use: a\n      after: {tokens: 0}\n", "groups[0].rules[0].after.tokens", "invalid_value"},
		{"after too large", "groups:\n - id: g\n   members: [a]\n   rules:\n    - pause: true\n      use: a\n      after: {tokens: 1000000000000001}\n", "groups[0].rules[0].after.tokens", "invalid_value"},
		{"after bad text", "groups:\n - id: g\n   members: [a]\n   rules:\n    - pause: true\n      use: a\n      after: {tokens: nope}\n", "groups[0].rules[0].after.tokens", "invalid_value"},
		{"after unknown field", "groups:\n - id: g\n   members: [a]\n   rules:\n    - pause: true\n      use: a\n      after: {tokens: 10, window: daily}\n", "groups[0].rules[0].after.window", "unknown_field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireIssue(t, tc.src, tc.path, tc.code)
		})
	}
	// after is itself a pause condition, so a local-day limit is valid.
	c := mustDecodeConfig(t, "groups:\n - id: g\n   members: [a]\n   rules:\n    - pause: true\n      use: a\n      after: {tokens: 500k}\n")
	if c.Groups[0].Rules[0].After.Tokens != 500_000 {
		t.Fatalf("500k not parsed: %+v", c.Groups[0].Rules[0].After)
	}
}

func TestPauseAfterHoldsOnlyAtThresholdAndResetsNextDay(t *testing.T) {
	loc := time.Local
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, loc)
	used := int64(50)
	var queries []UsageQuery
	lookup := func(q UsageQuery) (int64, bool) {
		queries = append(queries, q)
		return used, true
	}
	e := mustEngine(t, Config{Groups: []Group{{ID: "g", Members: []Member{{Model: "a"}, {Model: "b"}}, Rules: []Rule{afterRule("a", 100, false)}}}})
	res, err := e.Preview("group/g", PlanOptions{Facts: Facts{At: at}, Usage: lookup})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 2 || res.Candidates[0].Model != "a" || res.Candidates[1].Model != "b" {
		t.Fatalf("below threshold should keep a first: %+v", res.Candidates)
	}
	wantStart := time.Date(2026, 12, 24, 0, 0, 0, 0, loc)
	wantEnd := wantStart.AddDate(0, 0, 1)
	if len(queries) == 0 || !queries[0].From.Equal(wantStart) || !queries[0].To.Equal(wantEnd) {
		t.Fatalf("amount window = %+v want [%v,%v)", queries, wantStart, wantEnd)
	}

	used = 100
	res, err = e.Preview("group/g", PlanOptions{Facts: Facts{At: at}, Usage: lookup})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 1 || res.Candidates[0].Model != "b" {
		t.Fatalf("at threshold should pause a: %+v", res.Candidates)
	}
	if len(res.Excluded) != 1 || res.Excluded[0].Member != "a" || res.Excluded[0].Reason != "paused" {
		t.Fatalf("missing amount pause exclusion: %+v", res.Excluded)
	}
	if len(res.Matches) != 1 || res.Matches[0].Action != "pause" || res.Matches[0].RuleIndex != 0 {
		t.Fatalf("missing pause match: %+v", res.Matches)
	}

	used = 0
	res, err = e.Preview("group/g", PlanOptions{Facts: Facts{At: at.AddDate(0, 0, 1)}, Usage: lookup})
	if err != nil || len(res.Candidates) != 2 || res.Candidates[0].Model != "a" {
		t.Fatalf("new day did not reset: %+v %v", res, err)
	}
}

func TestPauseAfterCrossMidnightWindowAndCacheReads(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	at := time.Date(2026, 12, 25, 1, 30, 0, 0, loc)
	var got UsageQuery
	rule := Rule{
		Pause: true, Use: "a", Time: &TimeWindow{From: "22:00", To: "08:00", Zone: "Asia/Shanghai"},
		After: &PauseAfter{Tokens: 10, CacheReads: true},
	}
	group := Group{ID: "g", Members: []Member{{Model: "a", Provider: "mock"}, {Model: "b"}}, Rules: []Rule{rule}}
	e := mustEngine(t, Config{Groups: []Group{group}})
	res, err := e.Preview("group/g", PlanOptions{Facts: Facts{At: at}, Usage: func(q UsageQuery) (int64, bool) {
		got = q
		return 0, true
	}})
	if err != nil || len(res.Candidates) != 2 {
		t.Fatalf("preview: %+v %v", res, err)
	}
	wantFrom := time.Date(2026, 12, 24, 22, 0, 0, 0, loc)
	wantTo := time.Date(2026, 12, 25, 8, 0, 0, 0, loc)
	if !got.From.Equal(wantFrom) || !got.To.Equal(wantTo) || !got.CacheReads {
		t.Fatalf("cross-midnight query = %+v want [%v,%v) cacheReads", got, wantFrom, wantTo)
	}
	if !reflect.DeepEqual(got.Models, []UsageModel{{Provider: "mock", Model: "a"}}) {
		t.Fatalf("usage models = %+v", got.Models)
	}
}

func TestPauseAfterUnknownHoldsAndNilLookupDoesNot(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.Local)
	e := mustEngine(t, Config{Groups: []Group{{ID: "g", Members: []Member{{Model: "a"}, {Model: "b"}}, Rules: []Rule{afterRule("a", 1, false)}}}})
	res, err := e.Preview("group/g", PlanOptions{Facts: Facts{At: at}, Usage: func(UsageQuery) (int64, bool) { return 0, false }})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Model != "b" {
		t.Fatalf("unknown usage must fail closed: %+v %v", res, err)
	}
	res, err = e.Preview("group/g", PlanOptions{Facts: Facts{At: at}})
	if err != nil || len(res.Candidates) != 2 || res.Candidates[0].Model != "a" {
		t.Fatalf("nil lookup should leave amount unjudged: %+v %v", res, err)
	}
}

func TestPauseAfterGroupCountsAllGroupModels(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.Local)
	var got []UsageModel
	e := mustEngine(t, Config{Groups: []Group{
		{ID: "root", Members: []Member{{Group: "sub"}, {Model: "fallback"}}, Rules: []Rule{afterRule("group/sub", 100, false)}},
		{ID: "sub", Members: []Member{{Model: "a", Provider: "one"}, {Model: "b", Provider: "two"}}},
	}})
	used := int64(0)
	res, err := e.Preview("group/root", PlanOptions{Facts: Facts{At: at}, Usage: func(q UsageQuery) (int64, bool) {
		got = q.Models
		return used, true
	}})
	if err != nil || len(res.Candidates) != 3 || res.Candidates[0].Model != "a" {
		t.Fatalf("below threshold group: %+v %v", res, err)
	}
	wantModels := []UsageModel{{Provider: "one", Model: "a"}, {Provider: "two", Model: "b"}}
	if !reflect.DeepEqual(got, wantModels) {
		t.Fatalf("group usage models = %+v want %+v", got, wantModels)
	}
	used = 100
	res, err = e.Preview("group/root", PlanOptions{Facts: Facts{At: at}, Usage: func(q UsageQuery) (int64, bool) { return used, true }})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Model != "fallback" {
		t.Fatalf("spent group should pause all children: %+v %v", res, err)
	}
}

func TestPauseAfterRecheckedBeforeNextAttempt(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.Local)
	used := int64(0)
	lookup := func(UsageQuery) (int64, bool) { return used, true }
	e := mustEngine(t, Config{Groups: []Group{{ID: "g", Members: []Member{{Model: "a"}, {Model: "b", Provider: "mock"}}, Rules: []Rule{afterRule("b", 100, false)}}}})
	p, err := e.Plan("group/g", PlanOptions{Facts: Facts{At: at}, Usage: lookup})
	if err != nil {
		t.Fatal(err)
	}
	first, ok := p.Next()
	if !ok || first.Model != "a" {
		t.Fatalf("first = %+v %v", first, ok)
	}
	// The first try used up b's limit through parallel work while this plan
	// was already alive. b must be skipped before its try begins.
	used = 100
	if next, ok := p.Next(); ok {
		t.Fatalf("newly spent b still offered: %+v", next)
	}
}

func TestTimeWindowSpanHandlesWindowAndDST(t *testing.T) {
	loc, _ := time.LoadLocation("America/New_York")
	w := TimeWindow{From: "22:00", To: "08:00", Zone: "America/New_York"}
	at := time.Date(2026, 11, 1, 1, 30, 0, 0, loc)
	start, end, ok := w.Span(at)
	if !ok || start.Hour() != 22 || start.Day() != 31 || end.Hour() != 8 || end.Day() != 1 || end.Sub(start) != 11*time.Hour {
		t.Fatalf("DST span = [%v,%v) ok=%v duration=%v", start, end, ok, end.Sub(start))
	}
	if _, _, ok := w.Span(at.Add(12 * time.Hour)); ok {
		t.Fatal("outside window reported a span")
	}
}
