package main

import (
	"encoding/json"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
)

func callPlanAPI(t *testing.T, host hostCaller, simulate bool, body []byte) mgmtResponse {
	t.Helper()
	suffix := "/preview"
	if simulate {
		suffix = "/simulate"
	}
	return callManagementAPI(t, host, "POST", suffix, body, nil)
}

func planBody(t *testing.T, group string, config json.RawMessage, sample any, includeSample bool) []byte {
	t.Helper()
	m := map[string]any{"group": group}
	if len(config) > 0 {
		m["config"] = config
	}
	if includeSample {
		m["sample"] = sample
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal plan body: %v", err)
	}
	return raw
}

func configJSONFromYAML(t *testing.T, yamlText string) json.RawMessage {
	t.Helper()
	cfg, err := router.DecodeConfig([]byte(yamlText))
	if err != nil {
		t.Fatalf("DecodeConfig: %v", err)
	}
	engine, err := router.Compile(cfg)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	raw, err := json.Marshal(engine.Config())
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	return json.RawMessage(raw)
}

func previewTestCatalog() pluginapi.HostModelCatalogResponse {
	return pluginapi.HostModelCatalogResponse{Models: []pluginapi.HostModelCatalogEntry{
		{ID: "strong", Providers: []string{"mock"}},
		{ID: "cheap-a", Providers: []string{"mock"}},
		{ID: "cheap-b", Providers: []string{"mock"}},
		{ID: "judge", Providers: []string{"mock"}},
	}}
}

func assertPlanningZeroSideEffects(t *testing.T, snap *runtimeSnapshot, host *fakeHost, eventsBefore int, orderingBefore router.OrderingState) {
	t.Helper()
	if len(host.execCallsSnapshot()) != 0 {
		t.Fatalf("preview called host.model.execute: %+v", host.execCallsSnapshot())
	}
	snap.intent.mu.Lock()
	values, prior, inflight := len(snap.intent.values), len(snap.intent.prior), len(snap.intent.inflight)
	snap.intent.mu.Unlock()
	if values != 0 || prior != 0 || inflight != 0 {
		t.Fatalf("intent cache changed: values=%d prior=%d inflight=%d", values, prior, inflight)
	}
	snap.continuity.mu.Lock()
	turns, sessions := len(snap.continuity.turn), len(snap.continuity.session)
	snap.continuity.mu.Unlock()
	if turns != 0 || sessions != 0 {
		t.Fatalf("continuity changed: turns=%d sessions=%d", turns, sessions)
	}
	strictState.mu.Lock()
	strictEntries, strictPending := len(strictState.entries), len(strictState.pending)
	strictState.mu.Unlock()
	if strictEntries != 0 || strictPending != 0 {
		t.Fatalf("strict store changed: entries=%d pending=%d", strictEntries, strictPending)
	}
	if got := snap.engine.PreviewSnapshot(); !reflect.DeepEqual(got, orderingBefore) {
		t.Fatalf("ordering state changed: before=%+v after=%+v", orderingBefore, got)
	}
	if got := len(recentEvents()); got != eventsBefore {
		t.Fatalf("events changed: before=%d after=%d", eventsBefore, got)
	}
}

func TestPreviewRuntimeZeroSideEffects(t *testing.T) {
	isolatePluginState(t)
	snap, err := applySnapshot([]byte(managementTestConfigYAML()))
	if err != nil {
		t.Fatalf("applySnapshot: %v", err)
	}
	host := &fakeHost{catalog: previewTestCatalog()}
	eventsBefore := len(recentEvents())
	orderingBefore := snap.engine.PreviewSnapshot()

	res := callPlanAPI(t, host, false, planBody(t, "group/coding", nil, nil, false))
	if res.Status != 200 {
		t.Fatalf("preview status=%d body=%s", res.Status, res.Body)
	}
	body := decodeJSONMap(t, res.Body)
	if body["group"] != "group/coding" || body["source"] != "runtime" || body["strategy_state"] != "snapshot" {
		t.Fatalf("preview meta=%s", res.Body)
	}
	if body["side_effects"] != false || body["routing"] != "order" || body["config_revision"] != snap.revision {
		t.Fatalf("preview flags=%s", res.Body)
	}
	if _, ok := body["candidates"].([]any); !ok {
		t.Fatalf("candidates must be array: %s", res.Body)
	}
	if _, ok := body["excluded"].([]any); !ok {
		t.Fatalf("excluded must be array: %s", res.Body)
	}
	if _, ok := body["matches"].([]any); !ok {
		t.Fatalf("matches must be array: %s", res.Body)
	}
	if _, ok := body["patterns"].([]any); !ok {
		t.Fatalf("patterns must be array: %s", res.Body)
	}
	cands := body["candidates"].([]any)
	if len(cands) != 3 {
		t.Fatalf("candidates=%s", res.Body)
	}
	wantModels := []string{"strong", "cheap-a", "cheap-b"}
	for i, want := range wantModels {
		c := cands[i].(map[string]any)
		if c["model"] != want {
			t.Fatalf("candidate[%d]=%v want %s", i, c, want)
		}
		if _, ok := c["auth_id"]; ok {
			t.Fatalf("candidate leaked auth_id: %v", c)
		}
	}
	strongPath := cands[0].(map[string]any)["path"].([]any)
	if len(strongPath) != 1 || strongPath[0] != "group/coding" {
		t.Fatalf("strong path=%v", strongPath)
	}
	nestedPath := cands[1].(map[string]any)["path"].([]any)
	if len(nestedPath) != 2 || nestedPath[0] != "group/coding" || nestedPath[1] != "group/economy" {
		t.Fatalf("nested path=%v", nestedPath)
	}
	unresolved := body["unresolved_intents"].([]any)
	if len(unresolved) != 1 {
		t.Fatalf("unresolved_intents=%s", res.Body)
	}
	u := unresolved[0].(map[string]any)
	if u["group"] != "group/coding" {
		t.Fatalf("unresolved group=%v", u)
	}
	choices := u["choices"].([]any)
	if len(choices) != 2 || choices[0] != "复杂代码" || choices[1] != "简单问答" {
		t.Fatalf("unresolved choices=%v", choices)
	}
	if strings.Contains(string(res.Body), "auth_id") || strings.Contains(string(res.Body), "session") {
		t.Fatalf("preview leaked sensitive fields: %s", res.Body)
	}

	// Repeating preview returns the same order and mutates nothing.
	res2 := callPlanAPI(t, host, false, planBody(t, "group/coding", nil, nil, false))
	if res2.Status != 200 || !reflect.DeepEqual(decodeJSONMap(t, res2.Body)["candidates"], cands) {
		t.Fatalf("preview not stable: %s", res2.Body)
	}
	assertPlanningZeroSideEffects(t, snap, host, eventsBefore, orderingBefore)

	// Runtime rotate group keeps live counters untouched.
	rot := callPlanAPI(t, host, true, planBody(t, "group/economy", nil, map[string]any{}, true))
	if rot.Status != 200 {
		t.Fatalf("rotate simulate status=%d body=%s", rot.Status, rot.Body)
	}
	rb := decodeJSONMap(t, rot.Body)
	if rb["source"] != "runtime" || rb["strategy_state"] != "snapshot" {
		t.Fatalf("rotate meta=%s", rot.Body)
	}
	rc := rb["candidates"].([]any)
	if len(rc) != 2 || rc[0].(map[string]any)["model"] != "cheap-a" || rc[1].(map[string]any)["model"] != "cheap-b" {
		t.Fatalf("rotate candidates=%s", rot.Body)
	}
	if rb["token_source"] != "missing" {
		t.Fatalf("token_source=%v body=%s", rb["token_source"], rot.Body)
	}
	rot2 := callPlanAPI(t, host, true, planBody(t, "group/economy", nil, map[string]any{}, true))
	if rot2.Status != 200 || !reflect.DeepEqual(decodeJSONMap(t, rot2.Body)["candidates"], rc) {
		t.Fatalf("rotate simulate advanced live state: %s", rot2.Body)
	}
	assertPlanningZeroSideEffects(t, snap, host, eventsBefore, orderingBefore)

	// Draft config uses fresh counters and reports source=draft.
	draftCfg := configJSONFromYAML(t, managementTestConfigYAML())
	dres := callPlanAPI(t, host, false, planBody(t, "group/economy", draftCfg, nil, false))
	if dres.Status != 200 {
		t.Fatalf("draft preview status=%d body=%s", dres.Status, dres.Body)
	}
	db := decodeJSONMap(t, dres.Body)
	if db["source"] != "draft" || db["strategy_state"] != "fresh" || db["config_revision"] == "" {
		t.Fatalf("draft meta=%s", dres.Body)
	}
	dc := db["candidates"].([]any)
	if len(dc) != 2 || dc[0].(map[string]any)["model"] != "cheap-a" {
		t.Fatalf("draft candidates=%s", dres.Body)
	}
	assertPlanningZeroSideEffects(t, snap, host, eventsBefore, orderingBefore)
}

func TestSimulateDecisionsRulesAndMatches(t *testing.T) {
	isolatePluginState(t)
	snap, err := applySnapshot([]byte(managementTestConfigYAML()))
	if err != nil {
		t.Fatalf("applySnapshot: %v", err)
	}
	host := &fakeHost{catalog: previewTestCatalog()}
	eventsBefore := len(recentEvents())
	orderingBefore := snap.engine.PreviewSnapshot()

	// Configured intent routes through rule use -> more -> strategy.
	sample := map[string]any{
		"message":   "写单元测试",
		"last":      []string{"写单元测试"},
		"decisions": map[string]any{"group/coding": map[string]any{"intent": "复杂代码"}},
	}
	res := callPlanAPI(t, host, true, planBody(t, "group/coding", nil, sample, true))
	if res.Status != 200 {
		t.Fatalf("simulate status=%d body=%s", res.Status, res.Body)
	}
	body := decodeJSONMap(t, res.Body)
	matches := body["matches"].([]any)
	if len(matches) != 1 {
		t.Fatalf("matches=%s", res.Body)
	}
	m := matches[0].(map[string]any)
	if m["group"] != "group/coding" || m["rule_index"].(float64) != 1 || m["action"] != "prefer" {
		t.Fatalf("match=%v", m)
	}
	targets := m["targets"].([]any)
	if len(targets) != 2 || targets[0] != "strong" || targets[1] != "group/economy" {
		t.Fatalf("targets=%v", targets)
	}
	cands := body["candidates"].([]any)
	if len(cands) != 3 || cands[0].(map[string]any)["model"] != "strong" || cands[0].(map[string]any)["reason"] != "rule_use" {
		t.Fatalf("candidates=%s", res.Body)
	}
	if len(body["unresolved_intents"].([]any)) != 0 {
		t.Fatalf("resolved intents reported unresolved: %s", res.Body)
	}

	// Simple intent prefers the economy subgroup first.
	sampleSimple := map[string]any{
		"message":   "简单问题",
		"decisions": map[string]any{"group/coding": map[string]any{"intent": "简单问答"}},
	}
	res = callPlanAPI(t, host, true, planBody(t, "group/coding", nil, sampleSimple, true))
	if res.Status != 200 {
		t.Fatalf("simple simulate status=%d body=%s", res.Status, res.Body)
	}
	body = decodeJSONMap(t, res.Body)
	cands = body["candidates"].([]any)
	if len(cands) != 3 || cands[0].(map[string]any)["model"] != "cheap-a" || cands[2].(map[string]any)["model"] != "strong" {
		t.Fatalf("simple candidates=%s", res.Body)
	}

	// Explicit empty intent means a confirmed no-match and is not unresolved.
	sampleNone := map[string]any{
		"decisions": map[string]any{"group/coding": map[string]any{"intent": ""}},
	}
	res = callPlanAPI(t, host, true, planBody(t, "group/coding", nil, sampleNone, true))
	if res.Status != 200 {
		t.Fatalf("none simulate status=%d body=%s", res.Status, res.Body)
	}
	body = decodeJSONMap(t, res.Body)
	if len(body["unresolved_intents"].([]any)) != 0 || len(body["matches"].([]any)) != 0 {
		t.Fatalf("explicit none should resolve without match: %s", res.Body)
	}
	cands = body["candidates"].([]any)
	if len(cands) != 3 || cands[0].(map[string]any)["model"] != "strong" {
		t.Fatalf("none candidates=%s", res.Body)
	}

	// Missing decision keeps the intent unresolved (never guessed).
	res = callPlanAPI(t, host, true, planBody(t, "group/coding", nil, map[string]any{}, true))
	body = decodeJSONMap(t, res.Body)
	if len(body["unresolved_intents"].([]any)) != 1 || body["token_source"] != "missing" {
		t.Fatalf("missing decision body=%s", res.Body)
	}

	// Image condition selects the vision rule without any classification answer.
	sampleImage := map[string]any{"images": true}
	res = callPlanAPI(t, host, true, planBody(t, "group/coding", nil, sampleImage, true))
	if res.Status != 200 {
		t.Fatalf("image simulate status=%d body=%s", res.Status, res.Body)
	}
	body = decodeJSONMap(t, res.Body)
	matches = body["matches"].([]any)
	if len(matches) != 1 {
		t.Fatalf("image matches=%s", res.Body)
	}
	if matches[0].(map[string]any)["rule_index"].(float64) != 0 {
		t.Fatalf("image match=%v", matches[0])
	}
	if body["candidates"].([]any)[0].(map[string]any)["model"] != "strong" {
		t.Fatalf("image candidates=%s", res.Body)
	}
	if len(body["unresolved_intents"].([]any)) != 0 {
		t.Fatalf("deterministic image rule should not require classification: %s", res.Body)
	}

	// Text condition ANDs with a configured intent.
	sampleWord := map[string]any{
		"last":      []string{"please hit the cache"},
		"decisions": map[string]any{"group/coding": map[string]any{"intent": "带词意图"}},
	}
	res = callPlanAPI(t, host, true, planBody(t, "group/coding", nil, sampleWord, true))
	if res.Status != 200 {
		t.Fatalf("word simulate status=%d body=%s", res.Status, res.Body)
	}
	body = decodeJSONMap(t, res.Body)
	matches = body["matches"].([]any)
	if len(matches) != 1 || matches[0].(map[string]any)["rule_index"].(float64) != 3 {
		t.Fatalf("word matches=%s", res.Body)
	}
	if body["candidates"].([]any)[0].(map[string]any)["model"] != "strong" {
		t.Fatalf("word candidates=%s", res.Body)
	}

	// A configured label that is not eligible for the current conditions warns
	// and behaves as a no-match instead of silently matching.
	sampleIneligible := map[string]any{
		"last":      []string{"nothing relevant"},
		"decisions": map[string]any{"group/coding": map[string]any{"intent": "带词意图"}},
	}
	res = callPlanAPI(t, host, true, planBody(t, "group/coding", nil, sampleIneligible, true))
	if res.Status != 200 {
		t.Fatalf("ineligible simulate status=%d body=%s", res.Status, res.Body)
	}
	body = decodeJSONMap(t, res.Body)
	warnFound := false
	for _, w := range body["warnings"].([]any) {
		wm := w.(map[string]any)
		if wm["code"] == "intent_not_eligible" && wm["path"] == "group/coding" {
			warnFound = true
		}
	}
	if !warnFound {
		t.Fatalf("missing intent_not_eligible warning: %s", res.Body)
	}
	if len(body["unresolved_intents"].([]any)) != 0 || len(body["matches"].([]any)) != 0 {
		t.Fatalf("ineligible intent should be no-match, not unresolved: %s", res.Body)
	}
	if body["token_source"] != "estimated" {
		t.Fatalf("token_source=%v body=%s", body["token_source"], res.Body)
	}

	// Explicit tokens win over estimation.
	sampleTokens := map[string]any{"tokens": 2200, "message": "hello", "last": []string{"hello"}}
	res = callPlanAPI(t, host, true, planBody(t, "group/coding", nil, sampleTokens, true))
	body = decodeJSONMap(t, res.Body)
	if body["token_source"] != "sample" {
		t.Fatalf("explicit tokens source=%v", body["token_source"])
	}
	if strings.Contains(string(res.Body), "hello") {
		t.Fatalf("sample text leaked into result: %s", res.Body)
	}

	assertPlanningZeroSideEffects(t, snap, host, eventsBefore, orderingBefore)
}

func TestSimulateSampleValidation(t *testing.T) {
	isolatePluginState(t)
	snap, err := applySnapshot([]byte(managementTestConfigYAML()))
	if err != nil {
		t.Fatalf("applySnapshot: %v", err)
	}
	host := &fakeHost{catalog: previewTestCatalog()}
	eventsBefore := len(recentEvents())
	orderingBefore := snap.engine.PreviewSnapshot()

	cases := []struct {
		name      string
		body      []byte
		status    int
		errorCode string
		issuePath string
		issueCode string
	}{
		{"invalid_at", planBody(t, "group/coding", nil, map[string]any{"at": "2026-13-01T00:00:00Z"}, true), 422, "invalid_sample", "sample.at", "invalid_value"},
		{"negative_tokens", planBody(t, "group/coding", nil, map[string]any{"tokens": -1}, true), 422, "invalid_sample", "sample.tokens", "invalid_value"},
		{"invalid_effort", planBody(t, "group/coding", nil, map[string]any{"effort": "turbo"}, true), 422, "invalid_sample", "sample.effort", "invalid_value"},
		{"invalid_protocol", planBody(t, "group/coding", nil, map[string]any{"protocol": "grpc"}, true), 422, "invalid_sample", "sample.protocol", "invalid_value"},
		{"unreachable_group", planBody(t, "group/coding", nil, map[string]any{"decisions": map[string]any{"group/other": map[string]any{"intent": ""}}}, true), 422, "invalid_sample", "sample.decisions.group/other", "group_not_reachable"},
		{"unknown_group", planBody(t, "group/coding", nil, map[string]any{"decisions": map[string]any{"group/nope": map[string]any{"intent": ""}}}, true), 422, "invalid_sample", "sample.decisions.group/nope", "group_not_reachable"},
		{"unknown_intent", planBody(t, "group/coding", nil, map[string]any{"decisions": map[string]any{"group/coding": map[string]any{"intent": "不存在意图"}}}, true), 422, "invalid_sample", "sample.decisions.group/coding.intent", "intent_not_configured"},
		{"bad_decision_effort", planBody(t, "group/coding", nil, map[string]any{"decisions": map[string]any{"group/coding": map[string]any{"effort": "broken"}}}, true), 422, "invalid_sample", "sample.decisions.group/coding.effort", "invalid_value"},
		{"holding_empty", planBody(t, "group/coding", nil, map[string]any{"holding": map[string]any{}}, true), 422, "invalid_sample", "sample.holding.model", "missing_field"},
		{"holding_bad_path", planBody(t, "group/coding", nil, map[string]any{"holding": map[string]any{"model": "strong", "provider": "mock", "auth_id": "id-a", "path": []string{"group/other"}}}, true), 422, "invalid_sample", "sample.holding.path", "invalid_value"},
		{"sample_unknown_field", planBody(t, "group/coding", nil, map[string]any{"bogus": 1}, true), 400, "invalid_request", "", ""},
		{"simulate_missing_sample", planBody(t, "group/coding", nil, nil, false), 400, "invalid_request", "sample", "is_required"},
		{"simulate_null_sample", planBody(t, "group/coding", nil, nil, true), 400, "invalid_request", "sample", "is_required"},
		{"preview_with_sample", planBody(t, "group/coding", nil, map[string]any{}, true), 400, "invalid_request", "sample", "unknown_field"},
		{"nonexistent_root", planBody(t, "group/nope", nil, nil, false), 404, "group_not_found", "group", "group_not_found"},
		{"disabled_root", planBody(t, "group/disabled-group", nil, nil, false), 422, "group_unavailable", "group", "group_unavailable"},
		{"bad_group_shape", planBody(t, "coding", nil, nil, false), 400, "invalid_request", "group", "invalid_value"},
	}
	for _, tc := range cases {
		simulate := tc.name != "preview_with_sample" && tc.name != "nonexistent_root" && tc.name != "disabled_root" && tc.name != "bad_group_shape"
		res := callPlanAPI(t, host, simulate, tc.body)
		if res.Status != tc.status {
			t.Fatalf("%s status=%d want %d body=%s", tc.name, res.Status, tc.status, res.Body)
		}
		body := decodeJSONMap(t, res.Body)
		if body["error"] != tc.errorCode {
			t.Fatalf("%s error=%v want %s body=%s", tc.name, body["error"], tc.errorCode, res.Body)
		}
		if _, ok := body["message"].(string); !ok {
			t.Fatalf("%s missing message: %s", tc.name, res.Body)
		}
		if tc.issueCode != "" {
			issues, ok := body["issues"].([]any)
			if !ok || len(issues) == 0 {
				t.Fatalf("%s missing issues: %s", tc.name, res.Body)
			}
			found := false
			for _, it := range issues {
				im := it.(map[string]any)
				if im["code"] == tc.issueCode && im["path"] == tc.issuePath {
					found = true
				}
			}
			if !found {
				t.Fatalf("%s expected issue %s/%s in %s", tc.name, tc.issuePath, tc.issueCode, res.Body)
			}
		}
	}

	// Unknown top-level key.
	res := callPlanAPI(t, host, false, []byte(`{"group":"group/coding","extra":1}`))
	if res.Status != 400 {
		t.Fatalf("unknown top-level status=%d body=%s", res.Status, res.Body)
	}

	// Invalid draft config is rejected with 422 and issues, never trimmed.
	badCfg := []byte(`{"enabled":true,"groups":[{"id":"g","routing":"smart","members":["m"]}]}`)
	res = callPlanAPI(t, host, false, planBody(t, "group/g", badCfg, nil, false))
	if res.Status != 422 {
		t.Fatalf("bad draft config status=%d body=%s", res.Status, res.Body)
	}
	body := decodeJSONMap(t, res.Body)
	if body["error"] != "validation_failed" {
		t.Fatalf("bad draft config error=%s", res.Body)
	}
	found := false
	for _, it := range body["issues"].([]any) {
		if it.(map[string]any)["code"] == "unsupported_strategy" {
			found = true
		}
	}
	if !found {
		t.Fatalf("bad draft config issues=%s", res.Body)
	}

	// Oversize body is rejected before decoding.
	big := planBody(t, "group/coding", nil, map[string]any{"message": strings.Repeat("a", managementMaxBodyBytes)}, true)
	res = callPlanAPI(t, host, true, big)
	if res.Status != 413 {
		t.Fatalf("oversize simulate status=%d body=%s", res.Status, res.Body)
	}

	// Catalog failure still allows static planning with a warning.
	failHost := &fakeHost{catalogErr: errTraversalTest{}}
	res = callPlanAPI(t, failHost, false, planBody(t, "group/coding", nil, nil, false))
	if res.Status != 200 {
		t.Fatalf("catalog failure preview status=%d body=%s", res.Status, res.Body)
	}
	body = decodeJSONMap(t, res.Body)
	found = false
	for _, w := range body["warnings"].([]any) {
		if w.(map[string]any)["code"] == "catalog_unavailable" {
			found = true
		}
	}
	if !found {
		t.Fatalf("catalog failure warning missing: %s", res.Body)
	}
	if len(body["candidates"].([]any)) == 0 {
		t.Fatalf("catalog failure dropped static candidates: %s", res.Body)
	}

	assertPlanningZeroSideEffects(t, snap, host, eventsBefore, orderingBefore)
}

type errTraversalTest struct{}

func (errTraversalTest) Error() string { return "catalog offline" }

func TestSimulateHoldingAffinityModes(t *testing.T) {
	isolatePluginState(t)
	cfgYAML := strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: hold",
		"    routing: order",
		"    affinity: session",
		"    members: [cheap-a, strong]",
		"  - id: strict-g",
		"    routing: order",
		"    affinity: strict",
		"    members:",
		"      - cheap-a",
		"      - {model: strong, provider: mock, auth_id: id-a}",
	}, "\n") + "\n"
	snap, err := applySnapshot([]byte(cfgYAML))
	if err != nil {
		t.Fatalf("applySnapshot: %v", err)
	}
	host := &fakeHost{catalog: previewTestCatalog()}
	eventsBefore := len(recentEvents())
	orderingBefore := snap.engine.PreviewSnapshot()

	// Non-strict hold moves the matching leaf to the front with reason affinity.
	holdSample := map[string]any{"holding": map[string]any{
		"model": "strong", "provider": "mock", "auth_id": "id-a", "path": []string{"group/hold"},
	}}
	res := callPlanAPI(t, host, true, planBody(t, "group/hold", nil, holdSample, true))
	if res.Status != 200 {
		t.Fatalf("hold simulate status=%d body=%s", res.Status, res.Body)
	}
	body := decodeJSONMap(t, res.Body)
	cands := body["candidates"].([]any)
	if len(cands) != 2 {
		t.Fatalf("hold candidates=%s", res.Body)
	}
	first := cands[0].(map[string]any)
	if first["model"] != "strong" || first["reason"] != "affinity" {
		t.Fatalf("hold first=%v body=%s", first, res.Body)
	}
	if cands[1].(map[string]any)["model"] != "cheap-a" {
		t.Fatalf("hold fallback order=%s", res.Body)
	}

	// Strict hold with an exact bound candidate limits candidates to that target
	// and never exposes the account ID.
	strictSample := map[string]any{"holding": map[string]any{
		"model": "strong", "provider": "mock", "auth_id": "id-a", "path": []string{"group/strict-g"},
	}}
	res = callPlanAPI(t, host, true, planBody(t, "group/strict-g", nil, strictSample, true))
	if res.Status != 200 {
		t.Fatalf("strict simulate status=%d body=%s", res.Status, res.Body)
	}
	if strings.Contains(string(res.Body), "id-a") {
		t.Fatalf("strict simulate leaked account id: %s", res.Body)
	}
	body = decodeJSONMap(t, res.Body)
	cands = body["candidates"].([]any)
	if len(cands) != 1 {
		t.Fatalf("strict candidates=%s", res.Body)
	}
	sc := cands[0].(map[string]any)
	if sc["model"] != "strong" || sc["provider"] != "mock" || sc["bound_account"] != true || sc["reason"] != "affinity" {
		t.Fatalf("strict candidate=%v body=%s", sc, res.Body)
	}

	// Strict hold with an unreachable/unknown account reports strict_target_unavailable.
	badStrict := map[string]any{"holding": map[string]any{
		"model": "strong", "provider": "mock", "auth_id": "id-b", "path": []string{"group/strict-g"},
	}}
	res = callPlanAPI(t, host, true, planBody(t, "group/strict-g", nil, badStrict, true))
	if res.Status != 200 {
		t.Fatalf("strict missing simulate status=%d body=%s", res.Status, res.Body)
	}
	body = decodeJSONMap(t, res.Body)
	if len(body["candidates"].([]any)) != 0 {
		t.Fatalf("strict unavailable should have no candidates: %s", res.Body)
	}
	warnFound := false
	for _, w := range body["warnings"].([]any) {
		wm := w.(map[string]any)
		if wm["code"] == "strict_target_unavailable" {
			warnFound = true
		}
	}
	if !warnFound {
		t.Fatalf("strict unavailable missing warning: %s", res.Body)
	}
	exFound := false
	for _, ex := range body["excluded"].([]any) {
		if ex.(map[string]any)["reason"] == "strict_target_unavailable" {
			exFound = true
		}
	}
	if !exFound {
		t.Fatalf("strict unavailable missing excluded reason: %s", res.Body)
	}

	// Draft source plans from fresh counters with the draft revision.
	draftCfg := configJSONFromYAML(t, cfgYAML)
	res = callPlanAPI(t, host, false, planBody(t, "group/hold", draftCfg, nil, false))
	if res.Status != 200 {
		t.Fatalf("draft hold preview status=%d body=%s", res.Status, res.Body)
	}
	body = decodeJSONMap(t, res.Body)
	if body["source"] != "draft" || body["strategy_state"] != "fresh" {
		t.Fatalf("draft hold meta=%s", res.Body)
	}
	assertPlanningZeroSideEffects(t, snap, host, eventsBefore, orderingBefore)
}

func TestManagementQueryHelpers(t *testing.T) {
	// sanity: query values are parsed from the management request
	q := url.Values{"include_accounts": {"0"}}
	if q.Get("include_accounts") != "0" {
		t.Fatal("unexpected url values behavior")
	}
}

func TestSimulateEffortGatedIntentRules(t *testing.T) {
	isolatePluginState(t)
	cfgYAML := strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: intelligent-dev-routing",
		"    name: 开发路由组",
		"    routing: order",
		"    classifier: deepseek-v4.1-flash",
		"    members: [MiniMax-M3.1-Flash, deepseek-v4.1-flash, gpt-6.2-sol, gpt-6.1-terra, gpt-6.3-astra]",
		"    rules:",
		"      - intent: 复杂难题、高难度技术问题、疑难故障排查、复杂算法、深度推理及架构难题",
		"        effort: high",
		"        use: gpt-6.2-sol",
		"        useEffort: high",
		"      - intent: 代码开发、功能实现、业务逻辑编写、接口开发、代码重构、常规Bug修复及测试代码编写",
		"        effort: high",
		"        use: deepseek-v4.1-flash",
		"        useEffort: high",
	}, "\n") + "\n"
	if _, err := applySnapshot([]byte(cfgYAML)); err != nil {
		t.Fatalf("applySnapshot: %v", err)
	}
	host := &fakeHost{answer: "2", catalog: pluginapi.HostModelCatalogResponse{Models: []pluginapi.HostModelCatalogEntry{
		{ID: "MiniMax-M3.1-Flash", Providers: []string{"mock"}},
		{ID: "deepseek-v4.1-flash", Providers: []string{"mock"}},
		{ID: "gpt-6.2-sol", Providers: []string{"mock"}},
		{ID: "gpt-6.1-terra", Providers: []string{"mock"}},
		{ID: "gpt-6.3-astra", Providers: []string{"mock"}},
	}}}

	firstModel := func(t *testing.T, sample map[string]any) string {
		t.Helper()
		res := callPlanAPI(t, host, true, planBody(t, "group/intelligent-dev-routing", nil, sample, true))
		if res.Status != 200 {
			t.Fatalf("simulate status=%d body=%s", res.Status, res.Body)
		}
		body := decodeJSONMap(t, res.Body)
		cands := body["candidates"].([]any)
		if len(cands) == 0 {
			t.Fatalf("no candidates: %s", res.Body)
		}
		return cands[0].(map[string]any)["model"].(string)
	}

	// Message text alone is not classified during simulation: effort-gated
	// intent rules are not eligible, so the order stays on configured members.
	const msg = "帮我分析这个bug成因并修复"
	if got := firstModel(t, map[string]any{"message": msg}); got != "MiniMax-M3.1-Flash" {
		t.Fatalf("message-only first candidate = %q, want MiniMax-M3.1-Flash", got)
	}

	// The same intent decision also needs the request effort >= high because
	// every rule carries an effort:high condition.
	const codeIntent = "代码开发、功能实现、业务逻辑编写、接口开发、代码重构、常规Bug修复及测试代码编写"
	if got := firstModel(t, map[string]any{
		"message":   msg,
		"decisions": map[string]any{"group/intelligent-dev-routing": map[string]any{"intent": codeIntent}},
	}); got != "MiniMax-M3.1-Flash" {
		t.Fatalf("intent without effort first candidate = %q, want MiniMax-M3.1-Flash", got)
	}

	// Intent decision + effort high matches the rule and moves the target first.
	if got := firstModel(t, map[string]any{
		"message":   msg,
		"effort":    "high",
		"decisions": map[string]any{"group/intelligent-dev-routing": map[string]any{"intent": codeIntent}},
	}); got != "deepseek-v4.1-flash" {
		t.Fatalf("intent+effort first candidate = %q, want deepseek-v4.1-flash", got)
	}
	if len(host.execCallsSnapshot()) != 0 {
		t.Fatal("manual simulation called the classifier")
	}

	const classifyBody = `{"group":"group/intelligent-dev-routing","classify":true,"sample":{"message":"帮我分析这个bug成因并修复","effort":"high"}}`
	const textOnlyBody = `{"group":"group/intelligent-dev-routing","classify":true,"sample":{"message":"帮我分析这个bug成因并修复"}}`
	checkClassified := func(t *testing.T, requestBody string, wantCalls int) {
		t.Helper()
		res := callPlanAPI(t, host, true, []byte(requestBody))
		var live planResponse
		if res.Status != 200 || json.Unmarshal(res.Body, &live) != nil {
			t.Fatalf("classification simulation status=%d body=%s", res.Status, res.Body)
		}
		if len(live.Candidates) == 0 || live.Candidates[0].Model != "deepseek-v4.1-flash" || len(live.Matches) != 1 || live.Matches[0].RuleIndex != 1 || !live.SideEffects {
			t.Fatalf("classifier result did not reorder the candidates: %s", res.Body)
		}
		if len(live.Classifications) != 1 || live.Classifications[0].Intent == nil || *live.Classifications[0].Intent != codeIntent {
			t.Fatalf("classifier output missing: %s", res.Body)
		}
		calls := host.execCallsSnapshot()
		if len(calls) != wantCalls || calls[wantCalls-1].Model != "deepseek-v4.1-flash" || !strings.Contains(string(calls[wantCalls-1].Body), msg) {
			t.Fatalf("expected the classifier to receive the sample message, got %+v", calls)
		}
	}
	res := callPlanAPI(t, host, true, []byte(textOnlyBody))
	if res.Status != 200 || decodeJSONMap(t, res.Body)["side_effects"] != false || len(host.execCallsSnapshot()) != 0 {
		t.Fatalf("effort-gated rules must not classify this sample: %s", res.Body)
	}
	checkClassified(t, classifyBody, 1)

	// Removing the effort condition lets the same text classify on its own.
	if _, err := applySnapshot([]byte(strings.ReplaceAll(cfgYAML, "        effort: high\n", ""))); err != nil {
		t.Fatalf("apply updated snapshot: %v", err)
	}
	checkClassified(t, textOnlyBody, 2)
}
