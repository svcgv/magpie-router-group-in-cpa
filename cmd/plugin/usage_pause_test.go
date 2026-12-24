package main

import (
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
)

func recordCompletedUsage(snap *runtimeSnapshot, provider, model string, total, cacheRead int64) {
	snap.usage.Record(pluginapi.UsageRecord{
		Provider: provider, Model: model, RequestedAt: time.Now(),
		Detail: pluginapi.UsageDetail{TotalTokens: total, CacheReadTokens: cacheRead},
	})
}

func TestExecuteSkipsModelWhosePauseTokenLimitIsUsed(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"groups:",
		"  - id: main",
		"    members: [a, b]",
		"    rules:",
		"      - pause: true",
		"        use: a",
		"        after: {tokens: 100}",
	}, "\n"))
	recordCompletedUsage(snap, "mock", "a", 120, 0)
	h := &fakeHost{answers: map[string]string{"b": "ok"}}
	req := testExecRequest("group/main", `{"messages":[{"role":"user","content":"hi"}]}`, nil, nil)
	resp, err := executeNonStream(h, snap, req)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(h.execCalls) != 1 || h.execCalls[0].Model != "b" || !strings.Contains(string(resp.Payload), "ok") {
		t.Fatalf("calls=%+v payload=%s", h.execCalls, resp.Payload)
	}
	if ev := recentEvents()[0]; ev.Model != "b" || ev.Reason != "strategy" {
		t.Fatalf("event=%+v", ev)
	}
}

func TestExecuteRechecksTokenLimitBeforeNextFallback(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"groups:",
		"  - id: main",
		"    members: [a, b]",
		"    rules:",
		"      - pause: true",
		"        use: b",
		"        after: {tokens: 100}",
	}, "\n"))
	h := &fakeHost{}
	h.executeFn = func(req hostRequest) (pluginapi.HostModelExecutionResponse, error) {
		if req.Model == "a" {
			// Another completed call exhausts b while a is being tried.
			recordCompletedUsage(snap, "mock", "b", 150, 0)
			return pluginapi.HostModelExecutionResponse{StatusCode: 503}, nil
		}
		return pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(`{"choices":[{"message":{"content":"wrong"}}]}`)}, nil
	}
	req := testExecRequest("group/main", `{"messages":[{"role":"user","content":"hi"}]}`, nil, nil)
	_, err := executeNonStream(h, snap, req)
	if err == nil {
		t.Fatal("expected all_members_failed after b became paused")
	}
	if len(h.execCalls) != 1 || h.execCalls[0].Model != "a" {
		t.Fatalf("newly paused b was still called: %+v", h.execCalls)
	}
}

func TestPauseAfterCountsOnlyMatchingProvider(t *testing.T) {
	snap := mustSnapshot(t, strings.Join([]string{
		"groups:",
		"  - id: main",
		"    members:",
		"      - {model: a, provider: one}",
		"      - {model: b, provider: two}",
		"    rules:",
		"      - pause: true",
		"        use: a",
		"        after: {tokens: 100}",
	}, "\n"))
	// Same-named model from another provider does not spend provider one's
	// configured member limit.
	recordCompletedUsage(snap, "other", "a", 150, 0)
	res, err := snap.engine.Preview("group/main", router.PlanOptions{Facts: router.Facts{At: time.Now()}, Usage: snap.usage.Lookup})
	if err != nil || len(res.Candidates) != 2 || res.Candidates[0].Model != "a" {
		t.Fatalf("other provider counted: %+v %v", res, err)
	}
	recordCompletedUsage(snap, "one", "a", 100, 0)
	res, err = snap.engine.Preview("group/main", router.PlanOptions{Facts: router.Facts{At: time.Now()}, Usage: snap.usage.Lookup})
	if err != nil || len(res.Candidates) != 1 || res.Candidates[0].Model != "b" {
		t.Fatalf("matching provider not counted: %+v %v", res, err)
	}
}

func TestStrictBindingDoesNotBypassTokenPause(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"groups:",
		"  - id: strictg",
		"    routing: rotate",
		"    affinity: strict",
		"    accounts: [mock/id-a]",
		"    members:",
		"      - {model: m, provider: mock}",
		"      - {model: other, provider: mock}",
		"    rules:",
		"      - pause: true",
		"        use: m",
		"        after: {tokens: 100}",
	}, "\n"))
	meta := map[string]any{pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "sess-token-pause"}
	h := &fakeHost{answers: map[string]string{"m": "ok", "other": "ok"}}
	req := testExecRequest("group/strictg", `{"messages":[{"role":"user","content":"hi"}]}`, meta, nil)
	if _, err := executeNonStream(h, snap, req); err != nil {
		t.Fatalf("first strict execute: %v", err)
	}
	if len(h.execCalls) != 1 || h.execCalls[0].Model != "m" {
		t.Fatalf("first call=%+v", h.execCalls)
	}
	recordCompletedUsage(snap, "mock", "m", 150, 0)
	_, err := executeNonStream(h, snap, req)
	if routeErrorCode(err) != "strict_target_unavailable" {
		t.Fatalf("strict binding bypassed token pause: code=%s err=%v", routeErrorCode(err), err)
	}
	if len(h.execCalls) != 1 {
		t.Fatalf("paused strict target was called again: %+v", h.execCalls)
	}
}
