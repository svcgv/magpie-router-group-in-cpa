package main

import (
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
)

func TestTurnHoldReordersSameTurnOnly(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: main",
		"    routing: rotate",
		"    affinity: turn",
		"    members: [a, b, c]",
	}, "\n"))
	meta := map[string]any{pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "turn-sess"}
	h := &fakeHost{}
	body1 := `{"messages":[{"role":"user","content":"earlier"},{"role":"assistant","content":"ok"},{"role":"user","content":"hello"}]}`
	body1Tool := `{"messages":[{"role":"user","content":"earlier"},{"role":"assistant","content":"ok"},{"role":"user","content":"hello"},{"role":"assistant","content":null},{"role":"user","content":[{"type":"tool_result","content":"result"}]}]}`
	body2 := `{"messages":[{"role":"user","content":"earlier"},{"role":"assistant","content":"ok"},{"role":"user","content":"hello"},{"role":"assistant","content":"done"},{"role":"user","content":"hello"}]}`
	for i, body := range []string{body1, body1Tool, body2} {
		if _, err := executeNonStream(h, snap, testExecRequest("group/main", body, meta, nil)); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if len(h.execCalls) != 3 {
		t.Fatalf("calls=%+v", h.execCalls)
	}
	if h.execCalls[0].Model != "a" || h.execCalls[1].Model != "a" || h.execCalls[2].Model != "c" {
		t.Fatalf("turn hold sequence=%v", []string{h.execCalls[0].Model, h.execCalls[1].Model, h.execCalls[2].Model})
	}
}

func TestSessionHoldPersistsAcrossTurnsAndSkipsPaused(t *testing.T) {
	isolatePluginState(t)
	snap := mustSnapshot(t, strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: main",
		"    routing: rotate",
		"    affinity: session",
		"    members: [a, b]",
		"    rules:",
		"      - pause: true",
		"        use: a",
		"        agents: [codex]",
	}, "\n"))
	h := &fakeHost{}
	bodies := []string{
		`{"messages":[{"role":"user","content":"earlier"},{"role":"assistant","content":"ok"},{"role":"user","content":"one"}]}`,
		`{"messages":[{"role":"user","content":"earlier"},{"role":"assistant","content":"ok"},{"role":"user","content":"one"},{"role":"assistant","content":"done"},{"role":"user","content":"two"}]}`,
		`{"messages":[{"role":"user","content":"earlier"},{"role":"assistant","content":"ok"},{"role":"user","content":"one"},{"role":"assistant","content":"done"},{"role":"user","content":"two"},{"role":"assistant","content":"done"},{"role":"user","content":"three"}]}`,
	}
	for i, body := range bodies {
		m := map[string]any{pluginapi.CallerScopeMetadataKey: "client-a", "execution_session_id": "sess-hold"}
		if i == 2 {
			m["agent"] = "codex"
		}
		if _, err := executeNonStream(h, snap, testExecRequest("group/main", body, m, nil)); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if len(h.execCalls) != 3 || h.execCalls[0].Model != "a" || h.execCalls[1].Model != "a" || h.execCalls[2].Model != "b" {
		t.Fatalf("session hold sequence=%+v", h.execCalls)
	}
}

func TestStrictStoreCapacityExpiryAndTouch(t *testing.T) {
	now := time.Unix(2000, 0)
	store := newStrictStore(func() time.Time { return now }, time.Hour, 1)
	lease, err := store.acquire("d1", nil)
	if err != nil || !lease.leader {
		t.Fatalf("acquire leader: %v %+v", err, lease)
	}
	target := routerTargetForTest("m", "mock", "id-a", "group/r")
	lease.commit(target)

	// Existing binding returned with clone and can extend idle window.
	now = now.Add(30 * time.Minute)
	existing, err := store.acquire("d1", nil)
	if err != nil || existing.leader || existing.binding == nil || existing.binding.Model != "m" {
		t.Fatalf("existing binding: %v %+v", err, existing)
	}
	existing.touch()
	now = now.Add(40 * time.Minute)
	if got, ok := store.lookup("d1"); !ok || got.Model != "m" {
		t.Fatalf("touch did not extend idle window: %+v ok=%v", got, ok)
	}

	// Capacity rejects a new strict session without evicting active binding.
	if _, err := store.acquire("d2", nil); routeErrorCode(err) != "strict_session_limit" {
		t.Fatalf("capacity error=%v code=%s", err, routeErrorCode(err))
	}
	if _, ok := store.lookup("d1"); !ok {
		t.Fatal("active binding must not be evicted at capacity")
	}

	// Idle expiry frees the slot.
	now = now.Add(2 * time.Hour)
	lease2, err := store.acquire("d2", nil)
	if err != nil || !lease2.leader {
		t.Fatalf("expired slot not freed: %v %+v", err, lease2)
	}
	lease2.release()
}

func TestStrictStoreLeaderReleaseLetsWaiterLead(t *testing.T) {
	store := newStrictStore(time.Now, time.Hour, 4)
	store.pollInterval = time.Millisecond
	leader, err := store.acquire("d", nil)
	if err != nil || !leader.leader {
		t.Fatalf("leader acquire: %v", err)
	}
	done := make(chan *strictLease, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		l, err := store.acquire("d", nil)
		if err != nil {
			done <- nil
			return
		}
		done <- l
	}()
	<-started
	leader.release()
	var waiter *strictLease
	select {
	case waiter = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not acquire after leader release")
	}
	if waiter == nil || !waiter.leader {
		t.Fatalf("waiter=%+v", waiter)
	}
	waiter.release()
}

func routerTargetForTest(model, provider, authID, path string) router.HoldTarget {
	return router.HoldTarget{Model: model, Provider: provider, AuthID: authID, Path: []string{path}}
}
