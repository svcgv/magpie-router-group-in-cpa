package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
)

func draftTestConfigYAML(extra ...string) string {
	lines := []string{
		"enabled: true",
		"groups:",
		"  - id: economy",
		"    routing: rotate",
		"    members: [cheap-a, cheap-b]",
		"  - id: judge-pool",
		"    routing: rotate",
		"    members: [judge, cheap-c]",
		"  - id: disabled-group",
		"    disabled: true",
		"    members: [cheap-a]",
	}
	lines = append(lines, extra...)
	return strings.Join(lines, "\n") + "\n"
}

func draftResponseContent(content string) pluginapi.HostModelExecutionResponse {
	body, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"message": map[string]any{"content": content}}},
	})
	return pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: body}
}

func draftRequestJSON(t *testing.T, model, text string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"model": model, "text": text})
	if err != nil {
		t.Fatalf("marshal draft body: %v", err)
	}
	return raw
}

func draftTestCatalog() pluginapi.HostModelCatalogResponse {
	return pluginapi.HostModelCatalogResponse{Models: []pluginapi.HostModelCatalogEntry{
		{ID: "judge", Providers: []string{"mock"}},
		{ID: "cheap-a", Providers: []string{"mock"}},
		{ID: "cheap-b", Providers: []string{"mock"}},
		{ID: "cheap-c", Providers: []string{"mock"}},
		{ID: "strong", Providers: []string{"mock"}},
	}}
}

func assertDraftStateUntouched(t *testing.T, snap *runtimeSnapshot, orderingBefore router.OrderingState) {
	t.Helper()
	if current.Load() != snap {
		t.Fatal("draft replaced the running snapshot")
	}
	if got := snap.engine.PreviewSnapshot(); !reflect.DeepEqual(got, orderingBefore) {
		t.Fatalf("draft changed live ordering state: before=%+v after=%+v", orderingBefore, got)
	}
	snap.intent.mu.Lock()
	values, prior := len(snap.intent.values), len(snap.intent.prior)
	snap.intent.mu.Unlock()
	if values != 0 || prior != 0 {
		t.Fatalf("draft polluted intent cache: values=%d prior=%d", values, prior)
	}
	snap.continuity.mu.Lock()
	turns, sessions := len(snap.continuity.turn), len(snap.continuity.session)
	snap.continuity.mu.Unlock()
	if turns != 0 || sessions != 0 {
		t.Fatalf("draft polluted continuity: turns=%d sessions=%d", turns, sessions)
	}
	strictState.mu.Lock()
	entries, pending := len(strictState.entries), len(strictState.pending)
	strictState.mu.Unlock()
	if entries != 0 || pending != 0 {
		t.Fatalf("draft polluted strict store: entries=%d pending=%d", entries, pending)
	}
	if got := len(recentEvents()); got != 0 {
		t.Fatalf("draft wrote route events: %d", got)
	}
}

func TestDraftPlainModelReturnsValidatedGroupWithoutSaving(t *testing.T) {
	isolatePluginState(t)
	snap, err := applySnapshot([]byte(draftTestConfigYAML()))
	if err != nil {
		t.Fatalf("applySnapshot: %v", err)
	}
	orderingBefore := snap.engine.PreviewSnapshot()
	groupText := `{"id":"draft","name":"Draft","routing":"order","classifier":"judge","members":["cheap-a","group/economy"],"rules":[{"intent":"hard","use":"cheap-a"}]}`
	host := &fakeHost{catalog: draftTestCatalog()}
	host.executeFn = func(req hostRequest) (pluginapi.HostModelExecutionResponse, error) {
		return draftResponseContent(groupText), nil
	}

	res := callManagementAPI(t, host, "POST", "/draft", draftRequestJSON(t, "judge", "route hard tasks to a strong model"), nil)
	if res.Status != 200 {
		t.Fatalf("draft status=%d body=%s", res.Status, res.Body)
	}
	group := decodeJSONMap(t, res.Body)
	if group["id"] != "draft" || group["classifier"] != "judge" || group["routing"] != "order" {
		t.Fatalf("draft group=%s", res.Body)
	}
	members := group["members"].([]any)
	if len(members) != 2 {
		t.Fatalf("draft members=%s", res.Body)
	}
	m0 := members[0].(map[string]any)
	m1 := members[1].(map[string]any)
	if m0["model"] != "cheap-a" || m1["group"] != "economy" {
		t.Fatalf("draft member order/shape=%s", res.Body)
	}
	rules := group["rules"].([]any)
	if len(rules) != 1 || rules[0].(map[string]any)["intent"] != "hard" || rules[0].(map[string]any)["use"] != "cheap-a" {
		t.Fatalf("draft rules=%s", res.Body)
	}
	if strings.Contains(string(res.Body), "disabled-group") {
		t.Fatalf("draft leaked disabled group: %s", res.Body)
	}

	calls := host.execCallsSnapshot()
	if len(calls) != 1 {
		t.Fatalf("draft model calls=%d", len(calls))
	}
	if calls[0].Model != "judge" || calls[0].Stream {
		t.Fatalf("draft call=%+v", calls[0])
	}
	body := string(calls[0].Body)
	if !strings.Contains(body, "Create a routing group") || !strings.Contains(body, "route hard tasks to a strong model") {
		t.Fatalf("draft prompt missing instructions/text: %s", body)
	}
	if !strings.Contains(body, "group/economy") || strings.Contains(body, "group/disabled-group") {
		t.Fatalf("draft prompt groups wrong: %s", body)
	}
	assertDraftStateUntouched(t, snap, orderingBefore)
}

func TestDraftGroupModelPlansLeafAndFallsBack(t *testing.T) {
	isolatePluginState(t)
	snap, err := applySnapshot([]byte(draftTestConfigYAML()))
	if err != nil {
		t.Fatalf("applySnapshot: %v", err)
	}
	orderingBefore := snap.engine.PreviewSnapshot()
	groupText := `{"id":"draft","classifier":"judge","members":["cheap-a","group/economy"],"rules":[{"intent":"hard","use":"cheap-a"}]}`

	host := &fakeHost{catalog: draftTestCatalog()}
	host.executeFn = func(req hostRequest) (pluginapi.HostModelExecutionResponse, error) {
		if req.Model == "judge" {
			return draftResponseContent(groupText), nil
		}
		return pluginapi.HostModelExecutionResponse{StatusCode: 500}, nil
	}
	res := callManagementAPI(t, host, "POST", "/draft", draftRequestJSON(t, "group/judge-pool", "draft via group"), nil)
	if res.Status != 200 {
		t.Fatalf("group draft status=%d body=%s", res.Status, res.Body)
	}
	calls := host.execCallsSnapshot()
	if len(calls) != 1 || calls[0].Model != "judge" {
		t.Fatalf("group draft calls=%+v", calls)
	}
	if decodeJSONMap(t, res.Body)["classifier"] != "judge" {
		t.Fatalf("group draft body=%s", res.Body)
	}
	assertDraftStateUntouched(t, snap, orderingBefore)

	// Primary leaf 503 is retried by the next plan candidate inside the draft.
	host2 := &fakeHost{catalog: draftTestCatalog()}
	host2.executeFn = func(req hostRequest) (pluginapi.HostModelExecutionResponse, error) {
		if req.Model == "judge" {
			return pluginapi.HostModelExecutionResponse{StatusCode: 503}, nil
		}
		if req.Model == "cheap-c" {
			return draftResponseContent(groupText), nil
		}
		return pluginapi.HostModelExecutionResponse{StatusCode: 400}, nil
	}
	res = callManagementAPI(t, host2, "POST", "/draft", draftRequestJSON(t, "group/judge-pool", "draft via group"), nil)
	if res.Status != 200 {
		t.Fatalf("group draft fallback status=%d body=%s", res.Status, res.Body)
	}
	calls = host2.execCallsSnapshot()
	if len(calls) != 2 || calls[0].Model != "judge" || calls[1].Model != "cheap-c" {
		t.Fatalf("group draft fallback calls=%+v", calls)
	}
	assertDraftStateUntouched(t, snap, orderingBefore)
}

func TestDraftRejectsUnavailableModelsBeforeCallingModel(t *testing.T) {
	isolatePluginState(t)
	if _, err := applySnapshot([]byte(draftTestConfigYAML())); err != nil {
		t.Fatalf("applySnapshot: %v", err)
	}
	host := &fakeHost{catalog: draftTestCatalog()}
	host.executeFn = func(req hostRequest) (pluginapi.HostModelExecutionResponse, error) {
		t.Fatalf("model must not be called for rejected drafts: %+v", req)
		return pluginapi.HostModelExecutionResponse{}, nil
	}
	cases := []struct {
		model  string
		status int
		code   string
	}{
		{"group/disabled-group", 422, "draft_model_disabled"},
		{"group/nope", 422, "draft_model_unavailable"},
		{"not-a-model", 422, "draft_model_unavailable"},
	}
	for _, tc := range cases {
		res := callManagementAPI(t, host, "POST", "/draft", draftRequestJSON(t, tc.model, "route hard tasks"), nil)
		if res.Status != tc.status {
			t.Fatalf("%s status=%d body=%s", tc.model, res.Status, res.Body)
		}
		if got := decodeJSONMap(t, res.Body)["error"]; got != tc.code {
			t.Fatalf("%s error=%v want %s body=%s", tc.model, got, tc.code, res.Body)
		}
		if len(host.execCallsSnapshot()) != 0 {
			t.Fatalf("%s called the model", tc.model)
		}
	}

	// Catalog failure is a 502, never "model disappeared".
	catHost := &fakeHost{catalogErr: fmt.Errorf("catalog-down")}
	res := callManagementAPI(t, catHost, "POST", "/draft", draftRequestJSON(t, "judge", "route hard tasks"), nil)
	if res.Status != 502 || decodeJSONMap(t, res.Body)["error"] != "catalog_unavailable" {
		t.Fatalf("catalog failure draft status=%d body=%s", res.Status, res.Body)
	}
	if strings.Contains(string(res.Body), "catalog-down") {
		t.Fatalf("catalog error leaked: %s", res.Body)
	}

	// Unconfigured plugin.
	isolatePluginState(t)
	res = callManagementAPI(t, &fakeHost{catalog: draftTestCatalog()}, "POST", "/draft", draftRequestJSON(t, "judge", "route"), nil)
	if res.Status != 503 || decodeJSONMap(t, res.Body)["error"] != "not_configured" {
		t.Fatalf("unconfigured draft status=%d body=%s", res.Status, res.Body)
	}
}

func TestDraftRequestValidation(t *testing.T) {
	isolatePluginState(t)
	if _, err := applySnapshot([]byte(draftTestConfigYAML())); err != nil {
		t.Fatalf("applySnapshot: %v", err)
	}
	host := &fakeHost{catalog: draftTestCatalog()}
	host.executeFn = func(req hostRequest) (pluginapi.HostModelExecutionResponse, error) {
		t.Fatalf("invalid request must not call model")
		return pluginapi.HostModelExecutionResponse{}, nil
	}
	res := callManagementAPI(t, host, "POST", "/draft", []byte(`{"model":"judge","text":"x","extra":true}`), nil)
	if res.Status != 400 || decodeJSONMap(t, res.Body)["error"] != "invalid_request" {
		t.Fatalf("unknown field draft status=%d body=%s", res.Status, res.Body)
	}
	res = callManagementAPI(t, host, "POST", "/draft", draftRequestJSON(t, "judge", "   "), nil)
	if res.Status != 422 {
		t.Fatalf("empty text status=%d body=%s", res.Status, res.Body)
	}
	if issueHasPath(decodeJSONMap(t, res.Body), "text") == false {
		t.Fatalf("empty text issues=%s", res.Body)
	}
	res = callManagementAPI(t, host, "POST", "/draft", draftRequestJSON(t, "judge", strings.Repeat("长", 4001)), nil)
	if res.Status != 422 || !issueHasPath(decodeJSONMap(t, res.Body), "text") {
		t.Fatalf("long text status=%d body=%s", res.Status, res.Body)
	}
	big, _ := json.Marshal(map[string]any{"model": "judge", "text": strings.Repeat("a", managementMaxBodyBytes)})
	res = callManagementAPI(t, host, "POST", "/draft", big, nil)
	if res.Status != 413 || decodeJSONMap(t, res.Body)["error"] != "request_too_large" {
		t.Fatalf("oversize draft status=%d body=%s", res.Status, res.Body)
	}
	if len(host.execCallsSnapshot()) != 0 {
		t.Fatal("invalid draft request reached the model")
	}
}

func issueHasPath(body map[string]any, path string) bool {
	issues, ok := body["issues"].([]any)
	if !ok {
		return false
	}
	for _, it := range issues {
		if it.(map[string]any)["path"] == path {
			return true
		}
	}
	return false
}

func TestDraftRetriesLimitedAndValidatesStrictly(t *testing.T) {
	isolatePluginState(t)
	_, err := applySnapshot([]byte(draftTestConfigYAML()))
	if err != nil {
		t.Fatalf("applySnapshot: %v", err)
	}

	// Always-invalid output: exactly three model calls, then 502 with no raw output.
	badHost := &fakeHost{catalog: draftTestCatalog()}
	badHost.executeFn = func(req hostRequest) (pluginapi.HostModelExecutionResponse, error) {
		return draftResponseContent("not a json object"), nil
	}
	res := callManagementAPI(t, badHost, "POST", "/draft", draftRequestJSON(t, "judge", "route hard tasks"), nil)
	if res.Status != 502 || decodeJSONMap(t, res.Body)["error"] != "draft_failed" {
		t.Fatalf("invalid output draft status=%d body=%s", res.Status, res.Body)
	}
	if strings.Contains(string(res.Body), "not a json object") {
		t.Fatalf("draft failure leaked model output: %s", res.Body)
	}
	calls := badHost.execCallsSnapshot()
	if len(calls) != 3 {
		t.Fatalf("draft attempts=%d want 3", len(calls))
	}
	if strings.Contains(string(calls[0].Body), "Your last response was rejected") {
		t.Fatalf("first attempt should not contain correction: %s", calls[0].Body)
	}
	if !strings.Contains(string(calls[1].Body), "Your last response was rejected") || !strings.Contains(string(calls[2].Body), "Your last response was rejected") {
		t.Fatalf("retry prompts missing correction notice")
	}

	// First attempt references a disabled group, second misses the classifier,
	// third is valid: corrections are applied and the valid draft is returned.
	valid := `{"id":"draft","name":"Draft","routing":"order","classifier":"judge","members":["cheap-a","group/economy"],"rules":[{"intent":"hard","use":"cheap-a"}]}`
	disabledRef := `{"id":"draft","routing":"order","classifier":"judge","members":["cheap-a","group/disabled-group"],"rules":[{"intent":"hard","use":"cheap-a"}]}`
	missingClassifier := `{"id":"draft","routing":"order","members":["cheap-a"],"rules":[{"intent":"hard","use":"cheap-a"}]}`
	seq := 0
	host := &fakeHost{catalog: draftTestCatalog()}
	host.executeFn = func(req hostRequest) (pluginapi.HostModelExecutionResponse, error) {
		seq++
		switch seq {
		case 1:
			return draftResponseContent(disabledRef), nil
		case 2:
			return draftResponseContent(missingClassifier), nil
		default:
			return draftResponseContent(valid), nil
		}
	}
	res = callManagementAPI(t, host, "POST", "/draft", draftRequestJSON(t, "judge", "route hard tasks"), nil)
	if res.Status != 200 {
		t.Fatalf("corrected draft status=%d body=%s", res.Status, res.Body)
	}
	if len(host.execCallsSnapshot()) != 3 {
		t.Fatalf("corrected draft calls=%d want 3", len(host.execCallsSnapshot()))
	}
	if decodeJSONMap(t, res.Body)["classifier"] != "judge" {
		t.Fatalf("corrected draft body=%s", res.Body)
	}

	// Unknown draft field and unsupported strategy are rejected before retry.
	unknownField := `{"id":"draft","routing":"order","members":["cheap-a"],"surprise":1}`
	strategy := `{"id":"draft","routing":"smart","members":["cheap-a"]}`
	seq = 0
	host2 := &fakeHost{catalog: draftTestCatalog()}
	host2.executeFn = func(req hostRequest) (pluginapi.HostModelExecutionResponse, error) {
		seq++
		if seq == 1 {
			return draftResponseContent(unknownField), nil
		}
		if seq == 2 {
			return draftResponseContent(strategy), nil
		}
		return draftResponseContent(valid), nil
	}
	res = callManagementAPI(t, host2, "POST", "/draft", draftRequestJSON(t, "judge", "route hard tasks"), nil)
	if res.Status != 200 || len(host2.execCallsSnapshot()) != 3 {
		t.Fatalf("strict retry status=%d calls=%d body=%s", res.Status, len(host2.execCallsSnapshot()), res.Body)
	}
}

func TestDraftIDCollisionAndGroupRoundTrip(t *testing.T) {
	isolatePluginState(t)
	extra := []string{
		"  - id: draft",
		"    members: [cheap-a]",
		"  - id: draft-2",
		"    disabled: true",
		"    members: [cheap-b]",
	}
	if _, err := applySnapshot([]byte(draftTestConfigYAML(extra...))); err != nil {
		t.Fatalf("applySnapshot: %v", err)
	}
	content := `{"id":"draft","name":"Draft","routing":"order","classifier":"judge","members":[{"group":"economy"},"cheap-a"],"rules":[{"intent":"hard","use":"group/economy"}]}`
	host := &fakeHost{catalog: draftTestCatalog()}
	host.executeFn = func(req hostRequest) (pluginapi.HostModelExecutionResponse, error) {
		return draftResponseContent(content), nil
	}
	res := callManagementAPI(t, host, "POST", "/draft", draftRequestJSON(t, "judge", "route via existing group"), nil)
	if res.Status != 200 {
		t.Fatalf("collision draft status=%d body=%s", res.Status, res.Body)
	}
	group := decodeJSONMap(t, res.Body)
	if group["id"] != "draft-3" {
		t.Fatalf("draft id=%v want draft-3 body=%s", group["id"], res.Body)
	}
	members := group["members"].([]any)
	if len(members) != 2 || members[0].(map[string]any)["group"] != "economy" || members[1].(map[string]any)["model"] != "cheap-a" {
		t.Fatalf("draft members=%s", res.Body)
	}
	rules := group["rules"].([]any)
	if len(rules) != 1 || rules[0].(map[string]any)["use"] != "group/economy" {
		t.Fatalf("draft rule group ref=%s", res.Body)
	}
}

func TestDraftAllowlistNotLimitedByPromptCap(t *testing.T) {
	isolatePluginState(t)
	if _, err := applySnapshot([]byte(draftTestConfigYAML())); err != nil {
		t.Fatalf("applySnapshot: %v", err)
	}
	models := make([]pluginapi.HostModelCatalogEntry, 0, 250)
	for i := 1; i <= 250; i++ {
		models = append(models, pluginapi.HostModelCatalogEntry{ID: fmt.Sprintf("m%03d", i), Providers: []string{"mock"}})
	}
	host := &fakeHost{catalog: pluginapi.HostModelCatalogResponse{Models: models}}
	content := `{"id":"draft","routing":"order","members":["m220","m250"]}`
	host.executeFn = func(req hostRequest) (pluginapi.HostModelExecutionResponse, error) {
		body := string(req.Body)
		if !strings.Contains(body, "m250") || !strings.Contains(body, "truncated") {
			t.Fatalf("prompt must keep selected model and mention truncation: %s", body)
		}
		if strings.Contains(body, "m220") {
			t.Fatalf("test precondition: m220 should be outside the 200-item prompt list: %s", body)
		}
		return draftResponseContent(content), nil
	}
	res := callManagementAPI(t, host, "POST", "/draft", draftRequestJSON(t, "m250", "pick far models"), nil)
	if res.Status != 200 {
		t.Fatalf("far model draft status=%d body=%s", res.Status, res.Body)
	}
	members := decodeJSONMap(t, res.Body)["members"].([]any)
	if len(members) != 2 || members[0].(map[string]any)["model"] != "m220" || members[1].(map[string]any)["model"] != "m250" {
		t.Fatalf("far model draft members=%s", res.Body)
	}
}

func TestDraftModelTransportFailureMapsTo502(t *testing.T) {
	isolatePluginState(t)
	if _, err := applySnapshot([]byte(draftTestConfigYAML())); err != nil {
		t.Fatalf("applySnapshot: %v", err)
	}
	host := &fakeHost{catalog: draftTestCatalog()}
	host.executeFn = func(req hostRequest) (pluginapi.HostModelExecutionResponse, error) {
		return pluginapi.HostModelExecutionResponse{StatusCode: 401, Body: []byte("raw upstream secret body")}, nil
	}
	res := callManagementAPI(t, host, "POST", "/draft", draftRequestJSON(t, "judge", "route hard tasks"), nil)
	if res.Status != 502 || decodeJSONMap(t, res.Body)["error"] != "draft_failed" {
		t.Fatalf("model failure draft status=%d body=%s", res.Status, res.Body)
	}
	if strings.Contains(string(res.Body), "raw upstream") || strings.Contains(string(res.Body), "401") {
		t.Fatalf("draft failure leaked upstream details: %s", res.Body)
	}
	if len(host.execCallsSnapshot()) != 1 {
		t.Fatalf("plain model transport failure should not retry: calls=%d", len(host.execCallsSnapshot()))
	}
}
