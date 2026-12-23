package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
)

// factsNow is injectable for deterministic tests.
var factsNow = func() time.Time { return time.Now() }

// requestFacts is the read-only extraction of one inbound executor request.
// It never stores image bytes or sends raw tool outputs to classifiers.
type requestFacts struct {
	Facts router.Facts
	// Protocol is the normalized client protocol of the parsed body:
	// openai, openai-response, claude, gemini or "" when unknown.
	Protocol string
	// ClassifyText is the last human turn text (bounded); it is empty for a
	// pure-image turn even when earlier turns contained text.
	ClassifyText string
	Images       int
	LastImages   int
	Effort       string
	EffortRaw    string
	Agent        string
	Folder       string
	CallerScope  string
	// SessionID prefers host metadata or falls back to documented headers
	// for non-strict affinity/cache use; ReliableSessionID is metadata-only.
	SessionID         string
	ReliableSessionID string
	UserCount         int
	HasTurnHistory    bool
	TurnDigest        string
	TokensEstimated   bool
	HasBody           bool
}

type userTurn struct {
	text   string
	blocks []string
	images int
}

type parsedRequest struct {
	users     []userTurn
	system    []string
	images    int
	effortRaw string
	effort    string
}

const maxFactTextRunes = 8000
const maxSystemBlocks = 32

func (p *parsedRequest) addUser(blocks []string, images int) {
	var clean []string
	for _, b := range blocks {
		b = strings.TrimSpace(b)
		if b != "" {
			clean = append(clean, b)
		}
	}
	if len(clean) == 0 && images <= 0 {
		return
	}
	p.users = append(p.users, userTurn{text: strings.Join(clean, "\n"), blocks: clean, images: images})
	p.images += images
}

func (p *parsedRequest) addSystem(blocks []string) {
	for _, b := range blocks {
		b = strings.TrimSpace(b)
		if b == "" {
			continue
		}
		if len(p.system) >= maxSystemBlocks*4 {
			return
		}
		p.system = append(p.system, b)
	}
}

// FactsFromRequest extracts rule/classification facts from the original
// request body, falling back to the translated payload only when the
// original request is absent. Supported structures are OpenAI Chat,
// OpenAI Responses, Anthropic Messages and Gemini generateContent.
func FactsFromRequest(req execRequest) requestFacts {
	rf := requestFacts{Facts: router.Facts{At: factsNow()}}
	rf.CallerScope = strings.TrimSpace(metadataString(req.Metadata, pluginapi.CallerScopeMetadataKey))
	rf.ReliableSessionID = strings.TrimSpace(metadataString(req.Metadata, "canonical_session_id", "execution_session_id"))
	rf.SessionID = rf.ReliableSessionID
	if rf.SessionID == "" && rf.CallerScope != "" {
		// Legacy header session IDs are only a non-strict fallback with a
		// confirmed caller scope; strict affinity never uses them.
		rf.SessionID = strings.TrimSpace(headerString(req.Headers, "X-Session-Id", "Session-Id", "X-Codex-Session-Id"))
	}
	rf.Agent = agentFromRequest(req)
	rf.Folder = folderFromRequest(req)

	body := req.OriginalRequest
	fromOriginal := len(body) > 0
	if !fromOriginal {
		body = req.Payload
	}
	proto := normalizeProtocol(req.SourceFormat)
	if !fromOriginal {
		if p := normalizeProtocol(req.Format); p != "" {
			proto = p
		}
	} else if proto == "" {
		proto = normalizeProtocol(req.Format)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		rf.Facts.Agent = rf.Agent
		rf.Facts.Folder = rf.Folder
		return rf
	}
	rf.HasBody = true
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil || root == nil {
		rf.Facts.Agent = rf.Agent
		rf.Facts.Folder = rf.Folder
		return rf
	}
	if proto == "" {
		proto = inferProtocol(root)
	}
	rf.Protocol = proto
	var parsed parsedRequest
	switch proto {
	case "openai":
		parsed = parseChatRequest(root)
	case "openai-response":
		parsed = parseResponsesRequest(root)
	case "claude":
		parsed = parseClaudeRequest(root)
	case "gemini":
		parsed = parseGeminiRequest(root)
	default:
		rf.Protocol = ""
	}
	rf.EffortRaw = parsed.effortRaw
	rf.Effort = parsed.effort
	rf.Images = parsed.images
	rf.Facts.TokensKnown = true
	rf.TokensEstimated = true
	rf.Facts.Tokens = estimateRequestTokens(root)
	rf.Facts.Images = parsed.images > 0
	rf.Facts.Effort = parsed.effort
	rf.Facts.Agent = rf.Agent
	rf.Facts.Folder = rf.Folder
	rf.Facts.System = append([]string(nil), parsed.system...)
	rf.UserCount = len(parsed.users)
	if len(parsed.users) > 0 {
		last := parsed.users[len(parsed.users)-1]
		text := clipText(last.text)
		rf.ClassifyText = text
		rf.LastImages = last.images
		rf.Facts.Message = text
		for _, b := range last.blocks {
			rf.Facts.Last = append(rf.Facts.Last, clipText(b))
		}
		norm := normalizeTurnText(last.text)
		if norm == "" {
			norm = fmt.Sprintf("images:%d", last.images)
		}
		sum := sha256.Sum256([]byte(norm))
		rf.TurnDigest = hex.EncodeToString(sum[:])
		rf.HasTurnHistory = len(parsed.users) >= 2
	}
	return rf
}

func metadataString(metadata map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := metadata[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func headerString(h map[string][]string, keys ...string) string {
	if len(h) == 0 {
		return ""
	}
	// Header maps in tests may not be canonicalized; check exact keys first
	// then canonical case-insensitive lookup.
	for _, k := range keys {
		if vals := h[k]; len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
			return strings.TrimSpace(vals[0])
		}
	}
	for _, k := range keys {
		for hk, vals := range h {
			if strings.EqualFold(hk, k) && len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
				return strings.TrimSpace(vals[0])
			}
		}
	}
	return ""
}

func agentFromRequest(req execRequest) string {
	// Only explicit host metadata or documented client declaration headers
	// identify an agent. Never infer it from User-Agent.
	v := metadataString(req.Metadata, "agent", "agent_id", "proxy_id", "client", "client_name")
	if v == "" {
		v = headerString(req.Headers, "X-Magpie-Agent", "X-Agent-Id", "X-Proxy-Id", "X-Client-Agent")
	}
	v = strings.ToLower(strings.TrimSpace(v))
	if len([]rune(v)) > 100 {
		v = string([]rune(v)[:100])
	}
	return v
}

func folderFromRequest(req execRequest) string {
	v := metadataString(req.Metadata, "folder", "working_directory", "workdir", "cwd")
	if v == "" {
		v = headerString(req.Headers, "X-Magpie-Folder", "X-Working-Directory", "X-Workdir")
	}
	v = strings.TrimSpace(v)
	if len([]rune(v)) > 1024 {
		v = string([]rune(v)[:1024])
	}
	return v
}

func requestSessionID(req execRequest) string {
	if v := reliableSessionID(req); v != "" {
		return v
	}
	if scope := callerScopeOf(req); scope == "" {
		return ""
	}
	return strings.TrimSpace(headerString(req.Headers, "X-Session-Id", "Session-Id", "X-Codex-Session-Id"))
}

func reliableSessionID(req execRequest) string {
	return strings.TrimSpace(metadataString(req.Metadata, "canonical_session_id", "execution_session_id"))
}

func callerScopeOf(req execRequest) string {
	return strings.TrimSpace(metadataString(req.Metadata, pluginapi.CallerScopeMetadataKey))
}

func normalizeProtocol(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "openai", "chat", "openai-chat", "openai_chat":
		return "openai"
	case "openai-response", "openai-responses", "openai_response", "openai_responses", "responses":
		return "openai-response"
	case "claude", "anthropic":
		return "claude"
	case "gemini", "google":
		return "gemini"
	}
	return ""
}

func inferProtocol(root map[string]any) string {
	if _, ok := root["contents"]; ok {
		return "gemini"
	}
	if _, ok := root["systemInstruction"]; ok {
		return "gemini"
	}
	if _, ok := root["system_instruction"]; ok {
		return "gemini"
	}
	if _, ok := root["generationConfig"]; ok {
		return "gemini"
	}
	if _, ok := root["generation_config"]; ok {
		return "gemini"
	}
	if _, ok := root["input"]; ok {
		return "openai-response"
	}
	if _, ok := root["instructions"]; ok {
		return "openai-response"
	}
	if _, ok := root["system"]; ok {
		return "claude"
	}
	if msgs, ok := root["messages"].([]any); ok {
		for _, raw := range msgs {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			switch c := m["content"].(type) {
			case []any:
				for _, rb := range c {
					b, ok := rb.(map[string]any)
					if !ok {
						continue
					}
					switch lowerStr(stringField(b, "type")) {
					case "tool_result", "tool_use", "thinking", "redacted_thinking", "image":
						return "claude"
					case "image_url", "input_image", "input_text":
						return "openai"
					}
				}
			}
		}
		return "openai"
	}
	return ""
}

func parseChatRequest(root map[string]any) parsedRequest {
	var p parsedRequest
	msgs, _ := root["messages"].([]any)
	for _, raw := range msgs {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch lowerStr(stringField(m, "role")) {
		case "system", "developer":
			p.addSystem(systemTextBlocks(m["content"]))
		case "user":
			blocks, images := chatUserContent(m["content"])
			p.addUser(blocks, images)
		}
	}
	p.effortRaw, p.effort = extractChatEffort(root)
	return p
}

func parseResponsesRequest(root map[string]any) parsedRequest {
	var p parsedRequest
	if s, ok := root["instructions"].(string); ok && strings.TrimSpace(s) != "" {
		p.addSystem([]string{s})
	}
	switch inp := root["input"].(type) {
	case string:
		if strings.TrimSpace(inp) != "" {
			p.addUser([]string{inp}, 0)
		}
	case []any:
		for _, raw := range inp {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			typ := lowerStr(stringField(m, "type"))
			role := lowerStr(stringField(m, "role"))
			switch typ {
			case "function_call_output", "custom_tool_call_output", "local_shell_call_output", "computer_call_output", "tool_call_output", "mcp_call_output":
				continue
			}
			switch role {
			case "system", "developer":
				p.addSystem(systemTextBlocks(m["content"]))
			case "user":
				blocks, images := responsesUserContent(m["content"])
				p.addUser(blocks, images)
			}
		}
	}
	p.effortRaw, p.effort = extractResponsesEffort(root)
	return p
}

func parseClaudeRequest(root map[string]any) parsedRequest {
	var p parsedRequest
	if sys, ok := root["system"]; ok {
		p.addSystem(systemTextBlocks(sys))
	}
	msgs, _ := root["messages"].([]any)
	for _, raw := range msgs {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch lowerStr(stringField(m, "role")) {
		case "system", "developer":
			p.addSystem(systemTextBlocks(m["content"]))
		case "user":
			blocks, images := claudeUserContent(m["content"])
			p.addUser(blocks, images)
		}
	}
	p.effortRaw, p.effort = extractClaudeEffort(root)
	return p
}

func parseGeminiRequest(root map[string]any) parsedRequest {
	var p parsedRequest
	for _, key := range []string{"systemInstruction", "system_instruction"} {
		if v, ok := root[key]; ok {
			p.addSystem(geminiSystemText(v))
		}
	}
	if v, ok := root["system"]; ok {
		if s, ok := v.(string); ok {
			p.addSystem([]string{s})
		} else {
			p.addSystem(systemTextBlocks(v))
		}
	}
	contents, _ := root["contents"].([]any)
	for _, raw := range contents {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		role := lowerStr(stringField(m, "role"))
		if role == "" {
			role = "user"
		}
		switch role {
		case "system", "developer":
			p.addSystem(geminiPartsText(m["parts"]))
		case "user":
			blocks, images := geminiUserParts(m["parts"])
			p.addUser(blocks, images)
		}
	}
	p.effortRaw, p.effort = extractGeminiEffort(root)
	return p
}

func lowerStr(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func stringField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok {
			return s
		}
	}
	return ""
}

func mapField(m map[string]any, keys ...string) map[string]any {
	for _, k := range keys {
		if v, ok := m[k].(map[string]any); ok {
			return v
		}
	}
	return nil
}

func intField(m map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			switch n := v.(type) {
			case float64:
				return int(n), true
			case int:
				return n, true
			case int64:
				return int(n), true
			case json.Number:
				if i, err := n.Int64(); err == nil {
					return int(i), true
				}
			case string:
				if i, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
					return i, true
				}
			}
		}
	}
	return 0, false
}

func systemTextBlocks(v any) []string {
	switch x := v.(type) {
	case string:
		if strings.TrimSpace(x) == "" {
			return nil
		}
		return []string{x}
	case []any:
		var out []string
		for _, raw := range x {
			m, ok := raw.(map[string]any)
			if !ok {
				if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
					out = append(out, s)
				}
				continue
			}
			typ := lowerStr(stringField(m, "type"))
			if typ != "" && typ != "text" && typ != "input_text" {
				continue
			}
			if s := stringField(m, "text"); strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
		return out
	case map[string]any:
		if s := stringField(x, "text"); strings.TrimSpace(s) != "" {
			return []string{s}
		}
	}
	return nil
}

func chatUserContent(content any) ([]string, int) {
	var blocks []string
	images := 0
	switch x := content.(type) {
	case string:
		if strings.TrimSpace(x) != "" {
			blocks = append(blocks, x)
		}
	case []any:
		for _, raw := range x {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			typ := lowerStr(stringField(m, "type"))
			switch typ {
			case "text", "input_text":
				if s := stringField(m, "text"); strings.TrimSpace(s) != "" {
					blocks = append(blocks, s)
				}
			case "image_url", "input_image":
				images++
			case "tool_result", "function_result", "tool_output", "tool_use", "function_call", "input_file", "file":
				// Never inspect nested tool outputs or files.
			case "":
				if s := stringField(m, "text"); strings.TrimSpace(s) != "" {
					blocks = append(blocks, s)
				}
			}
		}
	}
	return blocks, images
}

func responsesUserContent(content any) ([]string, int) {
	var blocks []string
	images := 0
	switch x := content.(type) {
	case string:
		if strings.TrimSpace(x) != "" {
			blocks = append(blocks, x)
		}
	case []any:
		for _, raw := range x {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			switch lowerStr(stringField(m, "type")) {
			case "input_text", "text":
				if s := stringField(m, "text"); strings.TrimSpace(s) != "" {
					blocks = append(blocks, s)
				}
			case "input_image":
				images++
			case "input_file", "tool_result", "function_call_output", "output_text", "refusal":
			}
		}
	}
	return blocks, images
}

func claudeUserContent(content any) ([]string, int) {
	var blocks []string
	images := 0
	switch x := content.(type) {
	case string:
		if strings.TrimSpace(x) != "" {
			blocks = append(blocks, x)
		}
	case []any:
		for _, raw := range x {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			switch lowerStr(stringField(m, "type")) {
			case "text":
				if s := stringField(m, "text"); strings.TrimSpace(s) != "" {
					blocks = append(blocks, s)
				}
			case "image":
				images++
			case "tool_result", "tool_use", "thinking", "redacted_thinking", "server_tool_use", "web_search_tool_result":
				// Tool results (including embedded images) and assistant
				// thinking blocks never count as human input.
			}
		}
	}
	return blocks, images
}

func geminiPartsText(v any) []string {
	parts, _ := v.([]any)
	var out []string
	for _, raw := range parts {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if s := stringField(m, "text"); strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func geminiSystemText(v any) []string {
	if s, ok := v.(string); ok {
		if strings.TrimSpace(s) == "" {
			return nil
		}
		return []string{s}
	}
	if m, ok := v.(map[string]any); ok {
		return geminiPartsText(m["parts"])
	}
	if arr, ok := v.([]any); ok {
		return geminiPartsText(arr)
	}
	return nil
}

func geminiUserParts(v any) ([]string, int) {
	parts, _ := v.([]any)
	var blocks []string
	images := 0
	for _, raw := range parts {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if s := stringField(m, "text"); strings.TrimSpace(s) != "" {
			blocks = append(blocks, s)
		}
		for _, key := range []string{"inlineData", "inline_data", "fileData", "file_data"} {
			part, ok := m[key].(map[string]any)
			if !ok {
				continue
			}
			mime := strings.ToLower(strings.TrimSpace(stringField(part, "mimeType", "mime_type", "mediaType", "media_type")))
			if strings.HasPrefix(mime, "image/") {
				images++
			}
		}
	}
	return blocks, images
}

func normalizeEffortValue(raw string) (normalized string) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	switch raw {
	case "off", "none", "disabled", "disable", "false", "0":
		return "off"
	case "on", "auto", "enabled", "enable", "true":
		return "on"
	}
	for _, lvl := range router.Efforts {
		if raw == lvl {
			return lvl
		}
	}
	return ""
}

func extractChatEffort(root map[string]any) (raw, val string) {
	if s, ok := root["reasoning_effort"].(string); ok {
		raw = strings.TrimSpace(s)
		val = normalizeEffortValue(s)
		return raw, val
	}
	if m, ok := root["reasoning"].(map[string]any); ok {
		if s, ok := m["effort"].(string); ok {
			raw = strings.TrimSpace(s)
			val = normalizeEffortValue(s)
		}
	}
	return raw, val
}

func extractResponsesEffort(root map[string]any) (raw, val string) {
	if m, ok := root["reasoning"].(map[string]any); ok {
		if s, ok := m["effort"].(string); ok {
			raw = strings.TrimSpace(s)
			val = normalizeEffortValue(s)
			return
		}
	}
	if s, ok := root["reasoning_effort"].(string); ok {
		raw = strings.TrimSpace(s)
		val = normalizeEffortValue(s)
	}
	return
}

func extractClaudeEffort(root map[string]any) (raw, val string) {
	off := false
	named := ""
	if oc := mapField(root, "output_config", "outputConfig"); oc != nil {
		if s, ok := oc["effort"].(string); ok {
			raw = strings.TrimSpace(s)
			nv := normalizeEffortValue(s)
			if nv == "off" {
				off = true
			} else if nv != "" && nv != "on" {
				named = nv
			} else if nv == "on" {
				named = "on"
			}
		}
	}
	thinking := ""
	if th := mapField(root, "thinking"); th != nil {
		switch lowerStr(stringField(th, "type")) {
		case "disabled":
			off = true
			if raw == "" {
				raw = "disabled"
			}
		case "adaptive":
			thinking = "on"
		case "enabled":
			if budget, ok := intField(th, "budget_tokens", "budgetTokens"); ok {
				if budget <= 0 {
					off = true
					if raw == "" {
						raw = "0"
					}
				} else {
					thinking = "on"
				}
			} else {
				thinking = "on"
			}
		}
	}
	if off {
		return raw, "off"
	}
	if named != "" {
		return raw, named
	}
	if thinking == "on" {
		return raw, "on"
	}
	return raw, ""
}

func extractGeminiEffort(root map[string]any) (raw, val string) {
	gen := mapField(root, "generationConfig", "generation_config")
	if gen == nil {
		return "", ""
	}
	tc := mapField(gen, "thinkingConfig", "thinking_config")
	if tc != nil {
		if s, ok := tc["thinkingLevel"].(string); ok && strings.TrimSpace(s) != "" {
			raw = strings.TrimSpace(s)
			return raw, normalizeEffortValue(s)
		}
		if s, ok := tc["thinking_level"].(string); ok && strings.TrimSpace(s) != "" {
			raw = strings.TrimSpace(s)
			return raw, normalizeEffortValue(s)
		}
		if budget, ok := intField(tc, "thinkingBudget", "thinking_budget"); ok {
			raw = strconv.Itoa(budget)
			if budget <= 0 {
				return raw, "off"
			}
			return raw, "on"
		}
	}
	if s, ok := gen["thinkingLevel"].(string); ok && strings.TrimSpace(s) != "" {
		raw = strings.TrimSpace(s)
		return raw, normalizeEffortValue(s)
	}
	if s, ok := gen["thinking_level"].(string); ok && strings.TrimSpace(s) != "" {
		raw = strings.TrimSpace(s)
		return raw, normalizeEffortValue(s)
	}
	return "", ""
}

func normalizeTurnText(s string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
}

// lastUserText returns the last human turn text for compatibility with older
// call sites and tests. It does not borrow earlier text for a pure-image turn.
func lastUserText(raw []byte) string {
	var root map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &root) != nil || root == nil {
		return ""
	}
	var p parsedRequest
	switch inferProtocol(root) {
	case "openai":
		p = parseChatRequest(root)
	case "openai-response":
		p = parseResponsesRequest(root)
	case "claude":
		p = parseClaudeRequest(root)
	case "gemini":
		p = parseGeminiRequest(root)
	}
	if len(p.users) == 0 {
		return ""
	}
	return clipText(p.users[len(p.users)-1].text)
}

func clipText(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > maxFactTextRunes {
		r = r[len(r)-maxFactTextRunes:]
	}
	return string(r)
}

func clipHead(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > max {
		r = r[:max]
	}
	return string(r)
}

// estimateRequestTokens ports the approximate Magpie byte-based estimate
// (text, args and tool descriptions divided by four). It is explicitly an
// estimate and is never reported as exact usage.
func estimateRequestTokens(root map[string]any) int {
	n := estimateTextBytes(root)
	if n <= 0 {
		return 0
	}
	return n / 4
}

func estimateTextBytes(v any) int {
	switch x := v.(type) {
	case string:
		return len(x)
	case []any:
		total := 0
		for _, item := range x {
			total += estimateTextBytes(item)
		}
		return total
	case map[string]any:
		total := 0
		for k, val := range x {
			if skipEstimateKey(k) {
				continue
			}
			total += estimateTextBytes(val)
		}
		return total
	}
	return 0
}

func skipEstimateKey(k string) bool {
	switch strings.ToLower(k) {
	case "role", "type", "model", "object", "id", "created", "format",
		"source", "data", "image_url", "inlinedata", "inline_data",
		"filedata", "file_data", "mime_type", "mimetype", "media_type",
		"mediatype", "detail", "url", "file_id", "fileid",
		"reasoning_effort", "effort", "thinkinglevel", "thinking_level",
		"thinkingbudget", "thinking_budget", "encoding":
		return true
	}
	return false
}

// RewriteEffort applies one resolved reasoning level to an independent copy
// of the client request for the verified protocol shapes. It never writes
// into the original bytes, never converts a fixed thinking budget into an
// unknown level, and reports false when the target shape is not supported.
func RewriteEffort(body []byte, protocol, level string) ([]byte, bool) {
	level = strings.ToLower(strings.TrimSpace(level))
	if level == "" || level == "off" || body == nil {
		return body, false
	}
	if !isSupportedEffortLevel(level) {
		return body, false
	}
	protocol = normalizeProtocol(protocol)
	if protocol == "" {
		return body, false
	}
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil || root == nil {
		return body, false
	}
	applied := false
	switch protocol {
	case "openai":
		root["reasoning_effort"] = level
		applied = true
	case "openai-response":
		reasoning, exists := root["reasoning"]
		if !exists || reasoning == nil {
			root["reasoning"] = map[string]any{"effort": level}
			applied = true
		} else if m, ok := reasoning.(map[string]any); ok {
			m["effort"] = level
			applied = true
		}
	case "claude":
		thinking := mapField(root, "thinking")
		if thinking != nil {
			typ := lowerStr(stringField(thinking, "type"))
			if typ == "disabled" {
				return body, false
			}
			if budget, ok := intField(thinking, "budget_tokens", "budgetTokens"); ok && budget > 0 && typ != "adaptive" {
				// Fixed-budget thinking: do not replace with a named level.
				return body, false
			}
		}
		key := ""
		if _, ok := root["output_config"].(map[string]any); ok {
			key = "output_config"
		} else if _, ok := root["outputConfig"].(map[string]any); ok {
			key = "outputConfig"
		}
		if key == "" {
			for _, existing := range []string{"output_config", "outputConfig"} {
				if v, ok := root[existing]; ok && v != nil {
					if _, isMap := v.(map[string]any); !isMap {
						return body, false
					}
				}
			}
			// A non-off, non-fixed-budget Claude request is a named-level
			// target: write output_config.effort on an independent copy.
			m := map[string]any{}
			root["output_config"] = m
			m["effort"] = level
			applied = true
		} else {
			m := root[key].(map[string]any)
			m["effort"] = level
			applied = true
		}
	case "gemini":
		genKey, camel := "", true
		if _, ok := root["generationConfig"].(map[string]any); ok {
			genKey = "generationConfig"
		} else if _, ok := root["generation_config"].(map[string]any); ok {
			genKey, camel = "generation_config", false
		}
		if genKey == "" {
			for _, existing := range []string{"generationConfig", "generation_config"} {
				if v, ok := root[existing]; ok && v != nil {
					if _, isMap := v.(map[string]any); !isMap {
						return body, false
					}
				}
			}
			genKey = "generationConfig"
			root[genKey] = map[string]any{}
		}
		gen := root[genKey].(map[string]any)
		tcKey, levelKey, otherLevelKey, budgetKey := "thinkingConfig", "thinkingLevel", "thinking_level", "thinkingBudget"
		if !camel {
			tcKey, levelKey, otherLevelKey, budgetKey = "thinking_config", "thinking_level", "thinkingLevel", "thinking_budget"
		}
		chosenKey := tcKey
		tc, ok := gen[tcKey].(map[string]any)
		if !ok {
			// Respect a sibling snake/camel thinking config style if present.
			altKey := "thinking_config"
			if !camel {
				altKey = "thinkingConfig"
			}
			if alt, okAlt := gen[altKey].(map[string]any); okAlt {
				tc = alt
				chosenKey = altKey
				if altKey == "thinking_config" {
					levelKey, otherLevelKey, budgetKey = "thinking_level", "thinkingLevel", "thinking_budget"
				} else {
					levelKey, otherLevelKey, budgetKey = "thinkingLevel", "thinking_level", "thinkingBudget"
				}
			}
		}
		if tc == nil {
			// A generationConfig without thinking controls is treated as a
			// named-level capable target; budget-style bodies are excluded
			// below before writing.
			tc = map[string]any{}
			gen[tcKey] = tc
			chosenKey = tcKey
		}
		if _, hasNamed := tc[levelKey]; !hasNamed {
			if _, hasOther := tc[otherLevelKey]; !hasOther {
				if budget, okBudget := intField(tc, budgetKey, "thinkingBudget", "thinking_budget"); okBudget && budget > 0 {
					return body, false
				}
			}
		}
		delete(tc, otherLevelKey)
		tc[levelKey] = level
		// Also clean a conflicting sibling level field if both naming styles
		// were present in the same thinking config.
		if chosenKey != "thinkingConfig" {
			if other, okOther := gen["thinkingConfig"].(map[string]any); okOther {
				delete(other, "thinkingLevel")
			}
		}
		if chosenKey != "thinking_config" {
			if other, okOther := gen["thinking_config"].(map[string]any); okOther {
				delete(other, "thinking_level")
			}
		}
		applied = true
	}
	if !applied {
		return body, false
	}
	out, err := json.Marshal(root)
	if err != nil {
		return body, false
	}
	return out, true
}

func isSupportedEffortLevel(s string) bool {
	for _, l := range router.Efforts {
		if s == l {
			return true
		}
	}
	return false
}

// streamPayloadHasContent reports whether one raw upstream stream payload
// carries meaningful text, content or tool-call fragments rather than only
// metadata, heartbeats, role announcements, usage or end markers.
func streamPayloadHasContent(payload []byte, protocol string) bool {
	if len(payload) == 0 {
		return false
	}
	datas := streamPayloadData(payload)
	if len(datas) == 0 {
		return false
	}
	for _, d := range datas {
		d = strings.TrimSpace(d)
		if d == "" || d == "[DONE]" || strings.EqualFold(d, "ping") {
			continue
		}
		var v any
		if err := json.Unmarshal([]byte(d), &v); err != nil {
			// Unknown non-JSON upstream data is treated as opaque content.
			return true
		}
		if jsonStreamHasContent(v, protocol) {
			return true
		}
	}
	return false
}

func streamPayloadData(payload []byte) []string {
	s := string(payload)
	if !strings.Contains(s, "data:") {
		t := strings.TrimSpace(s)
		if t == "" || strings.HasPrefix(t, ":") || strings.HasPrefix(t, "event:") || strings.HasPrefix(t, "id:") || strings.HasPrefix(t, "retry:") {
			return nil
		}
		return []string{t}
	}
	var out []string
	var cur []string
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.Join(cur, "\n"))
			cur = nil
		}
	}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, "\n")
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimPrefix(line, "data:")
			val = strings.TrimPrefix(val, " ")
			cur = append(cur, val)
			continue
		}
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "id:") || strings.HasPrefix(line, "retry:") {
			continue
		}
	}
	flush()
	return out
}

func jsonStreamHasContent(v any, protocol string) bool {
	switch x := v.(type) {
	case []any:
		for _, item := range x {
			if jsonStreamHasContent(item, protocol) {
				return true
			}
		}
		return false
	case map[string]any:
		if e, ok := x["error"]; ok && e != nil {
			return false
		}
		if s, ok := x["delta"].(string); ok && s != "" {
			return true
		}
		if s, ok := x["text"].(string); ok && s != "" {
			return true
		}
		if choices, ok := x["choices"].([]any); ok {
			for _, raw := range choices {
				cm, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if delta, ok := cm["delta"].(map[string]any); ok && deltaHasContent(delta) {
					return true
				}
				if msg, ok := cm["message"].(map[string]any); ok {
					if s, ok := msg["content"].(string); ok && s != "" {
						return true
					}
					if tc, ok := msg["tool_calls"].([]any); ok && len(tc) > 0 {
						return true
					}
				}
				if s, ok := cm["text"].(string); ok && s != "" {
					return true
				}
			}
		}
		if cands, ok := x["candidates"].([]any); ok {
			for _, raw := range cands {
				cm, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				content, _ := cm["content"].(map[string]any)
				parts, _ := content["parts"].([]any)
				for _, rp := range parts {
					pm, ok := rp.(map[string]any)
					if !ok {
						continue
					}
					if s, ok := pm["text"].(string); ok && s != "" {
						return true
					}
					for _, k := range []string{"functionCall", "function_call", "inlineData", "inline_data", "executableCode", "executable_code"} {
						if val, ok := pm[k]; ok && val != nil {
							return true
						}
					}
				}
			}
		}
		if delta, ok := x["delta"].(map[string]any); ok && deltaHasContent(delta) {
			return true
		}
		typ := lowerStr(stringField(x, "type"))
		switch typ {
		case "content_block_delta":
			if delta, ok := x["delta"].(map[string]any); ok && deltaHasContent(delta) {
				return true
			}
		case "content_block_start":
			if cb, ok := x["content_block"].(map[string]any); ok {
				cbt := lowerStr(stringField(cb, "type"))
				if cbt == "tool_use" || cbt == "server_tool_use" {
					return true
				}
				if s, ok := cb["text"].(string); ok && s != "" {
					return true
				}
				if s, ok := cb["thinking"].(string); ok && s != "" {
					return true
				}
			}
		case "message_start", "message_delta", "message_stop", "content_block_stop", "ping":
			return false
		case "response.output_item.added", "response.output_item.done":
			if item, ok := x["item"].(map[string]any); ok {
				it := lowerStr(stringField(item, "type"))
				if strings.HasPrefix(it, "function_call") || it == "custom_tool_call" || it == "mcp_call" || it == "computer_call" {
					return true
				}
				if s, ok := item["arguments"].(string); ok && s != "" {
					return true
				}
				if content, ok := item["content"].([]any); ok && len(content) > 0 && jsonStreamHasContent(map[string]any{"content": content}, protocol) {
					return true
				}
			}
		}
		if strings.HasSuffix(typ, ".delta") {
			if s, ok := x["delta"].(string); ok && s != "" {
				return true
			}
			if d, ok := x["delta"].(map[string]any); ok && deltaHasContent(d) {
				return true
			}
		}
		if content, ok := x["content"].(string); ok && content != "" {
			return true
		}
		if content, ok := x["content"].([]any); ok {
			for _, part := range content {
				pm, ok := part.(map[string]any)
				if !ok {
					continue
				}
				if s, ok := pm["text"].(string); ok && s != "" {
					return true
				}
				pt := lowerStr(stringField(pm, "type"))
				if pt == "tool_use" || pt == "tool_call" || pt == "function_call" {
					return true
				}
			}
		}
		if output, ok := x["output"].([]any); ok {
			for _, item := range output {
				if jsonStreamHasContent(item, protocol) {
					return true
				}
			}
		}
		if resp, ok := x["response"].(map[string]any); ok {
			if jsonStreamHasContent(resp, protocol) {
				return true
			}
		}
		if s, ok := x["output_text"].(string); ok && s != "" {
			return true
		}
		if s, ok := x["partial_json"].(string); ok && s != "" {
			return true
		}
		if s, ok := x["arguments"].(string); ok && s != "" {
			return true
		}
		if tc, ok := x["tool_calls"].([]any); ok && len(tc) > 0 {
			return true
		}
		if fc, ok := x["function_call"].(map[string]any); ok && len(fc) > 0 {
			return true
		}
	}
	return false
}

func deltaHasContent(d map[string]any) bool {
	for _, k := range []string{"content", "text", "thinking", "partial_json", "reasoning_content", "reasoning", "arguments"} {
		if s, ok := d[k].(string); ok && s != "" {
			return true
		}
	}
	if tc, ok := d["tool_calls"].([]any); ok && len(tc) > 0 {
		return true
	}
	if fc, ok := d["function_call"].(map[string]any); ok && len(fc) > 0 {
		return true
	}
	if _, ok := d["tool_use"]; ok {
		return true
	}
	return false
}
