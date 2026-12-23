package main

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestFactsFromRequestProtocols(t *testing.T) {
	cases := []struct {
		name     string
		format   string
		body     string
		wantText string
		wantSys  string
		wantEff  string
		images   int
	}{
		{
			name: "chat", format: "openai",
			body:     `{"messages":[{"role":"system","content":"sys"},{"role":"user","content":[{"type":"text","text":"hello"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}],"reasoning_effort":"high"}`,
			wantText: "hello", wantSys: "sys", wantEff: "high", images: 1,
		},
		{
			name: "responses", format: "openai-response",
			body:     `{"instructions":"sysr","reasoning":{"effort":"medium"},"input":[{"role":"user","content":[{"type":"input_text","text":"task"}]},{"type":"function_call_output","output":"ignore"}]}`,
			wantText: "task", wantSys: "sysr", wantEff: "medium",
		},
		{
			name: "claude", format: "claude",
			body:     `{"system":[{"type":"text","text":"sysc"}],"output_config":{"effort":"xhigh"},"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image","source":{"type":"base64","data":"AAAA"}}]},{"role":"assistant","content":"ok"},{"role":"user","content":[{"type":"tool_result","content":[{"type":"text","text":"tool out"},{"type":"image","source":{"type":"base64","data":"BBBB"}}]}]}]}`,
			wantText: "hi", wantSys: "sysc", wantEff: "xhigh", images: 1,
		},
		{
			name: "gemini", format: "gemini",
			body:     `{"systemInstruction":{"parts":[{"text":"sysg"}]},"generationConfig":{"thinkingConfig":{"thinkingLevel":"low"}},"contents":[{"role":"user","parts":[{"text":"g task"},{"inlineData":{"mimeType":"image/png","data":"AAAA"}}]}]}`,
			wantText: "g task", wantSys: "sysg", wantEff: "low", images: 1,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := execRequest{ExecutorRequest: pluginapi.ExecutorRequest{SourceFormat: c.format, Format: c.format, OriginalRequest: []byte(c.body)}}
			f := FactsFromRequest(req)
			if f.Protocol != c.format {
				t.Fatalf("protocol=%q want %q", f.Protocol, c.format)
			}
			if f.ClassifyText != c.wantText || f.Facts.Message != c.wantText {
				t.Fatalf("text=%q facts.message=%q want %q", f.ClassifyText, f.Facts.Message, c.wantText)
			}
			if len(f.Facts.System) == 0 || f.Facts.System[0] != c.wantSys {
				t.Fatalf("system=%v want %q", f.Facts.System, c.wantSys)
			}
			if f.Effort != c.wantEff || f.Facts.Effort != c.wantEff {
				t.Fatalf("effort=%q facts=%q want %q", f.Effort, f.Facts.Effort, c.wantEff)
			}
			if f.Images != c.images || f.Facts.Images != (c.images > 0) || f.LastImages != c.images {
				t.Fatalf("images=%d last=%d facts=%v want %d", f.Images, f.LastImages, f.Facts.Images, c.images)
			}
			if !f.Facts.TokensKnown || !f.TokensEstimated || f.Facts.Tokens <= 0 {
				t.Fatalf("token estimate missing: %+v", f.Facts)
			}
			if f.UserCount != 1 || f.TurnDigest == "" {
				t.Fatalf("turn facts=%d/%q", f.UserCount, f.TurnDigest)
			}
		})
	}
}

func TestFactsPureImageTurnDoesNotBorrowEarlierText(t *testing.T) {
	body := `{"messages":[{"role":"user","content":"earlier"},{"role":"assistant","content":"ok"},{"role":"user","content":[{"type":"image","source":{"type":"base64","data":"AAAA"}}]}]}`
	req := execRequest{ExecutorRequest: pluginapi.ExecutorRequest{SourceFormat: "claude", OriginalRequest: []byte(body)}}
	f := FactsFromRequest(req)
	if f.ClassifyText != "" || f.Facts.Message != "" || len(f.Facts.Last) != 0 {
		t.Fatalf("pure-image turn borrowed earlier text: %+v", f)
	}
	if f.LastImages != 1 || !f.Facts.Images || f.UserCount != 2 || !f.HasTurnHistory || f.TurnDigest == "" {
		t.Fatalf("pure-image turn facts incomplete: %+v", f)
	}
}

func TestFactsMetadataAndEffortOff(t *testing.T) {
	req := execRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			SourceFormat: "openai",
			Metadata: map[string]any{
				pluginapi.CallerScopeMetadataKey: "scope-a",
				"execution_session_id":           "exec-1",
				"cwd":                            "/work/app",
				"agent":                          "Codex",
			},
			OriginalRequest: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"none"}`),
		},
	}
	f := FactsFromRequest(req)
	if f.Facts.Folder != "/work/app" || f.Facts.Agent != "codex" || f.Facts.Effort != "off" {
		t.Fatalf("metadata facts=%+v", f.Facts)
	}
	if f.CallerScope != "scope-a" || f.SessionID != "exec-1" || f.ReliableSessionID != "exec-1" {
		t.Fatalf("identity scope=%q session=%q reliable=%q", f.CallerScope, f.SessionID, f.ReliableSessionID)
	}
	// User-Agent is never adopted as an agent identity.
	req2 := execRequest{ExecutorRequest: pluginapi.ExecutorRequest{Headers: map[string][]string{"User-Agent": {"SomeAgent/1.0"}}}}
	if got := FactsFromRequest(req2).Facts.Agent; got != "" {
		t.Fatalf("User-Agent leaked into agent: %q", got)
	}
	gem := FactsFromRequest(execRequest{ExecutorRequest: pluginapi.ExecutorRequest{
		SourceFormat:    "gemini",
		OriginalRequest: []byte(`{"generationConfig":{"thinkingConfig":{"thinkingBudget":0}},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
	}})
	if gem.Effort != "off" {
		t.Fatalf("gemini budget 0 effort=%q", gem.Effort)
	}
	claude := FactsFromRequest(execRequest{ExecutorRequest: pluginapi.ExecutorRequest{
		SourceFormat:    "claude",
		OriginalRequest: []byte(`{"thinking":{"type":"enabled","budget_tokens":2048},"messages":[{"role":"user","content":"hi"}]}`),
	}})
	if claude.Effort != "on" {
		t.Fatalf("claude fixed budget effort=%q", claude.Effort)
	}
}

func TestEstimateTokensFixedVector(t *testing.T) {
	f := FactsFromRequest(execRequest{ExecutorRequest: pluginapi.ExecutorRequest{
		SourceFormat:    "openai",
		OriginalRequest: []byte(`{"messages":[{"role":"user","content":"hello world"}]}`),
	}})
	if !f.Facts.TokensKnown || f.Facts.Tokens != 2 {
		t.Fatalf("token estimate=%d known=%v want 2", f.Facts.Tokens, f.Facts.TokensKnown)
	}
	bad := FactsFromRequest(execRequest{ExecutorRequest: pluginapi.ExecutorRequest{SourceFormat: "openai", OriginalRequest: []byte("not-json")}})
	if bad.Facts.TokensKnown {
		t.Fatal("malformed body must not claim known tokens")
	}
}

func TestRewriteEffortProtocols(t *testing.T) {
	// Chat
	out, ok := RewriteEffort([]byte(`{"model":"m","temperature":0.5,"messages":[]}`), "openai", "high")
	if !ok || !bodyContains(out, `"reasoning_effort":"high"`) || !bodyContains(out, `"temperature":0.5`) {
		t.Fatalf("chat rewrite: %s ok=%v", out, ok)
	}
	// Responses
	out, ok = RewriteEffort([]byte(`{"model":"m","reasoning":{"summary":"auto"},"input":"hi"}`), "openai-response", "xhigh")
	if !ok || !bodyContains(out, `"effort":"xhigh"`) || !bodyContains(out, `"summary":"auto"`) {
		t.Fatalf("responses rewrite: %s ok=%v", out, ok)
	}
	// Claude adaptive + existing output_config preserves extra fields
	out, ok = RewriteEffort([]byte(`{"thinking":{"type":"adaptive"},"output_config":{"format":{"type":"json_schema"}}}`), "claude", "xhigh")
	if !ok || !bodyContains(out, `"effort":"xhigh"`) || !bodyContains(out, `"json_schema"`) {
		t.Fatalf("claude rewrite: %s ok=%v", out, ok)
	}
	// Claude bare request (no thinking) is a named-level target too.
	out, ok = RewriteEffort([]byte(`{"model":"m","messages":[]}`), "claude", "high")
	if !ok || !bodyContains(out, `"output_config"`) || !bodyContains(out, `"effort":"high"`) {
		t.Fatalf("claude bare rewrite: %s ok=%v", out, ok)
	}
	// Claude fixed budget is never converted to a named level
	budgetBody := []byte(`{"thinking":{"type":"enabled","budget_tokens":2048},"model":"m"}`)
	if out, ok = RewriteEffort(budgetBody, "claude", "high"); ok || string(out) != string(budgetBody) {
		t.Fatalf("claude budget body changed: %s ok=%v", out, ok)
	}
	// Gemini camel existing + conflicting snake level cleanup
	out, ok = RewriteEffort([]byte(`{"generationConfig":{"thinkingConfig":{"thinking_level":"low","includeThoughts":true}}}`), "gemini", "high")
	if !ok || !bodyContains(out, `"thinkingLevel":"high"`) || bodyContains(out, `"thinking_level"`) || !bodyContains(out, `"includeThoughts":true`) {
		t.Fatalf("gemini rewrite: %s ok=%v", out, ok)
	}
	budgetGem := []byte(`{"generationConfig":{"thinkingConfig":{"thinkingBudget":2048}}}`)
	if out, ok = RewriteEffort(budgetGem, "gemini", "high"); ok || string(out) != string(budgetGem) {
		t.Fatalf("gemini budget body changed: %s ok=%v", out, ok)
	}
	out, ok = RewriteEffort([]byte(`{"generation_config":{"thinking_config":{"include_thoughts":true}}}`), "gemini", "medium")
	if !ok || !bodyContains(out, `"thinking_level":"medium"`) || !bodyContains(out, `"include_thoughts":true`) {
		t.Fatalf("gemini snake rewrite: %s ok=%v", out, ok)
	}
	// Gemini bare request creates camelCase generationConfig.thinkingConfig.
	out, ok = RewriteEffort([]byte(`{"contents":[]}`), "gemini", "high")
	if !ok || !bodyContains(out, `"generationConfig"`) || !bodyContains(out, `"thinkingLevel":"high"`) {
		t.Fatalf("gemini bare rewrite: %s ok=%v", out, ok)
	}
	// Explicit off and unknown protocol never write
	orig := []byte(`{"messages":[]}`)
	if out, ok = RewriteEffort(orig, "openai", "off"); ok || string(out) != string(orig) {
		t.Fatalf("off must not rewrite: %s ok=%v", out, ok)
	}
	if out, ok = RewriteEffort(orig, "unknown", "high"); ok || string(out) != string(orig) {
		t.Fatalf("unknown protocol must not rewrite: %s ok=%v", out, ok)
	}
}

func TestStreamPayloadHasContent(t *testing.T) {
	cases := []struct {
		name     string
		protocol string
		payload  string
		want     bool
	}{
		{"chat-role-metadata", "openai", `data: {"choices":[{"delta":{"role":"assistant"}}]}` + "\n\n", false},
		{"chat-usage-metadata", "openai", `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"total_tokens":3}}` + "\n\n", false},
		{"chat-content", "openai", `data: {"choices":[{"delta":{"content":"hi"}}]}` + "\n\n", true},
		{"chat-tool-call", "openai", `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1"}]}}]}` + "\n\n", true},
		{"claude-message-start", "claude", `event: message_start
data: {"type":"message_start","message":{"id":"msg_1"}}

`, false},
		{"claude-empty-block-start", "claude", `data: {"type":"content_block_start","content_block":{"type":"text","text":""}}` + "\n\n", false},
		{"claude-tool-start", "claude", `data: {"type":"content_block_start","content_block":{"type":"tool_use","id":"toolu_1","name":"bash"}}` + "\n\n", true},
		{"claude-text-delta", "claude", `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}` + "\n\n", true},
		{"claude-input-json", "claude", `data: {"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{"a":"}}` + "\n\n", true},
		{"gemini-usage-only", "gemini", `data: {"usageMetadata":{"totalTokenCount":3}}` + "\n\n", false},
		{"gemini-text", "gemini", `data: {"candidates":[{"content":{"parts":[{"text":"hi"}]}}]}` + "\n\n", true},
		{"gemini-tool", "gemini", `data: {"candidates":[{"content":{"parts":[{"functionCall":{"name":"bash"}}]}}]}` + "\n\n", true},
		{"responses-created", "openai-response", `event: response.created
data: {"type":"response.created","response":{"id":"r_1"}}

`, false},
		{"responses-delta", "openai-response", `data: {"type":"response.output_text.delta","delta":"hi"}` + "\n\n", true},
		{"done", "openai", "data: [DONE]\n\n", false},
		{"heartbeat", "openai", ": ping\n\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := streamPayloadHasContent([]byte(c.payload), c.protocol); got != c.want {
				t.Fatalf("got %v want %v", got, c.want)
			}
		})
	}
}
