package main

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func waitDownClose(t *testing.T, h *fakeHost) closeCall {
	t.Helper()
	select {
	case cc := <-h.downCloseCh:
		return cc
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for downstream stream close")
		return closeCall{}
	}
}

func TestStreamPreContentRetryableErrorFallsBackBeforeEmit(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: main",
		"    routing: order",
		"    members: [a, b]",
	}, "\n"))
	h := &fakeHost{
		downCloseCh: make(chan closeCall, 4),
		streamScripts: []streamScript{
			{Status: 503},
			{Status: 200, Chunks: []pluginapi.HostModelStreamReadResponse{
				jsonChunk(`data: {"choices":[{"delta":{"role":"assistant"}}]}` + "\n\n"),
				jsonChunk(`data: {"choices":[{"delta":{"content":"hello"}}]}` + "\n\n"),
			}},
		},
	}
	req := testExecRequest("group/main", `{"messages":[{"role":"user","content":"hi"}]}`, nil, nil)
	if err := startStream(h, snap, req); err != nil {
		t.Fatalf("startStream: %v", err)
	}
	cc := waitDownClose(t, h)
	if cc.Error != "" || cc.Detail != nil {
		t.Fatalf("unexpected downstream error: %+v", cc)
	}
	opened := h.streamOpenedSnapshot()
	if len(opened) != 2 || opened[0].Model != "a" || opened[1].Model != "b" {
		t.Fatalf("stream opens=%+v", opened)
	}
	emits := h.emitsSnapshot()
	if len(emits) != 2 || !strings.Contains(string(emits[0].Payload), "role") || !strings.Contains(string(emits[1].Payload), "hello") {
		t.Fatalf("emits=%+v", emits)
	}
	closes := h.upstreamClosesSnapshot()
	if len(closes) != 1 || closes[0] != "upstream-2" {
		t.Fatalf("upstream closes=%v", closes)
	}
	ev := recentEvents()[0]
	if ev.Status != "success" || ev.Model != "b" || !ev.Fallback {
		t.Fatalf("event=%+v", ev)
	}
}

func TestStreamDailyCreditLimitFallsBackBeforeEmit(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: main",
		"    routing: order",
		"    members: [a, b]",
	}, "\n"))
	h := &fakeHost{
		downCloseCh: make(chan closeCall, 4),
		streamScripts: []streamScript{
			{Status: 200, Chunks: []pluginapi.HostModelStreamReadResponse{{
				Error: "host_call_failed: daily_credit_limit: 账号今日积分额度已用完或正在核对扣费",
				Done:  true,
			}}},
			{Status: 200, Chunks: []pluginapi.HostModelStreamReadResponse{
				jsonChunk(`data: {"choices":[{"delta":{"content":"official"}}]}` + "\n\n"),
			}},
		},
	}
	req := testExecRequest("group/main", `{"messages":[{"role":"user","content":"hi"}]}`, nil, nil)
	if err := startStream(h, snap, req); err != nil {
		t.Fatalf("startStream: %v", err)
	}
	if cc := waitDownClose(t, h); cc.Error != "" || cc.Detail != nil {
		t.Fatalf("unexpected downstream error: %+v", cc)
	}
	opened := h.streamOpenedSnapshot()
	if len(opened) != 2 || opened[0].Model != "a" || opened[1].Model != "b" {
		t.Fatalf("stream opens=%+v", opened)
	}
	emits := h.emitsSnapshot()
	if len(emits) != 1 || !strings.Contains(string(emits[0].Payload), "official") {
		t.Fatalf("emits=%+v", emits)
	}
	ev := recentEvents()[0]
	if ev.Status != "success" || ev.Model != "b" || !ev.Fallback {
		t.Fatalf("event=%+v", ev)
	}
}

func TestStreamPostContentErrorDoesNotRetry(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: main",
		"    routing: order",
		"    members: [a, b]",
	}, "\n"))
	h := &fakeHost{
		downCloseCh: make(chan closeCall, 4),
		streamScripts: []streamScript{
			{Status: 200, Chunks: []pluginapi.HostModelStreamReadResponse{
				jsonChunk(`data: {"choices":[{"delta":{"content":"hello"}}]}` + "\n\n"),
				{Error: "503 service unavailable", Done: true},
			}},
			{Status: 200, Chunks: []pluginapi.HostModelStreamReadResponse{jsonChunk(`data: {"choices":[{"delta":{"content":"other"}}]}` + "\n\n")}},
		},
	}
	req := testExecRequest("group/main", `{"messages":[{"role":"user","content":"hi"}]}`, nil, nil)
	if err := startStream(h, snap, req); err != nil {
		t.Fatalf("startStream: %v", err)
	}
	cc := waitDownClose(t, h)
	if cc.Detail == nil || cc.Detail.Code != "upstream_stream_error" {
		t.Fatalf("downstream error=%+v", cc)
	}
	if opened := h.streamOpenedSnapshot(); len(opened) != 1 || opened[0].Model != "a" {
		t.Fatalf("post-content error retried another model: %+v", opened)
	}
	emits := h.emitsSnapshot()
	if len(emits) != 1 || !strings.Contains(string(emits[0].Payload), "hello") {
		t.Fatalf("emits=%+v", emits)
	}
	ev := recentEvents()[0]
	if ev.Status != "failed" || ev.ErrorCode != "upstream_stream_error" {
		t.Fatalf("event=%+v", ev)
	}
}

func TestStreamEmptyDoesNotCommitHold(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: main",
		"    routing: rotate",
		"    affinity: session",
		"    members: [a, b]",
	}, "\n"))
	meta := map[string]any{pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "sess-empty-stream"}
	h := &fakeHost{
		downCloseCh: make(chan closeCall, 4),
		streamScripts: []streamScript{
			{Status: 200},
			{Status: 200, Chunks: []pluginapi.HostModelStreamReadResponse{
				jsonChunk(`data: {"choices":[{"delta":{"content":"ok"}}]}` + "\n\n"),
			}},
		},
	}
	body := `{"messages":[{"role":"user","content":"hi"}]}`
	if err := startStream(h, snap, testExecRequest("group/main", body, meta, nil)); err != nil {
		t.Fatalf("first stream: %v", err)
	}
	if cc := waitDownClose(t, h); cc.Detail != nil {
		t.Fatalf("empty stream should close cleanly: %+v", cc)
	}
	key := snap.continuity.sessionKey("client-a", "sess-empty-stream", "group/main")
	if _, ok := snap.continuity.lookupSession(key); ok {
		t.Fatal("empty stream must not establish session hold")
	}
	if err := startStream(h, snap, testExecRequest("group/main", body, meta, nil)); err != nil {
		t.Fatalf("second stream: %v", err)
	}
	if cc := waitDownClose(t, h); cc.Detail != nil {
		t.Fatalf("second stream close: %+v", cc)
	}
	opened := h.streamOpenedSnapshot()
	if len(opened) != 2 || opened[0].Model != "a" || opened[1].Model != "b" {
		t.Fatalf("stream opens=%+v", opened)
	}
}

func TestStreamEmitFailureDoesNotRetryOrCommit(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: main",
		"    routing: rotate",
		"    affinity: session",
		"    members: [a, b]",
	}, "\n"))
	meta := map[string]any{pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "sess-emit-fail"}
	h := &fakeHost{
		downCloseCh: make(chan closeCall, 4),
		emitErrAt:   1,
		streamScripts: []streamScript{
			{Status: 200, Chunks: []pluginapi.HostModelStreamReadResponse{
				jsonChunk(`data: {"choices":[{"delta":{"content":"hello"}}]}` + "\n\n"),
			}},
			{Status: 200, Chunks: []pluginapi.HostModelStreamReadResponse{
				jsonChunk(`data: {"choices":[{"delta":{"content":"ok"}}]}` + "\n\n"),
			}},
		},
	}
	body1 := `{"messages":[{"role":"user","content":"hi"}]}`
	if err := startStream(h, snap, testExecRequest("group/main", body1, meta, nil)); err != nil {
		t.Fatalf("first stream: %v", err)
	}
	cc := waitDownClose(t, h)
	if cc.Detail == nil || cc.Detail.Code != "stream_emit_failed" {
		t.Fatalf("emit failure close=%+v", cc)
	}
	if len(h.emitsSnapshot()) != 0 {
		t.Fatal("failed emit was recorded as delivered")
	}
	if opened := h.streamOpenedSnapshot(); len(opened) != 1 || opened[0].Model != "a" {
		t.Fatalf("emit failure retried: %+v", opened)
	}
	h.mu.Lock()
	h.emitErrAt = 0
	h.mu.Unlock()
	body2 := `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"ok"},{"role":"user","content":"next"}]}`
	if err := startStream(h, snap, testExecRequest("group/main", body2, meta, nil)); err != nil {
		t.Fatalf("second stream: %v", err)
	}
	if cc := waitDownClose(t, h); cc.Detail != nil {
		t.Fatalf("second stream close: %+v", cc)
	}
	opened := h.streamOpenedSnapshot()
	if len(opened) != 2 || opened[1].Model != "b" {
		t.Fatalf("failed emit unexpectedly committed hold: %+v", opened)
	}
}

func TestStreamCancelBeforeContentDoesNotRetry(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: main",
		"    routing: order",
		"    members: [a, b]",
	}, "\n"))
	var canceled atomic.Bool
	h := &fakeHost{
		downCloseCh:   make(chan closeCall, 4),
		contextDoneFn: func() bool { return canceled.Load() },
	}
	h.streamReadFn = func(streamID string, n int) (pluginapi.HostModelStreamReadResponse, error) {
		canceled.Store(true)
		return jsonChunk(`data: {"choices":[{"delta":{"role":"assistant"}}]}` + "\n\n"), nil
	}
	req := testExecRequest("group/main", `{"messages":[{"role":"user","content":"hi"}]}`, nil, nil)
	if err := startStream(h, snap, req); err != nil {
		t.Fatalf("startStream: %v", err)
	}
	cc := waitDownClose(t, h)
	if cc.Detail == nil || cc.Detail.Code != "canceled" {
		t.Fatalf("cancel close=%+v", cc)
	}
	if opened := h.streamOpenedSnapshot(); len(opened) != 1 || opened[0].Model != "a" {
		t.Fatalf("cancel retried: %+v", opened)
	}
	if emits := h.emitsSnapshot(); len(emits) != 0 {
		t.Fatalf("metadata emitted before content during cancel: %+v", emits)
	}
	ev := recentEvents()[0]
	if ev.Status != "canceled" || ev.ErrorCode != "canceled" {
		t.Fatalf("event=%+v", ev)
	}
}

func TestStrictStreamCommitsOnContentAndDoesNotFallback(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strictConfigYAML("other"))
	meta := map[string]any{pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "sess-strict-stream"}
	h := &fakeHost{
		downCloseCh: make(chan closeCall, 4),
		streamScripts: []streamScript{
			{Status: 200, Chunks: []pluginapi.HostModelStreamReadResponse{
				jsonChunk(`data: {"choices":[{"delta":{"role":"assistant"}}]}` + "\n\n"),
				jsonChunk(`data: {"choices":[{"delta":{"content":"strict ok"}}]}` + "\n\n"),
			}},
			{Status: 503},
		},
	}
	body := `{"messages":[{"role":"user","content":"hi"}]}`
	if err := startStream(h, snap, testExecRequest("group/strictg", body, meta, nil)); err != nil {
		t.Fatalf("strict stream: %v", err)
	}
	if cc := waitDownClose(t, h); cc.Detail != nil {
		t.Fatalf("strict stream close: %+v", cc)
	}
	domain := strictDomain("client-a", "sess-strict-stream", []string{"group/strictg"})
	target, ok := strictState.lookup(domain)
	if !ok || target.Model != "m" || target.Provider != "mock" || target.AuthID != "id-a" {
		t.Fatalf("strict binding after first content=%+v ok=%v", target, ok)
	}
	if err := startStream(h, snap, testExecRequest("group/strictg", body, meta, nil)); err != nil {
		t.Fatalf("second strict stream: %v", err)
	}
	cc := waitDownClose(t, h)
	if cc.Detail == nil || cc.Detail.Code != "strict_upstream_failed" {
		t.Fatalf("strict stream failure close=%+v", cc)
	}
	opened := h.streamOpenedSnapshot()
	if len(opened) != 2 {
		t.Fatalf("strict stream fell back: %+v", opened)
	}
	for _, c := range opened {
		if c.Model != "m" || c.Provider != "mock" || c.AuthID != "id-a" {
			t.Fatalf("strict stream changed target: %+v", opened)
		}
	}
}

func TestStrictStreamEmptyDoesNotCommit(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strictConfigYAML(""))
	meta := map[string]any{pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "sess-strict-empty"}
	h := &fakeHost{
		downCloseCh:   make(chan closeCall, 4),
		streamScripts: []streamScript{{Status: 200}},
	}
	if err := startStream(h, snap, testExecRequest("group/strictg", `{"messages":[{"role":"user","content":"hi"}]}`, meta, nil)); err != nil {
		t.Fatalf("strict empty stream: %v", err)
	}
	if cc := waitDownClose(t, h); cc.Detail != nil {
		t.Fatalf("strict empty stream close=%+v", cc)
	}
	domain := strictDomain("client-a", "sess-strict-empty", []string{"group/strictg"})
	if _, ok := strictState.lookup(domain); ok {
		t.Fatal("empty strict stream must not commit a binding")
	}
}

func TestStreamFallbackSubgroupClassifiesLazily(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: fallback",
		"    routing: order",
		"    classifier: subjudge",
		"    members: [b1, b2]",
		"    rules:",
		"      - intent: easy",
		"        use: b1",
		"      - intent: hard",
		"        use: b2",
		"  - id: main",
		"    routing: order",
		"    members: [a, group/fallback]",
	}, "\n"))
	h := &fakeHost{
		downCloseCh: make(chan closeCall, 4),
		answers:     map[string]string{"subjudge": "2"},
		streamScripts: []streamScript{
			{Status: 503},
			{Status: 200, Chunks: []pluginapi.HostModelStreamReadResponse{
				jsonChunk(`data: {"choices":[{"delta":{"content":"from b2"}}]}` + "\n\n"),
			}},
		},
	}
	req := testExecRequest("group/main", `{"messages":[{"role":"user","content":"hard task"}]}`, nil, nil)
	if err := startStream(h, snap, req); err != nil {
		t.Fatalf("startStream: %v", err)
	}
	if cc := waitDownClose(t, h); cc.Detail != nil {
		t.Fatalf("close=%+v", cc)
	}
	opened := h.streamOpenedSnapshot()
	if len(opened) != 2 || opened[0].Model != "a" || opened[1].Model != "b2" {
		t.Fatalf("fallback subgroup stream opens=%+v", opened)
	}
	exec := h.execCallsSnapshot()
	if len(exec) != 1 || exec[0].Model != "subjudge" {
		t.Fatalf("fallback subgroup classifier calls=%+v", exec)
	}
	emits := h.emitsSnapshot()
	if len(emits) != 1 || !strings.Contains(string(emits[0].Payload), "from b2") {
		t.Fatalf("emits=%+v", emits)
	}
	ev := recentEvents()[0]
	if ev.Status != "success" || ev.Model != "b2" || !ev.Fallback {
		t.Fatalf("event=%+v", ev)
	}
}
