package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
)

const (
	managementContractVersion = 1
	managementMaxBodyBytes    = 512 * 1024
)

var galleryIDPattern = regexp.MustCompile(`^[a-z2-7]{12}$`)

// apiErrorBody is the single error shape for plugin management endpoints.
type apiErrorBody struct {
	Error   string         `json:"error"`
	Message string         `json:"message"`
	Issues  []router.Issue `json:"issues,omitempty"`
}

var errTrailingJSON = errors.New("unexpected trailing JSON data")

func writeJSONResult(status int, value any) *wire.Result {
	raw, err := json.Marshal(value)
	if err != nil {
		return managementJSON(500, []byte(`{"error":"internal_error","message":"内部错误"}`))
	}
	return managementJSON(status, raw)
}

func writeErrorResult(status int, code, message string, issues []router.Issue) *wire.Result {
	body := apiErrorBody{Error: code, Message: message}
	if len(issues) > 0 {
		body.Issues = issues
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return managementJSON(status, []byte(`{"error":"internal_error","message":"内部错误"}`))
	}
	return managementJSON(status, raw)
}

// decodeStrictJSON decodes exactly one JSON value and rejects unknown fields,
// wrong types and trailing data. Request bodies are never echoed back.
func decodeStrictJSON(body []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errTrailingJSON
		}
		return err
	}
	return nil
}

func nonNilIssues(err error) []router.Issue {
	issues := router.Issues(err)
	if issues == nil {
		return []router.Issue{}
	}
	return issues
}

// managementRoutes registers explicit method+path management routes. The host
// enforces authentication and plugin generation before dispatching here.
func managementRoutes() []any {
	prefix := "/plugins/" + pluginID
	routes := []struct {
		method string
		path   string
	}{
		{"GET", "/catalog"},
		{"GET", "/gallery"},
		{"GET", "/events"},
		{"POST", "/draft"},
		{"POST", "/validate"},
		{"POST", "/preview"},
		{"POST", "/simulate"},
	}
	out := make([]any, 0, len(routes))
	for _, r := range routes {
		out = append(out, map[string]any{"Method": r.method, "Path": prefix + r.path})
	}
	return out
}

func handleManagement(call *wire.Call, req managementRequest) (*wire.Result, error) {
	var host hostCaller
	if call != nil {
		host = call.HostClient()
	}
	return handleManagementRequest(host, req), nil
}

func handleManagementRequest(host hostCaller, req managementRequest) *wire.Result {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	path := strings.TrimSpace(req.Path)
	switch {
	case (method == "GET" || method == "HEAD") && strings.HasSuffix(path, "/ui"):
		return managementUIResult()
	case method == "GET" && strings.HasSuffix(path, "/catalog"):
		return handleCatalog(host, req)
	case method == "POST" && strings.HasSuffix(path, "/validate"):
		return handleValidate(req)
	case method == "POST" && strings.HasSuffix(path, "/preview"):
		return handlePlanRequest(host, req, false)
	case method == "POST" && strings.HasSuffix(path, "/simulate"):
		return handlePlanRequest(host, req, true)
	case method == "POST" && strings.HasSuffix(path, "/draft"):
		return handleDraft(host, req)
	case method == "GET" && strings.HasSuffix(path, "/events"):
		return handleEvents()
	case method == "GET" && strings.HasSuffix(path, "/gallery"):
		return handleGallery(host, req)
	default:
		return writeErrorResult(404, "not_found", "接口不存在", nil)
	}
}

func managementUIResult() *wire.Result {
	return &wire.Result{Data: pluginapi.ManagementResponse{
		StatusCode: 200,
		Headers: http.Header{
			"Content-Type":            []string{"text/html; charset=utf-8"},
			"Cache-Control":           []string{"no-store"},
			"Content-Security-Policy": []string{"default-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'"},
		},
		Body: ui,
	}}
}

type catalogModelRow struct {
	pluginapi.HostModelCatalogEntry
	Kind string `json:"kind,omitempty"`
}

type catalogGroupRow struct {
	ID         string   `json:"id"`
	Ref        string   `json:"ref"`
	Name       string   `json:"name"`
	Disabled   bool     `json:"disabled"`
	References []string `json:"references"`
}

type catalogResponse struct {
	ContractVersion       int               `json:"contract_version"`
	RuntimeConfigRevision string            `json:"runtime_config_revision"`
	Models                []catalogModelRow `json:"models"`
	Groups                []catalogGroupRow `json:"groups"`
	Accounts              []catalogAccount  `json:"accounts"`
	AccountsStatus        string            `json:"accounts_status"`
	Warnings              []router.Issue    `json:"warnings"`
}

func appendUniqueString(list []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return list
	}
	for _, existing := range list {
		if existing == value {
			return list
		}
	}
	return append(list, value)
}

func handleCatalog(host hostCaller, req managementRequest) *wire.Result {
	includeRaw := strings.TrimSpace(req.Query.Get("include_accounts"))
	if includeRaw != "" && includeRaw != "0" && includeRaw != "1" {
		return writeErrorResult(400, "invalid_request", "include_accounts 只允许 0 或 1", []router.Issue{{
			Path: "query.include_accounts", Code: "invalid_value", Message: "include_accounts 只允许 0 或 1",
		}})
	}
	includeAccounts := includeRaw == "1"
	snap := current.Load()
	if snap == nil || snap.engine == nil {
		return writeErrorResult(503, "not_configured", "路由插件尚未配置", nil)
	}
	if host == nil {
		return writeErrorResult(502, "catalog_unavailable", "读取 CPA 模型目录失败", nil)
	}
	res := readCatalogSource(host, includeAccounts)
	if res.CatalogErr != nil {
		return writeErrorResult(502, "catalog_unavailable", "读取 CPA 模型目录失败", nil)
	}

	models := make([]catalogModelRow, 0, len(res.Models))
	modelIndex := map[string]int{}
	for _, entry := range res.Models {
		id := strings.TrimSpace(entry.ID)
		if id == "" || strings.HasPrefix(id, "group/") {
			continue
		}
		if idx, ok := modelIndex[id]; ok {
			models[idx].Providers = mergeProviders(models[idx].Providers, entry.Providers)
			continue
		}
		modelIndex[id] = len(models)
		row := catalogModelRow{HostModelCatalogEntry: entry}
		row.ID = id
		if len(entry.Providers) > 0 {
			row.Providers = mergeProviders(nil, entry.Providers)
		}
		models = append(models, row)
	}

	allGroups := snap.engine.AllGroups()
	for _, g := range allGroups {
		if g.Disabled {
			continue
		}
		ref := "group/" + g.ID
		if _, ok := modelIndex[ref]; ok {
			continue
		}
		modelIndex[ref] = len(models)
		models = append(models, catalogModelRow{
			HostModelCatalogEntry: pluginapi.HostModelCatalogEntry{
				ID: ref, DisplayName: g.Name, OwnedBy: pluginID,
			},
			Kind: "group",
		})
	}

	groups := make([]catalogGroupRow, 0, len(allGroups))
	for _, g := range allGroups {
		refs := groupReferences(g)
		if refs == nil {
			refs = []string{}
		}
		groups = append(groups, catalogGroupRow{
			ID: g.ID, Ref: "group/" + g.ID, Name: g.Name, Disabled: g.Disabled, References: refs,
		})
	}

	accounts := make([]catalogAccount, 0)
	if includeAccounts {
		accounts = append(accounts, res.Accounts...)
	}
	warnings := make([]router.Issue, 0, len(res.Warnings))
	warnings = append(warnings, res.Warnings...)
	status := res.AccountsStatus
	if includeAccounts && status == "" {
		status = "unavailable"
	}
	if !includeAccounts {
		status = "not_requested"
	}
	return writeJSONResult(200, catalogResponse{
		ContractVersion:       managementContractVersion,
		RuntimeConfigRevision: snap.revision,
		Models:                models,
		Groups:                groups,
		Accounts:              accounts,
		AccountsStatus:        status,
		Warnings:              warnings,
	})
}

func mergeProviders(dst, src []string) []string {
	for _, p := range src {
		dst = appendUniqueString(dst, p)
	}
	return dst
}

type validateResponse struct {
	Valid          bool           `json:"valid"`
	ConfigRevision string         `json:"config_revision"`
	Warnings       []router.Issue `json:"warnings"`
}

func handleValidate(req managementRequest) *wire.Result {
	if len(req.Body) > managementMaxBodyBytes {
		return writeErrorResult(413, "request_too_large", "请求内容过大（上限 512 KiB）", nil)
	}
	cfg, err := router.DecodeConfig(req.Body)
	if err != nil {
		return writeErrorResult(400, "validation_failed", "配置无效", nonNilIssues(err))
	}
	engine, err := router.Compile(cfg)
	if err != nil {
		return writeErrorResult(400, "validation_failed", "配置无效", nonNilIssues(err))
	}
	return writeJSONResult(200, validateResponse{
		Valid:          true,
		ConfigRevision: engine.ConfigRevision(),
		Warnings:       []router.Issue{},
	})
}

func handleEvents() *wire.Result {
	evs := recentEvents()
	if evs == nil {
		evs = []routeEvent{}
	}
	return writeJSONResult(200, map[string]any{"events": evs})
}

func handleGallery(host hostCaller, req managementRequest) *wire.Result {
	q := req.Query
	endpoint := "https://usemagpie.ai/api/groups"
	if id := q.Get("id"); id != "" {
		if !galleryIDPattern.MatchString(id) {
			return writeErrorResult(400, "invalid_request", "invalid group ID", nil)
		}
		endpoint += "/" + id
	} else {
		params := url.Values{}
		sortKey := q.Get("sort")
		switch sortKey {
		case "top", "hot", "liked", "new":
		default:
			sortKey = "top"
		}
		params.Set("sort", sortKey)
		if query := q.Get("q"); query != "" {
			if len(query) > 60 {
				return writeErrorResult(400, "invalid_request", "search query too long", nil)
			}
			params.Set("q", query)
		}
		if p := q.Get("page"); p != "" {
			n, err := strconv.Atoi(p)
			if err != nil || n < 0 || n > 10000 {
				return writeErrorResult(400, "invalid_request", "invalid page", nil)
			}
			params.Set("page", p)
		}
		endpoint += "?" + params.Encode()
	}
	if host == nil {
		return writeErrorResult(502, "gallery_unavailable", "读取路由组市场失败", nil)
	}
	var out pluginapi.HTTPResponse
	if err := host.Do(pluginabi.MethodHostHTTPDo, wire.HTTPRequest{Method: "GET", URL: endpoint, HostCallbackID: req.HostCallbackID}, &out, false); err != nil {
		return writeErrorResult(502, "gallery_unavailable", "读取路由组市场失败", nil)
	}
	return managementJSON(out.StatusCode, out.Body)
}

// groupReferences returns the direct group edges of one group, deduplicated in
// configuration order: members, classifiers, manual pick, rule targets and
// group effort overrides.
func groupReferences(g router.Group) []string {
	out := make([]string, 0)
	seen := map[string]bool{}
	add := func(ref string) {
		ref = strings.TrimSpace(ref)
		if !strings.HasPrefix(ref, "group/") || seen[ref] {
			return
		}
		seen[ref] = true
		out = append(out, ref)
	}
	for _, m := range g.Members {
		if m.Group != "" {
			add("group/" + m.Group)
		} else {
			add(m.Model)
		}
	}
	add(g.Classifier)
	for _, ref := range g.ClassifierMore {
		add(ref)
	}
	add(g.Pick)
	for _, r := range g.Rules {
		add(r.Use)
		for _, ref := range r.More {
			add(ref)
		}
	}
	keys := make([]string, 0, len(g.GroupEfforts))
	for k := range g.GroupEfforts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		add(k)
	}
	return out
}
