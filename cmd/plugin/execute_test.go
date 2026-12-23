package main

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestExecuteNonStreamUsesLazyPlanAndClassification(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: main",
		"    routing: order",
		"    members: [a, b]",
		"    classifier: judge",
		"    rules:",
		"      - intent: easy",
		"        use: a",
		"      - intent: hard",
		"        use: b",
	}, "\n"))
	h := &fakeHost{answers: map[string]string{"judge": "2"}}
	req := testExecRequest("group/main", `{"messages":[{"role":"user","content":"hard task"}]}`, nil, nil)
	resp, err := executeNonStream(h, snap, req)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(h.execCalls) != 2 || h.execCalls[0].Model != "judge" || h.execCalls[1].Model != "b" {
		t.Fatalf("exec calls=%+v", h.execCalls)
	}
	if len(resp.Payload) == 0 {
		t.Fatal("empty response payload")
	}
	evs := recentEvents()
	if len(evs) != 1 || evs[0].Status != "success" || evs[0].Model != "b" || evs[0].Intent != "hard" || evs[0].Reason != "rule_use" {
		t.Fatalf("events=%+v", evs)
	}
}

func TestExecuteNonStreamRetriesWhitelistOnly(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: main",
		"    routing: order",
		"    members: [a, b, c]",
	}, "\n"))
	h := &fakeHost{statuses: map[string]int{"a": 503, "b": 503}}
	req := testExecRequest("group/main", `{"messages":[{"role":"user","content":"hi"}]}`, nil, nil)
	if _, err := executeNonStream(h, snap, req); err != nil {
		t.Fatalf("expected fallback success: %v", err)
	}
	if len(h.execCalls) != 3 || h.execCalls[0].Model != "a" || h.execCalls[1].Model != "b" || h.execCalls[2].Model != "c" {
		t.Fatalf("calls=%+v", h.execCalls)
	}
	if ev := recentEvents()[0]; ev.Status != "success" || ev.Model != "c" || !ev.Fallback {
		t.Fatalf("event=%+v", ev)
	}

	isolatePluginState(t)
	h2 := &fakeHost{statuses: map[string]int{"a": 400}}
	_, err := executeNonStream(h2, snap, req)
	if routeErrorCode(err) != "upstream_error" {
		t.Fatalf("error=%v code=%s", err, routeErrorCode(err))
	}
	if len(h2.execCalls) != 1 || h2.execCalls[0].Model != "a" {
		t.Fatalf("non-retryable status must not fall back: %+v", h2.execCalls)
	}
}

func strictConfigYAML(secondMember string) string {
	lines := []string{
		"enabled: true",
		"groups:",
		"  - id: strictg",
		"    routing: rotate",
		"    affinity: strict",
		"    accounts:",
		"      - mock/id-a",
		"    members:",
	}
	if secondMember != "" {
		lines = append(lines,
			"      - model: m",
			"        provider: mock",
			"      - model: "+secondMember,
			"        provider: mock",
		)
	} else {
		lines = append(lines,
			"      - model: m",
			"        provider: mock",
		)
	}
	return strings.Join(lines, "\n")
}

func TestStrictBindingCommitsAndNeverFallsBack(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strictConfigYAML("other"))
	meta := map[string]any{pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "sess-1"}
	h := &fakeHost{answers: map[string]string{"m": "ok", "other": "ok"}}
	req := testExecRequest("group/strictg", `{"messages":[{"role":"user","content":"hi"}]}`, meta, nil)
	if _, err := executeNonStream(h, snap, req); err != nil {
		t.Fatalf("first strict execute: %v", err)
	}
	if len(h.execCalls) != 1 || h.execCalls[0].Model != "m" || h.execCalls[0].Provider != "mock" || h.execCalls[0].AuthID != "id-a" {
		t.Fatalf("first strict call=%+v", h.execCalls)
	}
	if _, err := executeNonStream(h, snap, req); err != nil {
		t.Fatalf("second strict execute: %v", err)
	}
	for i, c := range h.execCalls {
		if c.Model != "m" || c.Provider != "mock" || c.AuthID != "id-a" {
			t.Fatalf("call %d broke strict binding: %+v", i, c)
		}
	}
	if len(h.execCalls) != 2 {
		t.Fatalf("binding rolled strategy: %+v", h.execCalls)
	}
	h.mu.Lock()
	h.statuses = map[string]int{"m": 503}
	h.mu.Unlock()
	_, err := executeNonStream(h, snap, req)
	if routeErrorCode(err) != "strict_upstream_failed" {
		t.Fatalf("strict upstream failure code=%s err=%v", routeErrorCode(err), err)
	}
	if len(h.execCalls) != 3 {
		t.Fatalf("strict failure fell back to sibling: %+v", h.execCalls)
	}
	for i, c := range h.execCalls {
		if c.Model != "m" || c.AuthID != "id-a" {
			t.Fatalf("call %d changed binding on failure: %+v", i, c)
		}
	}
	// Binding survives the failed upstream attempt and is still used.
	h.mu.Lock()
	h.statuses = nil
	h.mu.Unlock()
	if _, err := executeNonStream(h, snap, req); err != nil {
		t.Fatalf("strict execute after transient failure: %v", err)
	}
	if len(h.execCalls) != 4 || h.execCalls[3].Model != "m" || h.execCalls[3].AuthID != "id-a" {
		t.Fatalf("binding lost after transient failure: %+v", h.execCalls)
	}
}

func TestStrictRequiresIdentityAndExactAccount(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strictConfigYAML(""))
	body := `{"messages":[{"role":"user","content":"hi"}]}`
	h := &fakeHost{answers: map[string]string{"m": "ok"}}
	reqNoID := testExecRequest("group/strictg", body, nil, nil)
	if _, err := executeNonStream(h, snap, reqNoID); routeErrorCode(err) != "strict_session_required" {
		t.Fatalf("missing identity code=%s err=%v", routeErrorCode(err), err)
	}
	if len(h.execCalls) != 0 {
		t.Fatalf("strict missing identity executed: %+v", h.execCalls)
	}
	// Remove the account restriction so the candidate is unbound.
	unbound := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: strictg",
		"    routing: order",
		"    affinity: strict",
		"    members: [m]",
	}, "\n"))
	meta := map[string]any{pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "sess-2"}
	req := testExecRequest("group/strictg", body, meta, nil)
	if _, err := executeNonStream(h, unbound, req); routeErrorCode(err) != "strict_account_required" {
		t.Fatalf("unbound strict code=%s err=%v", routeErrorCode(err), err)
	}
	if len(h.execCalls) != 0 {
		t.Fatalf("unbound strict executed: %+v", h.execCalls)
	}
}

func TestStrictTargetInvalidAfterConfigUpdate(t *testing.T) {
	isolatePluginState(t)
	snap1 := mustSnapshot(t, strictConfigYAML(""))
	meta := map[string]any{pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "sess-3"}
	body := `{"messages":[{"role":"user","content":"hi"}]}`
	h := &fakeHost{answers: map[string]string{"m": "ok"}}
	req := testExecRequest("group/strictg", body, meta, nil)
	if _, err := executeNonStream(h, snap1, req); err != nil {
		t.Fatalf("initial strict: %v", err)
	}
	snap2 := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: strictg",
		"    routing: order",
		"    affinity: strict",
		"    accounts:",
		"      - mock/id-a",
		"    members:",
		"      - model: other",
		"        provider: mock",
	}, "\n"))
	before := len(h.execCalls)
	if _, err := executeNonStream(h, snap2, req); routeErrorCode(err) != "strict_target_unavailable" {
		t.Fatalf("updated strict code=%s err=%v", routeErrorCode(err), err)
	}
	if len(h.execCalls) != before {
		t.Fatalf("invalid strict target was executed: %+v", h.execCalls)
	}
}

func TestStrictConcurrentFirstRequestElectsOneLeader(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strictConfigYAML("other"))
	meta := map[string]any{pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "sess-concurrent"}
	body := `{"messages":[{"role":"user","content":"hi"}]}`
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	h := &fakeHost{}
	h.executeFn = func(req hostRequest) (pluginapi.HostModelExecutionResponse, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(`{"choices":[{"message":{"content":"ok"}}]}`)}, nil
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = executeNonStream(h, snap, testExecRequest("group/strictg", body, meta, nil))
		}(i)
	}
	<-started
	close(release)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("request %d error: %v", i, err)
		}
	}
	if len(h.execCalls) != 2 {
		t.Fatalf("calls=%+v", h.execCalls)
	}
	for _, c := range h.execCalls {
		if c.Model != "m" || c.AuthID != "id-a" {
			t.Fatalf("concurrent strict requests selected different targets: %+v", h.execCalls)
		}
	}
}

func TestNestedStrictBranchLocksAndPropagatesFailure(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: root",
		"    routing: order",
		"    members:",
		"      - group: sub1",
		"      - group: sub2",
		"  - id: sub1",
		"    routing: rotate",
		"    affinity: strict",
		"    accounts:",
		"      - mock/id-a",
		"    members:",
		"      - model: m",
		"        provider: mock",
		"      - model: n",
		"        provider: mock",
		"  - id: sub2",
		"    routing: order",
		"    members:",
		"      - model: other",
		"        provider: mock",
	}, "\n"))
	meta := map[string]any{pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "sess-nested"}
	body := `{"messages":[{"role":"user","content":"hi"}]}`
	h := &fakeHost{answers: map[string]string{"m": "ok", "n": "ok", "other": "ok"}}
	req := testExecRequest("group/root", body, meta, nil)
	if _, err := executeNonStream(h, snap, req); err != nil {
		t.Fatalf("first nested strict: %v", err)
	}
	if len(h.execCalls) != 1 || h.execCalls[0].Model != "m" {
		t.Fatalf("first nested call=%+v", h.execCalls)
	}
	if _, err := executeNonStream(h, snap, req); err != nil {
		t.Fatalf("second nested strict: %v", err)
	}
	if len(h.execCalls) != 2 || h.execCalls[1].Model != "m" {
		t.Fatalf("nested strict did not keep m: %+v", h.execCalls)
	}
	h.mu.Lock()
	h.statuses = map[string]int{"m": 503}
	h.mu.Unlock()
	_, err := executeNonStream(h, snap, req)
	if routeErrorCode(err) != "strict_upstream_failed" {
		t.Fatalf("nested strict failure code=%s err=%v", routeErrorCode(err), err)
	}
	if len(h.execCalls) != 3 {
		t.Fatalf("nested strict fell back through sibling root branch: %+v", h.execCalls)
	}
	for _, c := range h.execCalls {
		if c.Model == "other" || c.Model == "n" {
			t.Fatalf("unexpected fallback target executed: %+v", h.execCalls)
		}
	}
}

func TestExecuteEventsDoNotLeakUpstreamOrAccounts(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: main",
		"    routing: order",
		"    accounts:",
		"      - mock/id-secret",
		"    members:",
		"      - model: m",
		"        provider: mock",
	}, "\n"))
	h := &fakeHost{statuses: map[string]int{"m": 503}}
	meta := map[string]any{pluginapi.CallerScopeMetadataKey: "client-a"}
	req := testExecRequest("group/main", `{"messages":[{"role":"user","content":"SECRET PROMPT"}]}`, meta, nil)
	_, err := executeNonStream(h, snap, req)
	if err == nil {
		t.Fatal("expected failure")
	}
	raw, _ := json.Marshal(recentEvents())
	for _, forbidden := range []string{"SECRET PROMPT", "upstream error body", "id-secret"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("event leaked %q: %s", forbidden, raw)
		}
	}
}
