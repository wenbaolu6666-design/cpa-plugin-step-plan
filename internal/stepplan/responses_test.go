package stepplan

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestResponsesProtocolRequested(t *testing.T) {
	chatPayload, err := json.Marshal(map[string]any{"model": "step-5", "messages": []any{}})
	if err != nil {
		t.Fatalf("marshal chat payload: %v", err)
	}
	responsesPayload, err := json.Marshal(map[string]any{"model": "step-5", "input": []any{}})
	if err != nil {
		t.Fatalf("marshal responses payload: %v", err)
	}
	if responsesProtocolRequested("chat-completions", responsesPayload) {
		t.Fatal("explicit chat format must win over payload shape")
	}
	if !responsesProtocolRequested("openai-response", chatPayload) {
		t.Fatal("explicit responses format must be honored")
	}
	if !responsesProtocolRequested("", responsesPayload) {
		t.Fatal("payload shape fallback should detect responses")
	}
	if responsesProtocolRequested("", chatPayload) {
		t.Fatal("chat payload must not be treated as responses")
	}
}

func TestResponsesRequestBodyRewritesModelAndSanitizesTools(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"model": "step-plan/step-5-research",
		"input": []any{map[string]any{"type": "message", "role": "user", "content": "hi"}},
		"tools": []any{map[string]any{
			"type": "function",
			"name": "automation_update",
			"parameters": map[string]any{
				"oneOf": []any{
					map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "string"}}},
					map[string]any{"type": "object", "properties": map[string]any{"mode": map[string]any{"type": "string"}}},
				},
			},
		}},
		"reasoning": map[string]any{"effort": "xhigh"},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	out, err := responsesRequestBody(payload, "step-5", true)
	if err != nil {
		t.Fatalf("responsesRequestBody: %v", err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(out, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if rawString(body["model"]) != "step-5" {
		t.Fatalf("expected upstream model, got %s", rawString(body["model"]))
	}
	if string(body["stream"]) != "true" {
		t.Fatalf("expected stream true, got %s", string(body["stream"]))
	}
	var tools []map[string]json.RawMessage
	if err := json.Unmarshal(body["tools"], &tools); err != nil {
		t.Fatalf("unmarshal tools: %v", err)
	}
	var schema map[string]any
	if err := json.Unmarshal(tools[0]["parameters"], &schema); err != nil {
		t.Fatalf("unmarshal parameters: %v", err)
	}
	if schema["type"] != "object" {
		t.Fatalf("expected object schema, got %v", schema["type"])
	}
	if _, ok := schema["oneOf"]; ok {
		t.Fatal("expected top level oneOf to be flattened")
	}
	var reasoning map[string]json.RawMessage
	if err := json.Unmarshal(body["reasoning"], &reasoning); err != nil {
		t.Fatalf("unmarshal reasoning: %v", err)
	}
	if rawString(reasoning["effort"]) != "xhigh" {
		t.Fatal("reasoning effort must be preserved on the responses channel")
	}
}

func TestResponsesToChatRequestBody(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"model":        "step-plan/step-5",
		"instructions": "SYS",
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "hello"}}},
			map[string]any{"type": "function_call", "call_id": "c1", "name": "f", "arguments": "{}"},
			map[string]any{"type": "function_call_output", "call_id": "c1", "output": "ok"},
		},
		"tools":             []any{map[string]any{"type": "function", "name": "f", "parameters": map[string]any{"type": "object"}}},
		"reasoning":         map[string]any{"effort": "high"},
		"max_output_tokens": 1024,
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	out, err := responsesToChatRequestBody(payload, "step-5", true)
	if err != nil {
		t.Fatalf("responsesToChatRequestBody: %v", err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(out, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if rawString(body["model"]) != "step-5" {
		t.Fatalf("expected upstream model, got %s", rawString(body["model"]))
	}
	if rawString(body["reasoning_effort"]) != "high" {
		t.Fatalf("expected reasoning_effort high, got %s", rawString(body["reasoning_effort"]))
	}
	var messages []map[string]any
	if err := json.Unmarshal(body["messages"], &messages); err != nil {
		t.Fatalf("unmarshal messages: %v", err)
	}
	if len(messages) != 4 {
		t.Fatalf("expected 4 messages, got %d", len(messages))
	}
	if messages[0]["role"] != "system" || messages[0]["content"] != "SYS" {
		t.Fatalf("expected leading system message, got %v", messages[0])
	}
	if messages[1]["role"] != "user" || messages[1]["content"] != "hello" {
		t.Fatalf("expected user message, got %v", messages[1])
	}
	if messages[2]["role"] != "assistant" {
		t.Fatalf("expected assistant tool call message, got %v", messages[2])
	}
	if messages[3]["role"] != "tool" || messages[3]["tool_call_id"] != "c1" {
		t.Fatalf("expected tool result message, got %v", messages[3])
	}
	var tools []map[string]any
	if err := json.Unmarshal(body["tools"], &tools); err != nil {
		t.Fatalf("unmarshal tools: %v", err)
	}
	function, ok := tools[0]["function"].(map[string]any)
	if !ok || function["name"] != "f" {
		t.Fatalf("expected nested chat function tool, got %v", tools[0])
	}
}

func TestResponsesStreamEventsDetectsCompletion(t *testing.T) {
	stream := "event: response.created\n" +
		"data: {\"type\":\"response.created\",\"response\":{\"model\":\"upstream\",\"status\":\"in_progress\"}}\n\n" +
		"event: response.completed\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"model\":\"upstream\",\"status\":\"completed\"}}\n\n"
	var emitted [][]byte
	err := responsesStreamEvents(strings.NewReader(stream), "research", "step-5", func(chunk []byte) error {
		emitted = append(emitted, chunk)
		return nil
	})
	if err != nil {
		t.Fatalf("expected completed stream, got %v", err)
	}
	if len(emitted) != 2 {
		t.Fatalf("expected 2 events, got %d", len(emitted))
	}
	if !strings.Contains(string(emitted[0]), "\"model\":\"step-5\"") {
		t.Fatalf("expected model normalization, got %s", string(emitted[0]))
	}
	if !strings.Contains(string(emitted[1]), "\"service_tier\":\"research\"") {
		t.Fatalf("expected service tier injection, got %s", string(emitted[1]))
	}
}

func TestResponsesStreamEventsReportsTruncation(t *testing.T) {
	stream := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n"
	err := responsesStreamEvents(strings.NewReader(stream), "research", "step-5", func(chunk []byte) error {
		return nil
	})
	if err == nil {
		t.Fatal("expected truncation to be reported")
	}
}
