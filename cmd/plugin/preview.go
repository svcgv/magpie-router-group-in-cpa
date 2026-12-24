package main

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
)

type planHTTPRequest struct {
	Group    string          `json:"group"`
	Config   json.RawMessage `json:"config"`
	Sample   json.RawMessage `json:"sample"`
	Classify bool            `json:"classify,omitempty"`
}

type sampleRequest struct {
	At        string                    `json:"at"`
	Agent     string                    `json:"agent"`
	Folder    string                    `json:"folder"`
	Message   string                    `json:"message"`
	System    []string                  `json:"system"`
	Last      []string                  `json:"last"`
	Tokens    *int                      `json:"tokens"`
	Images    bool                      `json:"images"`
	Effort    string                    `json:"effort"`
	Protocol  string                    `json:"protocol"`
	Decisions map[string]sampleDecision `json:"decisions"`
	Holding   *sampleHolding            `json:"holding"`
}

type sampleDecision struct {
	Intent *string `json:"intent"`
	Effort *string `json:"effort"`
}

type sampleHolding struct {
	Model    string   `json:"model"`
	Provider string   `json:"provider"`
	AuthID   string   `json:"auth_id"`
	Path     []string `json:"path"`
}

type parsedSample struct {
	Facts       router.Facts
	TokenSource string
	Decisions   map[string]sampleDecision
	Holding     *router.HoldTarget
	Protocol    string
}

type planResponse struct {
	Group             string                    `json:"group"`
	ConfigRevision    string                    `json:"config_revision"`
	Source            string                    `json:"source"`
	StrategyState     string                    `json:"strategy_state"`
	Routing           string                    `json:"routing"`
	SideEffects       bool                      `json:"side_effects"`
	Candidates        []router.Candidate        `json:"candidates"`
	Excluded          []router.Excluded         `json:"excluded"`
	Matches           []router.RuleMatch        `json:"matches"`
	UnresolvedIntents []router.UnresolvedIntent `json:"unresolved_intents"`
	Patterns          []router.PatternHit       `json:"patterns"`
	Warnings          []router.Issue            `json:"warnings"`
	TokenSource       string                    `json:"token_source,omitempty"`
	Classifications   []planClassification      `json:"classifications,omitempty"`
}

type planClassification struct {
	Group  string   `json:"group"`
	Path   []string `json:"path"`
	Intent *string  `json:"intent,omitempty"`
	Effort string   `json:"effort,omitempty"`
}

type simDecider struct {
	decisions       map[string]sampleDecision
	classifier      *classifyRuntime
	classifications []planClassification
	warnings        []router.Issue
	seen            map[string]bool
}

func (d *simDecider) warn(code, path, message string) {
	key := code + "|" + path + "|" + message
	if d.seen == nil {
		d.seen = map[string]bool{}
	}
	if d.seen[key] {
		return
	}
	d.seen[key] = true
	d.warnings = append(d.warnings, router.Issue{Path: path, Code: code, Message: message})
}

func (d *simDecider) decide(ask router.ClassifyAsk) router.Classification {
	out := d.manualDecision(ask)
	if d.classifier == nil {
		return out
	}
	result := planClassification{Group: ask.Ref, Path: ask.Path}
	if len(ask.Intents) > 0 && out.IntentUnresolved {
		v := d.classifier.classifyQuestion(ask, classifyQuestionIntent, ask.Intents)
		if v.Resolved {
			out.Intent, out.IntentUnresolved = v.Value, false
			result.Intent = &v.Value
		} else {
			d.warn("intent_classification_failed", ask.Ref, "分类器未能返回有效意图；候选顺序使用其余规则与成员配置")
		}
	}
	if ask.NeedEffort && out.EffortUnresolved {
		v := d.classifier.classifyQuestion(ask, classifyQuestionEffort, router.Efforts)
		if v.Resolved && v.Value != "" {
			out.Effort, out.EffortUnresolved = v.Value, false
			result.Effort = v.Value
		}
	}
	if result.Intent != nil || result.Effort != "" {
		d.classifications = append(d.classifications, result)
	}
	return out
}

func (d *simDecider) manualDecision(ask router.ClassifyAsk) router.Classification {
	out := router.Classification{IntentUnresolved: true, EffortUnresolved: true}
	dec, ok := d.decisions[ask.Ref]
	if !ok {
		return out
	}
	if len(ask.Intents) > 0 && dec.Intent != nil {
		label := strings.TrimSpace(*dec.Intent)
		switch {
		case label == "":
			out.Intent = ""
			out.IntentUnresolved = false
		default:
			if matched, found := matchFoldValue(ask.Intents, label); found {
				out.Intent = matched
				out.IntentUnresolved = false
			} else {
				d.warn("intent_not_eligible", ask.Ref, "模拟意图在当前条件下不适用")
				out.Intent = ""
				out.IntentUnresolved = false
			}
		}
	}
	if ask.NeedEffort && dec.Effort != nil {
		out.Effort = strings.ToLower(strings.TrimSpace(*dec.Effort))
		out.EffortUnresolved = false
	}
	return out
}

func matchFoldValue(list []string, value string) (string, bool) {
	value = strings.TrimSpace(value)
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item), value) {
			return item, true
		}
	}
	return "", false
}

func validGroupRef(ref string) bool {
	if !strings.HasPrefix(ref, "group/") {
		return false
	}
	id := strings.TrimPrefix(ref, "group/")
	return id != "" && !strings.Contains(id, "/")
}

func sampleEffortAllowed(v string) bool {
	switch v {
	case "off", "on", "low", "medium", "high", "xhigh", "max":
		return true
	}
	return false
}

func sampleProtocolAllowed(v string) bool {
	switch v {
	case "openai", "openai-response", "claude", "gemini":
		return true
	}
	return false
}

func sampleIssue(path, code, message string) router.Issue {
	return router.Issue{Path: path, Code: code, Message: message}
}

func reachableGroupRefs(rootRef string, groups map[string]router.Group) map[string]bool {
	out := map[string]bool{rootRef: true}
	queue := []string{rootRef}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		g, ok := groups[cur]
		if !ok {
			continue
		}
		for _, ref := range groupReferences(g) {
			if out[ref] {
				continue
			}
			if _, exists := groups[ref]; !exists {
				continue
			}
			out[ref] = true
			queue = append(queue, ref)
		}
	}
	return out
}

func cleanTextBlocks(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func validateSample(sr sampleRequest, groupsByRef map[string]router.Group, rootRef string, now time.Time) (parsedSample, []router.Issue) {
	out := parsedSample{Facts: router.Facts{At: now}, TokenSource: "missing"}
	var issues []router.Issue

	if rawAt := strings.TrimSpace(sr.At); rawAt != "" {
		parsedAt, err := time.Parse(time.RFC3339, rawAt)
		if err != nil {
			parsedAt, err = time.Parse("2006-01-02T15:04Z07:00", rawAt)
		}
		if err != nil {
			issues = append(issues, sampleIssue("sample.at", "invalid_value", "at 需为 RFC3339 时间"))
		} else {
			out.Facts.At = parsedAt
		}
	}

	if sr.Tokens != nil {
		if *sr.Tokens < 0 {
			issues = append(issues, sampleIssue("sample.tokens", "invalid_value", "tokens 必须是非负整数"))
		} else {
			out.Facts.Tokens = *sr.Tokens
			out.Facts.TokensKnown = true
			out.TokenSource = "sample"
		}
	}

	effort := strings.ToLower(strings.TrimSpace(sr.Effort))
	if effort != "" && !sampleEffortAllowed(effort) {
		issues = append(issues, sampleIssue("sample.effort", "invalid_value", "不支持的样本推理等级"))
	} else {
		out.Facts.Effort = effort
	}

	protocol := strings.ToLower(strings.TrimSpace(sr.Protocol))
	if protocol != "" && !sampleProtocolAllowed(protocol) {
		issues = append(issues, sampleIssue("sample.protocol", "invalid_value", "不支持的样本协议"))
	} else {
		out.Protocol = protocol
	}

	out.Facts.Images = sr.Images
	out.Facts.Agent = strings.TrimSpace(sr.Agent)
	out.Facts.Folder = strings.TrimSpace(sr.Folder)
	out.Facts.Message = strings.TrimSpace(sr.Message)
	out.Facts.System = cleanTextBlocks(sr.System)
	out.Facts.Last = cleanTextBlocks(sr.Last)

	if sr.Tokens == nil && (out.Facts.Message != "" || len(out.Facts.System) > 0 || len(out.Facts.Last) > 0) {
		bytesCount := estimateTextBytes(map[string]any{
			"message": out.Facts.Message,
			"system":  stringSliceAny(out.Facts.System),
			"last":    stringSliceAny(out.Facts.Last),
		})
		out.Facts.Tokens = bytesCount / 4
		out.Facts.TokensKnown = true
		out.TokenSource = "estimated"
	}

	reachable := reachableGroupRefs(rootRef, groupsByRef)
	keys := make([]string, 0, len(sr.Decisions))
	for ref := range sr.Decisions {
		keys = append(keys, ref)
	}
	sort.Strings(keys)
	for _, ref := range keys {
		dec := sr.Decisions[ref]
		trimmed := strings.TrimSpace(ref)
		g, exists := groupsByRef[trimmed]
		if trimmed != ref || !validGroupRef(ref) || !exists || !reachable[ref] {
			issues = append(issues, sampleIssue("sample.decisions."+ref, "group_not_reachable", "模拟决策引用了不可达或不存在的路由组"))
			continue
		}
		if dec.Intent != nil {
			label := strings.TrimSpace(*dec.Intent)
			if label != "" && !containsStringFold(groupIntentLabels(g), label) {
				issues = append(issues, sampleIssue("sample.decisions."+ref+".intent", "intent_not_configured", "该路由组没有配置此意图"))
			}
		}
		if dec.Effort != nil {
			v := strings.ToLower(strings.TrimSpace(*dec.Effort))
			if v == "" || !sampleEffortAllowed(v) {
				issues = append(issues, sampleIssue("sample.decisions."+ref+".effort", "invalid_value", "不支持的模拟推理等级"))
			}
		}
	}
	out.Decisions = sr.Decisions

	if sr.Holding != nil {
		target := router.HoldTarget{
			Model:    strings.TrimSpace(sr.Holding.Model),
			Provider: strings.TrimSpace(sr.Holding.Provider),
			AuthID:   strings.TrimSpace(sr.Holding.AuthID),
		}
		if target.Model == "" {
			issues = append(issues, sampleIssue("sample.holding.model", "missing_field", "holding 需要 model"))
		}
		if target.Provider == "" {
			issues = append(issues, sampleIssue("sample.holding.provider", "missing_field", "holding 需要 provider"))
		}
		if target.AuthID == "" {
			issues = append(issues, sampleIssue("sample.holding.auth_id", "missing_field", "holding 需要 auth_id"))
		}
		if len(sr.Holding.Path) == 0 {
			issues = append(issues, sampleIssue("sample.holding.path", "missing_field", "holding 需要 path"))
		} else {
			clean := make([]string, 0, len(sr.Holding.Path))
			badPath := false
			for _, p := range sr.Holding.Path {
				p = strings.TrimSpace(p)
				if !validGroupRef(p) {
					badPath = true
					break
				}
				clean = append(clean, p)
			}
			if badPath {
				issues = append(issues, sampleIssue("sample.holding.path", "invalid_value", "holding path 每项必须为 group/<id> 形式"))
			} else if len(clean) > 0 && clean[0] != rootRef {
				issues = append(issues, sampleIssue("sample.holding.path", "invalid_value", "holding path 必须从根组开始"))
			} else {
				target.Path = clean
			}
		}
		out.Holding = &target
	}
	return out, issues
}

func stringSliceAny(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

func handlePlanRequest(host hostCaller, req managementRequest, simulate bool) *wire.Result {
	if len(req.Body) > managementMaxBodyBytes {
		return writeErrorResult(413, "request_too_large", "请求内容过大（上限 512 KiB）", nil)
	}
	var pr planHTTPRequest
	if err := decodeStrictJSON(req.Body, &pr); err != nil {
		return writeErrorResult(400, "invalid_request", "请求体格式或字段无效", nil)
	}
	pr.Group = strings.TrimSpace(pr.Group)
	if !validGroupRef(pr.Group) {
		return writeErrorResult(400, "invalid_request", "group 必须为 group/<id> 形式", []router.Issue{{
			Path: "group", Code: "invalid_value", Message: "group 必须为 group/<id> 形式",
		}})
	}
	if !simulate && len(bytes.TrimSpace(pr.Sample)) > 0 {
		return writeErrorResult(400, "invalid_request", "preview 不接受 sample", []router.Issue{{
			Path: "sample", Code: "unknown_field", Message: "preview 不接收 sample",
		}})
	}
	if !simulate && pr.Classify {
		return writeErrorResult(400, "invalid_request", "只有模拟可以调用分类器", nil)
	}
	var sampleJSON []byte
	if simulate {
		trimmed := bytes.TrimSpace(pr.Sample)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return writeErrorResult(400, "invalid_request", "simulate 需要 sample 对象", []router.Issue{{
				Path: "sample", Code: "is_required", Message: "simulate 需要 sample 对象（可为空对象）",
			}})
		}
		sampleJSON = trimmed
	}

	var engine *router.Engine
	source := "runtime"
	strategyState := "snapshot"
	revision := ""
	if cfgRaw := bytes.TrimSpace(pr.Config); len(cfgRaw) > 0 && !bytes.Equal(cfgRaw, []byte("null")) {
		cfg, err := router.DecodeConfig(cfgRaw)
		if err != nil {
			return writeErrorResult(422, "validation_failed", "草稿配置无效", nonNilIssues(err))
		}
		compiled, err := router.Compile(cfg)
		if err != nil {
			return writeErrorResult(422, "validation_failed", "草稿配置无效", nonNilIssues(err))
		}
		engine, source, strategyState, revision = compiled, "draft", "fresh", compiled.ConfigRevision()
	} else {
		snap := current.Load()
		if snap == nil || snap.engine == nil {
			return writeErrorResult(503, "not_configured", "路由插件尚未配置", nil)
		}
		engine, revision = snap.engine, snap.revision
	}
	var usage router.UsageLookup
	if snap := current.Load(); snap != nil && snap.usage != nil {
		usage = snap.usage.Lookup
	}

	rootID := strings.TrimPrefix(pr.Group, "group/")
	groups := engine.AllGroups()
	groupsByRef := make(map[string]router.Group, len(groups))
	var rootGroup router.Group
	foundRoot := false
	for _, g := range groups {
		groupsByRef["group/"+g.ID] = g
		if g.ID == rootID {
			rootGroup = g
			foundRoot = true
		}
	}
	if !foundRoot {
		return writeErrorResult(404, "group_not_found", "找不到路由组 "+pr.Group, []router.Issue{{
			Path: "group", Code: "group_not_found", Message: "找不到路由组",
		}})
	}
	if rootGroup.Disabled {
		return writeErrorResult(422, "group_unavailable", "路由组已停用", []router.Issue{{
			Path: "group", Code: "group_unavailable", Message: "路由组已停用",
		}})
	}

	now := time.Now()
	parsed := parsedSample{Facts: router.Facts{At: now}}
	if simulate {
		var sr sampleRequest
		if err := decodeStrictJSON(sampleJSON, &sr); err != nil {
			return writeErrorResult(400, "invalid_request", "sample 格式或字段无效", nil)
		}
		var issues []router.Issue
		parsed, issues = validateSample(sr, groupsByRef, pr.Group, now)
		if len(issues) > 0 {
			return writeErrorResult(422, "invalid_sample", "模拟样本无效", issues)
		}
		if pr.Classify && parsed.Facts.Message == "" && len(parsed.Facts.Last) == 0 && !parsed.Facts.Images {
			return writeErrorResult(422, "invalid_sample", "用分类器测试需要样本文本或图片标记", nil)
		}
	}

	if host == nil {
		return writeErrorResult(502, "catalog_unavailable", "读取 CPA 模型目录失败", nil)
	}
	catRes := readCatalogSource(host, false)
	warnings := make([]router.Issue, 0)
	seenWarn := map[string]bool{}
	addWarn := func(w router.Issue) {
		key := w.Code + "|" + w.Path + "|" + w.Message
		if seenWarn[key] {
			return
		}
		seenWarn[key] = true
		warnings = append(warnings, w)
	}
	for _, w := range catRes.Warnings {
		addWarn(w)
	}

	dec := &simDecider{decisions: parsed.Decisions}
	if pr.Classify {
		message := parsed.Facts.Message
		if message == "" {
			message = strings.Join(parsed.Facts.Last, "\n")
		}
		facts := requestFacts{Facts: parsed.Facts, ClassifyText: clipText(message)}
		if parsed.Facts.Images {
			facts.Images, facts.LastImages = 1, 1
		}
		dec.classifier = newClassifyRuntime(host, execRequest{HostCallbackID: req.HostCallbackID}, engine, facts, catRes.Snapshot, nil, cancelCheck(host, req.HostCallbackID), nil)
		if snap := current.Load(); snap != nil {
			dec.classifier.usage = snap.usage
		}
		dec.classifier.readOnlyOrdering = true
	}
	opts := router.PlanOptions{
		Facts:   parsed.Facts,
		Catalog: catRes.Snapshot,
		Decide:  dec.decide,
		Usage:   usage,
		Live:    false,
		Purpose: router.PurposeSend,
	}
	if simulate && parsed.Holding != nil {
		opts.Hold = parsed.Holding
	}
	plan, err := engine.Plan(pr.Group, opts)
	if err != nil {
		issues := nonNilIssues(err)
		code := issues[0].Code
		switch code {
		case "unknown_group":
			return writeErrorResult(404, "group_not_found", "找不到路由组 "+pr.Group, issues)
		case "group_unavailable":
			return writeErrorResult(422, "group_unavailable", "路由组已停用", issues)
		default:
			return writeErrorResult(422, "validation_failed", "无法规划路由组", issues)
		}
	}
	for {
		if _, ok := plan.Next(); !ok {
			break
		}
	}
	res := plan.Result()
	for _, w := range dec.warnings {
		addWarn(w)
	}
	for _, w := range res.Warnings {
		addWarn(w)
	}

	candidates := res.Candidates
	if candidates == nil {
		candidates = []router.Candidate{}
	}
	excluded := res.Excluded
	if excluded == nil {
		excluded = []router.Excluded{}
	}
	matches := res.Matches
	if matches == nil {
		matches = []router.RuleMatch{}
	}
	unresolved := res.UnresolvedIntents
	if unresolved == nil {
		unresolved = []router.UnresolvedIntent{}
	}
	patterns := res.Patterns
	if patterns == nil {
		patterns = []router.PatternHit{}
	}

	if simulate && parsed.Holding != nil && parseAffinity(rootGroup.Affinity) == affinityStrict {
		matchedIdx := -1
		for i, c := range candidates {
			if c.BoundAccount && c.Model == parsed.Holding.Model && c.Provider == parsed.Holding.Provider &&
				c.AuthID == parsed.Holding.AuthID && equalStrings(c.Path, parsed.Holding.Path) {
				matchedIdx = i
				break
			}
		}
		if matchedIdx >= 0 {
			candidates = []router.Candidate{candidates[matchedIdx]}
		} else {
			candidates = []router.Candidate{}
			addWarn(router.Issue{Path: pr.Group, Code: "strict_target_unavailable", Message: "严格保持目标不可用"})
			dup := false
			for _, ex := range excluded {
				if ex.Reason == "strict_target_unavailable" && ex.Member == parsed.Holding.Model && equalStrings(ex.Path, parsed.Holding.Path) {
					dup = true
					break
				}
			}
			if !dup {
				excluded = append(excluded, router.Excluded{
					Member: parsed.Holding.Model, Path: append([]string(nil), parsed.Holding.Path...), Reason: "strict_target_unavailable",
				})
			}
		}
	}

	groupName := res.Group
	if groupName == "" {
		groupName = pr.Group
	}
	return writeJSONResult(200, planResponse{
		Group:             groupName,
		ConfigRevision:    revision,
		Source:            source,
		StrategyState:     strategyState,
		Routing:           res.Routing,
		SideEffects:       dec.classifier != nil && dec.classifier.budget.used > 0,
		Candidates:        candidates,
		Excluded:          excluded,
		Matches:           matches,
		UnresolvedIntents: unresolved,
		Patterns:          patterns,
		Warnings:          warnings,
		TokenSource:       parsed.TokenSource,
		Classifications:   dec.classifications,
	})
}
