package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type mgmtResponse struct {
	Status  int
	Headers http.Header
	Body    []byte
}

func callManagementAPI(t *testing.T, host hostCaller, method, suffix string, body []byte, query url.Values) mgmtResponse {
	t.Helper()
	req := managementRequest{HostCallbackID: "cb-mgmt"}
	req.Method = method
	req.Path = "/v8/management/plugin-routes/magpie-router-group/plugins/magpie-router-group" + suffix
	req.Query = query
	req.Body = body
	res := handleManagementRequest(host, req)
	if res == nil {
		t.Fatalf("%s %s returned nil result", method, suffix)
	}
	mr, ok := res.Data.(pluginapi.ManagementResponse)
	if !ok {
		t.Fatalf("%s %s unexpected result type %T", method, suffix, res.Data)
	}
	got := mr.Headers.Get("Content-Type")
	if got != "application/json; charset=utf-8" && !strings.HasPrefix(got, "text/html") {
		t.Fatalf("%s %s Content-Type=%q", method, suffix, got)
	}
	if mr.Headers.Get("Cache-Control") != "no-store" {
		t.Fatalf("%s %s Cache-Control=%q", method, suffix, mr.Headers.Get("Cache-Control"))
	}
	return mgmtResponse{Status: mr.StatusCode, Headers: mr.Headers, Body: mr.Body}
}

func decodeJSONMap(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode JSON %q: %v", string(body), err)
	}
	return out
}

func managementTestConfigYAML() string {
	return strings.Join([]string{
		"enabled: true",
		"groups:",
		"  - id: economy",
		"    name: 经济组",
		"    routing: rotate",
		"    members: [cheap-a, cheap-b]",
		"  - id: judges",
		"    name: 判定池",
		"    members: [judge]",
		"  - id: coding",
		"    name: 编程",
		"    routing: order",
		"    members: [strong, group/economy]",
		"    classifier: group/judges",
		"    groupEfforts:",
		"      group/economy: high",
		"    rules:",
		"      - images: true",
		"        use: strong",
		"      - intent: 复杂代码",
		"        use: strong",
		"        more: [group/economy]",
		"      - intent: 简单问答",
		"        use: group/economy",
		"      - where:",
		"          - {field: last, op: contains, value: hit}",
		"        intent: 带词意图",
		"        use: strong",
		"  - id: quick",
		"    routing: manual",
		"    members: [strong, group/economy]",
		"    pick: group/economy",
		"  - id: other",
		"    members: [strong]",
		"  - id: disabled-group",
		"    disabled: true",
		"    members: [strong]",
	}, "\n") + "\n"
}

func TestCatalogMergesGroupsAndProjectsAccounts(t *testing.T) {
	isolatePluginState(t)
	snap, err := applySnapshot([]byte(managementTestConfigYAML()))
	if err != nil {
		t.Fatalf("applySnapshot: %v", err)
	}
	host := &fakeHost{
		catalog: pluginapi.HostModelCatalogResponse{Models: []pluginapi.HostModelCatalogEntry{
			{ID: "strong", Object: "model", DisplayName: "Strong", Providers: []string{"mock"}},
			{ID: "strong", Object: "model", DisplayName: "Strong", Providers: []string{"alt"}},
			{ID: "group/judges", Object: "model", DisplayName: "stale"},
			{ID: "cheap-a", Object: "model", Providers: []string{"mock"}},
		}},
		authModels: pluginapi.HostAuthModelsResponse{Credentials: []pluginapi.HostAuthModels{
			{ID: "id-a", AuthIndex: "0", Provider: "mock", Models: []string{"strong", "cheap-a"}},
			{ID: "id-b", AuthIndex: "1", Provider: "mock", Models: []string{"strong"}},
		}},
		authFiles: []pluginapi.HostAuthFileEntry{
			{ID: "id-a", AuthIndex: "0", Provider: "mock", Label: "账号 1", Status: "active", Email: "secret@example.com", Name: "file-secret.json"},
			{ID: "id-b", AuthIndex: "1", Provider: "mock", Label: "账号 2", Disabled: true},
		},
	}

	res := callManagementAPI(t, host, "GET", "/catalog", nil, nil)
	if res.Status != 200 {
		t.Fatalf("catalog status=%d body=%s", res.Status, res.Body)
	}
	if strings.Contains(string(res.Body), "stale") {
		t.Fatalf("catalog leaked stale/disabled entries: %s", res.Body)
	}
	body := decodeJSONMap(t, res.Body)
	if body["contract_version"].(float64) != 1 {
		t.Fatalf("contract_version=%v", body["contract_version"])
	}
	if body["runtime_config_revision"] != snap.revision || snap.revision == "" {
		t.Fatalf("revision=%v snap=%q", body["runtime_config_revision"], snap.revision)
	}
	if body["accounts_status"] != "not_requested" {
		t.Fatalf("accounts_status=%v", body["accounts_status"])
	}
	models := body["models"].([]any)
	if len(models) != 7 {
		t.Fatalf("models len=%d: %s", len(models), res.Body)
	}
	first := models[0].(map[string]any)
	if first["id"] != "strong" || first["display_name"] != "Strong" {
		t.Fatalf("first model=%v", first)
	}
	provs := first["providers"].([]any)
	if len(provs) != 2 || provs[0] != "mock" || provs[1] != "alt" {
		t.Fatalf("merged providers=%v", provs)
	}
	if models[1].(map[string]any)["id"] != "cheap-a" {
		t.Fatalf("second model=%v", models[1])
	}
	groupModel := models[2].(map[string]any)
	if groupModel["id"] != "group/economy" || groupModel["kind"] != "group" || groupModel["display_name"] != "经济组" || groupModel["owned_by"] != pluginID {
		t.Fatalf("synthetic group model=%v", groupModel)
	}
	for i := 3; i < len(models); i++ {
		id := models[i].(map[string]any)["id"].(string)
		if !strings.HasPrefix(id, "group/") || id == "group/disabled-group" {
			t.Fatalf("unexpected synthetic row %d: %v", i, models[i])
		}
	}

	groups := body["groups"].([]any)
	if len(groups) != 6 {
		t.Fatalf("groups len=%d: %s", len(groups), res.Body)
	}
	var coding map[string]any
	for _, g := range groups {
		gm := g.(map[string]any)
		if gm["id"] == "coding" {
			coding = gm
		}
		if gm["id"] == "disabled-group" && gm["disabled"] != true {
			t.Fatalf("disabled group not marked: %v", gm)
		}
	}
	if coding == nil || coding["ref"] != "group/coding" || coding["name"] != "编程" || coding["disabled"] != false {
		t.Fatalf("coding row=%v", coding)
	}
	refs := coding["references"].([]any)
	wantRefs := []string{"group/economy", "group/judges"}
	if len(refs) != len(wantRefs) {
		t.Fatalf("references=%v", refs)
	}
	for i, ref := range wantRefs {
		if refs[i] != ref {
			t.Fatalf("references[%d]=%v want %s", i, refs[i], ref)
		}
	}
	for _, g := range groups {
		gm := g.(map[string]any)
		if gm["id"] == "quick" {
			qrefs := gm["references"].([]any)
			if len(qrefs) != 1 || qrefs[0] != "group/economy" {
				t.Fatalf("quick references=%v", qrefs)
			}
		}
	}
	if accs, ok := body["accounts"].([]any); !ok || len(accs) != 0 {
		t.Fatalf("accounts should be empty array when not requested: %s", res.Body)
	}
	if _, ok := body["warnings"].([]any); !ok {
		t.Fatalf("warnings should be array: %s", res.Body)
	}

	res = callManagementAPI(t, host, "GET", "/catalog", nil, url.Values{"include_accounts": {"1"}})
	if res.Status != 200 {
		t.Fatalf("catalog accounts status=%d body=%s", res.Status, res.Body)
	}
	raw := string(res.Body)
	for _, forbidden := range []string{"secret@example.com", "file-secret.json", "auth_index", "AuthIndex"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("catalog leaked %q: %s", forbidden, raw)
		}
	}
	body = decodeJSONMap(t, res.Body)
	if body["accounts_status"] != "available" {
		t.Fatalf("accounts_status=%v", body["accounts_status"])
	}
	accounts := body["accounts"].([]any)
	if len(accounts) != 2 {
		t.Fatalf("accounts=%v", accounts)
	}
	accA := accounts[0].(map[string]any)
	if accA["id"] != "id-a" || accA["provider"] != "mock" || accA["label"] != "账号 1" || accA["status"] != "available" {
		t.Fatalf("account[0]=%v", accA)
	}
	accB := accounts[1].(map[string]any)
	if accB["id"] != "id-b" || accB["status"] != "disabled" {
		t.Fatalf("account[1]=%v", accB)
	}

	bad := callManagementAPI(t, host, "GET", "/catalog", nil, url.Values{"include_accounts": {"2"}})
	if bad.Status != 400 {
		t.Fatalf("include_accounts=2 status=%d body=%s", bad.Status, bad.Body)
	}
	if decodeJSONMap(t, bad.Body)["error"] != "invalid_request" {
		t.Fatalf("invalid include_accounts error=%s", bad.Body)
	}
}

func TestCatalogFailureAndAccountFailureNeverMasquerade(t *testing.T) {
	isolatePluginState(t)
	if _, err := applySnapshot([]byte(managementTestConfigYAML())); err != nil {
		t.Fatalf("applySnapshot: %v", err)
	}
	catErrHost := &fakeHost{catalogErr: fmt.Errorf("super-secret-catalog-down")}
	res := callManagementAPI(t, catErrHost, "GET", "/catalog", nil, nil)
	if res.Status != 502 {
		t.Fatalf("catalog failure status=%d body=%s", res.Status, res.Body)
	}
	body := decodeJSONMap(t, res.Body)
	if body["error"] != "catalog_unavailable" || strings.Contains(string(res.Body), "super-secret") {
		t.Fatalf("catalog failure body=%s", res.Body)
	}

	accErrHost := &fakeHost{authModelsErr: fmt.Errorf("super-secret-auth-down")}
	res = callManagementAPI(t, accErrHost, "GET", "/catalog", nil, url.Values{"include_accounts": {"1"}})
	if res.Status != 200 {
		t.Fatalf("account failure should stay 200 with warning, got %d body=%s", res.Status, res.Body)
	}
	if strings.Contains(string(res.Body), "super-secret") {
		t.Fatalf("account failure leaked raw error: %s", res.Body)
	}
	body = decodeJSONMap(t, res.Body)
	if body["accounts_status"] != "unavailable" {
		t.Fatalf("accounts_status=%v", body["accounts_status"])
	}
	if len(body["accounts"].([]any)) != 0 {
		t.Fatalf("accounts should be empty on failure: %s", res.Body)
	}
	foundWarning := false
	for _, w := range body["warnings"].([]any) {
		wm := w.(map[string]any)
		if wm["code"] == "accounts_unavailable" {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("missing accounts_unavailable warning: %s", res.Body)
	}
	if len(body["models"].([]any)) == 0 || len(body["groups"].([]any)) == 0 {
		t.Fatalf("catalog data lost during account failure: %s", res.Body)
	}

	isolatePluginState(t)
	res = callManagementAPI(t, &fakeHost{}, "GET", "/catalog", nil, nil)
	if res.Status != 503 || decodeJSONMap(t, res.Body)["error"] != "not_configured" {
		t.Fatalf("unconfigured catalog status=%d body=%s", res.Status, res.Body)
	}
}

func TestValidateEndpointShapeAndRevision(t *testing.T) {
	isolatePluginState(t)
	validBody := []byte("{\"enabled\":true,\"groups\":[{\"id\":\"g\",\"name\":\"G\",\"routing\":\"order\",\"members\":[\"future-model\"],\"classifier\":\"future-judge\",\"rules\":[{\"intent\":\"hard\",\"use\":\"future-model\"}]}]}")
	res := callManagementAPI(t, &fakeHost{}, "POST", "/validate", validBody, nil)
	if res.Status != 200 {
		t.Fatalf("validate status=%d body=%s", res.Status, res.Body)
	}
	body := decodeJSONMap(t, res.Body)
	if body["valid"] != true || body["config_revision"] == "" {
		t.Fatalf("validate body=%s", res.Body)
	}
	if _, ok := body["warnings"].([]any); !ok {
		t.Fatalf("validate warnings must be array: %s", res.Body)
	}
	snap, err := applySnapshot(validBody)
	if err != nil {
		t.Fatalf("applySnapshot: %v", err)
	}
	if body["config_revision"] != snap.revision {
		t.Fatalf("validate revision mismatch: %v vs %q", body["config_revision"], snap.revision)
	}

	yamlBody := []byte("enabled: true\ngroups:\n  - id: g\n    members: [m]\n")
	res = callManagementAPI(t, nil, "POST", "/validate", yamlBody, nil)
	if res.Status != 200 || decodeJSONMap(t, res.Body)["valid"] != true {
		t.Fatalf("yaml validate status=%d body=%s", res.Status, res.Body)
	}

	cases := []struct {
		name string
		body string
		code string
	}{
		{"unknown_group_field", "{\"groups\":[{\"id\":\"g\",\"members\":[\"m\"],\"surprise\":true}]}", "unknown_field"},
		{"unsupported_strategy", "{\"groups\":[{\"id\":\"g\",\"routing\":\"smart\",\"members\":[\"m\"]}]}", "unsupported_strategy"},
		{"cycle", "{\"groups\":[{\"id\":\"a\",\"members\":[\"group/b\"]},{\"id\":\"b\",\"members\":[\"group/a\"]}]}", "group_cycle"},
		{"unknown_ref", "{\"groups\":[{\"id\":\"a\",\"members\":[\"group/missing\"]}]}", "unknown_group"},
	}
	for _, tc := range cases {
		res := callManagementAPI(t, nil, "POST", "/validate", []byte(tc.body), nil)
		if res.Status != 400 {
			t.Fatalf("%s status=%d body=%s", tc.name, res.Status, res.Body)
		}
		eb := decodeJSONMap(t, res.Body)
		if eb["error"] != "validation_failed" {
			t.Fatalf("%s error=%s", tc.name, res.Body)
		}
		issues, ok := eb["issues"].([]any)
		if !ok || len(issues) == 0 {
			t.Fatalf("%s issues=%s", tc.name, res.Body)
		}
		found := false
		for _, it := range issues {
			im := it.(map[string]any)
			if im["code"] == tc.code {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s expected issue code %s: %s", tc.name, tc.code, res.Body)
		}
	}

	big := []byte(strings.Repeat("a", managementMaxBodyBytes+1))
	res = callManagementAPI(t, nil, "POST", "/validate", big, nil)
	if res.Status != 413 || decodeJSONMap(t, res.Body)["error"] != "request_too_large" {
		t.Fatalf("oversize validate status=%d body=%s", res.Status, res.Body)
	}
}

func TestEventsAndGalleryKeepLegacyContract(t *testing.T) {
	isolatePluginState(t)
	recordRouteEvent(routeEvent{Group: "group/g", Model: "m1", Provider: "mock", Path: []string{"group/g"}, Reason: "rule_use", Status: "success", Intent: "复杂代码", Effort: "high"})
	res := callManagementAPI(t, nil, "GET", "/events", nil, nil)
	if res.Status != 200 {
		t.Fatalf("events status=%d", res.Status)
	}
	body := decodeJSONMap(t, res.Body)
	evs := body["events"].([]any)
	if len(evs) != 1 {
		t.Fatalf("events=%s", res.Body)
	}
	ev := evs[0].(map[string]any)
	for _, key := range []string{"time", "group", "intent", "model", "provider", "path", "reason", "status", "effort"} {
		if _, ok := ev[key]; !ok {
			t.Fatalf("event missing %q: %s", key, res.Body)
		}
	}

	badID := callManagementAPI(t, nil, "GET", "/gallery", nil, url.Values{"id": {"NOT-AN-ID"}})
	if badID.Status != 400 {
		t.Fatalf("gallery bad id status=%d body=%s", badID.Status, badID.Body)
	}
	badPage := callManagementAPI(t, nil, "GET", "/gallery", nil, url.Values{"page": {"-1"}})
	if badPage.Status != 400 {
		t.Fatalf("gallery bad page status=%d body=%s", badPage.Status, badPage.Body)
	}
	badQuery := callManagementAPI(t, nil, "GET", "/gallery", nil, url.Values{"q": {strings.Repeat("x", 61)}})
	if badQuery.Status != 400 {
		t.Fatalf("gallery long query status=%d body=%s", badQuery.Status, badQuery.Body)
	}

	gh := &galleryTestHost{resp: pluginapi.HTTPResponse{StatusCode: 200, Body: []byte("{\"groups\":[{\"id\":\"abcdefghijkl\"}],\"more\":false}")}}
	res = callManagementAPI(t, gh, "GET", "/gallery", nil, url.Values{"q": {"code"}, "sort": {"hot"}, "page": {"2"}})
	if res.Status != 200 || !strings.Contains(string(res.Body), "abcdefghijkl") {
		t.Fatalf("gallery list status=%d body=%s", res.Status, res.Body)
	}
	if gh.url != "https://usemagpie.ai/api/groups?page=2&q=code&sort=hot" {
		t.Fatalf("gallery list url=%q", gh.url)
	}
	res = callManagementAPI(t, gh, "GET", "/gallery", nil, url.Values{"id": {"abcdefghijkl"}})
	if res.Status != 200 || gh.url != "https://usemagpie.ai/api/groups/abcdefghijkl" {
		t.Fatalf("gallery id status=%d url=%q", res.Status, gh.url)
	}
	gh.err = fmt.Errorf("secret upstream failure")
	res = callManagementAPI(t, gh, "GET", "/gallery", nil, url.Values{"id": {"abcdefghijkl"}})
	if res.Status != 502 || strings.Contains(string(res.Body), "secret") {
		t.Fatalf("gallery failure status=%d body=%s", res.Status, res.Body)
	}

	nf := callManagementAPI(t, nil, "GET", "/does-not-exist", nil, nil)
	if nf.Status != 404 || decodeJSONMap(t, nf.Body)["error"] != "not_found" {
		t.Fatalf("unknown route status=%d body=%s", nf.Status, nf.Body)
	}
	wrongMethod := callManagementAPI(t, nil, "GET", "/preview", nil, nil)
	if wrongMethod.Status != 404 {
		t.Fatalf("GET preview status=%d body=%s", wrongMethod.Status, wrongMethod.Body)
	}

	uiRes := callManagementAPI(t, nil, "GET", "/ui", nil, nil)
	if uiRes.Status != 200 || uiRes.Headers.Get("Content-Type") != "text/html; charset=utf-8" || len(uiRes.Body) == 0 {
		t.Fatalf("ui status=%d type=%q len=%d", uiRes.Status, uiRes.Headers.Get("Content-Type"), len(uiRes.Body))
	}
	if csp := uiRes.Headers.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'self'") {
		t.Fatalf("ui Content-Security-Policy = %q, want same-origin iframe embedding", csp)
	}
	// AdGuard's generic cosmetic filters hide .adv-block with !important, which
	// makes the advanced-settings panel render with no visible content.
	uiBody := string(uiRes.Body)
	if strings.Contains(uiBody, ".adv-block{") || strings.Contains(uiBody, "'adv-block'") {
		t.Fatal("management UI uses .adv-block, which is hidden by browser ad blockers")
	}

	routes := managementRoutes()
	if len(routes) != 7 {
		t.Fatalf("routes=%v", routes)
	}
	seen := map[string]bool{}
	for _, r := range routes {
		m := r.(map[string]any)
		seen[m["Method"].(string)+" "+m["Path"].(string)] = true
	}
	for _, want := range []string{
		"GET /plugins/magpie-router-group/catalog",
		"POST /plugins/magpie-router-group/validate",
		"POST /plugins/magpie-router-group/preview",
		"POST /plugins/magpie-router-group/simulate",
		"POST /plugins/magpie-router-group/draft",
		"GET /plugins/magpie-router-group/events",
		"GET /plugins/magpie-router-group/gallery",
	} {
		if !seen[want] {
			t.Fatalf("missing route %q in %v", want, routes)
		}
	}
}

type galleryTestHost struct {
	url  string
	resp pluginapi.HTTPResponse
	err  error
}

func (g *galleryTestHost) Do(method string, in, out any, _ bool) error {
	if method != pluginabi.MethodHostHTTPDo {
		return fmt.Errorf("unexpected method %s", method)
	}
	req, ok := in.(wire.HTTPRequest)
	if !ok {
		return fmt.Errorf("unexpected request type")
	}
	g.url = req.URL
	if g.err != nil {
		return g.err
	}
	if out != nil {
		*out.(*pluginapi.HTTPResponse) = g.resp
	}
	return nil
}
