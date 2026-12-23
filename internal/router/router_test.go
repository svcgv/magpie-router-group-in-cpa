package router

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestGroupsRotateAndNest(t *testing.T) {
	var c Config
	if err := yaml.Unmarshal([]byte("groups:\n - id: primary\n   routing: rotate\n   members: [a, group/nested]\n - id: nested\n   members: [b, c]\n"), &c); err != nil {
		t.Fatal(err)
	}
	e, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"a", "b", "c"}, {"b", "c", "a"}, {"a", "b", "c"}}
	for _, w := range want {
		got, err := e.Candidates("group/primary")
		if err != nil {
			t.Fatal(err)
		}
		for i := range w {
			if got[i].Model != w[i] {
				t.Fatalf("got %v want %v", got, w)
			}
		}
	}
}

func TestRejectCyclesAndUnsupportedStrategies(t *testing.T) {
	for _, s := range []string{
		"groups:\n - id: a\n   members: [group/b]\n - id: b\n   members: [group/a]",
		"groups:\n - id: a\n   routing: smart\n   members: [x]",
	} {
		var c Config
		if err := yaml.Unmarshal([]byte(s), &c); err != nil {
			t.Fatal(err)
		}
		if _, err := New(c); err == nil {
			t.Fatalf("accepted invalid %s", s)
		}
	}
}

func TestWeightAndManual(t *testing.T) {
	e, err := New(Config{Groups: []Group{
		{ID: "w", Routing: "weight", Members: []Member{{Model: "a", Weight: 3}, {Model: "b", Weight: 1}}},
		{ID: "m", Routing: "manual", Pick: "b", Members: []Member{{Model: "a"}, {Model: "b"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for i := 0; i < 40; i++ {
		a, _ := e.Candidates("group/w")
		count[a[0].Model]++
	}
	if count["a"] != 30 || count["b"] != 10 {
		t.Fatal(count)
	}
	a, _ := e.Candidates("group/m")
	if len(a) != 1 || a[0].Model != "b" {
		t.Fatal(a)
	}
}

func TestIntentPrioritizesRuleMembers(t *testing.T) {
	e, err := New(Config{Groups: []Group{{
		ID: "intents", Routing: "order", Classifier: "judge",
		Members: []Member{{Model: "cheap"}, {Model: "strong"}},
		Rules:   []Rule{{Intent: "complex", Use: "strong"}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	a, err := e.CandidatesForIntent("group/intents", "complex")
	if err != nil || len(a) != 2 || a[0].Model != "strong" || a[1].Model != "cheap" {
		t.Fatalf("%v %v", a, err)
	}
	b, _ := e.CandidatesForIntent("group/intents", "")
	if len(b) != 2 || b[0].Model != "cheap" {
		t.Fatal(b)
	}
}

func TestIntentRuleRequiresValidTargetAndClassifier(t *testing.T) {
	for _, g := range []Group{
		{ID: "a", Members: []Member{{Model: "one"}}, Rules: []Rule{{Intent: "x", Use: "one"}}},
		{ID: "a", Classifier: "judge", Members: []Member{{Model: "one"}}, Rules: []Rule{{Intent: "x", Use: "missing"}}},
	} {
		if _, err := New(Config{Groups: []Group{g}}); err == nil {
			t.Fatalf("accepted invalid group %+v", g)
		}
	}
}

func TestUnsupportedRulesAndFieldsAreRejected(t *testing.T) {
	for _, src := range []string{
		"groups:\n - id: g\n   members: [a]\n   classifier: judge\n   rules:\n    - intent: t\n      use: a\n      compact: true\n",
		"groups:\n - id: g\n   members: [a]\n   rules:\n    - where:\n       - {field: subagent, op: is, value: ''}\n      use: a\n",
		"groups:\n - id: g\n   members: [a]\n   affinity: bogus\n",
		"groups:\n - id: g\n   members: [a]\n   nope: 1\n",
	} {
		var c Config
		if err := yaml.Unmarshal([]byte(src), &c); err == nil {
			if _, err2 := New(c); err2 == nil {
				t.Fatalf("accepted unsupported %s", src)
			}
		}
	}
	src := "groups:\n - id: g\n   affinity: strict\n   members: [a]\n   rules:\n    - images: true\n      use: a\n"
	var c Config
	if err := yaml.Unmarshal([]byte(src), &c); err != nil {
		t.Fatalf("rejected supported shapes: %v", err)
	}
	if _, err := New(c); err != nil {
		t.Fatalf("rejected supported config: %v", err)
	}
}

func TestClassifierGroupCyclesRejected(t *testing.T) {
	for _, groups := range [][]Group{
		{{ID: "a", Classifier: "group/a", Members: []Member{{Model: "m"}}, Rules: []Rule{{Intent: "i", Use: "m"}}}},
		{{ID: "a", Classifier: "group/b", Members: []Member{{Model: "m"}}, Rules: []Rule{{Intent: "i", Use: "m"}}}, {ID: "b", Members: []Member{{Group: "a"}}}},
	} {
		if _, err := New(Config{Groups: groups}); err == nil {
			t.Fatalf("accepted classifier cycle: %+v", groups)
		}
	}
}

func TestNestedGroupIntentIsEvaluated(t *testing.T) {
	e, err := New(Config{Groups: []Group{
		{ID: "parent", Members: []Member{{Group: "child"}}},
		{ID: "child", Classifier: "judge", Members: []Member{{Model: "a"}, {Model: "b"}}, Rules: []Rule{{Intent: "hard", Use: "b"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.CandidatesForIntents("group/parent", func(g Group) string {
		if g.ID == "child" {
			return "hard"
		}
		return ""
	})
	if err != nil || out[0].Model != "b" {
		t.Fatalf("%v %v", out, err)
	}
}

func TestFallbackGroupsAreEvaluatedLazily(t *testing.T) {
	e, err := New(Config{Groups: []Group{
		{ID: "root", Members: []Member{{Model: "a"}, {Group: "fallback"}}},
		{ID: "fallback", Classifier: "judge", Members: []Member{{Model: "b"}}, Rules: []Rule{{Intent: "hard", Use: "b"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var judged []string
	err = e.ForEachCandidate("group/root", func(g Group) string { judged = append(judged, g.ID); return "hard" }, func(Member) bool { return true })
	if err != nil || len(judged) != 1 || judged[0] != "root" {
		t.Fatalf("unexpected classification %v, %v", judged, err)
	}
}

func TestLegacyAccountsStayDistinct(t *testing.T) {
	e, err := New(Config{Groups: []Group{{
		ID: "g", Routing: "order",
		Members: []Member{
			{Model: "x", Provider: "p", AuthID: "a"},
			{Model: "x", Provider: "p", AuthID: "b"},
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Candidates("group/g")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].AuthID != "a" || got[1].AuthID != "b" || got[0].Provider != "p" {
		t.Fatalf("accounts merged: %+v", got)
	}
}

func TestLegacyOldObjectGroupMemberNormalized(t *testing.T) {
	src := "groups:\n - id: p\n   members:\n    - model: group/c\n      weight: 2\n    - m\n - id: c\n   members: [c1]\n"
	var cfg Config
	if err := yaml.Unmarshal([]byte(src), &cfg); err != nil {
		t.Fatal(err)
	}
	e, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Candidates("group/p")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Model != "c1" || got[1].Model != "m" {
		t.Fatalf("unexpected candidates: %+v", got)
	}
	gs := e.AllGroups()
	if len(gs) != 2 || gs[0].Members[0].Group != "c" || gs[0].Members[0].Model != "" || gs[0].Members[0].Weight != 2 {
		t.Fatalf("not normalized: %+v", gs)
	}
}
