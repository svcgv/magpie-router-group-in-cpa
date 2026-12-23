package router

// Time-window, folder-key and rule-condition vectors follow Magpie v0.1.7162
// (Copyright yetone, MIT License) tests and behavior. See THIRD_PARTY_NOTICES.

import (
	"testing"
	"time"
)

func TestCondHoldsTable(t *testing.T) {
	base := Facts{
		Tokens: 5000, TokensKnown: true,
		Images:  true,
		Effort:  "high",
		Agent:   "Codex",
		Folder:  "/work/app/sub",
		At:      time.Date(2026, 12, 25, 23, 0, 0, 0, time.UTC),
		Message: "Please Refactor this module",
		System:  []string{"You are an assistant", "Follow RULES"},
		Last:    []string{"Refactor the parser"},
	}
	cases := []struct {
		name string
		cond Cond
		q    Facts
		want bool
	}{
		{"tokens gte equal", Cond{"tokens", "gte", "5000"}, base, true},
		{"tokens gt equal", Cond{"tokens", "gt", "5000"}, base, false},
		{"tokens lt", Cond{"tokens", "lt", "6000"}, base, true},
		{"tokens lte", Cond{"tokens", "lte", "4000"}, base, false},
		{"tokens unknown", Cond{"tokens", "lte", "99999"}, Facts{}, false},
		{"effort is high", Cond{"effort", "is", "high"}, base, true},
		{"effort is not high", Cond{"effort", "not", "high"}, base, false},
		{"effort is on", Cond{"effort", "is", "on"}, base, true},
		{"effort is off", Cond{"effort", "is", "off"}, base, false},
		{"effort off is off", Cond{"effort", "is", "off"}, Facts{Effort: "off"}, true},
		{"effort off not high", Cond{"effort", "not", "high"}, Facts{Effort: "off"}, true},
		{"effort on is level", Cond{"effort", "is", "high"}, Facts{Effort: "on"}, false},
		{"effort on is on", Cond{"effort", "is", "on"}, Facts{Effort: "on"}, true},
		{"effort gte high at high", Cond{"effort", "gte", "high"}, base, true},
		{"effort gte medium", Cond{"effort", "gte", "medium"}, base, true},
		{"effort gte max", Cond{"effort", "gte", "max"}, base, false},
		{"effort lte high", Cond{"effort", "lte", "high"}, base, true},
		{"effort lte low", Cond{"effort", "lte", "low"}, base, false},
		{"effort lte off unknown", Cond{"effort", "lte", "low"}, Facts{Effort: "off"}, true},
		{"effort unknown not off", Cond{"effort", "not", "off"}, Facts{}, false},
		{"agent is case fold", Cond{"agent", "is", "codex"}, base, true},
		{"agent is not codex", Cond{"agent", "not", "codex"}, base, false},
		{"agent unknown not codex", Cond{"agent", "not", "codex"}, Facts{}, false},
		{"message contains case fold", Cond{"message", "contains", "refactor"}, base, true},
		{"message excludes present", Cond{"message", "excludes", "refactor"}, base, false},
		{"message excludes absent", Cond{"message", "excludes", "deploy"}, base, true},
		{"message excludes no content", Cond{"message", "excludes", "deploy"}, Facts{}, false},
		{"system contains block", Cond{"system", "contains", "rules"}, base, true},
		{"system excludes block", Cond{"system", "excludes", "rules"}, base, false},
		{"system excludes no content", Cond{"system", "excludes", "rules"}, Facts{}, false},
		{"last starts", Cond{"last", "starts", "refactor"}, base, true},
		{"last starts no", Cond{"last", "starts", "parser"}, base, false},
		{"last matches", Cond{"last", "matches", "pars.r$"}, base, true},
		{"last matches case fold", Cond{"last", "matches", "^REFACTOR"}, base, true},
		{"last matches no content", Cond{"last", "matches", "x"}, Facts{}, false},
		{"last empty content excludes", Cond{"last", "excludes", "x"}, Facts{Last: []string{"  "}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cond.holds(tc.q); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestRuleBaseMatchesFieldsAndWhereAND(t *testing.T) {
	q := Facts{
		Tokens: 1200, TokensKnown: true,
		Images:  true,
		Effort:  "high",
		Agent:   "codex",
		Folder:  "/work/app/sub",
		At:      time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
		Message: "run the tests",
	}
	r := Rule{
		Tokens: 1000, Images: true, Effort: "medium",
		Agents:  []string{"codex", "claude"},
		Folders: []string{"/work"},
		Where: []Cond{
			{"tokens", "gte", "1000"},
			{"agent", "is", "codex"},
			{"message", "contains", "tests"},
		},
	}
	if !r.baseMatches(q) {
		t.Fatal("all fields should match")
	}
	r.Agents = []string{"claude"}
	if r.baseMatches(q) {
		t.Fatal("agents list should be OR and miss")
	}
	r.Agents = []string{"codex"}
	r.ExceptFolders = []string{"/work/app"}
	if r.baseMatches(q) {
		t.Fatal("exceptFolders should exclude")
	}
	r.ExceptFolders = []string{"/other"}
	if !r.baseMatches(q) {
		t.Fatal("exceptFolders unrelated should match")
	}
	r.Where = []Cond{{"tokens", "gte", "5000"}, {"message", "contains", "tests"}}
	if r.baseMatches(q) {
		t.Fatal("where conditions must be AND")
	}
	r = Rule{ExceptFolders: []string{"/work"}}
	if !r.baseMatches(Facts{}) {
		t.Fatal("unknown folder is outside exceptFolders")
	}
	if (Rule{Folders: []string{"/work"}}).baseMatches(Facts{}) {
		t.Fatal("unknown folder is in no folder")
	}
	if (Rule{Images: true}).baseMatches(Facts{}) {
		t.Fatal("images needs actual image")
	}
	if (Rule{Effort: "high"}).baseMatches(Facts{Effort: "medium"}) {
		t.Fatal("effort level should be >= requested")
	}
	if !(Rule{Effort: "on"}).baseMatches(Facts{Effort: "low"}) {
		t.Fatal("effort on should match named level")
	}
	if (Rule{Effort: "on"}).baseMatches(Facts{Effort: "off"}) {
		t.Fatal("effort on should not match off")
	}
}

func TestTimeWindowBoundariesShanghai(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	w := TimeWindow{From: "22:00", To: "08:00", Days: []string{"fri"}, Zone: "Asia/Shanghai"}
	at := func(day, hour, min int) time.Time {
		// day is December 2026 date: 25 Fri, 26 Sat, 27 Sun.
		return time.Date(2026, 12, day, hour, min, 0, 0, loc)
	}
	cases := []struct {
		name string
		t    time.Time
		want bool
	}{
		{"fri before start", at(25, 21, 59), false},
		{"fri at start", at(25, 22, 0), true},
		{"fri late", at(25, 23, 59), true},
		{"sat early", at(26, 7, 59), true},
		{"sat at end", at(26, 8, 0), false},
		{"sat evening not same start day", at(26, 21, 59), false},
		{"sat at start not fri", at(26, 22, 0), false},
		{"sun early not fri", at(27, 1, 0), false},
	}
	for _, tc := range cases {
		if got := w.Holds(tc.t); got != tc.want {
			t.Fatalf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
	if w.Holds(time.Time{}) {
		t.Fatal("zero time should not hold")
	}
	if (TimeWindow{From: "22:00", To: "08:00", Zone: "Mars/Base"}).Holds(at(25, 23, 0)) {
		t.Fatal("unknown zone should not hold")
	}
	allDay := TimeWindow{From: "09:00", To: "09:00", Days: []string{"fri"}, Zone: "Asia/Shanghai"}
	if !allDay.Holds(at(25, 3, 0)) || allDay.Holds(at(26, 3, 0)) {
		t.Fatal("from==to should be all day on listed days")
	}
	daytime := TimeWindow{From: "09:00", To: "18:00", Days: []string{"mon", "tue", "wed", "thu", "fri"}, Zone: "Asia/Shanghai"}
	if !daytime.Holds(at(25, 9, 0)) || daytime.Holds(at(25, 18, 0)) {
		t.Fatal("daytime boundaries wrong")
	}
	local := TimeWindow{From: "09:00", To: "18:00"}
	lt := time.Date(2026, 12, 25, 10, 0, 0, 0, time.Local)
	if !local.Holds(lt) {
		t.Fatal("empty zone should use server local time")
	}
}

func TestFolderKeyAndUnder(t *testing.T) {
	cases := []struct {
		folder, root string
		want         bool
	}{
		{"/a/b", "/a", true},
		{"/a/b/c", "/a", true},
		{"/ab/c", "/a", false},
		{"/a", "/a/b", false},
		{"/a/./b/../c/", "/a/c", true},
		{"/anything", "/", true},
		{"", "/a", false},
		{"~/work/sub", "~/work", true},
		{"~/workshop", "~/work", false},
		{"/Users/me/work", "~/work", false},
		{"C:\\Work\\App", "C:\\Work", true},
		{"/mnt/c/work/app", "C:\\Work", true},
		{"C:\\WORK\\app\\", "/mnt/c/work", true},
		{"\\\\wsl$\\Ubuntu\\home\\me\\x", "\\\\wsl$\\Ubuntu\\home\\me", true},
		{"/home/me/x", "\\\\wsl$\\Ubuntu\\home\\me", true},
	}
	for _, tc := range cases {
		if got := FolderUnder(tc.folder, tc.root); got != tc.want {
			t.Fatalf("FolderUnder(%q,%q)=%v want %v", tc.folder, tc.root, got, tc.want)
		}
	}
	if folderKey("/a/b") != "/a/b" || folderKey("C:\\Work") != "/mnt/c/work" || folderKey("/mnt/C/Work") != "/mnt/c/work" {
		t.Fatalf("keys wrong: %q %q %q", folderKey("/a/b"), folderKey("C:\\Work"), folderKey("/mnt/C/Work"))
	}
	for _, ok := range []string{"/work", "~/work", "C:\\work", "\\\\wsl$\\Ubuntu\\home"} {
		if c, good := cleanFolderInput(ok); !good || c == "" {
			t.Fatalf("valid folder rejected: %q", ok)
		}
	}
	for _, bad := range []string{"work", "", "  "} {
		if _, good := cleanFolderInput(bad); good {
			t.Fatalf("invalid folder accepted: %q", bad)
		}
	}
}

func TestPauseRules(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	r := Rule{
		Pause: true, Use: "a",
		Time:   &TimeWindow{From: "22:00", To: "08:00", Days: []string{"fri"}, Zone: "Asia/Shanghai"},
		Agents: []string{"codex"},
	}
	q := Facts{At: time.Date(2026, 12, 25, 23, 0, 0, 0, loc), Agent: "Codex"}
	if !r.pauses(q) {
		t.Fatal("pause should hold")
	}
	q.Agent = "claude"
	if r.pauses(q) {
		t.Fatal("pause should not hold for other agent")
	}
	q.Agent = ""
	if r.pauses(q) {
		t.Fatal("pause should not hold for unknown agent")
	}
	r2 := Rule{Pause: true, Use: "a", Where: []Cond{{"agent", "is", "codex"}}}
	if !r2.pauses(Facts{Agent: "codex"}) || r2.pauses(Facts{}) {
		t.Fatal("where agent pause wrong")
	}
	r3 := Rule{Pause: true, Use: "a", ExceptFolders: []string{"/big"}}
	if !r3.pauses(Facts{Folder: ""}) {
		t.Fatal("unknown folder is outside exceptFolders for pause")
	}
	if r3.pauses(Facts{Folder: "/big/task"}) {
		t.Fatal("folder inside exceptFolders should not pause")
	}
}

func TestEligibleIntentsCutoffAndDedup(t *testing.T) {
	g := Group{Rules: []Rule{
		{Intent: "Easy", Use: "a", Images: true},
		{Intent: "hard", Use: "b"},
		{Intent: "easy", Use: "c"},
		{Use: "d"},
		{Intent: "later", Use: "e"},
	}}
	q := Facts{Images: true, Agent: "codex"}
	got := eligibleIntents(&g, q)
	if len(got) != 2 || got[0] != "Easy" || got[1] != "hard" {
		t.Fatalf("unexpected intents %v", got)
	}
	// Without images, first rule fails; hard/easy are eligible, then cutoff at the
	// directly matching non-intent rule stops before "later".
	q.Images = false
	got = eligibleIntents(&g, q)
	if len(got) != 2 || got[0] != "hard" || got[1] != "easy" {
		t.Fatalf("unexpected intents %v", got)
	}
	q.Agent = "claude"
	got = eligibleIntents(&g, q)
	if len(got) != 2 || got[0] != "hard" || got[1] != "easy" {
		t.Fatalf("unexpected intents %v", got)
	}
}

func TestRuleTimeCondition(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Shanghai")
	r := Rule{
		Time: &TimeWindow{From: "09:00", To: "18:00", Days: []string{"fri"}, Zone: "Asia/Shanghai"},
		Use:  "a",
	}
	q := Facts{At: time.Date(2026, 12, 25, 10, 0, 0, 0, loc)}
	if !r.baseMatches(q) {
		t.Fatal("rule time condition should hold")
	}
	q.At = time.Date(2026, 12, 25, 18, 0, 0, 0, loc)
	if r.baseMatches(q) {
		t.Fatal("rule time condition should end at To")
	}
	if r.baseMatches(Facts{}) {
		t.Fatal("zero time should not match time condition")
	}
}
