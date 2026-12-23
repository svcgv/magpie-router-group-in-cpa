package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
	"gopkg.in/yaml.v3"
)

const (
	draftMaxTextRunes    = 4000
	draftMaxAttempts     = 3
	draftPromptListLimit = 200
	draftMaxOutputBytes  = 256 * 1024
)

var errDraftTransport = errors.New("draft model call failed")

const draftSystemPrompt = "Create a routing group for the user's needs. Return exactly one JSON object with keys id, name, routing, classifier, members, rules. Use routing order. members is an array of model strings or group/<id> routing group references from the supplied list. classifier is one model or routing group reference from the list. rules is an array of objects with intent and use, where use is one member. A group/ reference is an existing routing group and can be a member, rule target or classifier. Produce at least one intent rule and two members when possible. Use no other fields and no markdown."

type draftRequest struct {
	Model string `json:"model"`
	Text  string `json:"text"`
}

func handleDraft(host hostCaller, req managementRequest) *wire.Result {
	if len(req.Body) > managementMaxBodyBytes {
		return writeErrorResult(413, "request_too_large", "请求内容过大（上限 512 KiB）", nil)
	}
	var input draftRequest
	if err := decodeStrictJSON(req.Body, &input); err != nil {
		return writeErrorResult(400, "invalid_request", "请求体格式或字段无效", nil)
	}
	input.Model = strings.TrimSpace(input.Model)
	input.Text = strings.TrimSpace(input.Text)
	var issues []router.Issue
	if input.Model == "" {
		issues = append(issues, router.Issue{Path: "model", Code: "invalid_value", Message: "请选择起草模型或路由组"})
	}
	if input.Text == "" {
		issues = append(issues, router.Issue{Path: "text", Code: "invalid_value", Message: "请输入路由需求"})
	} else if utf8.RuneCountInString(input.Text) > draftMaxTextRunes {
		issues = append(issues, router.Issue{Path: "text", Code: "too_long", Message: "路由需求最多 4000 个字符"})
	}
	if len(issues) > 0 {
		return writeErrorResult(422, "invalid_request", "请求参数无效", issues)
	}
	if host == nil {
		return writeErrorResult(502, "draft_failed", "起草模型调用失败，无法生成草稿", nil)
	}

	snap := current.Load()
	if snap == nil || snap.engine == nil {
		return writeErrorResult(503, "not_configured", "路由插件尚未配置", nil)
	}
	catRes := readCatalogSource(host, false)
	if catRes.CatalogErr != nil {
		return writeErrorResult(502, "catalog_unavailable", "读取 CPA 模型目录失败", nil)
	}

	existing := snap.engine.AllGroups()
	existingIDs := make(map[string]bool, len(existing))
	enabledGroups := make(map[string]bool)
	disabledIDs := make(map[string]bool)
	enabledRefs := make([]string, 0, len(existing))
	for _, g := range existing {
		existingIDs[g.ID] = true
		if g.Disabled {
			disabledIDs[g.ID] = true
			continue
		}
		ref := "group/" + g.ID
		enabledGroups[ref] = true
		enabledRefs = append(enabledRefs, ref)
	}
	physical := make([]string, 0, len(catRes.Models))
	physicalSet := make(map[string]bool)
	for _, entry := range catRes.Models {
		id := strings.TrimSpace(entry.ID)
		if id == "" || strings.HasPrefix(id, "group/") || physicalSet[id] {
			continue
		}
		physicalSet[id] = true
		physical = append(physical, id)
	}

	if strings.HasPrefix(input.Model, "group/") {
		if !enabledGroups[input.Model] {
			id := strings.TrimPrefix(input.Model, "group/")
			if disabledIDs[id] {
				return writeErrorResult(422, "draft_model_disabled", "所选路由组已停用", []router.Issue{{
					Path: "model", Code: "draft_model_disabled", Message: "所选路由组已停用",
				}})
			}
			return writeErrorResult(422, "draft_model_unavailable", "所选路由组不存在或不可用", []router.Issue{{
				Path: "model", Code: "draft_model_unavailable", Message: "所选路由组不存在或不可用",
			}})
		}
	} else if !physicalSet[input.Model] {
		return writeErrorResult(422, "draft_model_unavailable", "所选模型不存在或不可用", []router.Issue{{
			Path: "model", Code: "draft_model_unavailable", Message: "所选模型不存在或不可用",
		}})
	}

	allowed := make(map[string]bool, len(physicalSet)+len(enabledGroups))
	for id := range physicalSet {
		allowed[id] = true
	}
	for ref := range enabledGroups {
		allowed[ref] = true
	}

	promptList := make([]string, 0, draftPromptListLimit)
	seenList := map[string]bool{}
	addPrompt := func(ref string) {
		if ref == "" || seenList[ref] || len(promptList) >= draftPromptListLimit {
			return
		}
		seenList[ref] = true
		promptList = append(promptList, ref)
	}
	addPrompt(input.Model)
	for _, ref := range enabledRefs {
		addPrompt(ref)
	}
	for _, id := range physical {
		addPrompt(id)
	}
	prompt := "Available CPA models and routing groups: " + strings.Join(promptList, ", ") + "\nUser request: " + input.Text
	if len(physical)+len(enabledRefs) > len(promptList) {
		prompt += "\nThe list above is truncated; choose only from the listed models and routing groups."
	}

	tempEngine, err := router.Compile(snap.engine.Config())
	if err != nil {
		return writeErrorResult(502, "draft_failed", "无法读取当前路由配置", nil)
	}
	budget := newClassifyBudget(defaultClassifyBudget)

	var lastErr error
	for attempt := 0; attempt < draftMaxAttempts; attempt++ {
		content, callErr := runDraftModelCall(host, tempEngine, catRes.Snapshot, req.HostCallbackID, input.Model, prompt, budget)
		if callErr != nil {
			if errors.Is(callErr, errDraftTransport) {
				return writeErrorResult(502, "draft_failed", "起草模型调用失败，无法生成草稿", nil)
			}
			lastErr = callErr
		} else {
			group, perr := buildDraftGroup(content, existing, allowed, enabledGroups)
			if perr == nil {
				raw, mErr := json.Marshal(group)
				if mErr != nil {
					return writeErrorResult(500, "internal_error", "内部错误", nil)
				}
				return managementJSON(200, raw)
			}
			lastErr = perr
		}
		if lastErr == nil {
			lastErr = errors.New("invalid draft response")
		}
		prompt = prompt + "\nYour last response was rejected: " + clipValidationForPrompt(lastErr.Error()) + ". Return a corrected JSON object."
	}
	return writeErrorResult(502, "draft_failed", "模型未能生成可校验的草稿", nil)
}

func clipValidationForPrompt(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > 600 {
		r = r[:600]
	}
	return string(r)
}

func runDraftModelCall(host hostCaller, tempEngine *router.Engine, catalog router.CatalogSnapshot, callback, modelRef, prompt string, budget *classifyBudget) (string, error) {
	body, err := json.Marshal(map[string]any{
		"model": modelRef,
		"messages": []any{
			map[string]any{"role": "system", "content": draftSystemPrompt},
			map[string]any{"role": "user", "content": prompt},
		},
		"stream":     false,
		"max_tokens": 2048,
	})
	if err != nil {
		return "", fmt.Errorf("%w: marshal", errDraftTransport)
	}
	dreq := execRequest{ExecutorRequest: pluginapi.ExecutorRequest{
		Model: modelRef, SourceFormat: "openai", Format: "openai", OriginalRequest: body,
	}, HostCallbackID: callback}

	if !strings.HasPrefix(modelRef, "group/") {
		hr, _, berr := buildHostRequest(dreq, router.Candidate{Model: modelRef}, false, "openai")
		if berr != nil {
			return "", fmt.Errorf("%w: build request", errDraftTransport)
		}
		var out pluginapi.HostModelExecutionResponse
		if err := host.Do(pluginabi.MethodHostModelExecute, hr, &out, false); err != nil {
			return "", fmt.Errorf("%w: execute", errDraftTransport)
		}
		if out.StatusCode >= 400 {
			return "", fmt.Errorf("%w: status %d", errDraftTransport, out.StatusCode)
		}
		return extractDraftContent(out.Body)
	}

	pf := FactsFromRequest(dreq)
	cr := newClassifyRuntime(host, dreq, tempEngine, pf, catalog, nil, nil, budget)
	cr.rootRef = modelRef
	plan, perr := tempEngine.Plan(modelRef, router.PlanOptions{
		Facts:   pf.Facts,
		Catalog: catalog,
		Decide:  cr.decide,
		Live:    false,
		Purpose: router.PurposeSend,
	})
	if perr != nil {
		return "", fmt.Errorf("%w: plan", errDraftTransport)
	}
	attempted := false
	var lastErr error
	for {
		cand, ok := plan.Next()
		if !ok {
			break
		}
		attempted = true
		hr, _, berr := buildHostRequest(dreq, cand, false, "openai")
		if berr != nil {
			lastErr = berr
			continue
		}
		var out pluginapi.HostModelExecutionResponse
		callErr := host.Do(pluginabi.MethodHostModelExecute, hr, &out, false)
		if callErr != nil {
			lastErr = callErr
			if isCandidateUnavailable(callErr) || retryable(callErr) {
				continue
			}
			return "", fmt.Errorf("%w: execute", errDraftTransport)
		}
		if out.StatusCode >= 400 {
			lastErr = fmt.Errorf("status %d", out.StatusCode)
			if retryStatus(out.StatusCode) {
				continue
			}
			return "", fmt.Errorf("%w: status %d", errDraftTransport, out.StatusCode)
		}
		return extractDraftContent(out.Body)
	}
	if !attempted {
		return "", fmt.Errorf("%w: no candidates", errDraftTransport)
	}
	if lastErr == nil {
		lastErr = errors.New("no candidate succeeded")
	}
	return "", fmt.Errorf("%w: %v", errDraftTransport, lastErr)
}

func extractDraftContent(body []byte) (string, error) {
	var resp struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []any  `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &resp); err != nil || len(resp.Choices) == 0 {
		return "", errors.New("draft model returned no message")
	}
	msg := resp.Choices[0].Message
	if len(msg.ToolCalls) > 0 {
		return "", errors.New("draft model returned tool calls")
	}
	text := strings.TrimSpace(msg.Content)
	if text == "" {
		return "", errors.New("draft model returned empty content")
	}
	if len(text) > draftMaxOutputBytes {
		return "", errors.New("draft response too large")
	}
	return text, nil
}

func buildDraftGroup(content string, existing []router.Group, allowed map[string]bool, enabledGroups map[string]bool) (router.Group, error) {
	a := strings.Index(content, "{")
	b := strings.LastIndex(content, "}")
	if a < 0 || b < a {
		return router.Group{}, errors.New("draft model did not return a JSON object")
	}
	raw := []byte(content[a : b+1])
	var group router.Group
	if err := yaml.Unmarshal(raw, &group); err != nil {
		return router.Group{}, fmt.Errorf("invalid group draft: %w", err)
	}

	existingIDs := make(map[string]bool, len(existing))
	for _, g := range existing {
		existingIDs[g.ID] = true
	}
	base := strings.TrimSpace(group.ID)
	if base == "" {
		base = "draft"
	}
	id := base
	for n := 2; existingIDs[id]; n++ {
		id = fmt.Sprintf("%s-%d", base, n)
	}
	group.ID = id

	cfg := router.Config{Enabled: true, Groups: make([]router.Group, 0, len(existing)+1)}
	cfg.Groups = append(cfg.Groups, existing...)
	cfg.Groups = append(cfg.Groups, group)
	engine, err := router.Compile(cfg)
	if err != nil {
		return router.Group{}, err
	}
	all := engine.AllGroups()
	if len(all) != len(existing)+1 {
		return router.Group{}, errors.New("draft group was not compiled")
	}
	normalized := all[len(all)-1]
	for i, m := range normalized.Members {
		if m.Group != "" {
			ref := "group/" + m.Group
			if !enabledGroups[ref] {
				return router.Group{}, fmt.Errorf("members[%d] references unavailable routing group %q", i, ref)
			}
			continue
		}
		if !allowed[m.Model] {
			return router.Group{}, fmt.Errorf("members[%d] references unavailable model %q", i, m.Model)
		}
	}
	classifierRefs := make([]string, 0, 1+len(normalized.ClassifierMore))
	classifierRefs = append(classifierRefs, normalized.Classifier)
	classifierRefs = append(classifierRefs, normalized.ClassifierMore...)
	for _, ref := range classifierRefs {
		if ref == "" {
			continue
		}
		if !allowed[ref] {
			return router.Group{}, fmt.Errorf("classifier %q is not available", ref)
		}
	}
	return normalized, nil
}
