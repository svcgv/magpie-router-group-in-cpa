package router

import (
	"strings"
	"testing"
)

func mustDecodeConfig(t *testing.T, src string) Config {
	t.Helper()
	c, err := DecodeConfig([]byte(src))
	if err != nil {
		t.Fatalf("DecodeConfig failed: %v", err)
	}
	return c
}

func decodeIssues(t *testing.T, src string) []Issue {
	t.Helper()
	_, err := DecodeConfig([]byte(src))
	if err == nil {
		t.Fatalf("expected error for:\n%s", src)
	}
	return Issues(err)
}

func requireIssue(t *testing.T, src, wantPath, wantCode string) {
	t.Helper()
	issues := decodeIssues(t, src)
	for _, is := range issues {
		if is.Code != wantCode {
			continue
		}
		if wantPath == "" || is.Path == wantPath {
			return
		}
	}
	t.Fatalf("want code %q path %q, got %+v", wantCode, wantPath, issues)
}

func TestDecodeOldAndNewShapes(t *testing.T) {
	src := `
priority: 100
groups:
  - id: coding
    name: 编程
    routing: order
    affinity: strict
    effort: auto
    members: [strong, 'group/economy']
    classifier: group/judges
    classifierMore: [backup, group/judges, backup]
    effortMaps:
      strong:
        high: xhigh
    groupEfforts:
      group/economy: medium
    rules:
      - images: true
        use: strong
      - intent: 复杂代码
        where:
          - {field: last, op: contains, value: refactor}
        use: group/economy
        more: [strong, strong]
  - id: manual
    routing: manual
    pick: group/economy
    accounts: ['mock/id-a', ' mock/id-b ']
    members:
      - model: strong
        provider: mock
        auth_id: id-a
      - model: group/economy
        weight: 2
  - id: economy
    routing: rotate
    members: [cheap-a, cheap-b]
  - id: judges
    members: [judge-a]
    match: ['mock/*']
  - id: dyn
    match: ['re:mock/.*']
`
	c := mustDecodeConfig(t, src)
	if !c.Enabled || c.Priority != 100 || len(c.Groups) != 5 {
		t.Fatalf("unexpected config: %+v", c)
	}
	g := c.Groups[0]
	if g.ID != "coding" || g.Affinity != "strict" || g.Effort != "auto" {
		t.Fatalf("new group fields lost: %+v", g)
	}
	if len(g.ClassifierMore) != 1 || g.ClassifierMore[0] != "backup" {
		t.Fatalf("classifierMore not cleaned: %v", g.ClassifierMore)
	}
	if g.Members[0].Model != "strong" || g.Members[1].Group != "economy" {
		t.Fatalf("members not normalized: %+v", g.Members)
	}
	if g.Rules[1].More == nil || len(g.Rules[1].More) != 1 || g.Rules[1].More[0] != "strong" {
		t.Fatalf("more not deduped: %+v", g.Rules[1].More)
	}
	if g.EffortMaps["strong"]["high"] != "xhigh" || g.GroupEfforts["group/economy"] != "medium" {
		t.Fatalf("effort maps lost: %+v %+v", g.EffortMaps, g.GroupEfforts)
	}
	m := c.Groups[1]
	if m.Members[1].Group != "economy" || m.Members[0].Provider != "mock" || m.Members[0].AuthID != "id-a" {
		t.Fatalf("manual members not normalized: %+v", m.Members)
	}
	if len(m.Accounts) != 2 || m.Accounts[0] != "mock/id-a" || m.Accounts[1] != "mock/id-b" {
		t.Fatalf("accounts not normalized: %v", m.Accounts)
	}
	if len(c.Groups[4].Members) != 0 || len(c.Groups[4].Match) != 1 {
		t.Fatalf("dynamic-only group lost: %+v", c.Groups[4])
	}

	j := `{"enabled":false,"priority":7,"groups":[{"id":"g","members":["m"],"rules":[{"images":true,"use":"m"}]}]}`
	jc := mustDecodeConfig(t, j)
	if jc.Enabled || jc.Priority != 7 || len(jc.Groups) != 1 || !jc.Groups[0].Rules[0].Images {
		t.Fatalf("json decode failed: %+v", jc)
	}
	defaultOn := mustDecodeConfig(t, "groups:\n - id: g\n   members: [m]\n")
	if !defaultOn.Enabled {
		t.Fatal("enabled should default to true")
	}
}

func TestDecodeStrictErrors(t *testing.T) {
	cases := []struct {
		name string
		src  string
		path string
		code string
	}{
		{"unknown config field", "foo: 1\n", "foo", "unknown_field"},
		{"known unsupported config field", "version: 1\n", "version", "unsupported_field"},
		{"bad enabled type", "enabled: 'yes'\n", "enabled", "invalid_type"},
		{"bad priority type", "priority: 1.5\n", "priority", "invalid_type"},
		{"bad groups type", "groups: nope\n", "groups", "invalid_type"},
		{"extra document", "groups: []\n---\ngroups: []\n", "", "extra_document"},
		{"unknown group field", "groups:\n - id: g\n   members: [a]\n   nope: 1\n", "groups[0].nope", "unknown_field"},
		{"known unsupported group field", "groups:\n - id: g\n   members: [a]\n   classifyImage: true\n", "groups[0].classifyImage", "unsupported_field"},
		{"group id slash", "groups:\n - id: a/b\n   members: [m]\n", "groups[0].id", "invalid_group_id"},
		{"duplicate group id", "groups:\n - id: g\n   members: [a]\n - id: g\n   members: [b]\n", "groups[1].id", "duplicate_group"},
		{"unsupported strategy", "groups:\n - id: g\n   routing: smart\n   members: [a]\n", "groups[0].routing", "unsupported_strategy"},
		{"invalid affinity", "groups:\n - id: g\n   affinity: always\n   members: [a]\n", "groups[0].affinity", "invalid_value"},
		{"invalid group effort", "groups:\n - id: g\n   effort: high\n   members: [a]\n", "groups[0].effort", "invalid_value"},
		{"unknown member field", "groups:\n - id: g\n   members:\n    - model: a\n      weird: 1\n", "groups[0].members[0].weird", "unknown_field"},
		{"member weight type", "groups:\n - id: g\n   members:\n    - model: a\n      weight: '2'\n", "groups[0].members[0].weight", "invalid_type"},
		{"member weight negative", "groups:\n - id: g\n   members:\n    - model: a\n      weight: -1\n", "groups[0].members[0].weight", "invalid_value"},
		{"member weight float", "groups:\n - id: g\n   members:\n    - model: a\n      weight: 1.5\n", "groups[0].members[0].weight", "invalid_type"},
		{"member both model and group", "groups:\n - id: g\n   members:\n    - model: a\n      group: x\n", "groups[0].members[0]", "invalid_value"},
		{"member auth without provider", "groups:\n - id: g\n   members:\n    - model: a\n      auth_id: id\n", "groups[0].members[0].auth_id", "invalid_value"},
		{"group member provider binding", "groups:\n - id: g\n   members:\n    - group: x\n      provider: p\n - id: x\n   members: [a]\n", "groups[0].members[0].provider", "group_binding"},
		{"object model group binding", "groups:\n - id: g\n   members:\n    - model: group/x\n      auth_id: id\n - id: x\n   members: [a]\n", "groups[0].members[0].model", "group_binding"},
		{"fixed effort suffix", "groups:\n - id: g\n   members: ['a:high']\n", "groups[0].members[0].model", "unsupported_field"},
		{"duplicate member", "groups:\n - id: g\n   members:\n    - model: a\n    - model: a\n", "groups[0].members[1]", "duplicate_member"},
		{"member scalar empty", "groups:\n - id: g\n   members: ['']\n", "groups[0].members[0]", "invalid_value"},
		{"member scalar number", "groups:\n - id: g\n   members: [123]\n", "groups[0].members[0]", "invalid_type"},
		{"rule unknown field", "groups:\n - id: g\n   members: [a]\n   rules:\n    - use: a\n      compact: true\n", "groups[0].rules[0].compact", "unsupported_field"},
		{"rule missing condition", "groups:\n - id: g\n   members: [a]\n   rules:\n    - use: a\n", "groups[0].rules[0]", "missing_condition"},
		{"rule target not member", "groups:\n - id: g\n   members: [a]\n   rules:\n    - images: true\n      use: ghost\n", "groups[0].rules[0].use", "not_member"},
		{"rule more target not member", "groups:\n - id: g\n   members: [a]\n   rules:\n    - images: true\n      use: a\n      more: [ghost]\n", "groups[0].rules[0].more[0]", "not_member"},
		{"intent rule no classifier", "groups:\n - id: g\n   members: [a]\n   rules:\n    - intent: t\n      use: a\n", "groups[0].classifier", "missing_classifier"},
		{"classifierMore no main", "groups:\n - id: g\n   members: [a]\n   classifierMore: [j]\n", "groups[0].classifierMore", "missing_classifier"},
		{"effort auto no classifier", "groups:\n - id: g\n   effort: auto\n   members: [a]\n", "groups[0].classifier", "missing_classifier"},
		{"classifier unknown group", "groups:\n - id: g\n   classifier: group/none\n   members: [a]\n", "groups[0].classifier", "unknown_group"},
		{"classifierMore unknown group", "groups:\n - id: g\n   classifier: j\n   classifierMore: [group/none]\n   members: [a]\n", "groups[0].classifierMore[0]", "unknown_group"},
		{"member unknown group", "groups:\n - id: g\n   members: [group/none]\n", "groups[0].members[0].group", "unknown_group"},
		{"pick not member", "groups:\n - id: g\n   routing: manual\n   pick: ghost\n   members: [a]\n", "groups[0].pick", "not_member"},
		{"manual only dynamic", "groups:\n - id: g\n   routing: manual\n   match: ['mock/*']\n", "groups[0].members", "missing_field"},
		{"no members or match", "groups:\n - id: g\n   name: empty\n", "groups[0].members", "missing_field"},
		{"rule tokens negative", "groups:\n - id: g\n   members: [a]\n   rules:\n    - tokens: -5\n      use: a\n", "groups[0].rules[0].tokens", "invalid_value"},
		{"rule effort invalid", "groups:\n - id: g\n   members: [a]\n   rules:\n    - effort: ultra\n      use: a\n", "groups[0].rules[0].effort", "invalid_value"},
		{"rule useEffort invalid", "groups:\n - id: g\n   members: [a]\n   rules:\n    - images: true\n      use: a\n      useEffort: turbo\n", "groups[0].rules[0].useEffort", "invalid_value"},
		{"pause with more", "groups:\n - id: g\n   members: [a, b]\n   rules:\n    - pause: true\n      use: a\n      more: [b]\n      agents: [codex]\n", "groups[0].rules[0].more", "invalid_value"},
		{"pause with useEffort", "groups:\n - id: g\n   members: [a]\n   rules:\n    - pause: true\n      use: a\n      useEffort: high\n      agents: [codex]\n", "groups[0].rules[0].useEffort", "invalid_value"},
		{"pause with tokens", "groups:\n - id: g\n   members: [a]\n   rules:\n    - pause: true\n      use: a\n      tokens: 10\n      agents: [codex]\n", "groups[0].rules[0].tokens", "invalid_value"},
		{"pause with images", "groups:\n - id: g\n   members: [a]\n   rules:\n    - pause: true\n      use: a\n      images: true\n      agents: [codex]\n", "groups[0].rules[0].images", "invalid_value"},
		{"pause with intent", "groups:\n - id: g\n   members: [a]\n   classifier: j\n   rules:\n    - pause: true\n      use: a\n      intent: t\n      agents: [codex]\n", "groups[0].rules[0].intent", "invalid_value"},
		{"pause without allowed condition", "groups:\n - id: g\n   members: [a]\n   rules:\n    - pause: true\n      use: a\n", "groups[0].rules[0]", "invalid_value"},
		{"pause non-agent where", "groups:\n - id: g\n   members: [a]\n   rules:\n    - pause: true\n      use: a\n      where:\n       - {field: message, op: contains, value: x}\n", "groups[0].rules[0].where[0].field", "invalid_value"},
		{"where unsupported field", "groups:\n - id: g\n   members: [a]\n   rules:\n    - where:\n       - {field: subagent, op: is, value: ''}\n      use: a\n", "groups[0].rules[0].where[0].field", "unsupported_condition"},
		{"where unknown field", "groups:\n - id: g\n   members: [a]\n   rules:\n    - where:\n       - {field: weather, op: is, value: sunny}\n      use: a\n", "groups[0].rules[0].where[0].field", "unsupported_condition"},
		{"where bad op", "groups:\n - id: g\n   members: [a]\n   rules:\n    - where:\n       - {field: tokens, op: is, value: '10'}\n      use: a\n", "groups[0].rules[0].where[0].op", "unsupported_condition"},
		{"where value type", "groups:\n - id: g\n   members: [a]\n   rules:\n    - where:\n       - {field: tokens, op: gte, value: 100}\n      use: a\n", "groups[0].rules[0].where[0].value", "invalid_type"},
		{"where tokens not positive", "groups:\n - id: g\n   members: [a]\n   rules:\n    - where:\n       - {field: tokens, op: gte, value: '0'}\n      use: a\n", "groups[0].rules[0].where[0].value", "invalid_value"},
		{"where effort invalid", "groups:\n - id: g\n   members: [a]\n   rules:\n    - where:\n       - {field: effort, op: is, value: turbo}\n      use: a\n", "groups[0].rules[0].where[0].value", "invalid_value"},
		{"where agent empty", "groups:\n - id: g\n   members: [a]\n   rules:\n    - where:\n       - {field: agent, op: is, value: ' , '}\n      use: a\n", "groups[0].rules[0].where[0].value", "invalid_value"},
		{"where text empty", "groups:\n - id: g\n   members: [a]\n   rules:\n    - where:\n       - {field: message, op: contains, value: '  '}\n      use: a\n", "groups[0].rules[0].where[0].value", "invalid_value"},
		{"where bad regex", "groups:\n - id: g\n   members: [a]\n   rules:\n    - where:\n       - {field: message, op: matches, value: '(?=x)'}\n      use: a\n", "groups[0].rules[0].where[0].value", "invalid_pattern"},
		{"time bad from", "groups:\n - id: g\n   members: [a]\n   rules:\n    - time: {from: '25:00', to: '08:00'}\n      use: a\n", "groups[0].rules[0].time.from", "invalid_value"},
		{"time bad to", "groups:\n - id: g\n   members: [a]\n   rules:\n    - time: {from: '22:00', to: '8:5'}\n      use: a\n", "groups[0].rules[0].time.to", "invalid_value"},
		{"time bad zone", "groups:\n - id: g\n   members: [a]\n   rules:\n    - time: {from: '22:00', to: '08:00', zone: 'Mars/Base'}\n      use: a\n", "groups[0].rules[0].time.zone", "invalid_value"},
		{"time bad day", "groups:\n - id: g\n   members: [a]\n   rules:\n    - time: {from: '22:00', to: '08:00', days: [funday]}\n      use: a\n", "groups[0].rules[0].time.days[0]", "invalid_value"},
		{"folder relative", "groups:\n - id: g\n   members: [a]\n   rules:\n    - folders: [work]\n      use: a\n", "groups[0].rules[0].folders[0]", "invalid_value"},
		{"match invalid pattern", "groups:\n - id: g\n   match: ['mock-model']\n", "groups[0].match[0]", "invalid_pattern"},
		{"match free unsupported", "groups:\n - id: g\n   match: ['free:mock/*']\n", "groups[0].match[0]", "unsupported_pattern"},
		{"match bad re2", "groups:\n - id: g\n   match: ['re:(?=x)']\n", "groups[0].match[0]", "invalid_pattern"},
		{"account bad entry", "groups:\n - id: g\n   accounts: ['no-slash']\n   members: [a]\n", "groups[0].accounts[0]", "invalid_value"},
		{"effortMaps bad key", "groups:\n - id: g\n   effortMaps:\n     ghost: {high: xhigh}\n   members: [a]\n", "groups[0].effortMaps.ghost", "not_member"},
		{"effortMaps bad level", "groups:\n - id: g\n   effortMaps:\n     a: {high: ultra}\n   members: [a]\n", "groups[0].effortMaps.a.high", "invalid_value"},
		{"groupEfforts bad key", "groups:\n - id: g\n   groupEfforts:\n     group/ghost: high\n   members: [a]\n", "groups[0].groupEfforts[\"group/ghost\"]", "not_member"},
		{"groupEfforts bad level", "groups:\n - id: g\n   groupEfforts:\n     group/sub: ultra\n   members: [group/sub]\n - id: sub\n   members: [a]\n", "groups[0].groupEfforts[\"group/sub\"]", "invalid_value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireIssue(t, tc.src, tc.path, tc.code)
		})
	}
}

func TestDuplicateKeysRejected(t *testing.T) {
	issues := decodeIssues(t, "enabled: true\nenabled: false\ngroups: []\n")
	found := false
	for _, is := range issues {
		if is.Code == "duplicate_key" {
			found = true
		}
	}
	if !found {
		t.Fatalf("duplicate key not reported: %+v", issues)
	}
	issues = decodeIssues(t, "{\"groups\": [], \"groups\": []}")
	found = false
	for _, is := range issues {
		if is.Code == "duplicate_key" {
			found = true
		}
	}
	if !found {
		t.Fatalf("duplicate JSON key not reported: %+v", issues)
	}
	issues = decodeIssues(t, "groups:\n - id: g\n   members: [a]\n   id: h\n")
	found = false
	for _, is := range issues {
		if is.Code == "duplicate_key" {
			found = true
		}
	}
	if !found {
		t.Fatalf("duplicate group key not reported: %+v", issues)
	}
}

func TestGraphCycleReportsPathAndChain(t *testing.T) {
	src := `
groups:
  - id: a
    members: [m]
    classifier: group/b
  - id: b
    members: [group/a]
`
	issues := decodeIssues(t, src)
	if len(issues) == 0 || issues[0].Code != "group_cycle" {
		t.Fatalf("want group_cycle, got %+v", issues)
	}
	is := issues[0]
	if is.Path != "groups[1].members[0].group" {
		t.Fatalf("unexpected path %q", is.Path)
	}
	if !strings.Contains(is.Message, "group/a.classifier") || !strings.Contains(is.Message, "group/b.members[0]") || !strings.Contains(is.Message, "group/a") {
		t.Fatalf("cycle chain missing: %q", is.Message)
	}

	self := "groups:\n - id: a\n   disabled: true\n   members: [group/a]\n"
	issues = decodeIssues(t, self)
	if len(issues) == 0 || issues[0].Code != "group_cycle" || issues[0].Path != "groups[0].members[0].group" {
		t.Fatalf("disabled self cycle not located: %+v", issues)
	}
	if !strings.Contains(issues[0].Message, "group/a.members[0] → group/a") {
		t.Fatalf("self cycle chain: %q", issues[0].Message)
	}
}

func TestGraphClassifierMoreCycleAndRuleEdge(t *testing.T) {
	src := `
groups:
  - id: a
    members: [m]
    classifier: j
    classifierMore: [group/b]
  - id: b
    members: [group/a]
`
	issues := decodeIssues(t, src)
	if len(issues) == 0 || issues[0].Code != "group_cycle" || issues[0].Path != "groups[1].members[0].group" {
		t.Fatalf("classifierMore cycle: %+v", issues)
	}
	if !strings.Contains(issues[0].Message, "group/a.classifierMore[0]") {
		t.Fatalf("classifierMore chain: %q", issues[0].Message)
	}
}

func TestGraphDepthLimitDetectsSharedDeepNode(t *testing.T) {
	// n0 -> n1 -> ... -> n8 is 8 nested edges (allowed).
	build := func(extra bool) string {
		var b strings.Builder
		b.WriteString("groups:\n")
		for i := 0; i <= 8; i++ {
			if i < 8 {
				b.WriteString("  - id: n" + itoa(i) + "\n    members: [group/n" + itoa(i+1) + "]\n")
			} else {
				b.WriteString("  - id: n8\n    members: [leaf]\n")
			}
		}
		if extra {
			b.WriteString("  - id: x\n    members: [group/n0]\n")
		}
		return b.String()
	}
	if _, err := DecodeConfig([]byte(build(false))); err != nil {
		t.Fatalf("8 edges should be allowed: %v", err)
	}
	issues := decodeIssues(t, build(true))
	if len(issues) == 0 || issues[0].Code != "group_too_deep" {
		t.Fatalf("want group_too_deep, got %+v", issues)
	}
	if issues[0].Path != "groups[9]" || !strings.Contains(issues[0].Message, "group/x.members[0]") || !strings.Contains(issues[0].Message, "group/n8") {
		t.Fatalf("unexpected deep issue: %+v", issues[0])
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

func TestCompileFailureKeepsOldEngine(t *testing.T) {
	old, err := New(Config{Groups: []Group{{ID: "g", Members: []Member{{Model: "a"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{Groups: []Group{{ID: "g", Members: []Member{{Group: "missing"}}}}}); err == nil {
		t.Fatal("bad config accepted")
	}
	got, err := old.Candidates("group/g")
	if err != nil || len(got) != 1 || got[0].Model != "a" {
		t.Fatalf("old engine changed: %+v %v", got, err)
	}
}

func TestAllGroupsOrderDisabledAndImmutableCopies(t *testing.T) {
	e, err := New(Config{Groups: []Group{
		{ID: "z", Name: "Z", Members: []Member{{Model: "a"}}},
		{ID: "a", Name: "A", Disabled: true, Members: []Member{{Model: "b"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	all := e.AllGroups()
	if len(all) != 2 || all[0].ID != "z" || all[1].ID != "a" || !all[1].Disabled {
		t.Fatalf("AllGroups order/disabled wrong: %+v", all)
	}
	if len(e.Groups()) != 1 || e.Groups()[0].ID != "z" {
		t.Fatalf("Groups should contain only enabled: %+v", e.Groups())
	}
	if e.Has("group/a") || e.Has("a") || e.Has("group/z") == false {
		t.Fatal("Has behavior wrong")
	}
	if _, ok := e.Group("group/a"); ok {
		t.Fatal("disabled group returned by Group")
	}
	g, ok := e.Group("group/z")
	if !ok {
		t.Fatal("enabled group missing")
	}
	g.Members[0].Model = "mutated"
	g.Name = "mutated"
	if e.AllGroups()[0].Members[0].Model != "a" || e.AllGroups()[0].Name != "Z" {
		t.Fatal("caller mutated engine through copy")
	}
}

func TestDecodeInvalidYAML(t *testing.T) {
	issues := decodeIssues(t, "groups: [unclosed\n")
	if len(issues) == 0 || issues[0].Code != "invalid_yaml" {
		t.Fatalf("want invalid_yaml, got %+v", issues)
	}
}

func TestAllUnsupportedStrategiesRejected(t *testing.T) {
	for _, strategy := range []string{"smart", "cost", "price", "speed", "latency", "quota", "budget", "cheapest", "concurrency", "availability", "balance"} {
		src := "groups:\n - id: g\n   routing: " + strategy + "\n   members: [a]\n"
		requireIssue(t, src, "groups[0].routing", "unsupported_strategy")
	}
}
