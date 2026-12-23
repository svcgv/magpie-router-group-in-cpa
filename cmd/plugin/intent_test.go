package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
)

func TestClassifyIntentFallback(t *testing.T) {
	isolatePluginState(t)
	h := &fakeHost{answer: "2", errors: map[string]error{"bad": fmt.Errorf("failed")}}
	g := router.Group{Classifier: "bad", ClassifierMore: []string{"judge"}, Rules: []router.Rule{{Intent: "easy", Use: "a"}, {Intent: "hard", Use: "b"}}}
	body, _ := json.Marshal(map[string]any{"messages": []any{map[string]any{"role": "user", "content": "write tests"}}})
	got := classifyIntent(h, execRequest{ExecutorRequest: pluginapi.ExecutorRequest{OriginalRequest: body}}, g, nil)
	if got != "hard" || len(h.calls) != 2 {
		t.Fatalf("got %q calls %v", got, h.calls)
	}
}

func TestLastUserTextSupportsProtocols(t *testing.T) {
	for _, c := range []struct{ body, want string }{
		{`{"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"x"}]}`, "hello"},
		{`{"input":[{"role":"user","content":[{"type":"input_text","text":"task"}]}]}`, "task"},
		{`{"contents":[{"role":"user","parts":[{"text":"gemini"}]}]}`, "gemini"},
		{`{"messages":[{"role":"user","content":[{"type":"tool_result","content":"ignore"}]}]}`, ""},
	} {
		if got := lastUserText([]byte(c.body)); got != c.want {
			t.Fatalf("got %q want %q", got, c.want)
		}
	}
}

func TestIntentCacheKeepsToolRoundsAndSeparatesCallers(t *testing.T) {
	isolatePluginState(t)
	h := &fakeHost{answer: "1"}
	g := router.Group{ID: "cache", Classifier: "judge", Rules: []router.Rule{{Intent: "task", Use: "a"}}}
	body2 := `{"messages":[{"role":"user","content":"earlier"},{"role":"assistant","content":"ok"},{"role":"user","content":"hello"}]}`
	body2Tool := `{"messages":[{"role":"user","content":"earlier"},{"role":"assistant","content":"ok"},{"role":"user","content":"hello"},{"role":"assistant","content":null},{"role":"user","content":[{"type":"tool_result","content":"result"}]}]}`
	body3 := `{"messages":[{"role":"user","content":"earlier"},{"role":"assistant","content":"ok"},{"role":"user","content":"hello"},{"role":"assistant","content":"done"},{"role":"user","content":"hello"}]}`
	req := execRequest{ExecutorRequest: pluginapi.ExecutorRequest{Metadata: map[string]any{
		pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "session-1",
	}, OriginalRequest: []byte(body2)}}
	if got := classifyIntent(h, req, g, nil); got != "task" {
		t.Fatalf("first classification = %q", got)
	}
	if len(h.calls) != 1 {
		t.Fatalf("first classification calls = %v", h.calls)
	}
	req.OriginalRequest = []byte(body2Tool)
	classifyIntent(h, req, g, nil)
	if len(h.calls) != 1 {
		t.Fatalf("tool continuation repeated classifier: %v", h.calls)
	}
	req.OriginalRequest = []byte(body3)
	classifyIntent(h, req, g, nil)
	if len(h.calls) != 2 {
		t.Fatalf("new turn with same text must reclassify: %v", h.calls)
	}
	req.Metadata = map[string]any{pluginapi.CallerScopeMetadataKey: "client-b", "execution_session_id": "session-1"}
	req.OriginalRequest = []byte(body2)
	classifyIntent(h, req, g, nil)
	if len(h.calls) != 3 {
		t.Fatalf("caller scope not isolated: %v", h.calls)
	}
}

func TestClassifierCanUseAGroupWithFallback(t *testing.T) {
	isolatePluginState(t)
	e, err := router.New(router.Config{Groups: []router.Group{
		{ID: "judges", Routing: "order", Members: []router.Member{{Model: "bad"}, {Model: "judge"}}},
		{ID: "main", Classifier: "group/judges", Members: []router.Member{{Model: "cheap"}, {Model: "strong"}}, Rules: []router.Rule{{Intent: "easy", Use: "cheap"}, {Intent: "hard", Use: "strong"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHost{answer: "2", errors: map[string]error{"bad": fmt.Errorf("failed")}}
	g, _ := e.Group("group/main")
	req := execRequest{ExecutorRequest: pluginapi.ExecutorRequest{OriginalRequest: []byte(`{"messages":[{"role":"user","content":"task"}]}`)}}
	if got := classifyIntent(h, req, g, e); got != "hard" || len(h.calls) != 2 || h.calls[0] != "bad" || h.calls[1] != "judge" {
		t.Fatalf("intent %q calls %v", got, h.calls)
	}
}

func TestClassifierFailureKeepsPreviousIntent(t *testing.T) {
	isolatePluginState(t)
	h := &fakeHost{answer: "2"}
	g := router.Group{ID: "previous", Classifier: "judge", Rules: []router.Rule{{Intent: "easy", Use: "a"}, {Intent: "hard", Use: "b"}}}
	req := execRequest{ExecutorRequest: pluginapi.ExecutorRequest{
		Metadata:        map[string]any{pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "session-1"},
		OriginalRequest: []byte(`{"messages":[{"role":"user","content":"earlier"},{"role":"assistant","content":"ok"},{"role":"user","content":"complex task"}]}`),
	}}
	if got := classifyIntent(h, req, g, nil); got != "hard" {
		t.Fatalf("first = %q", got)
	}
	h.mu.Lock()
	h.answers = map[string]string{"judge": "not a number"}
	h.mu.Unlock()
	req.OriginalRequest = []byte(`{"messages":[{"role":"user","content":"earlier"},{"role":"assistant","content":"ok"},{"role":"user","content":"complex task"},{"role":"assistant","content":"done"},{"role":"user","content":"continue"}]}`)
	if got := classifyIntent(h, req, g, nil); got != "hard" {
		t.Fatalf("expected prior intent, got %q", got)
	}
}

func TestClassifierZeroIsExplicitNoMatch(t *testing.T) {
	isolatePluginState(t)
	h := &fakeHost{answers: map[string]string{"judge": "2", "backup": "2"}}
	g := router.Group{ID: "zero", Classifier: "judge", ClassifierMore: []string{"backup"}, Rules: []router.Rule{{Intent: "easy", Use: "a"}, {Intent: "hard", Use: "b"}}}
	meta := map[string]any{pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "session-1"}
	req := execRequest{ExecutorRequest: pluginapi.ExecutorRequest{
		Metadata:        meta,
		OriginalRequest: []byte(`{"messages":[{"role":"user","content":"earlier"},{"role":"assistant","content":"ok"},{"role":"user","content":"complex task"}]}`),
	}}
	if got := classifyIntent(h, req, g, nil); got != "hard" {
		t.Fatalf("first = %q", got)
	}
	h.mu.Lock()
	h.answers["judge"] = "0"
	h.mu.Unlock()
	req.OriginalRequest = []byte(`{"messages":[{"role":"user","content":"earlier"},{"role":"assistant","content":"ok"},{"role":"user","content":"complex task"},{"role":"assistant","content":"done"},{"role":"user","content":"just continue"}]}`)
	if got := classifyIntent(h, req, g, nil); got != "" {
		t.Fatalf("explicit 0 must not inherit prior or try backup, got %q calls %v", got, h.calls)
	}
	if len(h.calls) != 2 {
		t.Fatalf("unexpected backup/extra classifier calls: %v", h.calls)
	}
}

func TestClassifierGroupPrimaryFailureExpandsNextGroup(t *testing.T) {
	isolatePluginState(t)
	e, err := router.New(router.Config{Groups: []router.Group{
		{ID: "primary", Routing: "order", Members: []router.Member{{Model: "bad"}}},
		{ID: "backup", Routing: "order", Members: []router.Member{{Model: "judge"}}},
		{ID: "main", Classifier: "group/primary", ClassifierMore: []string{"group/backup"}, Members: []router.Member{{Model: "a"}, {Model: "b"}}, Rules: []router.Rule{{Intent: "easy", Use: "a"}, {Intent: "hard", Use: "b"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHost{answer: "2", errors: map[string]error{"bad": fmt.Errorf("failed")}}
	g, _ := e.Group("group/main")
	req := execRequest{ExecutorRequest: pluginapi.ExecutorRequest{OriginalRequest: []byte(`{"messages":[{"role":"user","content":"hard task"}]}`)}}
	if got := classifyIntent(h, req, g, e); got != "hard" || len(h.calls) != 2 || h.calls[0] != "bad" || h.calls[1] != "judge" {
		t.Fatalf("intent=%q calls=%v", got, h.calls)
	}
}

func TestClassifierInternalGroupDoesNotReclassify(t *testing.T) {
	isolatePluginState(t)
	e, err := router.New(router.Config{Groups: []router.Group{
		{ID: "judges", Routing: "order", Classifier: "recursiveJudge", Members: []router.Member{{Model: "bad"}, {Model: "judge"}}, Rules: []router.Rule{{Intent: "foo", Use: "judge"}}},
		{ID: "main", Classifier: "group/judges", Members: []router.Member{{Model: "a"}, {Model: "b"}}, Rules: []router.Rule{{Intent: "easy", Use: "a"}, {Intent: "hard", Use: "b"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHost{answer: "2", errors: map[string]error{"bad": fmt.Errorf("failed")}}
	g, _ := e.Group("group/main")
	req := execRequest{ExecutorRequest: pluginapi.ExecutorRequest{OriginalRequest: []byte(`{"messages":[{"role":"user","content":"hard task"}]}`)}}
	if got := classifyIntent(h, req, g, e); got != "hard" {
		t.Fatalf("intent=%q", got)
	}
	for _, m := range h.calls {
		if m == "recursiveJudge" {
			t.Fatalf("classifier group recursively classified itself: %v", h.calls)
		}
	}
	if len(h.calls) != 2 || h.calls[0] != "bad" || h.calls[1] != "judge" {
		t.Fatalf("calls=%v", h.calls)
	}
}

func TestClassifierExactAccountFromRestriction(t *testing.T) {
	isolatePluginState(t)
	h := &fakeHost{
		answer:  "1",
		catalog: pluginapi.HostModelCatalogResponse{Models: []pluginapi.HostModelCatalogEntry{{ID: "judge", Providers: []string{"mock"}}}},
	}
	e, err := router.New(router.Config{Groups: []router.Group{
		{ID: "main", Accounts: []string{"mock/id-a"}, Classifier: "judge", Members: []router.Member{{Model: "judge", Provider: "mock", AuthID: "id-a"}}, Rules: []router.Rule{{Intent: "easy", Use: "judge"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	g, _ := e.Group("group/main")
	req := execRequest{ExecutorRequest: pluginapi.ExecutorRequest{OriginalRequest: []byte(`{"messages":[{"role":"user","content":"easy"}]}`)}}
	if got := classifyIntent(h, req, g, e); got != "easy" {
		t.Fatalf("intent=%q calls=%v", got, h.calls)
	}
	if len(h.execCalls) != 1 || h.execCalls[0].Provider != "mock" || h.execCalls[0].AuthID != "id-a" {
		t.Fatalf("exact classifier account not used: %+v", h.execCalls)
	}
}

func TestIntentAndEffortIndependent(t *testing.T) {
	isolatePluginState(t)
	h := &fakeHost{}
	h.executeFn = func(req hostRequest) (pluginapi.HostModelExecutionResponse, error) {
		body := string(req.Body)
		content := "1"
		if strings.Contains(body, "Levels:") {
			content = "nope"
		}
		return pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(fmt.Sprintf(`{"choices":[{"message":{"content":%q}}]}`, content))}, nil
	}
	e, err := router.New(router.Config{Groups: []router.Group{
		{ID: "main", Classifier: "judge", Members: []router.Member{{Model: "a"}, {Model: "b"}}, Rules: []router.Rule{{Intent: "easy", Use: "a"}, {Intent: "hard", Use: "b"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	g, _ := e.Group("group/main")
	req := execRequest{ExecutorRequest: pluginapi.ExecutorRequest{OriginalRequest: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}}
	facts := FactsFromRequest(req)
	res := runClassification(ClassifyInput{
		Group: g, Ref: "group/main", Path: []string{"group/main"},
		EligibleIntents: []string{"easy", "hard"}, NeedEffort: true,
		RuleContext: ClassifyRuleContext{Host: h, Request: req, Engine: e, Facts: facts, Budget: newClassifyBudget(8)},
	})
	if res.Intent != "easy" || res.IntentUnresolved {
		t.Fatalf("intent not preserved: %+v", res)
	}
	if !res.EffortUnresolved || res.Effort != "" {
		t.Fatalf("effort should be unresolved: %+v", res)
	}
}

func TestClassifierBudgetStopsFurtherCalls(t *testing.T) {
	isolatePluginState(t)
	h := &fakeHost{answer: "1", errors: map[string]error{"bad": fmt.Errorf("failed"), "bad2": fmt.Errorf("failed")}}
	e, err := router.New(router.Config{Groups: []router.Group{
		{ID: "main", Classifier: "bad", ClassifierMore: []string{"bad2", "judge"}, Members: []router.Member{{Model: "a"}}, Rules: []router.Rule{{Intent: "easy", Use: "a"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	g, _ := e.Group("group/main")
	req := execRequest{ExecutorRequest: pluginapi.ExecutorRequest{OriginalRequest: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}}
	facts := FactsFromRequest(req)
	res := runClassification(ClassifyInput{
		Group: g, Ref: "group/main", Path: []string{"group/main"},
		EligibleIntents: []string{"easy"}, NeedEffort: true,
		RuleContext: ClassifyRuleContext{Host: h, Request: req, Engine: e, Facts: facts, Budget: newClassifyBudget(2)},
	})
	if res.IntentUnresolved != true || !res.EffortUnresolved {
		t.Fatalf("budget exhaustion should leave both unresolved: %+v", res)
	}
	if len(h.execCalls) != 2 {
		t.Fatalf("budget limit not enforced, calls=%+v", h.execCalls)
	}
}
