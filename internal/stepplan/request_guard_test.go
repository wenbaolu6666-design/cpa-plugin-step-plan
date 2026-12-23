package stepplan

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func buildToolPayload(t *testing.T, schema map[string]any) map[string]json.RawMessage {
	t.Helper()
	params, err := json.Marshal(schema)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	fn, err := json.Marshal(map[string]any{
		"name":       "automation_update",
		"parameters": json.RawMessage(params),
	})
	if err != nil {
		t.Fatalf("marshal function: %v", err)
	}
	tools, err := json.Marshal([]any{
		map[string]any{"type": "function", "function": json.RawMessage(fn)},
	})
	if err != nil {
		t.Fatalf("marshal tools: %v", err)
	}
	return map[string]json.RawMessage{"tools": tools}
}

func decodeToolSchema(t *testing.T, body map[string]json.RawMessage) map[string]any {
	t.Helper()
	var tools []map[string]json.RawMessage
	if err := json.Unmarshal(body["tools"], &tools); err != nil {
		t.Fatalf("unmarshal tools: %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("expected one tool, got %d", len(tools))
	}
	var fn map[string]json.RawMessage
	if err := json.Unmarshal(tools[0]["function"], &fn); err != nil {
		t.Fatalf("unmarshal function: %v", err)
	}
	var schema map[string]any
	if err := json.Unmarshal(fn["parameters"], &schema); err != nil {
		t.Fatalf("unmarshal parameters: %v", err)
	}
	return schema
}

func TestSanitizeToolSchemasFlattensTopLevelOneOf(t *testing.T) {
	body := buildToolPayload(t, map[string]any{
		"oneOf": []any{
			map[string]any{
				"type":       "object",
				"properties": map[string]any{"id": map[string]any{"type": "string"}},
				"required":   []any{"id"},
			},
			map[string]any{
				"type":       "object",
				"properties": map[string]any{"mode": map[string]any{"type": "string"}},
				"required":   []any{"mode"},
			},
		},
	})
	if !sanitizeToolSchemas(body) {
		t.Fatal("expected sanitizeToolSchemas to report a change")
	}
	schema := decodeToolSchema(t, body)
	if schema["type"] != "object" {
		t.Fatalf("expected object type, got %v", schema["type"])
	}
	for _, key := range []string{"oneOf", "anyOf", "allOf", "enum", "const", "not"} {
		if _, ok := schema[key]; ok {
			t.Fatalf("expected top level %s to be removed", key)
		}
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok || len(props) != 2 {
		t.Fatalf("expected merged properties, got %v", schema["properties"])
	}
	if _, ok := props["id"]; !ok {
		t.Fatal("expected merged property id")
	}
	if _, ok := props["mode"]; !ok {
		t.Fatal("expected merged property mode")
	}
}

func TestSanitizeToolSchemasKeepsValidSchema(t *testing.T) {
	body := buildToolPayload(t, map[string]any{
		"type":       "object",
		"properties": map[string]any{"id": map[string]any{"type": "string"}},
		"required":   []any{"id"},
	})
	if sanitizeToolSchemas(body) {
		t.Fatal("expected valid schema to stay untouched")
	}
}

func TestPreserveOriginalContextRestoresMissingSummary(t *testing.T) {
	original, err := json.Marshal(map[string]any{
		"instructions": "SYSTEM-INSTRUCTIONS",
		"input": []any{
			map[string]any{
				"type":    "message",
				"role":    "user",
				"content": []any{map[string]any{"type": "input_text", "text": "keep-me"}},
			},
			map[string]any{
				"type":    "compaction",
				"summary": "COMPACTED-TASK-SUMMARY",
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal original: %v", err)
	}
	payload, err := json.Marshal(map[string]any{
		"model": "step-5",
		"messages": []any{
			map[string]any{"role": "system", "content": "SYSTEM-INSTRUCTIONS"},
			map[string]any{"role": "user", "content": "keep-me"},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(payload, &body); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	restored := preserveOriginalContext(original, "responses", body)
	if restored != 1 {
		t.Fatalf("expected exactly one restored item, got %d", restored)
	}
	var messages []map[string]any
	if err := json.Unmarshal(body["messages"], &messages); err != nil {
		t.Fatalf("unmarshal messages: %v", err)
	}
	found := false
	for _, message := range messages {
		content, _ := message["content"].(string)
		if strings.Contains(content, "COMPACTED-TASK-SUMMARY") {
			found = true
		}
		if strings.Contains(content, "keep-me") && strings.Contains(content, restoredContextPrefix) {
			t.Fatal("already present content must not be restored again")
		}
	}
	if !found {
		t.Fatal("expected compaction summary to be restored")
	}
}

func TestPreserveOriginalContextNoopWhenEverythingPresent(t *testing.T) {
	original, err := json.Marshal(map[string]any{
		"instructions": "SYSTEM-INSTRUCTIONS",
		"input": []any{
			map[string]any{
				"type":    "message",
				"role":    "user",
				"content": []any{map[string]any{"type": "input_text", "text": "keep-me"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal original: %v", err)
	}
	payload, err := json.Marshal(map[string]any{
		"model": "step-5",
		"messages": []any{
			map[string]any{"role": "system", "content": "SYSTEM-INSTRUCTIONS"},
			map[string]any{"role": "user", "content": "keep-me"},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(payload, &body); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if restored := preserveOriginalContext(original, "responses", body); restored != 0 {
		t.Fatalf("expected no restoration, got %d", restored)
	}
}

func TestPreserveOriginalContextIgnoresChatCompletionsOriginal(t *testing.T) {
	original, err := json.Marshal(map[string]any{
		"model":    "step-5",
		"messages": []any{map[string]any{"role": "user", "content": "keep-me"}},
	})
	if err != nil {
		t.Fatalf("marshal original: %v", err)
	}
	payload, err := json.Marshal(map[string]any{
		"model":    "step-5",
		"messages": []any{map[string]any{"role": "user", "content": "keep-me"}},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(payload, &body); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if restored := preserveOriginalContext(original, "chat-completions", body); restored != 0 {
		t.Fatalf("expected no restoration for chat completions source, got %d", restored)
	}
}

func TestBodyWithoutReasoningEffort(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"model":            "step-5",
		"reasoning_effort": "max",
		"reasoning":        map[string]any{"effort": "max", "summary": "auto"},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	retryBody, ok := bodyWithoutReasoningEffort(payload)
	if !ok {
		t.Fatal("expected reasoning effort to be removed")
	}
	if strings.Contains(string(retryBody), "reasoning_effort") {
		t.Fatalf("expected reasoning_effort to be dropped, got %s", string(retryBody))
	}
	var decoded map[string]any
	if err := json.Unmarshal(retryBody, &decoded); err != nil {
		t.Fatalf("unmarshal retry body: %v", err)
	}
	reasoning, ok := decoded["reasoning"].(map[string]any)
	if !ok {
		t.Fatal("expected reasoning object to be preserved")
	}
	if _, exists := reasoning["effort"]; exists {
		t.Fatal("expected reasoning.effort to be removed")
	}
	if _, exists := reasoning["summary"]; !exists {
		t.Fatal("expected reasoning.summary to be preserved")
	}
}

func TestRequiresNoReasoningEffortWithTools(t *testing.T) {
	upstream := errors.New("model request failed: Step Plan returned HTTP 400 (Bad request: Function tools with reasoning_effort are not supported for MaaS in /v1/chat/completions. To use function tools, use /v1/responses or set reasoning_effort to none)")
	if !requiresNoReasoningEffortWithTools(upstream) {
		t.Fatal("expected upstream tools plus reasoning effort rejection to be detected")
	}
	if requiresNoReasoningEffortWithTools(errors.New("Step Plan returned HTTP 503")) {
		t.Fatal("unrelated errors must not trigger the fallback")
	}
	if requiresNoReasoningEffortWithTools(nil) {
		t.Fatal("nil error must not trigger the fallback")
	}
}

func TestSanitizeEmptyToolCallsDropsBrokenCallAndPairedOutput(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"model": "step-5",
		"messages": []any{
			map[string]any{"role": "user", "content": "继续"},
			map[string]any{
				"role":    "assistant",
				"content": "",
				"tool_calls": []any{
					map[string]any{
						"id":       "call_broken",
						"type":     "function",
						"function": map[string]any{"name": "", "arguments": "{}"},
					},
				},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_broken", "content": "unsupported call: "},
			map[string]any{
				"role":    "assistant",
				"content": "保留正文",
				"tool_calls": []any{
					map[string]any{
						"id":       "call_blank",
						"type":     "function",
						"function": map[string]any{"name": "   ", "arguments": "{}"},
					},
					map[string]any{
						"id":       "call_ok",
						"type":     "function",
						"function": map[string]any{"name": "exec_command", "arguments": `{"cmd":"echo hi"}`},
					},
				},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_blank", "content": "unsupported call: "},
			map[string]any{"role": "tool", "tool_call_id": "call_ok", "content": "hi"},
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	guarded := applyRequestGuards(payload, nil, "openai-response")
	var decoded struct {
		Messages []struct {
			Role       string `json:"role"`
			Content    string `json:"content"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(guarded, &decoded); err != nil {
		t.Fatalf("unmarshal guarded: %v", err)
	}
	if len(decoded.Messages) != 3 {
		t.Fatalf("expected 3 messages after cleanup, got %d: %s", len(decoded.Messages), string(guarded))
	}
	if decoded.Messages[1].Content != "保留正文" || len(decoded.Messages[1].ToolCalls) != 1 || decoded.Messages[1].ToolCalls[0].ID != "call_ok" {
		t.Fatalf("expected valid call and assistant text to be preserved, got %+v", decoded.Messages[1])
	}
	if decoded.Messages[2].Role != "tool" || decoded.Messages[2].ToolCallID != "call_ok" {
		t.Fatalf("expected matching valid tool response to be preserved, got %+v", decoded.Messages[2])
	}
}

func TestChatGuardKeepsOtherToolsAndReusedIDs(t *testing.T) {
	raw := []byte(`{"messages":[
        {"role":"assistant","content":null,"tool_calls":[{"id":"old","type":"function","function":{"name":""}}]},
        {"role":"tool","tool_call_id":"old","content":"discard"},
        {"role":"assistant","content":"keep","tool_calls":[{"id":"old","type":"function","function":{"name":"lookup","arguments":"{}"}},{"id":"free","type":"custom","custom":{"name":"patch","input":"test"}}]},
        {"role":"tool","tool_call_id":"old","content":"valid-result"},
        {"role":"tool","tool_call_id":"free","content":"custom-result"}
    ]}`)
	got := string(applyRequestGuards(raw, nil, "openai"))
	if strings.Contains(got, "discard") || !strings.Contains(got, "valid-result") || !strings.Contains(got, "custom-result") || !strings.Contains(got, "lookup") {
		t.Fatalf("wrong cleanup: %s", got)
	}
}
