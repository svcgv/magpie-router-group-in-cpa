package main

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestAccountUnavailableCandidateSkipsWithoutUnbinding(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: main",
		"    routing: order",
		"    members:",
		"      - model: a",
		"        provider: mock",
		"        auth_id: id-a",
		"      - model: b",
		"        provider: mock",
		"        auth_id: id-b",
	}, "\n"))
	h := &fakeHost{answers: map[string]string{"b": "ok"}}
	h.errors = map[string]error{"a": pluginabi.NewError("account_unavailable", "no available account")}
	req := testExecRequest("group/main", `{"messages":[{"role":"user","content":"hi"}]}`, nil, nil)
	if _, err := executeNonStream(h, snap, req); err != nil {
		t.Fatalf("execute: %v", err)
	}
	calls := h.execCallsSnapshot()
	if len(calls) != 2 || calls[0].Model != "a" || calls[0].AuthID != "id-a" || calls[1].Model != "b" || calls[1].AuthID != "id-b" {
		t.Fatalf("candidate unavailable fallback=%+v", calls)
	}
}

func TestDailyCreditLimitHostErrorFallsBack(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: main",
		"    routing: order",
		"    members: [a, b]",
	}, "\n"))
	h := &fakeHost{
		answers: map[string]string{"b": "official"},
		errors: map[string]error{
			"a": errors.New("host_call_failed: daily_credit_limit: 账号今日积分额度已用完或正在核对扣费"),
		},
	}
	req := testExecRequest("group/main", `{"messages":[{"role":"user","content":"hi"}]}`, nil, nil)
	resp, err := executeNonStream(h, snap, req)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(string(resp.Payload), "official") {
		t.Fatalf("payload=%s", resp.Payload)
	}
	calls := h.execCallsSnapshot()
	if len(calls) != 2 || calls[0].Model != "a" || calls[1].Model != "b" {
		t.Fatalf("quota-exhausted candidate fallback=%+v", calls)
	}
	ev := recentEvents()[0]
	if ev.Status != "success" || ev.Model != "b" || !ev.Fallback {
		t.Fatalf("event=%+v", ev)
	}
}

func TestStrictAccountUnavailableDoesNotFallback(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: strictg",
		"    routing: rotate",
		"    affinity: strict",
		"    accounts:",
		"      - mock/id-a",
		"      - mock/id-b",
		"    members:",
		"      - model: a",
		"        provider: mock",
		"      - model: b",
		"        provider: mock",
	}, "\n"))
	meta := map[string]any{pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "sess-acc-unavail"}
	h := &fakeHost{}
	h.errors = map[string]error{"a": pluginabi.NewError("account_unavailable", "no available account")}
	req := testExecRequest("group/strictg", `{"messages":[{"role":"user","content":"hi"}]}`, meta, nil)
	_, err := executeNonStream(h, snap, req)
	if routeErrorCode(err) != "strict_upstream_failed" {
		t.Fatalf("strict account unavailable code=%s err=%v", routeErrorCode(err), err)
	}
	calls := h.execCallsSnapshot()
	if len(calls) != 1 || calls[0].Model != "a" || calls[0].AuthID != "id-a" {
		t.Fatalf("strict fell back after account unavailable: %+v", calls)
	}
	domain := strictDomain("client-a", "sess-acc-unavail", []string{"group/strictg"})
	if _, ok := strictState.lookup(domain); ok {
		t.Fatal("failed strict request committed a binding")
	}
}

func TestStaleGenerationStrictCommitDoesNotWriteBinding(t *testing.T) {
	isolatePluginState(t)
	snap1 := mustSnapshot(t, strictConfigYAML(""))
	meta := map[string]any{pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "sess-stale-gen"}
	body := `{"messages":[{"role":"user","content":"hi"}]}`
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	h := &fakeHost{}
	h.executeFn = func(req hostRequest) (pluginapi.HostModelExecutionResponse, error) {
		once.Do(func() {
			close(started)
			<-release
		})
		return pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(`{"choices":[{"message":{"content":"ok"}}]}`)}, nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := executeNonStream(h, snap1, testExecRequest("group/strictg", body, meta, nil))
		done <- err
	}()
	<-started
	// Replace the runtime snapshot while the old-generation request is in flight.
	if _, err := applySnapshot([]byte(strings.Join([]string{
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
	}, "\n"))); err != nil {
		t.Fatalf("apply new snapshot: %v", err)
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("old-generation request should finish legally: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stale strict request did not finish")
	}
	domain := strictDomain("client-a", "sess-stale-gen", []string{"group/strictg"})
	if _, ok := strictState.lookup(domain); ok {
		t.Fatal("stale generation wrote a strict binding invalid in current tree")
	}
}

func TestExecuteAppliesEffortMappingAndPreservesUnknownCapability(t *testing.T) {
	isolatePluginState(t)
	yaml := strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: main",
		"    routing: order",
		"    members:",
		"      - model: m",
		"        provider: mock",
		"    rules:",
		"      - agents: [codex]",
		"        use: m",
		"        useEffort: high",
	}, "\n")
	snap := mustSnapshot(t, yaml)
	body := `{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"low"}`
	meta := map[string]any{"agent": "codex"}
	h := &fakeHost{catalog: pluginapi.HostModelCatalogResponse{Models: []pluginapi.HostModelCatalogEntry{{
		ID: "m", Providers: []string{"mock"}, Thinking: &pluginapi.HostModelCatalogThinking{Levels: []string{"low", "high"}},
	}}}}
	if _, err := executeNonStream(h, snap, testExecRequest("group/main", body, meta, nil)); err != nil {
		t.Fatalf("execute with effort mapping: %v", err)
	}
	calls := h.execCallsSnapshot()
	if len(calls) != 1 || !bodyContains(calls[0].Body, `"reasoning_effort":"high"`) {
		t.Fatalf("mapped effort not applied: %+v body=%s", calls, calls[0].Body)
	}

	hUnknown := &fakeHost{catalog: pluginapi.HostModelCatalogResponse{Models: []pluginapi.HostModelCatalogEntry{{
		ID: "m", Providers: []string{"mock"},
	}}}}
	if _, err := executeNonStream(hUnknown, snap, testExecRequest("group/main", body, meta, nil)); err != nil {
		t.Fatalf("execute without known capability: %v", err)
	}
	unknownCalls := hUnknown.execCallsSnapshot()
	if len(unknownCalls) != 1 || !bodyContains(unknownCalls[0].Body, `"reasoning_effort":"low"`) || bodyContains(unknownCalls[0].Body, `"reasoning_effort":"high"`) {
		t.Fatalf("unknown capability must preserve original request: %s", unknownCalls[0].Body)
	}
}
