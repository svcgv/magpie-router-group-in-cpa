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

const draftEditSystemPrompt = "Update the existing routing group for the user's requested change. Return exactly one JSON object with the complete updated group and keys id, name, routing, pick, classifier, classifierMore, members, rules. routing must be one of order, rotate, weight, manual. Keep every field and item the user did not ask to change and keep the current group's routing unless asked to change it. members is an array of model strings, member objects, or group/<id> routing group references from the supplied list; keep existing member objects (provider, auth_id, weight, disabled) as given unless asked to change them. classifier and classifierMore are one model or routing group reference from the supplied list. rules is an array of objects with intent and use, where use is one member. A group/ reference is an existing routing group and can be a member, rule target or classifier. Never reference the group being edited inside itself. Use no other fields and no markdown."

type draftRequest struct {
	Model  string        `json:"model"`
	Text   string        `json:"text"`
	Before *router.Group `json:"before,omitempty"`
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
	var before *router.Group
	if input.Before != nil {
		b := *input.Before
		b.ID = strings.TrimSpace(b.ID)
		before = &b
	}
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
		if before != nil && g.ID == before.ID {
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
		if before != nil && before.ID != "" && input.Model == "group/"+before.ID {
			return writeErrorResult(422, "draft_model_self", "不能选择正在修改的路由组作为起草模型", []router.Issue{{
				Path: "model", Code: "draft_model_self", Message: "不能选择正在修改的路由组作为起草模型",
			}})
		}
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

	allowed := make(map[string]bool, len(physicalSet)+len(enabledGroups)+16)
	for id := range physicalSet {
		allowed[id] = true
	}
	for ref := range enabledGroups {
		allowed[ref] = true
	}
	if before != nil {
		for _, ref := range draftGroupModelRefs(*before) {
			allowed[ref] = true
		}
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
	prompt := "Available CPA models and routing groups: " + strings.Join(promptList, ", ") + "\n"
	truncated := len(physical)+len(enabledRefs) > len(promptList)
	if before != nil {
		if truncated {
			prompt += "The list above is truncated; choose only from the listed models and routing groups.\n"
		}
		rawBefore, mErr := json.Marshal(draftBeforeForPrompt(*before))
		if mErr != nil {
			return writeErrorResult(500, "internal_error", "内部错误", nil)
		}
		prompt += "The group as it is now:\n" + string(rawBefore) + "\n\nChange it as the user asks, keeping the rest:\n" + input.Text
	} else {
		prompt += "User request: " + input.Text
		if truncated {
			prompt += "\nThe list above is truncated; choose only from the listed models and routing groups."
		}
	}
	systemPrompt := draftSystemPrompt
	if before != nil {
		systemPrompt = draftEditSystemPrompt
	}

	tempEngine, err := router.Compile(snap.engine.Config())
	if err != nil {
		return writeErrorResult(502, "draft_failed", "无法读取当前路由配置", nil)
	}
	budget := newClassifyBudget(defaultClassifyBudget)

	var lastErr error
	for attempt := 0; attempt < draftMaxAttempts; attempt++ {
		content, callErr := runDraftModelCall(host, tempEngine, catRes.Snapshot, req.HostCallbackID, input.Model, systemPrompt, prompt, budget)
		if callErr != nil {
			if errors.Is(callErr, errDraftTransport) {
				return writeErrorResult(502, "draft_failed", "起草模型调用失败，无法生成草稿", nil)
			}
			lastErr = callErr
		} else {
			group, perr := buildDraftGroup(content, before, existing, allowed, enabledGroups)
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

func runDraftModelCall(host hostCaller, tempEngine *router.Engine, catalog router.CatalogSnapshot, callback, modelRef, systemPrompt, prompt string, budget *classifyBudget) (string, error) {
	body, err := json.Marshal(map[string]any{
		"model": modelRef,
		"messages": []any{
			map[string]any{"role": "system", "content": systemPrompt},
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
	if snap := current.Load(); snap != nil {
		cr.usage = snap.usage
	}
	cr.rootRef = modelRef
	plan, perr := tempEngine.Plan(modelRef, router.PlanOptions{
		Facts:   pf.Facts,
		Catalog: catalog,
		Decide:  cr.decide,
		Usage:   cr.usageLookup(),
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

// draftBeforeForPrompt is the current group as the edit prompt shows it: the
// fields a smart edit may change. Everything else in the group is preserved
// from the request by mergeDraftBefore.
func draftBeforeForPrompt(g router.Group) router.Group {
	return router.Group{
		ID:             strings.TrimSpace(g.ID),
		Name:           g.Name,
		Routing:        g.Routing,
		Pick:           g.Pick,
		Members:        g.Members,
		Classifier:     g.Classifier,
		ClassifierMore: g.ClassifierMore,
		Rules:          g.Rules,
	}
}

// draftGroupModelRefs lists the concrete model references already in a group.
// A smart edit may keep them even when the CPA catalog no longer lists them.
func draftGroupModelRefs(g router.Group) []string {
	var out []string
	add := func(ref string) {
		ref = strings.TrimSpace(ref)
		if ref == "" || strings.HasPrefix(ref, "group/") {
			return
		}
		out = append(out, ref)
	}
	for _, m := range g.Members {
		if m.Group == "" {
			add(m.Model)
		}
	}
	for _, r := range g.Rules {
		for _, use := range r.Uses() {
			add(use)
		}
	}
	add(g.Pick)
	add(g.Classifier)
	for _, ref := range g.ClassifierMore {
		add(ref)
	}
	return out
}

// draftPresentFields reports which top-level keys the model actually returned,
// so a partial answer keeps the rest of the current group.
func draftPresentFields(raw []byte) map[string]bool {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil || len(doc.Content) == 0 {
		return nil
	}
	n := derefYAMLNode(doc.Content[0])
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	out := make(map[string]bool, len(n.Content)/2)
	for i := 0; i+1 < len(n.Content); i += 2 {
		if k := derefYAMLNode(n.Content[i]); k != nil && k.Kind == yaml.ScalarNode {
			out[k.Value] = true
		}
	}
	return out
}

func derefYAMLNode(n *yaml.Node) *yaml.Node {
	for i := 0; i < 16 && n != nil && n.Kind == yaml.AliasNode && n.Alias != nil; i++ {
		n = n.Alias
	}
	return n
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneEffortMaps(in map[string]map[string]string) map[string]map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]map[string]string, len(in))
	for k, v := range in {
		out[k] = cloneStringMap(v)
	}
	return out
}

// mergeDraftBefore carries the current group through a smart edit. Fields the
// model did not return stay as they were, and fields smart edit does not own
// (disabled, accounts, affinity, effort maps, match, classification prompt)
// always come from the current group. Member-specific effort settings for
// members the edit removed are dropped rather than left invalid.
func mergeDraftBefore(group *router.Group, before router.Group, present map[string]bool) {
	if !present["name"] {
		group.Name = before.Name
	}
	if !present["routing"] {
		group.Routing = before.Routing
	}
	if !present["pick"] {
		group.Pick = before.Pick
		if group.Pick != "" {
			kept := false
			for _, m := range group.Members {
				if m.Ref() == group.Pick {
					kept = true
					break
				}
			}
			if !kept {
				group.Pick = ""
			}
		}
	}
	if !present["members"] {
		group.Members = append([]router.Member(nil), before.Members...)
	}
	if !present["classifier"] {
		group.Classifier = before.Classifier
	}
	if !present["classifierMore"] {
		group.ClassifierMore = append([]string(nil), before.ClassifierMore...)
	}
	if !present["rules"] {
		group.Rules = append([]router.Rule(nil), before.Rules...)
	}
	group.Disabled = before.Disabled
	group.ClassifyPrompt = before.ClassifyPrompt
	group.Effort = before.Effort
	group.EffortMaps = cloneEffortMaps(before.EffortMaps)
	group.GroupEfforts = cloneStringMap(before.GroupEfforts)
	group.Accounts = append([]string(nil), before.Accounts...)
	group.Affinity = before.Affinity
	group.Match = append([]string(nil), before.Match...)
	pruneDraftMemberMaps(group)
}

func pruneDraftMemberMaps(g *router.Group) {
	if len(g.EffortMaps) > 0 {
		leaves := map[string]bool{}
		for _, m := range g.Members {
			if key := strings.TrimSpace(m.Model); m.Group == "" && key != "" {
				leaves[key] = true
			}
		}
		for key := range g.EffortMaps {
			if !leaves[strings.TrimSpace(key)] {
				delete(g.EffortMaps, key)
			}
		}
		if len(g.EffortMaps) == 0 {
			g.EffortMaps = nil
		}
	}
	if len(g.GroupEfforts) > 0 {
		groups := map[string]bool{}
		for _, m := range g.Members {
			if id := strings.TrimSpace(m.Group); id != "" {
				groups["group/"+id] = true
			}
		}
		for key := range g.GroupEfforts {
			if !groups[strings.TrimSpace(key)] {
				delete(g.GroupEfforts, key)
			}
		}
		if len(g.GroupEfforts) == 0 {
			g.GroupEfforts = nil
		}
	}
}

func buildDraftGroup(content string, before *router.Group, existing []router.Group, allowed map[string]bool, enabledGroups map[string]bool) (router.Group, error) {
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
	if before != nil {
		mergeDraftBefore(&group, *before, draftPresentFields(raw))
	}

	existingIDs := make(map[string]bool, len(existing))
	for _, g := range existing {
		existingIDs[g.ID] = true
	}
	id := strings.TrimSpace(group.ID)
	if before != nil && strings.TrimSpace(before.ID) != "" {
		id = strings.TrimSpace(before.ID)
	} else {
		if id == "" {
			id = "draft"
		}
		base := id
		for n := 2; existingIDs[id]; n++ {
			id = fmt.Sprintf("%s-%d", base, n)
		}
	}
	group.ID = id

	cfg := router.Config{Enabled: true, Groups: make([]router.Group, 0, len(existing)+1)}
	for _, g := range existing {
		if before != nil && g.ID == group.ID {
			continue
		}
		cfg.Groups = append(cfg.Groups, g)
	}
	cfg.Groups = append(cfg.Groups, group)
	engine, err := router.Compile(cfg)
	if err != nil {
		return router.Group{}, err
	}
	all := engine.AllGroups()
	if len(all) != len(cfg.Groups) {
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
